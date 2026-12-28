package handler

import (
	"errors"
	"net/http"
	"testing"

	commonconfig "github.com/0glabs/0g-serving-broker/common/config"
	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestGetTools(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.Service
		want string
	}{
		{"one tool", config.Service{Type: "tool", OwnedBy: "0G Foundation", ModelType: "web-search"},
			`{"object":"list","data":[{"id":"web-search","object":"tool","name":"Web Search","max_units":1,"verifiability":"TeeML","tee_attested":true,"owned_by":"0G Foundation"}]}`},
		{"several tools, in config order", config.Service{Type: "tool", OwnedBy: "0G Foundation", ModelType: "web-search", ModelPricing: []config.ModelPricingEntry{
			{Model: "file-parse", InputPrice: "0", OutputPrice: "0"}, {Model: "web-fetch", InputPrice: "0", OutputPrice: "0"},
		}}, `{"object":"list","data":[` +
			`{"id":"file-parse","object":"tool","name":"File Parse","max_units":200,"verifiability":"TeeML","tee_attested":true,"owned_by":"0G Foundation"},` +
			`{"id":"web-fetch","object":"tool","name":"Web Fetch","max_units":1,"verifiability":"TeeML","tee_attested":true,"owned_by":"0G Foundation"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.BuildModelPricingMap(); err != nil {
				t.Fatal(err)
			}
			h := newModelsTestHandler(&mockModelsCtrl{
				service:       model.Service{ModelType: "web-search", Type: "tool", Verifiability: "TeeML", TeeSignerAcknowledged: true},
				serviceConfig: tc.cfg,
			})
			w := performRequest(h.GetTools, "GET", "/v1/tools", "", nil)
			if w.Code != http.StatusOK || w.Body.String() != tc.want {
				t.Errorf("answered %d %s\nwant 200 %s", w.Code, w.Body, tc.want)
			}
		})
	}
}

// Not yet acknowledged on chain: listed, but not as TEE-attested. Verifiability
// is the chain's and owned_by the config's, empty included.
func TestGetTools_NotAcknowledged(t *testing.T) {
	h := newModelsTestHandler(&mockModelsCtrl{
		service:       model.Service{ModelType: "web-search", Type: "tool", Verifiability: "OpML"},
		serviceConfig: config.Service{Type: "tool", ModelType: "web-search"},
	})
	w := performRequest(h.GetTools, "GET", "/v1/tools", "", nil)
	want := `{"object":"list","data":[{"id":"web-search","object":"tool","name":"Web Search","max_units":1,"verifiability":"OpML","tee_attested":false,"owned_by":""}]}`
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Errorf("answered %d %s, want 200 %s", w.Code, w.Body, want)
	}
}

// A chain read that fails is a fixed 503: the error, which can carry the RPC URL,
// is logged and not sent on this public route.
func TestGetTools_ChainError(t *testing.T) {
	logger, err := log.GetLogger(&commonconfig.LoggerConfig{Format: "text", Level: "error"})
	if err != nil {
		t.Fatal(err)
	}
	h := newModelsTestHandler(&mockModelsCtrl{
		serviceErr:    errors.New(`Post "https://rpc.example/v1/SECRETKEY": dial tcp: i/o timeout`),
		serviceConfig: config.Service{Type: "tool", OwnedBy: "0G Foundation", ModelType: "web-search"},
	})
	h.logger = logger
	want := `{"error":"tool list unavailable: the service could not be read from chain"}`
	if w := performRequest(h.GetTools, "GET", "/v1/tools", "", nil); w.Code != http.StatusServiceUnavailable || w.Body.String() != want {
		t.Errorf("answered %d %s, want 503 %s", w.Code, w.Body, want)
	}
}
