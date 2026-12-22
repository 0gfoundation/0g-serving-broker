//go:build integration

package integration_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// A full global cap on a tool service is answered 429 tool_busy in the tool
// error format, attributed to the upstream: the router relays it instead of
// counting the provider as failed. The slot comes back after the held call.
func TestTool_GlobalCapFullIsToolBusy(t *testing.T) {
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.MaxGlobalConcurrent = 1
	}, "web-search", "web-fetch")

	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	te.replyTo = func(w http.ResponseWriter, body []byte) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		hold := false
		once.Do(func() { hold = true })
		if hold {
			arrived <- struct{}{}
			<-release
		}
		_, _ = io.WriteString(w, te.result(req.Model, "1"))
	}
	toolReq := func(tool string) *http.Request {
		return sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, tool, fmt.Sprintf(toolInputs[tool], te.marker)))
	}

	var wg sync.WaitGroup
	holder := httptest.NewRecorder()
	req := toolReq("web-search")
	wg.Add(1)
	go func() {
		defer wg.Done()
		te.engine.ServeHTTP(holder, req)
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
		waitFor(t, &wg, "the held search")
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the first search did not reach the tool server")
	}

	for _, tool := range []string{"web-search", "web-fetch"} {
		// A call that waited for the slot instead of being refused would hang:
		// give it a deadline.
		w := httptest.NewRecorder()
		r := toolReq(tool)
		done := make(chan struct{})
		go func() {
			defer close(done)
			te.engine.ServeHTTP(w, r)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s waited for the held slot instead of being refused", tool)
		}
		te.wantError(t, w, http.StatusTooManyRequests, "tool_busy")
		if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceUpstream {
			t.Errorf("%s: %s = %q, want %q", tool, monitor.FailureSourceHeader, got, monitor.FailureSourceUpstream)
		}
	}
	if got := rejectedTotal(t, te.testEnv, monitor.RejectionGlobalConcurrency); got != 2 {
		t.Errorf("rejections under reason %q = %v, want 2", monitor.RejectionGlobalConcurrency, got)
	}
	// The body is unread, so no tool is known: no model label, and no broken
	// invariant logged for each refusal.
	if got := failureModel(t, te.testEnv, monitor.RejectionGlobalConcurrency); got != "" {
		t.Errorf("a refusal before the body is read is labelled model %q, want none", got)
	}
	if strings.Contains(te.logs.String(), "resolvedModel missing") {
		t.Error("a refusal before the body is read logged a missing resolved model")
	}

	close(release)
	released = true
	waitFor(t, &wg, "the held search")
	if holder.Code != http.StatusOK {
		t.Fatalf("the held search: %d %s", holder.Code, holder.Body)
	}
	if w := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		te.engine.ServeHTTP(w, toolReq("web-search"))
		return w
	}(); w.Code != http.StatusOK {
		t.Errorf("a search after the slot came back: %d %s", w.Code, w.Body)
	}
	te.wantNoTrace(t)
}
