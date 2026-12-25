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
	"sync/atomic"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

// readTracker records whether anything read the request body.
type readTracker struct {
	io.ReadCloser
	read atomic.Bool
}

func (r *readTracker) Read(p []byte) (int, error) {
	r.read.Store(true)
	return r.ReadCloser.Read(p)
}

// A tool request with a body over 1 MiB is admitted by size, before its body is
// read: it takes a file-parse slot instead of a global one, so files in flight
// never crowd searches and fetches out of the global cap, and one over the
// file-parse cap is refused without its body being read.
func TestTool_LargeBodiesTakeFileSlots(t *testing.T) {
	const fileCap = 2
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.MaxGlobalConcurrent = fileCap
		cfg.ConcurrencyLimit.MaxFileParseConcurrent = fileCap
	}, "web-search", "web-fetch", "file-parse")
	padding := strings.Repeat("A", 1<<20+1024)
	largeFile := fmt.Sprintf(`{"filename":"%s.pdf","file_data":"%s"}`, te.marker, padding)
	smallFile := fmt.Sprintf(toolInputs["file-parse"], te.marker)
	largeSearch := fmt.Sprintf(`{"query":"%s %s"}`, te.marker, padding)

	// The first fileCap large files are held; any later call is answered at once,
	// so a broken gate fails the checks below instead of hanging.
	arrived := make(chan struct{}, fileCap)
	release := make(chan struct{})
	var holding sync.Mutex
	held := 0
	te.replyTo = func(w http.ResponseWriter, body []byte) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Model == "file-parse" && len(body) > 1<<20 {
			holding.Lock()
			hold := held < fileCap
			if hold {
				held++
			}
			holding.Unlock()
			if hold {
				arrived <- struct{}{}
				<-release
			}
		}
		_, _ = io.WriteString(w, te.result(req.Model, "1"))
	}

	holders := make([]*httptest.ResponseRecorder, fileCap)
	var wg sync.WaitGroup
	for i := range holders {
		req := sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, "file-parse", largeFile))
		if req.ContentLength <= 1<<20 {
			t.Fatalf("a large file body is %d bytes, want over 1 MiB", req.ContentLength)
		}
		holders[i] = httptest.NewRecorder()
		wg.Add(1)
		go func(w *httptest.ResponseRecorder) {
			defer wg.Done()
			te.engine.ServeHTTP(w, req)
		}(holders[i])
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
		waitFor(t, &wg, "the held file calls")
	}()
	for range holders {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("the large files under the cap did not all reach the tool server")
		}
	}

	// serve runs one call with a deadline, so a call that waits for a slot fails
	// the test instead of hanging it.
	serve := func(req *http.Request) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			te.engine.ServeHTTP(w, req)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			close(release)
			released = true
			select {
			case <-done:
			case <-time.After(10 * time.Second):
			}
			t.Fatal("a call waited while large files filled the file-parse cap")
		}
		return w
	}
	toolReq := func(tool, input string) *http.Request {
		return sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.sealTool(t, tool, input))
	}

	// The global cap is as large as the files in flight, yet searches and
	// fetches still run: the files hold no global slot.
	if w := serve(toolReq("web-search", fmt.Sprintf(toolInputs["web-search"], te.marker))); w.Code != http.StatusOK {
		t.Errorf("a search while large files fill the file cap: %d %s", w.Code, w.Body)
	}
	if w := serve(toolReq("web-fetch", fmt.Sprintf(toolInputs["web-fetch"], te.marker))); w.Code != http.StatusOK {
		t.Errorf("a fetch while large files fill the file cap: %d %s", w.Code, w.Body)
	}

	te.mu.Lock()
	calls := len(te.calls)
	te.mu.Unlock()
	// Over the cap, a large body is refused unread, and one of unknown length
	// (chunked) counts as large.
	for _, chunked := range []bool{false, true} {
		req := toolReq("file-parse", largeFile)
		if chunked {
			req.ContentLength = -1
		}
		body := &readTracker{ReadCloser: req.Body}
		req.Body = body
		w := serve(req)
		te.wantError(t, w, http.StatusTooManyRequests, "tool_busy")
		if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceUpstream {
			t.Errorf("chunked=%v: %s = %q, want %q", chunked, monitor.FailureSourceHeader, got, monitor.FailureSourceUpstream)
		}
		if body.read.Load() {
			t.Errorf("chunked=%v: the body of a refused large request was read", chunked)
		}
	}
	// Labelled with the tool before the body says which: a large body is a file.
	if got := failureModel(t, te.testEnv, monitor.RejectionToolConcurrency); got != "file-parse" {
		t.Errorf("model label of a large refusal = %q, want file-parse", got)
	}
	// A small file shares the cap.
	te.wantError(t, serve(toolReq("file-parse", smallFile)), http.StatusTooManyRequests, "tool_busy")
	te.mu.Lock()
	if len(te.calls) != calls {
		t.Error("a file call over the cap reached the tool server")
	}
	te.mu.Unlock()
	if got := rejectedTotal(t, te.testEnv, monitor.RejectionToolConcurrency); got != 3 {
		t.Errorf("rejections under reason %q = %v, want 3", monitor.RejectionToolConcurrency, got)
	}

	close(release)
	released = true
	waitFor(t, &wg, "the held file calls")
	for _, w := range holders {
		if w.Code != http.StatusOK {
			t.Errorf("a held large file: %d %s", w.Code, w.Body)
		}
	}

	// Slots come back; a large body that is not a file is served too, in a
	// file-parse slot.
	if w := serve(toolReq("file-parse", largeFile)); w.Code != http.StatusOK {
		t.Errorf("a large file after release: %d %s", w.Code, w.Body)
	}
	if w := serve(toolReq("web-search", largeSearch)); w.Code != http.StatusOK {
		t.Errorf("a large search: %d %s", w.Code, w.Body)
	}
	te.wantNoTrace(t)
}
