//go:build integration

package integration_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
)

// On a provider whose remote TEE signs, through New and the real handler: while
// the global cap is full a signature fetch still runs, and one the broker answers
// from its cache does not wait on lookups forwarded upstream. Forwarded lookups
// have a cap of their own, set by maxSignatureForwardConcurrent, and one over it
// never reaches the upstream.
func TestSignatureFetchesSkipTheGlobalCap(t *testing.T) {
	const forwardCap = 4

	var signatureCalls atomic.Int64
	arrived := make(chan struct{}, forwardCap+1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/signature/") {
			signatureCalls.Add(1)
		}
		if strings.Contains(r.URL.Path, "hold") || strings.Contains(r.URL.Path, "/attestation/") {
			arrived <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"t","signature":"s"}`)
	}))
	t.Cleanup(upstream.Close)

	env := setupTestEnv(t, func(cfg *config.Config) {
		cfg.Service.TargetURL = upstream.URL
		cfg.Service.ProviderType = constant.ProviderTypeDecentralized
		cfg.Service.TargetSeparated = true
		cfg.ConcurrencyLimit.MaxGlobalConcurrent = 1
		cfg.ConcurrencyLimit.MaxSignatureForwardConcurrent = forwardCap
	})
	env.ctrl.SeedChatSignatureForTest("cached-1", ctrl.ChatSignature{Text: "x"})

	var wg sync.WaitGroup
	released := false
	defer func() {
		if !released {
			close(release)
		}
		wg.Wait()
	}()
	// hold serves a GET in the background and waits until the upstream holds it.
	hold := func(target string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			env.engine.ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never reached the upstream", target)
		}
	}
	get := func(target string) int {
		w := httptest.NewRecorder()
		env.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		return w.Code
	}

	// An attestation request is not a signature fetch: it takes the only global slot.
	hold("/v1/proxy/attestation/report?model=sora-2")
	if code := get("/v1/proxy/attestation/report?model=sora-2"); code != http.StatusServiceUnavailable {
		t.Fatalf("a second request with the global cap full: %d, want 503", code)
	}

	calls := signatureCalls.Load()
	if code := get("/v1/proxy/signature/cached-1"); code != http.StatusOK {
		t.Errorf("a cached signature with the global cap full: %d, want 200", code)
	}
	if signatureCalls.Load() != calls {
		t.Error("a cached signature was forwarded upstream")
	}
	if code := get("/v1/proxy/signature/fwd-1"); code != http.StatusOK {
		t.Errorf("a forwarded signature with the global cap full: %d, want 200", code)
	}
	if signatureCalls.Load() != calls+1 {
		t.Error("an uncached signature was not forwarded upstream")
	}

	// Fill the forward cap with lookups the upstream has not answered.
	for i := 0; i < forwardCap; i++ {
		hold(fmt.Sprintf("/v1/proxy/signature/hold-%d", i))
	}
	calls = signatureCalls.Load()
	for _, target := range []string{
		"/v1/proxy/signature/cached-1",
		"/v1/proxy/v1/signature/cached-1",
		"/v1/proxy/signature/cached-1/",
	} {
		if code := get(target); code != http.StatusOK {
			t.Errorf("%s with the forward cap full: %d, want 200", target, code)
		}
	}
	if code := get("/v1/proxy/signature/fwd-2"); code != http.StatusServiceUnavailable {
		t.Errorf("a forwarded signature over its cap: %d, want 503", code)
	}
	if signatureCalls.Load() != calls {
		t.Error("a signature lookup over its cap reached the upstream")
	}

	close(release)
	released = true
	wg.Wait()
	if code := get("/v1/proxy/signature/fwd-3"); code != http.StatusOK {
		t.Errorf("a forwarded signature after the others finished: %d, want 200", code)
	}
}
