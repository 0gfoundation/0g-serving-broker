//go:build integration

package integration_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
)

// The router fetches a tool call's signature before it charges. With every
// global slot held, the fetch is still answered from the cache, not refused.
func TestTool_SignatureFetchTakesNoGlobalSlot(t *testing.T) {
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.MaxGlobalConcurrent = 1
	}, "web-search", "web-fetch")

	// The first call completes; the second holds the only global slot.
	var n atomic.Int32
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	te.replyTo = func(w http.ResponseWriter, body []byte) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		if n.Add(1) == 2 {
			arrived <- struct{}{}
			<-release
		}
		_, _ = io.WriteString(w, te.result(req.Model, "1"))
	}
	toolReq := func() *http.Request {
		return sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "web-search", fmt.Sprintf(toolInputs["web-search"], te.marker)))
	}

	first := httptest.NewRecorder()
	te.engine.ServeHTTP(first, toolReq())
	chatID := first.Header().Get("ZG-Res-Key")
	if first.Code != http.StatusOK || chatID == "" {
		t.Fatalf("the first search: %d %s, ZG-Res-Key %q", first.Code, first.Body, chatID)
	}

	var wg sync.WaitGroup
	holder := httptest.NewRecorder()
	req := toolReq()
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
		t.Fatal("the second search did not reach the tool server")
	}

	// The cap is full: a search is refused, the signature fetch is not.
	busy := httptest.NewRecorder()
	te.engine.ServeHTTP(busy, toolReq())
	te.wantError(t, busy, http.StatusTooManyRequests, "tool_busy")
	sig := httptest.NewRecorder()
	te.engine.ServeHTTP(sig, httptest.NewRequest(http.MethodGet, "/v1/proxy/signature/"+chatID+"?model=web-search", nil))
	if sig.Code != http.StatusOK {
		t.Errorf("a signature fetch while the global cap is full: %d %s, want 200", sig.Code, sig.Body)
	}
	// A miss is answered 404 here too, and goes nowhere.
	miss := httptest.NewRecorder()
	te.engine.ServeHTTP(miss, httptest.NewRequest(http.MethodGet, "/v1/proxy/signature/00000000-0000-4000-8000-000000000000?model=web-search", nil))
	if miss.Code != http.StatusNotFound {
		t.Errorf("an unknown signature while the global cap is full: %d %s, want 404", miss.Code, miss.Body)
	}
	if got := n.Load(); got != 2 {
		t.Errorf("the tool server got %d calls, want the 2 searches", got)
	}

	close(release)
	released = true
	waitFor(t, &wg, "the held search")
	if holder.Code != http.StatusOK {
		t.Errorf("the held search: %d %s", holder.Code, holder.Body)
	}
}
