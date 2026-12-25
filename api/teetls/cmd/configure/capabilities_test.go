package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCapabilityTags(t *testing.T) {
	chat := map[string]string{"openai": "/v1/chat/completions"}
	for _, caps := range [][]string{
		{""}, {"tools", "tools"}, {"tool_choice"}, {"json_mode"},
		{"cap:tools"}, {"tools,cache:2"}, {"tools", "responses_tools"},
	} {
		_, err := capabilityTags(caps, chat)
		require.Error(t, err, caps)
	}
	_, err := capabilityTags([]string{"tools"}, map[string]string{"embedding": "/v1/embeddings"})
	require.Error(t, err)
	tags, err := capabilityTags([]string{"tools", "response_format", "tool_choice"}, chat)
	require.NoError(t, err)
	require.Equal(t, "cap:response_format,cap:tool_choice,cap:tools", tags)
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
