//go:build integration

package integration_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/config"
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

// Only a tool service sets a read deadline and answers its passing with 408.
// Another service answers a body read that times out as it did before the tool
// service existed: 400 "read request body: …", the broker's error.
func TestRequestBodyReadTimeoutOffToolServiceIsUnchanged(t *testing.T) {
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
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "read request body:") {
		t.Errorf("a body read past its deadline: %d %s, want 400 read request body", w.Code, w.Body)
	}
	if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceBroker {
		t.Errorf("%s = %q, want %q", monitor.FailureSourceHeader, got, monitor.FailureSourceBroker)
	}
}

// On a tool service the 408 is in the tool error format, which the router
// relays as the caller's error instead of counting it against the provider.
func TestTool_BodyReadTimeoutIs408InToolFormat(t *testing.T) {
	te := setupToolsEnv(t, true, "web-search", "web-fetch")
	req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
	req.Body = &timeoutBody{}
	req.ContentLength = 1000
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
	w := httptest.NewRecorder()
	te.engine.ServeHTTP(w, req)
	te.wantError(t, w, http.StatusRequestTimeout, "request_timeout")
	want := `{"error":{"message":"The request body did not arrive in time.","type":"invalid_request_error","code":"request_timeout"}}`
	if got := strings.TrimSpace(w.Body.String()); got != want {
		t.Errorf("body %s, want %s", got, want)
	}
	if got := w.Header().Get(monitor.FailureSourceHeader); got != monitor.FailureSourceClient {
		t.Errorf("%s = %q, want %q", monitor.FailureSourceHeader, got, monitor.FailureSourceClient)
	}
	if len(te.calls) != 0 {
		t.Errorf("the tool server was called %d times", len(te.calls))
	}
	if strings.Contains(te.logs.String(), "resolvedModel missing") {
		t.Error("a body read past its deadline logged a missing resolved model")
	}
}

// A large tool body past its read deadline held a file-parse slot: its 408 is
// labelled file-parse, and the slot comes back.
func TestTool_LargeBodyReadTimeoutIsFileParse(t *testing.T) {
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.MaxFileParseConcurrent = 1
	}, "web-search", "file-parse")
	req := httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
	req.Body = &timeoutBody{}
	req.ContentLength = 2 << 20
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
	w := httptest.NewRecorder()
	te.engine.ServeHTTP(w, req)
	te.wantError(t, w, http.StatusRequestTimeout, "request_timeout")
	if got := failureModelByStatus(t, te.testEnv, "Request Timeout"); got != "file-parse" {
		t.Errorf("a large body past its deadline is labelled model %q, want file-parse", got)
	}
	if strings.Contains(te.logs.String(), "resolvedModel missing") {
		t.Error("a large body past its deadline logged a missing resolved model")
	}
	// The one file-parse slot came back: a second large body is admitted, and
	// times out the same way instead of getting 429 tool_busy.
	req = httptest.NewRequest(http.MethodPost, "/v1/proxy/tools/run", nil)
	req.Body = &timeoutBody{}
	req.ContentLength = 2 << 20
	req.Header.Set("Authorization", createAuthHeader(t, te.privateKey, te.providerAddr))
	w = httptest.NewRecorder()
	te.engine.ServeHTTP(w, req)
	te.wantError(t, w, http.StatusRequestTimeout, "request_timeout")
}

// failureModelByStatus is the model label of the broker_request_failures_total
// series with the given status label.
func failureModelByStatus(t *testing.T, env *testEnv, status string) string {
	t.Helper()
	families, err := env.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "broker_request_failures_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["status"] == status {
				return labels["model"]
			}
		}
	}
	t.Fatalf("no broker_request_failures_total series with status %q", status)
	return ""
}
