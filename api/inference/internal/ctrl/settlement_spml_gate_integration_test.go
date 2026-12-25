//go:build integration

package ctrl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/tee"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// gateFixture is a Ctrl in the deployed mode (strictVerdict on,
// rejectGatesSettlement off) against a real MySQL and a stand-in spml whose
// settlement check answers from `answers`, signing the final verdicts.
type gateFixture struct {
	c       *Ctrl
	answers map[string]spmlVerdictResult
	down    bool            // the settlement check answers 503
	omit    map[string]bool // hashes a 200 answer leaves out
	sign    func(verdict, hash string) string
}

func setupGate(t *testing.T) *gateFixture {
	t.Helper()
	c := setupReconcileCtrl(t)
	if err := c.db.Migrate(); err != nil {
		t.Fatal(err)
	}
	verdictKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	teeKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f := &gateFixture{c: c, answers: map[string]spmlVerdictResult{}}
	f.sign = func(verdict, hash string) string { return signSpmlVerdict(verdictKey, verdict, hash) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down {
			http.Error(w, "verdict line not on disk", http.StatusServiceUnavailable)
			return
		}
		var body struct {
			RequestHashes []string `json:"request_hashes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := spmlCheckResponse{Results: map[string]spmlVerdictResult{}}
		for _, h := range body.RequestHashes {
			if f.omit[h] {
				continue
			}
			a, ok := f.answers[h]
			if !ok {
				a = spmlVerdictResult{Verdict: constant.SpmlVerdictUnknown}
			}
			out.Results[h] = a
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)

	addr := crypto.PubkeyToAddress(verdictKey.PublicKey)
	c.logger = testLogger()
	c.teeService = &tee.TeeService{ProviderSigner: teeKey}
	c.httpClient = srv.Client()
	c.spmlVerifierURL = srv.URL
	c.spmlVerdictFilter = true
	c.spmlVerifierAddress = &addr
	c.spmlStrictVerdict = true
	return f
}

// seed writes one finalized, unsettled request row and backdates it by age.
func (f *gateFixture) seed(t *testing.T, hash, verdict string, age time.Duration) {
	t.Helper()
	r := model.Request{UserAddress: "0xuser", Nonce: hash, RequestHash: hash, Fee: "100", InputFee: "0", OutputFee: "100", OutputCount: 1, Node: "node_0"}
	if err := f.c.db.CreateRequest(r); err != nil {
		t.Fatal(err)
	}
	if verdict != "" {
		if err := f.c.db.UpdateRequestVerdict(hash, verdict); err != nil {
			t.Fatal(err)
		}
	}
	if age > 0 {
		if err := testGorm.Model(&model.Request{}).Where("request_hash = ?", hash).
			UpdateColumn("created_at", time.Now().Add(-age)).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// gate runs the settlement gate over the unsettled rows, exactly as
// SettleFeesWithTEE lists them, and returns the settleable hashes, sorted.
func (f *gateFixture) gate(t *testing.T) []string {
	t.Helper()
	reqs, _, err := f.c.db.ListRequest(model.RequestListOptions{
		Processed: false, Sort: model.PtrOf("created_at ASC"), ExcludeZeroOutput: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := requestHashes(f.c.gateSettlementWithSpml(context.Background(), reqs))
	sort.Strings(got)
	return got
}

// row returns the stored request, or nil once it has been deleted.
func (f *gateFixture) row(t *testing.T, hash string) *model.Request {
	t.Helper()
	rows, err := f.c.db.GetRequestsByHashes([]string{hash})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

// A VOID is not a threshold judgement, so it is withheld with
// spml.rejectGatesSettlement off — the row is deleted unsettled — while a
// REJECT in the same batch, which is one, still settles. The gate's other
// unconditional void, INVALID_SIG, had no test of its delete at all; it is
// covered here both as a verdict recorded from a response header and as a
// badly signed settlement-check answer.
func TestGateVoidsVoidAndInvalidSigButSettlesAdvisoryReject(t *testing.T) {
	f := setupGate(t)
	for _, h := range []string{"pass", "reject", "void", "badsig"} {
		f.seed(t, h, constant.SpmlVerdictPending, 0)
	}
	f.seed(t, "void-hdr", "", 0)
	f.seed(t, "invalid-hdr", constant.SpmlVerdictInvalidSig, 0)

	// A header that carries a signed VOID is recorded like any other verdict.
	hdr := http.Header{}
	hdr.Set(constant.HeaderZGVerdict, constant.SpmlVerdictVoid)
	hdr.Set(constant.HeaderZGVerdictSig, f.sign(constant.SpmlVerdictVoid, "void-hdr"))
	f.c.recordSpmlVerdict(&http.Response{Header: hdr}, model.Request{RequestHash: "void-hdr"})
	if r := f.row(t, "void-hdr"); r == nil || r.Verdict != constant.SpmlVerdictVoid {
		t.Fatalf("header VOID not recorded: %+v", r)
	}

	f.answers["pass"] = spmlVerdictResult{Verdict: constant.SpmlVerdictPass, Sig: f.sign(constant.SpmlVerdictPass, "pass")}
	f.answers["reject"] = spmlVerdictResult{Verdict: constant.SpmlVerdictReject, Sig: f.sign(constant.SpmlVerdictReject, "reject")}
	f.answers["void"] = spmlVerdictResult{Verdict: constant.SpmlVerdictVoid, Sig: f.sign(constant.SpmlVerdictVoid, "void")}
	f.answers["badsig"] = spmlVerdictResult{Verdict: constant.SpmlVerdictPass, Sig: f.sign(constant.SpmlVerdictPass, "another-request")}

	got := f.gate(t)

	if len(got) != 2 || got[0] != "pass" || got[1] != "reject" {
		t.Fatalf("settleable = %v, want [pass reject]", got)
	}
	for _, h := range []string{"void", "void-hdr", "badsig", "invalid-hdr"} {
		if r := f.row(t, h); r != nil {
			t.Errorf("%s survived the gate with verdict %q; want it deleted unsettled", h, r.Verdict)
		}
	}
	if r := f.row(t, "reject"); r == nil || r.Verdict != constant.SpmlVerdictReject {
		t.Errorf("reject row = %+v, want kept with verdict REJECT", r)
	}
	if r := f.row(t, "pass"); r == nil || r.Verdict != constant.SpmlVerdictPass {
		t.Errorf("pass row = %+v, want kept with verdict PASS", r)
	}
}

// Strict mode parks a request the spml answers UNKNOWN for, and used to park
// it forever. Past spml.pendingMaxAgeSeconds, by the row's own created_at, it
// is deleted unsettled; a younger one, and one whose audit is still running,
// stay parked. A row whose verdict was never recorded parks the same way
// instead of settling unaudited.
func TestGateAgesOutPendingTheSpmlLostInStrictMode(t *testing.T) {
	f := setupGate(t)
	f.c.spmlPendingMaxAge = 24 * time.Hour
	f.seed(t, "young", constant.SpmlVerdictPending, 23*time.Hour)
	f.seed(t, "old", constant.SpmlVerdictPending, 25*time.Hour)
	f.seed(t, "old-running", constant.SpmlVerdictPending, 25*time.Hour)
	f.seed(t, "noverdict-young", "", time.Hour)
	f.seed(t, "noverdict-old", "", 25*time.Hour)
	f.seed(t, "pass", constant.SpmlVerdictPending, 25*time.Hour)
	f.answers["old-running"] = spmlVerdictResult{Verdict: constant.SpmlVerdictPending}
	f.answers["pass"] = spmlVerdictResult{Verdict: constant.SpmlVerdictPass, Sig: f.sign(constant.SpmlVerdictPass, "pass")}

	got := f.gate(t)

	if len(got) != 1 || got[0] != "pass" {
		t.Fatalf("settleable = %v, want [pass]", got)
	}
	for _, h := range []string{"old", "noverdict-old"} {
		if r := f.row(t, h); r != nil {
			t.Errorf("%s is past the age and unknown to the spml but survived (verdict %q)", h, r.Verdict)
		}
	}
	for _, h := range []string{"young", "old-running", "noverdict-young"} {
		r := f.row(t, h)
		if r == nil {
			t.Errorf("%s was deleted; want it parked", h)
			continue
		}
		if r.Verdict != constant.SpmlVerdictPending || r.SkipUntil == nil || !r.SkipUntil.After(time.Now()) {
			t.Errorf("%s: verdict %q skip_until %v; want PENDING and parked", h, r.Verdict, r.SkipUntil)
		}
	}

	// With the age-out off, the same old row is parked as before.
	f.c.spmlPendingMaxAge = 0
	f.seed(t, "old-2", constant.SpmlVerdictPending, 25*time.Hour)
	f.gate(t)
	if r := f.row(t, "old-2"); r == nil || r.SkipUntil == nil {
		t.Errorf("old-2 with the age-out disabled: %+v; want parked", r)
	}
}

// A row whose ZG-Node write failed has a recorded verdict but no node. With
// the settlement check answering 503 the gate fell back to that verdict and
// let the row settle: the accrual skipped it for want of a node, the delete
// removed it, and the node's fee stayed in the pool with nothing to retry.
// Such a row is now held while the attributed row beside it settles; once the
// check answers, it gets its node, settles and accrues exactly once.
func TestGateHoldsPayableRowWithoutNodeUntilTheCheckNamesIt(t *testing.T) {
	f := setupGate(t)
	if err := f.c.db.MigrateSPML(); err != nil {
		t.Fatal(err)
	}
	f.c.spmlPayoutEnabled = true
	f.c.spmlPendingMaxAge = 24 * time.Hour
	opt := &db.SpmlPayoutOptions{}
	clearNode := func(h string) {
		t.Helper()
		if err := testGorm.Model(&model.Request{}).Where("request_hash = ?", h).UpdateColumn("node", "").Error; err != nil {
			t.Fatal(err)
		}
	}
	unpark := func(h string) {
		t.Helper()
		if err := testGorm.Model(&model.Request{}).Where("request_hash = ?", h).
			UpdateColumn("skip_until", time.Now().Add(-time.Second)).Error; err != nil {
			t.Fatal(err)
		}
	}
	settle := func(hashes []string) {
		t.Helper()
		if err := f.c.db.DeleteSettledRequestsByHashes(hashes, opt); err != nil {
			t.Fatal(err)
		}
	}
	cumulative := func() string {
		t.Helper()
		rows, err := f.c.db.ListSpmlPayouts()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Node == "node_0" {
				return r.Cumulative
			}
		}
		return "0"
	}

	f.seed(t, "healthy", constant.SpmlVerdictUnverified, 0)
	f.seed(t, "nonode", constant.SpmlVerdictUnverified, 0)
	f.seed(t, "nonode-reject", constant.SpmlVerdictReject, 0) // not payable: nothing to hold it for
	clearNode("nonode")
	clearNode("nonode-reject")

	// The check is down: only the attributed row and the unpayable one settle.
	f.down = true
	got := f.gate(t)
	if len(got) != 2 || got[0] != "healthy" || got[1] != "nonode-reject" {
		t.Fatalf("check down: settleable = %v, want [healthy nonode-reject]", got)
	}
	settle(got)
	if r := f.row(t, "nonode"); r == nil || r.SkipUntil == nil || !r.SkipUntil.After(time.Now()) {
		t.Fatalf("nonode after the 503 round = %+v; want kept and parked", r)
	}
	if c := cumulative(); c != "100" {
		t.Fatalf("cumulative after the 503 round = %s, want 100 (healthy only)", c)
	}

	// The park elapses, and the check answers again and names the node.
	unpark("nonode")
	f.down = false
	f.answers["nonode"] = spmlVerdictResult{Verdict: constant.SpmlVerdictUnverified, NodeID: "node_0",
		Sig: f.sign(constant.SpmlVerdictUnverified, "nonode")}
	got = f.gate(t)
	if len(got) != 1 || got[0] != "nonode" {
		t.Fatalf("check back: settleable = %v, want [nonode]", got)
	}
	if r := f.row(t, "nonode"); r == nil || r.Node != "node_0" {
		t.Fatalf("nonode after recovery = %+v; want node_0 written", r)
	}
	settle(got)
	settle(got) // the receipt replayed
	if c := cumulative(); c != "200" {
		t.Fatalf("cumulative after recovery and a replayed receipt = %s, want 200", c)
	}
	if r := f.row(t, "nonode"); r != nil {
		t.Fatalf("nonode survived its settlement: %+v", r)
	}

	// A check that answers but never names the node: held until the age-out,
	// then settled unattributed so the user's fee is not held for good.
	f.seed(t, "young", constant.SpmlVerdictUnverified, 23*time.Hour)
	f.seed(t, "old", constant.SpmlVerdictUnverified, 25*time.Hour)
	clearNode("young")
	clearNode("old")
	got = f.gate(t)
	if len(got) != 1 || got[0] != "old" {
		t.Fatalf("no node named: settleable = %v, want [old]", got)
	}
	settle(got)
	if c := cumulative(); c != "200" {
		t.Fatalf("cumulative after an unattributed settle = %s, want 200", c)
	}

	// Without payout nothing is accrued, so nothing is held.
	if r := f.row(t, "young"); r == nil || r.SkipUntil == nil || !r.SkipUntil.After(time.Now()) {
		t.Fatalf("young = %+v; want kept and parked", r)
	}
	unpark("young")
	f.c.spmlPayoutEnabled = false
	if got = f.gate(t); len(got) != 1 || got[0] != "young" {
		t.Fatalf("payout off: settleable = %v, want [young]", got)
	}
}

// A 200 that leaves a hash out, or answers it with nothing usable, audits
// nothing. In strict mode such a row used to settle when it had no recorded
// verdict. It is parked unwritten while the rest of the batch settles, and
// settles once the check gives a valid verdict.
func TestGateParksRowsTheCheckDidNotAnswerInStrictMode(t *testing.T) {
	f := setupGate(t)
	f.c.spmlPendingMaxAge = 24 * time.Hour
	for _, h := range []string{"healthy", "empty", "unrecognized"} {
		f.seed(t, h, "", 0)
	}
	f.seed(t, "missing", "", 25*time.Hour) // past the age-out: an omission is not an UNKNOWN, so not voided
	f.seed(t, "recorded", constant.SpmlVerdictPass, 0) // audited already: the gap changes nothing
	signed := func(h string) spmlVerdictResult {
		return spmlVerdictResult{Verdict: constant.SpmlVerdictPass, Sig: f.sign(constant.SpmlVerdictPass, h)}
	}
	f.answers["healthy"] = signed("healthy")
	f.answers["empty"] = spmlVerdictResult{}
	f.answers["unrecognized"] = spmlVerdictResult{Verdict: "MAYBE", Sig: f.sign("MAYBE", "unrecognized")}
	f.omit = map[string]bool{"missing": true, "recorded": true}

	got := f.gate(t)
	if len(got) != 2 || got[0] != "healthy" || got[1] != "recorded" {
		t.Fatalf("settleable = %v, want [healthy recorded]", got)
	}
	if err := f.c.db.DeleteSettledRequestsByHashes(got, nil); err != nil {
		t.Fatal(err)
	}
	parked := []string{"empty", "missing", "unrecognized"}
	for _, h := range parked {
		r := f.row(t, h)
		if r == nil || r.Verdict != "" || r.SkipUntil == nil || !r.SkipUntil.After(time.Now()) {
			t.Fatalf("%s = %+v; want kept, parked, and no verdict written", h, r)
		}
		f.answers[h] = signed(h)
		if err := testGorm.Model(&model.Request{}).Where("request_hash = ?", h).
			UpdateColumn("skip_until", time.Now().Add(-time.Second)).Error; err != nil {
			t.Fatal(err)
		}
	}

	f.omit = nil
	if got = f.gate(t); len(got) != 3 || got[0] != parked[0] || got[1] != parked[1] || got[2] != parked[2] {
		t.Fatalf("after a valid retry: settleable = %v, want %v", got, parked)
	}
	for _, h := range parked {
		if r := f.row(t, h); r == nil || r.Verdict != constant.SpmlVerdictPass {
			t.Errorf("%s after the retry = %+v; want PASS recorded", h, r)
		}
	}
}

// A row a settlement has reserved is kept whatever the gate decides about it:
// its debit may already be on chain, and the receipt is allocated over the
// reserved rows. The decision is not lost. The first gate after the reservation
// is released voids the row. An unreserved row in the same batch goes at once.
func TestGateKeepsAReservedRowUntilItsSettlementIsResolved(t *testing.T) {
	f := setupGate(t)
	for _, h := range []string{"reserved", "free"} {
		f.seed(t, h, constant.SpmlVerdictPending, 0)
		f.answers[h] = spmlVerdictResult{Verdict: constant.SpmlVerdictVoid, Sig: f.sign(constant.SpmlVerdictVoid, h)}
	}
	listed := []model.Request{*f.row(t, "reserved"), *f.row(t, "free")} // read before the reservation
	pending := []model.PendingSettlement{{TxHash: "tx", UserAddress: "0xuser", Nonce: "1", TotalFee: "100", Status: "pending", RequestHashes: `["reserved"]`}}
	if err := f.c.db.ReserveSettlementBatch(pending, model.SettlementBroadcast{TxHash: "tx", Signed: []byte{1}}); err != nil {
		t.Fatal(err)
	}

	if got := f.c.gateSettlementWithSpml(context.Background(), listed); len(got) != 0 {
		t.Fatalf("settleable = %v, want none", requestHashes(got))
	}
	if r := f.row(t, "reserved"); r == nil || !r.Settling {
		t.Fatalf("reserved row after the gate: %+v, want it kept and still reserved", r)
	}
	if r := f.row(t, "free"); r != nil {
		t.Fatalf("unreserved VOID row survived: %+v", r)
	}

	if err := f.c.db.ResolvePendingSettlement(pending[0].ID, "failed", func(tx *db.DB) error {
		return tx.MarkRequestsSettling([]string{"reserved"}, false)
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.gate(t); len(got) != 0 || f.row(t, "reserved") != nil {
		t.Fatalf("after the release: settleable %v, row %+v, want it voided", got, f.row(t, "reserved"))
	}
}
