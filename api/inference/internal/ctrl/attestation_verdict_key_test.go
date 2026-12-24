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
		"0X prefix in the config":      {func(in *scanInputs) { in.expectedVerdict = "0X" + fxVerdict[2:] }, true},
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

// A failed read makes a poll one that could not observe only when nothing
// else is wrong: next to an observed mismatch it carries nothing forward.
func TestFailedReadsDoNotHideAnObservedMismatch(t *testing.T) {
	raw, m := loadScanFixture(t)
	boom := errors.New("boom")
	good := func() scanInputs {
		in := goodInputs(m)
		in.expectedVerdict, in.liveVerdict = fxVerdict, fxVerdict
		return in
	}
	reads := map[string]func(*scanInputs){
		"registry": func(in *scanInputs) { in.chainErr, in.chainSigner = boom, "" },
		"tls":      func(in *scanInputs) { in.liveErr, in.verdictErr, in.liveTLS, in.liveVerdict = boom, boom, "", "" },
		"verdict":  func(in *scanInputs) { in.verdictErr, in.liveVerdict = boom, "" },
	}
	mismatches := map[string]func(*scanInputs){
		"another tls key":  func(in *scanInputs) { in.liveTLS = "0x" + strings.Repeat("22", 32) },
		"another signer":   func(in *scanInputs) { in.chainSigner = "0x" + strings.Repeat("33", 20) },
		"another image":    func(in *scanInputs) { in.expectedImage = "uki/other.json" },
		"another verdict":  func(in *scanInputs) { in.liveVerdict = "0x" + strings.Repeat("11", 20) },
		"tcb not accepted": func(in *scanInputs) { in.requireTcb = []string{"Nope"} },
	}
	for rn, failRead := range reads {
		in := good()
		failRead(&in)
		if un, why := couldNotObserve(raw, in, nil, nil); !un {
			t.Errorf("%s read failed alone: must count as unobserved (%s)", rn, why)
		}
		for mn, mismatch := range mismatches {
			in := good()
			mismatch(&in)
			failRead(&in)
			// A failed read hides the value it would have brought: only a
			// mismatch seen through another read must still count.
			hidden := (rn == "registry" && mn == "another signer") ||
				(rn == "tls" && (mn == "another tls key" || mn == "another verdict")) ||
				(rn == "verdict" && mn == "another verdict")
			if got, _ := couldNotObserve(raw, in, nil, nil); got != hidden {
				t.Errorf("%s read failed next to %q: unobserved = %v, want %v", rn, mn, got, hidden)
			}
		}
	}
	if un, _ := couldNotObserve(raw, good(), nil, nil); un {
		t.Error("a poll that read everything is observed")
	}
	if un, _ := couldNotObserve(nil, good(), boom, nil); !un {
		t.Error("no record and none verified before: nothing to hold the reads against")
	}
}

// Both values come off one connection: the key it was served on, and the body.
func TestLiveIdentityReadsKeyAndAddressFromOneAnswer(t *testing.T) {
	status, body := http.StatusOK, `{"framework":"tapp","signer":"`+fxVerdict+`"}`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/attestation" {
			http.Redirect(w, r, "/v1/attestation", http.StatusFound)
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
