//go:build integration

package ctrl

import (
	"context"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/tee"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

func setupPayoutReviewCtrl(t *testing.T, provider string, cutBps int64) *Ctrl {
	t.Helper()
	c := setupReconcileCtrl(t)
	if err := c.db.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := c.db.MigrateSPML(); err != nil {
		t.Fatal(err)
	}
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c.logger = testLogger()
	c.teeService = &tee.TeeService{ProviderSigner: priv}
	c.contract = &providercontract.ProviderContract{ProviderAddress: provider}
	c.spmlPayoutEnabled = true
	c.spmlVerifierCutBps = cutBps
	return c
}

// Re-review of 54092714 (PR #547, 2026-12-07), finding 1. The payee sweep has
// already succeeded; the spml then signs a new payee's first voucher and the
// response to that invoice is lost. The retry is answered "already covered",
// which is the only sign the broker ever gets that the voucher exists, so it
// has to lead to the payee being listed: with no further job and no restart,
// the next settlement round lists it.
func TestLostFirstVoucherResponseStillListsPayee(t *testing.T) {
	const (
		provider = "0x00000000000000000000000000000000000000f1"
		payee    = "0x00000000000000000000000000000000000000aa"
	)
	c := setupPayoutReviewCtrl(t, provider, 0)
	var (
		mu       sync.Mutex
		issued   bool
		invoices int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet { // the voucher list the sweep reads
			nodes := `{}`
			if issued {
				nodes = `{"node_0":{"cumulative":900,"voucher":{"node":"` + payee + `","provider":"` + provider + `"}}}`
			}
			_, _ = w.Write([]byte(`{"signer":"0x1","nodes":` + nodes + `}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req invoiceRequest
		if err := json.Unmarshal(raw, &req); err != nil || len(req.Invoices) != 1 {
			http.Error(w, "bad invoice", http.StatusBadRequest)
			return
		}
		invoices++
		if !issued {
			issued = true // signed and recorded, but the answer never arrives
			http.Error(w, "connection lost", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(invoiceResponse{Epoch: req.Epoch, Results: []invoiceResult{
			{NodeID: "node_0", Failures: []string{"h1: already covered by an earlier voucher"}}}})
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	var listed []common.Address
	c.ensureSpmlNode = func(_ context.Context, node common.Address) (bool, error) {
		listed = append(listed, node)
		return true, nil
	}
	ctx := context.Background()

	// The initial sweep completes: the spml has vouched for nobody yet.
	c.settleSpmlPayout(ctx)
	if !c.spmlPayeesSwept.Load() || len(listed) != 0 {
		t.Fatalf("initial sweep: swept=%v listed=%v, want true / none", c.spmlPayeesSwept.Load(), listed)
	}

	// node_0's first request settles.
	if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: "node_0", Cumulative: "900", Epoch: 7,
		PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900", Cut: "0", Bps: "0"}})}); err != nil {
		t.Fatal(err)
	}
	c.settleSpmlPayout(ctx) // the voucher is signed, its response is lost
	if len(listed) != 0 {
		t.Fatalf("listed %v before the broker knew of any voucher", listed)
	}
	c.settleSpmlPayout(ctx) // the retry: "already covered"
	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_0"]; !st.Invoiced || st.Cumulative != "900" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node after the retry: %+v (want invoiced, 900, nothing pending)", st)
	}
	c.settleSpmlPayout(ctx) // the next round: no traffic, nothing pending
	if len(listed) != 1 || listed[0] != common.HexToAddress(payee) || !c.spmlPayeesSwept.Load() {
		t.Fatalf("listed=%v swept=%v, want the payee listed once and the sweep complete", listed, c.spmlPayeesSwept.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if invoices != 2 {
		t.Fatalf("%d invoices sent, want 2 (the lost one and its retry)", invoices)
	}
}

// Re-review of 54092714 (PR #547, 2026-12-07), finding 2. be2c58da stored a
// pending entry's node fee and cut but not its rate. Such an entry, still
// pending when the configured rate changes, is invoiced at the rate its split
// was made at, so the spml (which recomputes the share at the declared rate)
// accepts it and the earned balance is kept.
func TestPreUpgradeEntrySurvivesRateChange(t *testing.T) {
	c := setupPayoutReviewCtrl(t, "0xprovider", 0) // the rate is 0 now; it was 10%
	gross := map[string]int64{"h1": 1000, "h2": 15}
	var (
		mu  sync.Mutex
		got []invoiceRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{}}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req invoiceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		resp := invoiceResponse{OK: true, Epoch: req.Epoch}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: true}
			for i, h := range it.Covered { // what payout.py validate does per hash
				want, _ := db.SplitFee(big.NewInt(gross[h]), req.CutBps)
				if i >= len(it.Fees) || it.Fees[i] != want.String() {
					res.OK = false
					res.Failures = append(res.Failures, h+": amount mismatch (got "+it.Fees[i]+", expected "+want.String()+")")
				}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL

	// The previous entry format: fee and cut, no "b". 15 at 10% is 14 + 1.
	for _, st := range []model.SpmlPayout{
		{Node: "node_0", Cumulative: "914", Epoch: 7, PendingCovered: `[{"h":"h1","f":"900","c":"100"},{"h":"h2","f":"14","c":"1"}]`},
		{Node: model.VerifierCutNode, Cumulative: "101", Epoch: 7, PendingCovered: db.EncodeCovered(nil)},
	} {
		if err := c.db.UpsertSpmlPayout(st); err != nil {
			t.Fatal(err)
		}
	}
	c.settleSpmlPayout(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || got[0].CutBps != 1000 || len(got[0].Invoices) != 1 || len(got[0].Invoices[0].Covered) != 2 {
		t.Fatalf("invoices %+v, want both entries in one request at their own 1000 bps", got)
	}
	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_0"]; !st.Invoiced || st.Cumulative != "914" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node: %+v (want the earned 914 kept and acknowledged)", st)
	}
	if st := states[model.VerifierCutNode]; st.Cumulative != "101" {
		t.Fatalf("cut row: %+v (want 101 kept)", st)
	}
}
