//go:build integration

package integration_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

// signatureEnv is a provider whose remote TEE signs, so uncached signature
// fetches are forwarded to upstream, configured by opt.
func signatureEnv(t *testing.T, upstream http.Handler, opt func(*config.ConcurrencyLimitConfig)) *testEnv {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	return setupTestEnv(t, func(cfg *config.Config) {
		cfg.Service.TargetURL = srv.URL
		cfg.Service.ProviderType = constant.ProviderTypeDecentralized
		cfg.Service.TargetSeparated = true
		opt(&cfg.ConcurrencyLimit)
	})
}

func signatureGet(env *testEnv, target, peer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RemoteAddr = peer + ":4000"
	w := httptest.NewRecorder()
	env.engine.ServeHTTP(w, req)
	return w
}

func signatureOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"text":"t","signature":"s"}`)
}

// A forwarded signature fetch the upstream never answers ends at
// signatureForwardTimeout with 504, not at the provider client's inference
// timeout, and gives its slot back.
func TestSignatureForwardTimeout(t *testing.T) {
	// stop ends a held upstream call when the test ends, so a broken timeout
	// fails the test instead of hanging its cleanup.
	stop := make(chan struct{})
	env := signatureEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "slow") {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		}
		signatureOK(w)
	}), func(cl *config.ConcurrencyLimitConfig) {
		cl.MaxSignatureForwardConcurrent = 1
		cl.SignatureForwardTimeout = time.Second
	})
	t.Cleanup(func() { close(stop) }) // runs before the upstream's Close

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- signatureGet(env, "/v1/proxy/signature/slow-1", "198.51.100.1") }()
	select {
	case w := <-done:
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("a lookup past its timeout: %d %s, want 504", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a lookup the upstream never answers was not cut off at the 1s timeout")
	}
	if w := signatureGet(env, "/v1/proxy/signature/fwd-1", "198.51.100.1"); w.Code != http.StatusOK {
		t.Errorf("a lookup after a timed-out one, with a cap of 1: %d, want 200", w.Code)
	}
}

// With maxSignatureForwardPerIP on, one direct peer cannot hold more forwards
// than that, while another peer still gets a slot.
func TestSignatureForwardPerIPCap(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 1)
	env := signatureEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "hold") {
			arrived <- struct{}{}
			<-release
		}
		signatureOK(w)
	}), func(cl *config.ConcurrencyLimitConfig) {
		cl.MaxSignatureForwardConcurrent = 2
		cl.MaxSignatureForwardPerIP = 1
		cl.SignatureForwardTimeout = 30 * time.Second
	})

	var wg sync.WaitGroup
	released := false
	defer func() {
		if !released {
			close(release)
		}
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		signatureGet(env, "/v1/proxy/signature/hold-1", "198.51.100.1")
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the held lookup never reached the upstream")
	}
	if w := signatureGet(env, "/v1/proxy/signature/fwd-2", "198.51.100.1"); w.Code != http.StatusTooManyRequests {
		t.Errorf("a peer over its per-IP cap: %d %s, want 429", w.Code, w.Body)
	}
	if w := signatureGet(env, "/v1/proxy/signature/fwd-3", "198.51.100.2"); w.Code != http.StatusOK {
		t.Errorf("another peer: %d %s, want 200", w.Code, w.Body)
	}
	close(release)
	released = true
	wg.Wait()
	if w := signatureGet(env, "/v1/proxy/signature/fwd-4", "198.51.100.1"); w.Code != http.StatusOK {
		t.Errorf("the first peer after its lookup finished: %d, want 200", w.Code)
	}
}
