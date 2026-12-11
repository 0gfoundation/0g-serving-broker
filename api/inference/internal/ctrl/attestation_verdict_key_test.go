package ctrl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const fxVerdict = "0xf61983F6aaD0be128FeAd667Bdb28ec81eeBA1aD"

// The verdict key is trusted because the spml, answering on its attested TLS
// key, names it. Each way that sentence can be false fails the check.
func TestScanVerdictKey(t *testing.T) {
	raw, m := loadScanFixture(t)
	for name, tc := range map[string]struct {
		mut  func(*scanInputs)
		want bool
	}{
		"reported on the attested key": {func(in *scanInputs) {}, true},
		"case differs":                 {func(in *scanInputs) { in.liveVerdict = strings.ToLower(fxVerdict) }, true},
		"another address":              {func(in *scanInputs) { in.liveVerdict = "0x" + strings.Repeat("11", 20) }, false},
		"no address reported":          {func(in *scanInputs) { in.liveVerdict = "" }, false},
		"read failed":                  {func(in *scanInputs) { in.verdictErr = errors.New("boom") }, false},
		"reported on another tls key":  {func(in *scanInputs) { in.liveTLS = "0x" + strings.Repeat("22", 32) }, false},
		"not configured":               {func(in *scanInputs) { in.expectedVerdict, in.liveVerdict = "", "" }, true},
	} {
		in := goodInputs(m)
		in.expectedVerdict, in.liveVerdict = fxVerdict, fxVerdict
		tc.mut(&in)
		ev := evaluateScanRecord(raw, in)
		if ev.checks.VerdictKey != tc.want {
			t.Errorf("%s: verdict_key = %v, want %v (%s)", name, ev.checks.VerdictKey, tc.want, ev.detail)
		}
		if !tc.want && (ev.ok || !strings.Contains(ev.detail, "verdict_key")) {
			t.Errorf("%s: ok=%v detail=%q", name, ev.ok, ev.detail)
		}
	}
}

// A failed read of the address is a poll that could not observe only when
// nothing else is wrong: next to an observed mismatch it carries nothing forward.
func TestVerdictReadFailureDoesNotHideAnObservedMismatch(t *testing.T) {
	raw, m := loadScanFixture(t)
	in := goodInputs(m)
	in.expectedVerdict, in.verdictErr = fxVerdict, errors.New("boom")
	if !verdictReadOnly(raw, in) {
		t.Fatal("a failed read alone must count as unobserved")
	}
	in.liveTLS = "0x" + strings.Repeat("22", 32)
	if verdictReadOnly(raw, in) {
		t.Fatal("a failed read next to a TLS key mismatch must not count as unobserved")
	}
	in = goodInputs(m)
	in.expectedVerdict, in.liveVerdict = fxVerdict, "0x"+strings.Repeat("11", 20)
	if verdictReadOnly(raw, in) {
		t.Fatal("an observed other address is a mismatch, not an unobserved poll")
	}
}

// Both values come off one connection: the key it was served on, and the body.
func TestLiveIdentityReadsKeyAndAddressFromOneAnswer(t *testing.T) {
	status, body := http.StatusOK, `{"status":"ok","verdict_address":"`+fxVerdict+`"}`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.Redirect(w, r, "/health", http.StatusFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	wantSPKI := "0x" + hex.EncodeToString(sum[:])

	spki, addr, tlsErr, vErr := liveIdentity(context.Background(), host)
	if spki != wantSPKI || addr != fxVerdict || tlsErr != nil || vErr != nil {
		t.Fatalf("got %s %s %v %v", spki, addr, tlsErr, vErr)
	}
	// An unreadable answer still yields the key, so tls_key can be judged.
	status = http.StatusServiceUnavailable
	spki, addr, tlsErr, vErr = liveIdentity(context.Background(), host)
	if spki != wantSPKI || addr != "" || tlsErr != nil || vErr == nil {
		t.Fatalf("503: got %s %q %v %v", spki, addr, tlsErr, vErr)
	}
	srv.Close()
	if _, _, tlsErr, vErr = liveIdentity(context.Background(), host); tlsErr == nil || vErr == nil {
		t.Fatalf("closed server: %v %v", tlsErr, vErr)
	}
}
