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
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// gateFixture is a Ctrl in the deployed mode (strictVerdict on,
// rejectGatesSettlement off) against a real MySQL and a stand-in spml whose
// settlement check answers from `answers`, signing the final verdicts.
type gateFixture struct {
	c       *Ctrl
	answers map[string]spmlVerdictResult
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
		var body struct {
			RequestHashes []string `json:"request_hashes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := spmlCheckResponse{Results: map[string]spmlVerdictResult{}}
		for _, h := range body.RequestHashes {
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
