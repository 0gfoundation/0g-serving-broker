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

// Regressions that turn on what the spml answers (re-reviews of PR #547,
// 2026-12-07 to 2026-12-09): a re-sent invoice whose response was lost, a
// hash with a zero node share, a hash the spml never saw. The spml's answer
// decides everything, so these tests run against the spml's own code when
// SPML_VERIFIER_HARNESS names it:
//
//	SPML_VERIFIER_HARNESS="<python> <0g-spml>/pipeline/tests/replay_harness.py"
//
// (the real invoice route, ledger and enforcing chain check; fixed prices,
// enough deposited, the on-chain cut cap each test asks for). Without it they run against replaySpmlModel,
// which follows the same order of decisions as that route for one node and
// the hashes of replayGross. It has no verdicts, attribution or deposited
// check: CI runs the model, so a change to the real route is only caught by
// a run with the harness.
const (
	replayProvider = "0x1111111111111111111111111111111111111111"
	replayPayee    = "0x2222222222222222222222222222222222222222"
	replayNode     = "gpu_0" // the harness knows h1 (worth 100) and h2 (40) of this node
)

// replayGross is what the harness's verdicts make each hash worth before the
// cut (test_invoice_replay.py wire()): tokens at price 1. The model treats a
// hash not in it as one the spml never saw (the harness also knows r1, a
// REJECTed request, and g1 of another node; the model cannot stand in for
// those).
var replayGross = map[string]int64{"h1": 100, "h2": 40, "h3": 2, "h0": 0}

// replaySpmlModel is serve_verifier.py's invoice route for one node, in the
// order it decides: the same cumulative again with every hash already
// covered returns the voucher already issued; hashes the ledger covers are
// refused by name; then the chain check (cut rate within the on-chain cap,
// each share recomputed at the declared rate, delta == sum of fees); then
// hashes that add nothing to the cumulative are recorded with no voucher
// signed, and anything else gets a voucher. A request with no node invoices
// and a cut is the verifier's cut voucher.
type replaySpmlModel struct {
	mu         sync.Mutex
	capBps     int64
	cumulative int64
	covered    map[string]bool
	voucher    string
	cut        int64
	cutVoucher string
}

func (m *replaySpmlModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Method == http.MethodGet {
		var rows []string
		if m.voucher != "" {
			rows = append(rows, fmt.Sprintf(`%q:{"cumulative":%d,"covered_count":%d,"voucher":%s}`, replayNode, m.cumulative, len(m.covered), m.voucher))
		} else if len(m.covered) > 0 {
			rows = append(rows, fmt.Sprintf(`%q:{"cumulative":%d,"covered_count":%d,"voucher":null}`, replayNode, m.cumulative, len(m.covered)))
		}
		if m.cutVoucher != "" {
			rows = append(rows, fmt.Sprintf(`%q:{"cumulative":%d,"voucher":%s}`, model.VerifierCutNode, m.cut, m.cutVoucher))
		}
		_, _ = w.Write([]byte(`{"signer":"0x1","nodes":{` + strings.Join(rows, ",") + `}}`))
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var req invoiceRequest
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Invoices) > 1 || (len(req.Invoices) == 0 && req.Cut == nil) {
		http.Error(w, "bad invoice", http.StatusBadRequest)
		return
	}
	if len(req.Invoices) == 0 {
		cut, _ := strconv.ParseInt(*req.Cut, 10, 64)
		switch {
		case m.cutVoucher != "" && cut == m.cut:
		case cut <= m.cut:
			_, _ = fmt.Fprintf(w, `{"epoch":%d,"results":[],"cut":{"ok":false,"failures":["cumulative %d not above already-issued %d"]}}`, req.Epoch, cut, m.cut)
			return
		default:
			m.cut = cut
			m.cutVoucher = fmt.Sprintf(`{"node":"0x1","provider":%q,"cumulative":"%d"}`, replayProvider, cut)
		}
		_, _ = fmt.Fprintf(w, `{"epoch":%d,"results":[],"cut":{"ok":true,"voucher":%s}}`, req.Epoch, m.cutVoucher)
		return
	}
	it := req.Invoices[0]
	cum, _ := strconv.ParseInt(it.Cumulative, 10, 64)
	answer := func(res string) {
		_, _ = fmt.Fprintf(w, `{"epoch":%d,"results":[%s]}`, req.Epoch, res)
	}
	refuse := func(failures ...string) {
		for i, f := range failures {
			failures[i] = fmt.Sprintf("%q", f)
		}
		answer(fmt.Sprintf(`{"node_id":%q,"ok":false,"failures":[%s]}`, it.NodeID, strings.Join(failures, ",")))
	}
	var spent, unknown, mismatch []string
	var fees int64
	for i, h := range it.Covered {
		var f int64
		if i < len(it.Fees) {
			f, _ = strconv.ParseInt(it.Fees[i], 10, 64)
		}
		fees += f
		if m.covered[h] {
			spent = append(spent, h+": already covered by an earlier voucher")
		}
		if _, known := replayGross[h]; !known {
			unknown = append(unknown, h+": not in my ledger (never verified here)")
		} else if share := replayGross[h] - replayGross[h]*req.CutBps/10000; f != share {
			mismatch = append(mismatch, fmt.Sprintf("%s: amount mismatch (got %d, expected %d)", h, f, share))
		}
	}
	voucher := "null"
	if m.voucher != "" {
		voucher = m.voucher
	}
	if m.voucher != "" && cum == m.cumulative && len(spent) == len(it.Covered) {
		answer(fmt.Sprintf(`{"node_id":%q,"ok":true,"idempotent":true,"voucher":%s}`, it.NodeID, m.voucher))
		return
	}
	switch {
	case len(spent) > 0:
		refuse(spent...)
		return
	case req.CutBps > m.capBps:
		refuse(fmt.Sprintf("cut_bps %d exceeds on-chain cut cap %d", req.CutBps, m.capBps))
		return
	case len(unknown)+len(mismatch) > 0:
		refuse(append(unknown, mismatch...)...)
		return
	case cum-m.cumulative != fees:
		refuse(fmt.Sprintf("delta %d is not the sum of fees %d", cum-m.cumulative, fees))
		return
	}
	if m.covered == nil {
		m.covered = map[string]bool{}
	}
	for _, h := range it.Covered {
		m.covered[h] = true
	}
	if cum == m.cumulative { // zero-share hashes: covered, no voucher signed
		answer(fmt.Sprintf(`{"node_id":%q,"ok":true,"acknowledged":true,"voucher":%s}`, it.NodeID, voucher))
		return
	}
	m.cumulative = cum
	m.voucher = fmt.Sprintf(`{"node":%q,"provider":%q,"cumulative":"%d"}`, replayPayee, replayProvider, cum)
	answer(fmt.Sprintf(`{"node_id":%q,"ok":true,"voucher":%s}`, it.NodeID, m.voucher))
}

// replaySpml is the spml the broker under test talks to (the harness when
// configured, the model otherwise) behind a front that can lose responses:
// while *lose > 0 an invoice is delivered and handled, and its answer dropped.
// invoices counts the invoice POSTs that reached the spml. capBps is the
// on-chain cut cap the spml sees.
func replaySpml(t *testing.T, capBps int64) (srv *httptest.Server, lose, invoices *int) {
	t.Helper()
	var upstream http.Handler = &replaySpmlModel{capBps: capBps}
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
		cmd.Env = append(os.Environ(), fmt.Sprintf("SPML_HARNESS_CUT_CAP=%d", capBps))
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

func setupReplay(t *testing.T) replayFixture { return setupReplayCut(t, 0, 0) }

// setupReplayCut: the broker takes cutBps for the spml; the on-chain cap the
// spml sees is capBps.
func setupReplayCut(t *testing.T, cutBps, capBps int64) replayFixture {
	t.Helper()
	c := setupPayoutReviewCtrl(t, replayProvider, cutBps)
	srv, lose, invoices := replaySpml(t, capBps)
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

// The lost voucher is the node's only one: the work that came after it is a
// hash the spml has no record of, so no later answer carries a voucher. The
// payee is listed from the spml's voucher list in the next round.
func TestLostVoucherResponseListsThePayeeWithoutAnotherVoucher(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	*f.lose = 1
	f.c.settleSpmlPayout(ctx) // the voucher for h1 is signed, its response is lost
	f.accrue(t, "105", replayH1, db.CoveredEntry{Hash: "nope", Fee: "5", Cut: "0", Bps: "0"})
	f.c.settleSpmlPayout(ctx) // h1 is named as already covered
	f.check(t, "after the mixed invoice", "105", 1, "100", 0)

	f.c.settleSpmlPayout(ctx) // the payee is listed; the unknown hash is un-accrued
	f.check(t, "after the follow-up", "100", 0, "100", 1)
}

// checkCut asserts the verifier-cut row and the cut voucher the spml issued
// ("" = none).
func (f replayFixture) checkCut(t *testing.T, when, row, issued string) {
	t.Helper()
	states, err := f.c.loadPayoutStates()
	if err != nil {
		t.Fatal(err)
	}
	if got := states[model.VerifierCutNode].Cumulative; got != row {
		t.Fatalf("%s: verifier cut row %q, want %q", when, got, row)
	}
	ledger, err := f.c.fetchSpmlVouchers(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Trim(string(ledger.Nodes[model.VerifierCutNode].Cumulative), `"`); got != issued {
		t.Fatalf("%s: the spml has issued a cut of %q, want %q", when, got, issued)
	}
}

// covered is how many of the node's hashes the spml's ledger holds as covered.
func (f replayFixture) covered(t *testing.T) int {
	t.Helper()
	resp, err := f.c.httpClient.Get(f.c.spmlVerifierURL + "/v1/payout/vouchers")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Nodes map[string]struct {
			Covered int `json:"covered_count"`
		} `json:"nodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	return list.Nodes[replayNode].Covered
}

// accrueCut is what settlement does to the verifier-cut row.
func (f replayFixture) accrueCut(t *testing.T, cumulative string) {
	t.Helper()
	if err := f.c.db.UpsertSpmlPayout(model.SpmlPayout{Node: model.VerifierCutNode, Cumulative: cumulative, Epoch: 7}); err != nil {
		t.Fatal(err)
	}
}

// Re-review of fe4e58ac with verifier c49196f (PR #547, 2026-12-09). A hash
// the spml has not covered was answered as a replay when its node share was
// zero and the node's cumulative unchanged: the old voucher came back as ok
// before the hash, its amount or the cut rate were checked, the broker
// cleared it, and its cut went out in a cut voucher. The shapes of a zero
// node share (against the spml's own route when SPML_VERIFIER_HARNESS is set):

// Positive gross fee, 100% cut, and the owner lowered the on-chain cap to
// 10% before the invoice. The spml must refuse the rate; the broker re-splits
// at the cap. Final amounts follow the current cap: node 100 + 36, cut 4.
func TestZeroNodeShareMeetsTheLoweredCutCap(t *testing.T) {
	f := setupReplayCut(t, 10000, 1000)
	ctx := context.Background()

	f.accrue(t, "100", replayH1) // earned before the cut was taken
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the first voucher", "100", 0, "100", 1)

	// h2 (gross 40) settles at the 100% cut: node share 0, cut 40
	f.accrue(t, "100", db.CoveredEntry{Hash: "h2", Fee: "0", Cut: "40", Bps: "10000"})
	f.accrueCut(t, "40")
	f.c.settleSpmlPayout(ctx) // refused over the cap; re-split, nothing vouched
	f.check(t, "after the cap refusal", "136", 1, "100", 1)
	f.checkCut(t, "after the cap refusal", "4", "")

	f.c.settleSpmlPayout(ctx) // invoiced at the cap
	f.check(t, "after the re-split invoice", "136", 0, "136", 1)
	f.checkCut(t, "after the re-split invoice", "4", "4")

	f.c.settleSpmlPayout(ctx)
	f.check(t, "one round later", "136", 0, "136", 1)
	f.checkCut(t, "one round later", "4", "4")
}

// The same hash with the cap still at 100%: valid zero-share work. The spml
// records it without touching the node's voucher and says so; the broker
// clears it on that answer and the cut is vouched, once.
func TestZeroNodeShareUnderTheCapIsAcknowledged(t *testing.T) {
	f := setupReplayCut(t, 10000, 10000)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the first voucher", "100", 0, "100", 1)

	f.accrue(t, "100", db.CoveredEntry{Hash: "h2", Fee: "0", Cut: "40", Bps: "10000"})
	f.accrueCut(t, "40")
	f.c.settleSpmlPayout(ctx) // acknowledged; the cut goes out in the same round
	f.check(t, "after the acknowledgement", "100", 0, "100", 1)
	f.checkCut(t, "after the acknowledgement", "40", "40")

	// h3 (gross 2) the same way, and this time the spml's answer is lost:
	// the re-sent invoice is a replay of covered hashes at the node's voucher
	f.accrue(t, "100", db.CoveredEntry{Hash: "h3", Fee: "0", Cut: "2", Bps: "10000"})
	f.accrueCut(t, "42")
	*f.lose = 1
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the lost acknowledgement", "100", 1, "100", 1)
	f.checkCut(t, "after the lost acknowledgement", "42", "40")
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the replay", "100", 0, "100", 1)
	f.checkCut(t, "after the replay", "42", "42")
	// recorded by the spml, not waved through as a replay of h1's voucher
	if n := f.covered(t); n != 3 {
		t.Fatalf("the spml holds %d covered hash(es) for the node, want 3 (h1, h2 and h3)", n)
	}

	sent := *f.invoices
	f.c.settleSpmlPayout(ctx)
	f.checkCut(t, "one round later", "42", "42")
	if *f.invoices != sent {
		t.Fatalf("%d more invoice(s) sent with nothing pending", *f.invoices-sent)
	}
}

// A genuinely zero gross fee, for a node the spml has never vouched for: it
// is checked and recorded, no voucher exists, so no payee is listed. The
// node's first money is then an ordinary voucher.
func TestZeroGrossFeeIsAcknowledgedWithoutAVoucher(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()
	h0 := db.CoveredEntry{Hash: "h0", Fee: "0", Cut: "0", Bps: "0"}

	f.accrue(t, "0", h0)
	*f.lose = 1
	f.c.settleSpmlPayout(ctx) // recorded by the spml, the answer lost
	f.check(t, "after the lost acknowledgement", "0", 1, "0", 0)

	f.c.settleSpmlPayout(ctx) // named as already covered; dropped
	f.check(t, "after the replay", "0", 0, "0", 0)

	f.accrue(t, "100", replayH1)
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the first money", "100", 0, "100", 1)
}

// A zero gross fee on a node that holds a voucher: the shape the older spml
// answered with that voucher as if the hash were a replay. It is checked and
// recorded now, and the node's voucher stays as it was.
func TestZeroGrossFeeOnANodeWithAVoucherIsRecorded(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the first voucher", "100", 0, "100", 1)

	f.accrue(t, "100", db.CoveredEntry{Hash: "h0", Fee: "0", Cut: "0", Bps: "0"})
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the zero-fee hash", "100", 0, "100", 1)
	if n := f.covered(t); n != 2 {
		t.Fatalf("the spml holds %d covered hash(es) for the node, want 2 (h1 and h0)", n)
	}
}

// A hash the spml has no record of, with the spml enforcing amounts (as
// deployed). The chain check met it before the ledger did and refused it as
// "no token data recorded", which the broker cannot act on: the node's later
// work queued behind it for good. It is named "not in my ledger" now, so the
// broker un-accrues it (the fee stays in the pool) and the node moves on.
func TestHashTheSpmlNeverSawIsUnaccrued(t *testing.T) {
	f := setupReplay(t)
	ctx := context.Background()

	f.accrue(t, "100", replayH1)
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the first voucher", "100", 0, "100", 1)

	f.accrue(t, "105", db.CoveredEntry{Hash: "nope", Fee: "5", Cut: "0", Bps: "0"})
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after the refusal", "100", 0, "100", 1)

	f.accrue(t, "140", replayH2) // later work is paid
	f.c.settleSpmlPayout(ctx)
	f.check(t, "after later work", "140", 0, "140", 1)
}

// Two nodes in one request, and the spml's chain check names a hash of
// node_a it has no record of. It refuses the request whole and gives node_b
// the same line. node_a is reconciled (the hash un-accrued); node_b, the only
// node left with a refusal that changed nothing of its own, must still be
// asked about again alone and paid in the same round, not a round later for
// as long as node_a keeps bringing such hashes.
func TestOtherNodeOfATwoNodeBatchIsNotHeldByAReconciledRefusal(t *testing.T) {
	c := setupPayoutReviewCtrl(t, replayProvider, 500) // configured rate; the entries were accrued at 1000
	var sizes []int
	var sent []string // provider, cut rate and epoch of each request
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
		sent = append(sent, fmt.Sprintf("%s %d %d", req.Provider, req.CutBps, req.Epoch))
		resp := invoiceResponse{Epoch: req.Epoch}
		bad := false
		for _, it := range req.Invoices {
			for _, h := range it.Covered {
				bad = bad || h == "gone"
			}
		}
		for _, it := range req.Invoices {
			res := invoiceResult{NodeID: it.NodeID, OK: !bad}
			if bad {
				res.Failures = []string{"gone: not in my ledger (never verified here)"}
			}
			resp.Results = append(resp.Results, res)
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	for _, st := range []model.SpmlPayout{
		{Node: "node_a", Cumulative: "5", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "gone", Fee: "5", Cut: "0", Bps: "1000"}})},
		{Node: "node_b", Cumulative: "9", Epoch: 7, PendingCovered: db.EncodeCovered([]db.CoveredEntry{{Hash: "hb", Fee: "9", Cut: "1", Bps: "1000"}})},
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
	if st := states["node_a"]; !st.Invoiced || st.Cumulative != "0" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node_a: %+v (want the unknown hash un-accrued)", st)
	}
	if st := states["node_b"]; !st.Invoiced || st.Cumulative != "9" || len(decodeCovered(st.PendingCovered)) != 0 {
		t.Fatalf("node_b: %+v (want acknowledged in the same round)", st)
	}
	if fmt.Sprint(sizes) != "[2 1]" {
		t.Fatalf("requests of sizes %v, want the batch and then node_b alone", sizes)
	}
	// the request for node_b alone is the batch's in everything but its nodes:
	// at another rate the spml would recompute node_b's shares and refuse them
	if want := fmt.Sprintf("%s 1000 7", replayProvider); len(sent) != 2 || sent[0] != want || sent[1] != want {
		t.Fatalf("requests sent as %q, want both %q (provider, cut rate, epoch)", sent, want)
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
