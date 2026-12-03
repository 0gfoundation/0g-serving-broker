//go:build integration

package ctrl

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/tee"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// Review comments 3 and 4 on PR #547, end to end through the real invoice
// path against a fake spml:
//   - the spml is down: nothing changes in spml_payout (state was persisted
//     before the POST), and the next round re-sends the identical invoice;
//   - the spml answers: an OK node is marked invoiced with its pending set
//     cleared; a "not in my ledger" refusal un-accrues exactly that fee and
//     clears the hash so the node is not wedged, and its cut leaves the cut
//     row; only then is the verifier cut invoiced, in a request of its own,
//     for the accepted requests alone (review item 2, 2026-12-02);
//   - with nothing left to invoice, no request is sent.
func TestInvoiceFailureKeepsStateAndRetryResendsSameInvoice(t *testing.T) {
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
	c.contract = &providercontract.ProviderContract{ProviderAddress: "0xprovider"}
	c.spmlPayoutEnabled = true
	c.spmlVerifierCutBps = 1000

	var (
		mu     sync.Mutex
		bodies []invoiceRequest
		down   = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req invoiceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sort.Slice(req.Invoices, func(i, j int) bool { return req.Invoices[i].NodeID < req.Invoices[j].NodeID })
		mu.Lock()
		bodies = append(bodies, req)
		isDown := down
		mu.Unlock()
		if r.Header.Get("ZG-Body-Sig") == "" {
			http.Error(w, "unsigned invoice", http.StatusUnauthorized)
			return
		}
		if isDown {
			http.Error(w, "spml unavailable", http.StatusInternalServerError)
			return
		}
		resp := invoiceResponse{OK: true, Epoch: req.Epoch, Cut: &invoiceResult{NodeID: model.VerifierCutNode, OK: true}}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: true}
			if it.NodeID == "node_1" {
				res.OK = false
				res.Failures = []string{"h5: not in my ledger (never verified here)"}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL

	seed := []model.SpmlPayout{
		{Node: "node_0", Cumulative: "1350", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900", Cut: "100", Bps: "1000"}, {Hash: "h2", Fee: "450", Cut: "50", Bps: "1000"}})},
		{Node: "node_1", Cumulative: "270", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h5", Fee: "270", Cut: "30", Bps: "1000"}})},
		{Node: model.VerifierCutNode, Cumulative: "180", Epoch: 7, PendingCovered: db.EncodeCovered(nil)},
	}
	for _, st := range seed {
		if err := c.db.UpsertSpmlPayout(st); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	requests := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(bodies)
	}

	// 1. Spml down: a failed POST changes nothing. No cut is sent: every cut
	//    still belongs to a pending hash.
	c.settleSpmlPayout(ctx)
	if requests() != 1 {
		t.Fatalf("expected 1 invoice attempt, got %d", requests())
	}
	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range seed {
		got := states[want.Node]
		if got.Invoiced || got.Cumulative != want.Cumulative || got.PendingCovered != want.PendingCovered || got.Epoch != want.Epoch {
			t.Fatalf("state changed after a failed invoice: %s = %+v, want %+v", want.Node, got, want)
		}
	}

	// 2. Spml back: the retry is the identical invoice, then the answer is
	//    applied, then the cut of the accepted hashes alone is invoiced.
	mu.Lock()
	down = false
	mu.Unlock()
	c.settleSpmlPayout(ctx)
	if requests() != 3 {
		t.Fatalf("expected 3 invoice attempts, got %d", requests())
	}
	mu.Lock()
	first, second, cutReq := bodies[0], bodies[1], bodies[2]
	mu.Unlock()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("retry sent a different invoice:\n first=%+v\nsecond=%+v", first, second)
	}
	if len(second.Invoices) != 2 || second.Cut != nil || second.Epoch != 7 || second.CutBps != 1000 || second.Provider != "0xprovider" {
		t.Fatalf("invoice shape: %+v", second)
	}
	if len(cutReq.Invoices) != 0 || cutReq.Cut == nil || *cutReq.Cut != "150" {
		t.Fatalf("cut invoice: %+v (want cut 150 = 180 less h5's refused 30, no node items)", cutReq)
	}
	states, err = c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_0"]; !st.Invoiced || st.Cumulative != "1350" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node_0 after OK: %+v", st)
	}
	if st := states["node_1"]; st.Cumulative != "0" || !st.Invoiced || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node_1 after 'not in my ledger': %+v (want fee un-accrued, hash dropped, not wedged)", st)
	}
	if st := states[model.VerifierCutNode]; !st.Invoiced || st.Cumulative != "150" {
		t.Fatalf("verifier cut after OK: %+v", st)
	}

	// 3. Everything acknowledged: no request goes out.
	c.settleSpmlPayout(ctx)
	if requests() != 3 {
		t.Fatalf("invoice sent with nothing pending (%d attempts)", requests())
	}
}

// The invoice path loads the payout rows, talks to the spml, then records the
// answer. The event process's reconciliation can accrue into the same row in
// between (it is the recovery path for a broker that died after the receipt).
// The answer must not overwrite that accrual: the row keeps the higher
// cumulative and the new pending hash, stays un-invoiced, and the next
// invoice carries the new hash while the spml reports the old ones as
// already covered.
func TestInvoiceAnswerDoesNotOverwriteConcurrentAccrual(t *testing.T) {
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
	c.contract = &providercontract.ProviderContract{ProviderAddress: "0xprovider"}
	c.spmlPayoutEnabled = true
	c.spmlVerifierCutBps = 1000

	var (
		mu     sync.Mutex
		bodies []invoiceRequest
		race   = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req invoiceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, req)
		doRace := race
		mu.Unlock()
		if doRace {
			// Layer 2 lands while the POST is in flight: +900 for h9.
			if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: "node_0", Cumulative: "2250", Epoch: 8,
				PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900"}, {Hash: "h2", Fee: "450"}, {Hash: "h9", Fee: "900"}})}); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		resp := invoiceResponse{OK: true, Epoch: req.Epoch}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: true}
			if !doRace {
				// second round: h1/h2 were vouched by the first answer
				for _, h := range it.Covered {
					if h != "h9" {
						res.OK = false
						res.Failures = append(res.Failures, h+": already covered by an earlier voucher")
					}
				}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL

	if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: "node_0", Cumulative: "1350", Epoch: 7,
		PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900"}, {Hash: "h2", Fee: "450"}})}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. OK answer for 1350/{h1,h2} arrives after the row moved to 2250/{h1,h2,h9}.
	c.settleSpmlPayout(ctx)
	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_0"]; st.Invoiced || st.Cumulative != "2250" || st.Epoch != 8 || len(decodeCovered(st.PendingCovered)) != 3 {
		t.Fatalf("concurrent accrual overwritten by the invoice answer: %+v", st)
	}

	// 2. Next round re-invoices 2250/{h1,h2,h9}; the spml says h1,h2 already covered -> they are dropped, cumulative kept.
	mu.Lock()
	race = false
	mu.Unlock()
	c.settleSpmlPayout(ctx)
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	if len(second.Invoices) != 1 || second.Invoices[0].Cumulative != "2250" || len(second.Invoices[0].Covered) != 3 {
		t.Fatalf("second invoice: %+v", second)
	}
	states, _ = c.loadPayoutStates()
	if st := states["node_0"]; st.Invoiced || st.Cumulative != "2250" || !reflect.DeepEqual(coveredHashes(decodeCovered(st.PendingCovered)), []string{"h9"}) {
		t.Fatalf("after reconciliation: %+v (want cumulative 2250, only h9 pending)", st)
	}

	// 3. Third round: only h9 is sent and accepted.
	c.settleSpmlPayout(ctx)
	states, _ = c.loadPayoutStates()
	if st := states["node_0"]; !st.Invoiced || st.Cumulative != "2250" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("after third round: %+v", st)
	}
	mu.Lock()
	n := len(bodies)
	mu.Unlock()
	if n != 3 {
		t.Fatalf("expected 3 invoices, got %d", n)
	}
}

// Review comment 4489874452 and review item 2 (2026-12-02) on PR #547, end
// to end through the invoice loop: a hash the spml refuses for good is
// un-accrued from its node AND its cut comes off the verifier-cut row; the cut
// voucher only ever covers accepted requests, so it is never issued above what
// the cut row ends up at, and node invoices are never affected.
func TestInvoiceUnaccruesCutOfRefusedHash(t *testing.T) {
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
	c.contract = &providercontract.ProviderContract{ProviderAddress: "0xprovider"}
	c.spmlPayoutEnabled = true
	c.spmlVerifierCutBps = 1000

	var (
		mu     sync.Mutex
		issued []string // every cut the spml vouched, in order
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req invoiceRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := invoiceResponse{OK: true, Epoch: req.Epoch}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: true}
			for _, h := range it.Covered {
				if h == "h2" {
					res.OK = false
					res.Failures = append(res.Failures, h+": not in my ledger (never verified here)")
				}
			}
			resp.Results = append(resp.Results, res)
		}
		if req.Cut != nil {
			mu.Lock()
			issued = append(issued, *req.Cut)
			mu.Unlock()
			resp.Cut = &invoiceResult{NodeID: model.VerifierCutNode, OK: true}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	ctx := context.Background()

	// h1 (900+100) and h2 (450+50) accrued; cut row holds both cuts, not yet vouched.
	if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: "node_0", Cumulative: "1350", Epoch: 7,
		PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "h1", Fee: "900", Cut: "100"}, {Hash: "h2", Fee: "450", Cut: "50"}})}); err != nil {
		t.Fatal(err)
	}

	// 0. Atomicity: a cut row that cannot absorb h2's cut (hand-edited to 20)
	//    fails the node's write as a whole — node_0 keeps 1350 with both hashes
	//    pending instead of losing h2's share while the verifier keeps its cut.
	if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: model.VerifierCutNode, Cumulative: "20", Epoch: 7, PendingCovered: "[]"}); err != nil {
		t.Fatal(err)
	}
	c.settleSpmlPayout(ctx)
	states, _ := c.loadPayoutStates()
	if st := states["node_0"]; st.Invoiced || st.Cumulative != "1350" || !reflect.DeepEqual(coveredHashes(decodeCovered(st.PendingCovered)), []string{"h1", "h2"}) {
		t.Fatalf("node after a failed cut un-accrue: %+v (want untouched: 1350, h1+h2 pending)", st)
	}
	if st := states[model.VerifierCutNode]; st.Cumulative != "20" {
		t.Fatalf("cut row after a failed un-accrue: %+v (want untouched 20)", st)
	}

	if err := c.db.UpsertSpmlPayout(model.SpmlPayout{Node: model.VerifierCutNode, Cumulative: "150", Epoch: 7, PendingCovered: "[]"}); err != nil {
		t.Fatal(err)
	}

	// 1. h2 refused for good: node loses h2's share (1350→900, h1 still
	//    pending), the cut row loses h2's cut (150→100), and no cut is
	//    vouched — all of it belongs to h1, which is still pending.
	c.settleSpmlPayout(ctx)
	states, _ = c.loadPayoutStates()
	if st := states["node_0"]; st.Invoiced || st.Cumulative != "900" || !reflect.DeepEqual(coveredHashes(decodeCovered(st.PendingCovered)), []string{"h1"}) {
		t.Fatalf("node after refusal: %+v (want 900, only h1 pending)", st)
	}
	if st := states[model.VerifierCutNode]; st.Invoiced || st.Cumulative != "100" {
		t.Fatalf("cut row after refusal: %+v (want 100, not invoiced)", st)
	}

	// 2. Node invoice 900/{h1} accepted, then the cut of h1 is vouched.
	c.settleSpmlPayout(ctx)
	states, _ = c.loadPayoutStates()
	if st := states["node_0"]; !st.Invoiced || st.Cumulative != "900" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node second round: %+v", st)
	}
	if st := states[model.VerifierCutNode]; !st.Invoiced || st.Cumulative != "100" {
		t.Fatalf("cut row second round: %+v (want 100, invoiced)", st)
	}

	// 3. Nothing pending: nothing is re-sent.
	c.settleSpmlPayout(ctx)
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(issued, []string{"100"}) {
		t.Fatalf("cuts vouched %v, want only [100]: never the refused h2's 50", issued)
	}
}
