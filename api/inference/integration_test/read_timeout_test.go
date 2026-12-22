//go:build integration

package integration_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/internal/handler"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// timeoutBody returns some bytes and then the error a passed read deadline gives.
type timeoutBody struct{ sent bool }

func (b *timeoutBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, `{"model":`), nil
	}
	return 0, os.ErrDeadlineExceeded
}

func (b *timeoutBody) Close() error { return nil }

// A body that does not arrive before the connection's read deadline is the
// caller's fault: 408, attributed to the client, not a broker error.
func TestRequestBodyReadTimeoutIs408(t *testing.T) {
	env := setupTestEnv(t, func(cfg *config.Config) {
		cfg.Service.TargetURL = "http://127.0.0.1:9" // never reached: the body read fails first
		cfg.Service.Type = "chatbot"
		cfg.Service.ModelType = "gpt-4o"
		cfg.Monitor.Enable = true
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/proxy/chat/completions", nil)
	req.Body = &timeoutBody{}
	req.ContentLength = 1000
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	env.engine.ServeHTTP(w, req)
	if w.Code != http.StatusRequestTimeout || !strings.Contains(w.Body.String(), "did not arrive in time") {
		t.Errorf("a body read past its deadline: %d %s, want 408", w.Code, w.Body)
	}
	if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
		t.Errorf("%s = %q, want %q", monitor.FailureSourceHeader, got, monitor.FailureSourceClient)
	}
}

// The async submit reads its own body, and answers a late one the same way.
func TestAsyncSubmitBodyReadTimeoutIs408(t *testing.T) {
	env := setupTestEnv(t, func(cfg *config.Config) {
		cfg.Service.TargetURL = "http://127.0.0.1:9"
		cfg.Service.Type = "text-to-image"
		cfg.Service.ModelType = "dall-e-3"
		cfg.Async = config.AsyncConfig{Enabled: true, MaxConcurrentJobs: 1, MaxQueueSize: 1,
			ResultTTL: time.Minute, CleanupInterval: time.Hour, JobTimeout: time.Minute}
	})
	if err := env.ctrl.InitAsyncProcessing(1, 1, time.Minute, time.Hour, time.Minute); err != nil {
		t.Fatalf("init async processing: %v", err)
	}
	t.Cleanup(func() { env.ctrl.ShutdownAsync() })
	handler.New(env.ctrl, env.proxy, newTestLogger()).Register(env.engine)

	req := httptest.NewRequest(http.MethodPost, "/v1/async/images/generations", nil)
	req.Body = &timeoutBody{}
	req.ContentLength = 1000
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", createAuthHeader(t, env.privateKey, env.providerAddr))
	w := httptest.NewRecorder()
	env.engine.ServeHTTP(w, req)
	if w.Code != http.StatusRequestTimeout || !strings.Contains(w.Body.String(), "did not arrive in time") {
		t.Errorf("an async body read past its deadline: %d %s, want 408", w.Code, w.Body)
	}
}
