//go:build integration

package integration_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/internal/handler"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// A tool broker lists its tools on GET /v1/tools, unauthenticated, and none on
// /v1/models.
func TestTool_ListsToolsNotModels(t *testing.T) {
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) { cfg.Service.OwnedBy = "0G Foundation" }, "web-search", "file-parse")
	handler.New(te.ctrl, te.proxy, newTestLogger()).Register(te.engine)
	te.ctrl.SeedServiceCache(model.Service{Type: "tool", ModelType: "web-search", Verifiability: "TeeML", TeeSignerAcknowledged: true})

	for path, want := range map[string]string{
		"/v1/tools": `{"object":"list","data":[` +
			`{"id":"web-search","object":"tool","name":"Web Search","max_units":1,"verifiability":"TeeML","tee_attested":true,"owned_by":"0G Foundation"},` +
			`{"id":"file-parse","object":"tool","name":"File Parse","max_units":200,"verifiability":"TeeML","tee_attested":true,"owned_by":"0G Foundation"}]}`,
		"/v1/models": `{"object":"list","data":[]}`,
	} {
		w := httptest.NewRecorder()
		te.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("%s answered %d %s\nwant 200 %s", path, w.Code, w.Body, want)
		}
	}
	te.mu.Lock()
	defer te.mu.Unlock()
	if n := len(te.calls); n != 0 {
		t.Errorf("the tool server got %d calls, want none", n)
	}
}

// Other service types have no GET /v1/tools.
func TestNonToolBrokerHasNoToolList(t *testing.T) {
	env := setupTestEnv(t, func(*config.Config) {})
	handler.New(env.ctrl, env.proxy, newTestLogger()).Register(env.engine)
	w := httptest.NewRecorder()
	env.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/tools", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("GET /v1/tools on a %s broker answered %d %s, want 404", env.ctrl.Service.Type, w.Code, w.Body)
	}
}
