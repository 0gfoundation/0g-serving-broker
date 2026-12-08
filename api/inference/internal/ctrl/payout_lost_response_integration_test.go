//go:build integration

package ctrl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// The lost-response regressions (re-reviews of PR #547, 2026-12-07 and
// 2026-12-08). The spml signs a voucher and the response never reaches the
// broker; the broker re-sends. What the spml answers to that replay decides
// everything, so these tests run against the spml's own code when
// SPML_VERIFIER_HARNESS names it:
//
//	SPML_VERIFIER_HARNESS="<python> <0g-spml>/pipeline/tests/replay_harness.py"
//
// (the real invoice route, ledger and enforcing chain check; cut 0, fixed
// prices, enough deposited). Without it they run against replaySpmlModel,
// which follows the same order of decisions as that route.
const (
	replayProvider = "0x1111111111111111111111111111111111111111"
	replayPayee    = "0x2222222222222222222222222222222222222222"
	replayNode     = "gpu_0" // the harness knows h1 (worth 100) and h2 (40) of this node
)

// replaySpmlModel is serve_verifier.py's invoice route for one node, in the
// order it decides: the same cumulative again, naming no unpaid hash with a
// fee, returns the voucher already issued; hashes an earlier voucher paid are
// refused by name; then the chain
// check (delta == sum of fees); then a voucher is issued.
type replaySpmlModel struct {
	mu         sync.Mutex
	cumulative int64
	covered    map[string]bool
	voucher    string
}

func (m *replaySpmlModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Method == http.MethodGet {
		nodes := `{}`
		if m.voucher != "" {
			nodes = fmt.Sprintf(`{%q:{"cumulative":%d,"voucher":%s}}`, replayNode, m.cumulative, m.voucher)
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
	it := req.Invoices[0]
	cum, _ := strconv.ParseInt(it.Cumulative, 10, 64)
	answer := func(res string) {
		_, _ = fmt.Fprintf(w, `{"epoch":%d,"results":[%s]}`, req.Epoch, res)
	}
	var spent []string
	var fees int64
	unpaid := false
	for i, h := range it.Covered {
		var f int64
		if i < len(it.Fees) {
			f, _ = strconv.ParseInt(it.Fees[i], 10, 64)
		}
		fees += f
		if m.covered[h] {
			spent = append(spent, fmt.Sprintf("%q", h+": already covered by an earlier voucher"))
		} else if f != 0 {
			unpaid = true
		}
	}
	if m.voucher != "" && cum == m.cumulative && !unpaid {
		answer(fmt.Sprintf(`{"node_id":%q,"ok":true,"idempotent":true,"voucher":%s}`, it.NodeID, m.voucher))
		return
	}
	if len(spent) > 0 {
		answer(fmt.Sprintf(`{"node_id":%q,"ok":false,"failures":[%s]}`, it.NodeID, strings.Join(spent, ",")))
		return
	}
	if cum-m.cumulative != fees {
		answer(fmt.Sprintf(`{"node_id":%q,"ok":false,"failures":["delta %d is not the sum of fees %d"]}`, it.NodeID, cum-m.cumulative, fees))
		return
	}
	if m.covered == nil {
		m.covered = map[string]bool{}
	}
	for _, h := range it.Covered {
		m.covered[h] = true
	}
	m.cumulative = cum
	m.voucher = fmt.Sprintf(`{"node":%q,"provider":%q,"cumulative":"%d"}`, replayPayee, replayProvider, cum)
	answer(fmt.Sprintf(`{"node_id":%q,"ok":true,"voucher":%s}`, it.NodeID, m.voucher))
}

// replaySpml is the spml the broker under test talks to (the harness when
// configured, the model otherwise) behind a front that can lose responses:
// while *lose > 0 an invoice is delivered and handled, and its answer dropped.
// invoices counts the invoice POSTs that reached the spml.
func replaySpml(t *testing.T) (srv *httptest.Server, lose, invoices *int) {
	t.Helper()
	var upstream http.Handler = &replaySpmlModel{}
	if harness := os.Getenv("SPML_VERIFIER_HARNESS"); harness != "" {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		_, port, _ := net.SplitHostPort(addr)
		argv := append(strings.Fields(harness), port)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start spml harness: %v", err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			if resp, err := http.Get("http://" + addr + "/v1/payout/vouchers"); err == nil {
				_ = resp.Body.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("spml harness did not come up")
			}
		}
		upstream = httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr})
		t.Log("running against the spml harness")
	}
	var mu sync.Mutex
	lose, invoices = new(int), new(int)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPost {
			upstream.ServeHTTP(w, r)
			return
		}
		*invoices++
		if *lose > 0 {
			*lose--
			upstream.ServeHTTP(httptest.NewRecorder(), r) // handled; the answer never arrives
			http.Error(w, "connection lost", http.StatusBadGateway)
			return
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, lose, invoices
}

type replayFixture struct {
	c        *Ctrl
	listed   *[]common.Address
	lose     *int
	invoices *int
}

func setupReplay(t *testing.T) replayFixture {
	t.Helper()
	c := setupPayoutReviewCtrl(t, replayProvider, 0)
	srv, lose, invoices := replaySpml(t)
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	listed := new([]common.Address)
	c.ensureSpmlNode = func(_ context.Context, node common.Address) (bool, error) {
		*listed = append(*listed, node)
		return true, nil
	}
	// The initial sweep completes: the spml has vouched for nobody yet.
	c.settleSpmlPayout(context.Background())
	if !c.spmlPayeesSwept.Load() || len(*listed) != 0 {
		t.Fatalf("initial sweep: swept=%v listed=%v, want true / none", c.spmlPayeesSwept.Load(), *listed)
	}
	return replayFixture{c, listed, lose, invoices}
}

// accrue is what settlement does to the node's row: add to the cumulative and
// append the pending entries.
func (f replayFixture) accrue(t *testing.T, cumulative string, pending ...db.CoveredEntry) {
	t.Helper()
	if err := f.c.db.UpsertSpmlPayout(model.SpmlPayout{Node: replayNode, Cumulative: cumulative, Epoch: 7,
		PendingCovered: db.EncodeCovered(pending)}); err != nil {
		t.Fatal(err)
	}
}

// check asserts the broker's row, what the spml has issued, and the payee
// listing.
func (f replayFixture) check(t *testing.T, when, cumulative string, pending int, issued string, listed int) {
	t.Helper()
	states, err := f.c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	st := states[replayNode]
	if st.Cumulative != cumulative || len(decodeCovered(st.PendingCovered)) != pending || st.Invoiced != (pending == 0) {
		t.Fatalf("%s: broker row %+v, want cumulative %s with %d pending", when, st, cumulative, pending)
	}
	ledger, err := f.c.fetchSpmlVouchers(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Trim(string(ledger.Nodes[replayNode].Cumulative), `"`); got != issued {
		t.Fatalf("%s: the spml has issued %q, want %q", when, got, issued)
	}
	if len(*f.listed) != listed || (listed == 1 && (*f.listed)[0] != common.HexToAddress(replayPayee)) {
		t.Fatalf("%s: listed %v, want %d listing(s) of the payee", when, *f.listed, listed)
	}
}

var (
	replayH1 = db.CoveredEntry{Hash: "h1", Fee: "100", Cut: "0", Bps: "0"}
	replayH2 = db.CoveredEntry{Hash: "h2", Fee: "40", Cut: "0", Bps: "0"}
)

// Exact replay. A new payee's first voucher is signed and its response lost;
// the node gets no further work. The re-sent invoice must get the payee
// listed, clear the pending hash, and issue nothing more.
func TestLostVoucherResponseExactReplay(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	*f.lose = 1
	f.c.settleSpmlPayout(ctx) // the voucher is signed, its response is lost
	f.check(t, "after the lost response", "100", 1, "100", 0)

	f.c.settleSpmlPayout(ctx) // the same invoice again, no new traffic
	f.check(t, "after the replay", "100", 0, "100", 1)

	f.c.settleSpmlPayout(ctx) // and nothing more happens after that
	f.check(t, "one round later", "100", 0, "100", 1)
	if *f.invoices != 2 {
		t.Fatalf("%d invoices sent, want 2 (the lost one and its replay)", *f.invoices)
	}
}

// Replay after new work accrued. The lost voucher covered h1 (100); h2 (40)
// settles before the retry. Only h2's share may be added, the payee must be
// listed, and nothing may stay pending.
func TestLostVoucherResponseThenNewWork(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	*f.lose = 1
	f.c.settleSpmlPayout(ctx) // the voucher for h1 is signed, its response is lost
	f.check(t, "after the lost response", "100", 1, "100", 0)

	f.accrue(t, "140", replayH1, replayH2)
	f.c.settleSpmlPayout(ctx) // h1 + h2: the spml names h1 as already covered
	f.check(t, "after the mixed invoice", "140", 1, "100", 0)

	f.c.settleSpmlPayout(ctx) // the payee is listed and h2 alone is invoiced
	f.check(t, "after the follow-up", "140", 0, "140", 1)

	f.c.settleSpmlPayout(ctx)
	f.check(t, "one round later", "140", 0, "140", 1)
	if *f.invoices != 3 {
		t.Fatalf("%d invoices sent, want 3 (lost, mixed, follow-up)", *f.invoices)
	}
}

// One node's refusal must not hold up the nodes batched with it (re-review of
// PR #547, 2026-12-08). The spml's chain check refuses a request whole and
// repeats its failures for every node; the batches are the same every round.
// The broker re-sends each such node alone, so node_a is paid in the same
// round and only node_b, which the refusal is about, stays pending.
func TestUnexplainedRefusalDoesNotHoldUpTheBatch(t *testing.T) {
	c := setupPayoutReviewCtrl(t, replayProvider, 0)
	const refusal = "delta 5 is not the sum of fees 9: node=node_b"
	var sizes []int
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
		sizes = append(sizes, len(req.Invoices))
		resp := invoiceResponse{Epoch: req.Epoch}
		bad := false
		for _, it := range req.Invoices {
			bad = bad || it.NodeID == "node_b"
		}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: !bad}
			if bad {
				res.Failures = []string{refusal}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	for _, st := range []model.SpmlPayout{
		{Node: "node_a", Cumulative: "7", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "ha", Fee: "7", Cut: "0", Bps: "0"}})},
		{Node: "node_b", Cumulative: "9", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "hb", Fee: "9", Cut: "0", Bps: "0"}})},
	} {
		if err := c.db.UpsertSpmlPayout(st); err != nil {
			t.Fatal(err)
		}
	}
	c.settleSpmlPayout(context.Background())

	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_a"]; !st.Invoiced || st.Cumulative != "7" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node_a: %+v (want acknowledged in the same round)", st)
	}
	if st := states["node_b"]; st.Invoiced || st.Cumulative != "9" || len(decodeCovered(st.PendingCovered)) != 1 {
		t.Fatalf("node_b: %+v (want untouched and still pending)", st)
	}
	if fmt.Sprint(sizes) != "[2 1 1]" {
		t.Fatalf("requests of sizes %v, want the batch and then each node alone", sizes)
	}
}

// The same when the shared refusal names a hash: node_b's entry is one the
// broker keeps for an operator (fee stored, no cut and no rate, so an amount
// mismatch is not written off), and the spml repeats "hb: amount mismatch"
// for node_a too. That line changes nothing of node_a's, so node_a is asked
// about again alone and paid; it must not wait on node_b's operator.
func TestKeptEntryOfOneNodeDoesNotHoldUpTheBatch(t *testing.T) {
	c := setupPayoutReviewCtrl(t, replayProvider, 0)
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
		resp := invoiceResponse{Epoch: req.Epoch}
		bad := false
		for _, it := range req.Invoices {
			bad = bad || it.NodeID == "node_b"
		}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: !bad}
			if bad {
				res.Failures = []string{"hb: amount mismatch (got 9, expected 5)"}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	for _, st := range []model.SpmlPayout{
		{Node: "node_a", Cumulative: "7", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "ha", Fee: "7", Cut: "0", Bps: "0"}})},
		{Node: "node_b", Cumulative: "9", Epoch: 7, PendingCovered: `[{"h":"hb","f":"9"}]`},
	} {
		if err := c.db.UpsertSpmlPayout(st); err != nil {
			t.Fatal(err)
		}
	}
	c.settleSpmlPayout(context.Background())

	states, err := c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if st := states["node_a"]; !st.Invoiced || st.Cumulative != "7" {
		t.Fatalf("node_a: %+v (want acknowledged in the same round)", st)
	}
	if st := states["node_b"]; st.Invoiced || st.Cumulative != "9" || len(decodeCovered(st.PendingCovered)) != 1 {
		t.Fatalf("node_b: %+v (want its earned 9 kept pending for an operator)", st)
	}
}
