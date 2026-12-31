package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
)

func TestChatCapabilityTags(t *testing.T) {
	var price teetls.ChatPricing
	for _, caps := range [][]string{
		{""}, {"tools", "tools"}, {"tool_choice"}, {"json_mode"},
		{"cap:tools"}, {"tools,cache:2"}, {"tools", "responses_tools"},
	} {
		_, err := price.Tariff(caps)
		require.Error(t, err, caps)
	}
	tags, err := price.Tariff([]string{"tools", "response_format", "tool_choice"})
	require.NoError(t, err)
	require.Equal(t, "cap:response_format,cap:tool_choice,cap:tools", tags.Tags)
}

func TestCapabilityProvisionAndReadback(t *testing.T) {
	const alias = "sample@vendor"
	meta := modelMetadata{Endpoints: `{"openai":"/v1/chat/completions"}`, Tags: "cap:tools"}
	p := &plan{Metadata: map[string]modelMetadata{alias: meta}}
	var rows []object
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch r.Method + " " + r.URL.Path {
		case "GET /api/channel/":
			data = object{"total": 0, "items": []channel{}}
		case "GET /api/models/":
			data = object{"total": len(rows), "items": rows}
		case "POST /api/models/":
			var body object
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["tags"] != meta.Tags || body["model_name"] != alias {
				t.Error("missing or incorrect model tags")
			}
			rows = append(rows, body)
		default:
			t.Errorf("unexpected metadata request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(object{"success": true, "data": data})
	}))
	defer server.Close()
	a := newAdmin(server.URL)
	require.NoError(t, a.catalog(p, true))
	require.NoError(t, a.catalog(p, false))
	require.NoError(t, a.catalog(p, true))
	require.Len(t, rows, 1)
	for _, tags := range []string{"", "cap:tools,cap:response_format", "cache:2"} {
		p.Metadata[alias] = modelMetadata{Endpoints: meta.Endpoints, Tags: tags}
		require.ErrorContains(t, a.catalog(p, true), "unexpected model metadata")
	}
}

func TestChatCapabilityErrorNamesModel(t *testing.T) {
	cfg, err := teetls.Load("../../deploy/line.example.json")
	require.NoError(t, err)
	const alias = "embed@beta"
	cfg.Vendors = map[string]teetls.Vendor{"beta": {
		Auth:       &teetls.UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_BETA_KEY"},
		Operations: map[string]string{"/embeddings": "/embeddings"},
		Models:     map[string]string{alias: "embed"},
	}}
	rate := 1.0
	_, err = buildPlan(cfg, map[string]modelPlan{alias: {Ratio: &rate, Completion: &rate, Capabilities: []string{"tools"}}})
	require.ErrorContains(t, err, "chat capabilities require Chat Completions for "+alias)
}
