package ctrl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"

	"github.com/0glabs/0g-serving-broker/common/tee"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// Tests left behind by the 2026-12-10 review: the fixes it asked for, and the
// mutants its campaign found alive in both the plain and the integration suite.
// None needs MySQL.

// dryRunDB is a db.DB that builds every UPDATE and executes none (gorm's
// DryRun; no connection is ever opened), and the statements it built.
func dryRunDB(t *testing.T) (*db.DB, *[]string) {
	t.Helper()
	gdb, err := gorm.Open(
		mysql.New(mysql.Config{DSN: "u:p@tcp(127.0.0.1:1)/x", SkipInitializeWithVersion: true}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true,
			NamingStrategy: schema.NamingStrategy{SingularTable: true}})
	if err != nil {
		t.Fatal(err)
	}
	var stmts []string
	if err := gdb.Callback().Update().After("gorm:update").Register("test:record", func(tx *gorm.DB) {
		stmts = append(stmts, fmt.Sprint(tx.Statement.SQL.String(), " ", tx.Statement.Vars))
	}); err != nil {
		t.Fatal(err)
	}
	return db.NewTestDB(gdb), &stmts
}

// verdictWrites are the verdicts the statements set, in order.
func verdictWrites(stmts []string) []string {
	var out []string
	for _, s := range stmts {
		if !strings.Contains(s, "`verdict`=?") {
			continue
		}
		vars := s[strings.LastIndex(s, "[")+1:]
		out = append(out, strings.Fields(vars)[0])
	}
	return out
}

// H01–H03: a response-header verdict decides settlement, so it is recorded
// only under the verifier's signature over this request's hash. A bad one is
// dropped outside strict mode and recorded INVALID_SIG in it; never accepted.
func TestRecordSpmlVerdictChecksTheHeaderSignature(t *testing.T) {
	key, _ := crypto.GenerateKey()
	signer := crypto.PubkeyToAddress(key.PublicKey)
	const hash = "0xabc"
	good := signSpmlVerdict(key, constant.SpmlVerdictPass, hash)
	other := signSpmlVerdict(key, constant.SpmlVerdictPass, "0xanother")
	for _, tc := range []struct {
		name         string
		verdict, sig string
		strict       bool
		want         string // "" = nothing recorded
	}{
		{"signed verdict is recorded", constant.SpmlVerdictPass, good, false, constant.SpmlVerdictPass},
		{"signed verdict is recorded in strict mode", constant.SpmlVerdictPass, good, true, constant.SpmlVerdictPass},
		{"signature of another request is dropped", constant.SpmlVerdictPass, other, false, ""},
		{"unsigned verdict is dropped", constant.SpmlVerdictPass, "", false, ""},
		{"signature of another verdict is dropped", constant.SpmlVerdictUnverified, good, false, ""},
		{"strict: signature of another request", constant.SpmlVerdictPass, other, true, constant.SpmlVerdictInvalidSig},
		{"strict: unsigned verdict", constant.SpmlVerdictPass, "", true, constant.SpmlVerdictInvalidSig},
		{"strict: no verdict header at all", "", "", true, constant.SpmlVerdictInvalidSig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, stmts := dryRunDB(t)
			c := &Ctrl{logger: testLogger(), db: d, spmlVerdictFilter: true,
				spmlVerifierAddress: &signer, spmlStrictVerdict: tc.strict}
			resp := &http.Response{Header: http.Header{}}
			if tc.verdict != "" {
				resp.Header.Set(constant.HeaderZGVerdict, tc.verdict)
			}
			if tc.sig != "" {
				resp.Header.Set(constant.HeaderZGVerdictSig, tc.sig)
			}
			c.recordSpmlVerdict(resp, model.Request{RequestHash: hash})
			got := verdictWrites(*stmts)
			if tc.want == "" && len(got) != 0 {
				t.Fatalf("recorded %v, want nothing", got)
			}
			if tc.want != "" && (len(got) != 1 || got[0] != tc.want) {
				t.Fatalf("recorded %v, want [%s]", got, tc.want)
			}
		})
	}
}

// G01: ZG-Body-Sig is over keccak256 of the body that is sent. A signature
// over anything else (keccak of nothing is a constant) would authenticate
// every request with one captured header.
func TestSignSpmlBodySignsTheBody(t *testing.T) {
	key, _ := crypto.GenerateKey()
	c := &Ctrl{teeService: &tee.TeeService{ProviderSigner: key}}
	body := []byte(`{"request_hashes":["0x01"]}`)
	req, _ := http.NewRequest(http.MethodPost, "https://spml.invalid/x", nil)
	if err := c.signSpmlBody(req, body); err != nil {
		t.Fatal(err)
	}
	sig, err := hexutil.Decode(req.Header.Get("ZG-Body-Sig"))
	if err != nil || len(sig) != 65 {
		t.Fatalf("ZG-Body-Sig %q", req.Header.Get("ZG-Body-Sig"))
	}
	sig[64] -= 27
	pub, err := crypto.SigToPub(accounts.TextHash(crypto.Keccak256(body)), sig)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := crypto.PubkeyToAddress(*pub), crypto.PubkeyToAddress(key.PublicKey); got != want {
		t.Fatalf("signature over the body recovers %s, want the TEE key %s", got.Hex(), want.Hex())
	}
}

// S13, P51: a non-200 answer is an error however well-formed its body is — a
// proxy's or a failing spml's 500 must not be read as verdicts or as vouchers.
// S14, P50: a call that cannot be signed is not sent.
func TestSpmlMoneyCallsRefuseNon200AndNeverGoUnsigned(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		if r.URL.Path == constant.SpmlInvoicePath {
			_, _ = w.Write([]byte(`{"results":[{"node_id":"node_0","ok":true}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":{"0x01":{"verdict":"PASS"}}}`))
	}))
	defer srv.Close()
	key, _ := crypto.GenerateKey()
	c := &Ctrl{logger: testLogger(), httpClient: srv.Client(), spmlVerifierURL: srv.URL,
		teeService: &tee.TeeService{ProviderSigner: key}}

	if got, err := c.fetchSpmlVerdicts(context.Background(), []string{"0x01"}); err == nil || got != nil {
		t.Errorf("settlement check answered 500: got %v err %v, want an error and no verdicts", got, err)
	}
	if got, err := c.postInvoice(context.Background(), invoiceRequest{}); err == nil || got != nil {
		t.Errorf("invoice answered 500: got %v err %v, want an error and no results", got, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("%d requests reached the spml, want 2", hits.Load())
	}

	c.teeService = nil // nothing to sign with
	if _, err := c.fetchSpmlVerdicts(context.Background(), []string{"0x01"}); err == nil {
		t.Error("unsigned settlement check: want an error")
	}
	if _, err := c.postInvoice(context.Background(), invoiceRequest{}); err == nil {
		t.Error("unsigned invoice: want an error")
	}
	if hits.Load() != 2 {
		t.Fatalf("a call that could not be signed was sent (%d requests, want 2)", hits.Load())
	}
}

// S18: UNVERIFIED_LOST is a decision. A later PENDING or UNKNOWN from the spml
// must not reopen it, and it settles.
func TestUnverifiedLostIsFinal(t *testing.T) {
	if !isFinalSpmlVerdict(constant.SpmlVerdictUnverifiedLost) {
		t.Fatal("UNVERIFIED_LOST must be a final verdict")
	}
	for _, answer := range []string{constant.SpmlVerdictPending, constant.SpmlVerdictUnknown} {
		reqs := []model.Request{{RequestHash: "h", Verdict: constant.SpmlVerdictUnverifiedLost}}
		changed, expired := resolveSpmlVerdicts(reqs, map[string]spmlVerdictResult{"h": {Verdict: answer}}, nil, false, time.Time{})
		if len(changed) != 0 || len(expired) != 0 || reqs[0].Verdict != constant.SpmlVerdictUnverifiedLost {
			t.Errorf("%s replaced UNVERIFIED_LOST: verdict %q changed %v", answer, reqs[0].Verdict, changed)
		}
	}
}

// Review item 5. When the settlement check fails the gate falls back to the
// recorded verdicts. Strict mode settles nothing unaudited, so a row with no
// recorded verdict is parked for the round; outside strict mode it settles.
func TestGateParksUnrecordedVerdictsWhenTheCheckFailsInStrictMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	key, _ := crypto.GenerateKey()
	for _, strict := range []bool{true, false} {
		d, stmts := dryRunDB(t)
		c := &Ctrl{logger: testLogger(), db: d, httpClient: srv.Client(), spmlVerifierURL: srv.URL,
			teeService: &tee.TeeService{ProviderSigner: key}, spmlVerdictFilter: true, spmlStrictVerdict: strict}
		got := requestHashes(c.gateSettlementWithSpml(context.Background(), []model.Request{
			{RequestHash: "unrecorded"},
			{RequestHash: "passed", Verdict: constant.SpmlVerdictPass},
		}))
		want := "[unrecorded passed]"
		if strict {
			want = "[passed]"
		}
		if fmt.Sprint(got) != want {
			t.Errorf("strict=%v: settleable %v, want %s", strict, got, want)
		}
		parked := strings.Contains(strings.Join(*stmts, "\n"), "skip_until")
		if parked != strict {
			t.Errorf("strict=%v: parked=%v (statements %v)", strict, parked, *stmts)
		}
		if w := verdictWrites(*stmts); len(w) != 0 {
			t.Errorf("strict=%v: the fallback wrote verdicts %v; parking must not be recorded", strict, w)
		}
	}
}

// The same rule when the check answers 200 but audits nothing for the row:
// omitted, empty, unrecognized, or no results at all. Strict parks it without
// writing a verdict and settles the audited row beside it.
func TestGateParksRowsAnIncompleteCheckLeavesUnauditedInStrictMode(t *testing.T) {
	key, _ := crypto.GenerateKey()
	for name, body := range map[string]string{
		"missing":      `{"results":{}}`,
		"null":         `{"results":null}`,
		"empty":        `{"results":{"gap":{"verdict":""}}}`,
		"unrecognized": `{"results":{"gap":{"verdict":"MAYBE"}}}`,
	} {
		for _, strict := range []bool{true, false} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			d, stmts := dryRunDB(t)
			c := &Ctrl{logger: testLogger(), db: d, httpClient: srv.Client(), spmlVerifierURL: srv.URL,
				teeService: &tee.TeeService{ProviderSigner: key}, spmlVerdictFilter: true, spmlStrictVerdict: strict}
			got := fmt.Sprint(requestHashes(c.gateSettlementWithSpml(context.Background(), []model.Request{
				{RequestHash: "gap"},
				{RequestHash: "odd", Verdict: "MAYBE"}, // a stored word that is no verdict
				{RequestHash: "passed", Verdict: constant.SpmlVerdictPass},
			})))
			srv.Close()
			want := "[gap odd passed]"
			if strict {
				want = "[passed]"
			}
			if got != want {
				t.Errorf("%s strict=%v: settleable %v, want %s", name, strict, got, want)
			}
			if parked := strings.Contains(strings.Join(*stmts, "\n"), "skip_until"); parked != strict {
				t.Errorf("%s strict=%v: parked=%v", name, strict, parked)
			}
			if w := verdictWrites(*stmts); len(w) != 0 {
				t.Errorf("%s strict=%v: wrote verdicts %v", name, strict, w)
			}
		}
	}
}

// A01–A03 and review item 3: the gate and the pin follow the last verification
// that passed, for MaxAge. A poll that could not observe keeps it; one that
// observed a mismatch, or MaxAge running out, ends it; warn-only never gates.
func TestSpmlAttestorFreshness(t *testing.T) {
	pin := []byte{1, 2, 3}
	newAttestor := func(onFail string) *spmlAttestor {
		return newSpmlAttestor(config.SpmlAttestation{OnFail: onFail, MaxAgeSeconds: 3600}, testLogger())
	}
	gated := func(a *spmlAttestor) bool { b, _ := a.blockSettlement(); return b }

	a := newAttestor("block-settlement")
	if a.fresh() || a.pinOrNil() != nil || !gated(a) {
		t.Fatal("never verified: must not be fresh, must have no pin, must gate")
	}
	a.record(attestedSpml{ok: true, pin: pin, checkedAt: time.Now()})
	if !a.fresh() || string(a.pinOrNil()) != string(pin) || gated(a) {
		t.Fatal("just verified: must be fresh, pinned, and not gate")
	}

	// One poll that could not reach tappscan / the RPC / the verifier.
	a.record(attestedSpml{checkedAt: time.Now(), detail: "tappscan fetch failed", unobserved: true})
	if a.current().ok {
		t.Fatal("the failed poll must still be reported as failed")
	}
	if !a.fresh() || string(a.pinOrNil()) != string(pin) || gated(a) {
		t.Fatal("a poll that could not observe discarded a verification still within MaxAge")
	}

	// The same failure once the last good verification has aged out.
	old := a.current()
	old.goodAt = time.Now().Add(-2 * time.Hour)
	a.snap.Store(old)
	a.record(attestedSpml{checkedAt: time.Now(), unobserved: true})
	if a.fresh() || a.pinOrNil() != nil || !gated(a) {
		t.Fatal("past MaxAge: must not be fresh, must have no pin, must gate")
	}

	// A poll that observed everything and found a mismatch ends it at once.
	a.record(attestedSpml{ok: true, pin: pin, checkedAt: time.Now()})
	a.record(attestedSpml{checkedAt: time.Now(), detail: "image: mismatch"})
	if a.fresh() || a.pinOrNil() != nil || !gated(a) {
		t.Fatal("an observed mismatch must drop the pin and gate at once")
	}

	// A passing snapshot that is itself too old (the loop stalled).
	a.snap.Store(attestedSpml{ok: true, pin: pin, checkedAt: time.Now().Add(-2 * time.Hour), goodAt: time.Now().Add(-2 * time.Hour)})
	if a.fresh() || a.pinOrNil() != nil || !gated(a) {
		t.Fatal("a stale pass must not be fresh, must have no pin, must gate")
	}

	w := newAttestor("warn-only")
	if w.fresh() || gated(w) {
		t.Fatal("warn-only: not fresh, and still must not gate")
	}
}

// C13: a record dated in the future is refused. Without the lower bound a
// tappscan (or a replayed record) with a far-future checked_at stays "fresh"
// for as long as it claims.
func TestScanRefusesFutureDatedRecord(t *testing.T) {
	raw, m := loadScanFixture(t)
	in := goodInputs(m)
	in.now = in.now.Add(-30*time.Minute - 4*time.Minute) // record 4 min ahead: clock skew, accepted
	if ev := evaluateScanRecord(raw, in); !ev.ok {
		t.Fatalf("4 minutes of skew must pass: %s", ev.detail)
	}
	in.now = in.now.Add(-2 * time.Minute) // record 6 min ahead
	ev := evaluateScanRecord(raw, in)
	if ev.ok || ev.checks.Fresh || !strings.Contains(ev.detail, "fresh") {
		t.Fatalf("a record dated 6 minutes ahead passed: ok=%v fresh=%v %s", ev.ok, ev.checks.Fresh, ev.detail)
	}
}

// Review item 2: the scan statement is public and signed. What an upstream
// error says (the RPC URL with its key, the verifier's address) stays out.
func TestScanStatementCarriesNoUpstreamErrorText(t *testing.T) {
	raw, m := loadScanFixture(t)
	in := goodInputs(m)
	in.chainErr = errors.New(`rpc: Post "https://rpc.secret.example/v1/APIKEY123": dial tcp 10.0.0.7:8545: connect: connection refused`)
	in.liveErr = errors.New("dial tcp 10.9.9.9:8200: i/o timeout")
	ev := evaluateScanRecord(raw, in)
	if ev.ok || ev.checks.ChainSigner || ev.checks.TlsKey {
		t.Fatalf("both observations failed, the record must not pass: %+v", ev.checks)
	}
	var cfg config.SpmlAttestation
	cfg.Tappscan.URL = "https://scan.example"
	cfg.Tappscan.PubkeyPin = "0x" + strings.Repeat("ab", 32)
	s, err := newScanSource(cfg, "https://verifier:8200", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.last = &ev
	body, _, err := s.statement("", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret", "APIKEY123", "10.0.0.7", "10.9.9.9"} {
		if strings.Contains(string(body), leak) || strings.Contains(ev.detail, leak) {
			t.Errorf("statement carries %q from an upstream error", leak)
		}
	}
}

// Review item 1: the voucher relay is public and a caller's signature is free
// to make, so repeated and concurrent calls for one payee must cost one fetch
// at the spml — and each payee still gets its own answer, never another's.
func TestRelaySpmlVoucherIsCachedPerPayee(t *testing.T) {
	const (
		a = "0xa3DB4ecaefb8448CFeADaF1Cd76e133c96a439E6"
		b = "0x85573D99f73BA49964c658bfa4Bf0E744a683790"
	)
	var hits atomic.Int32
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond) // long enough for every caller to pile up
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		payee := r.URL.Query().Get("payee")
		if !strings.EqualFold(payee, a) {
			_, _ = w.Write([]byte(`{"nodes":{}}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"nodes":{"node_a":{"voucher":{"node":%q,"cumulative":"7"}}}}`, a)
	}))
	defer srv.Close()
	c := relayTestCtrl(srv.URL)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entry, err := c.RelaySpmlVoucher(context.Background(), addr(a))
			if err != nil || entry.NodeID != "node_a" {
				t.Errorf("entry=%v err=%v", entry, err)
			}
		}()
	}
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Fatalf("%d fetches for 20 concurrent callers of one payee, want 1", n)
	}

	// Another payee is its own fetch and its own answer, both times.
	for i := 0; i < 2; i++ {
		if entry, err := c.RelaySpmlVoucher(context.Background(), addr(b)); !errors.Is(err, ErrNoVoucher) || entry != nil {
			t.Fatalf("payee b got entry=%v err=%v, want ErrNoVoucher", entry, err)
		}
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("%d fetches after payee b asked twice, want 2", n)
	}

	// A failure is remembered only briefly, and replaces nothing for long.
	down.Store(true)
	slot := c.spmlVoucherCache.slot(addr(a))
	slot.until = time.Time{} // expire payee a
	for i := 0; i < 2; i++ {
		if _, err := c.RelaySpmlVoucher(context.Background(), addr(a)); err == nil || errors.Is(err, ErrNoVoucher) {
			t.Fatalf("spml down: want a relay error, got %v", err)
		}
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("%d fetches after two calls during an outage, want 3", n)
	}
	if left := time.Until(slot.until); left > spmlVoucherRelayFailTTL {
		t.Fatalf("a failure is cached for %s, more than %s", left, spmlVoucherRelayFailTTL)
	}
}
