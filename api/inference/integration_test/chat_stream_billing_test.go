//go:build integration

package integration_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestChatStreamBilling(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Options struct {
				Include bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Options.Include {
			http.Error(w, "expected usage", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hello"}}]}`+"\n\n"+`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":31,"total_tokens":43}}`+"\n\ndata: [DONE]\n")
	}))
	defer upstream.Close()
	env := setupSealedTestEnv(t, func(cfg *config.Config) {
		cfg.Service.TargetURL = upstream.URL
		cfg.Service.Type = "chatbot"
		cfg.Service.ModelType = "m"
		cfg.Service.UpstreamModel = "m"
		cfg.Service.TargetSeparated = false
	})
	env.ctrl.SeedServiceCache(model.Service{Type: "chatbot", InputPrice: "2", OutputPrice: "3", TeeSignerAcknowledged: true})
	req := httptest.NewRequest("POST", "/v1/proxy/chat/completions", strings.NewReader(`{"model":"m","stream":true,"stream_options":{"include_usage":false},"messages":[{"role":"user","content":"Hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", createAuthHeader(t, env.privateKey, env.providerAddr))
	w := newCloseNotifierRecorder()
	env.engine.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"completion_tokens":31`) {
		t.Fatalf("response %d: %s", w.Code, w.Body.String())
	}
	rows := filterUserRequests(t, env)
	if len(rows) != 1 || rows[0].InputCount != 12 || rows[0].OutputCount != 31 || rows[0].Fee != "117" {
		t.Fatal("expected one 12/31 request with fee 117")
	}
}
