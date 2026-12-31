package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
)

// Return an already reconciled catalog. Only the public price varies, so
// neither an option write nor a metadata write can hide a missing readback.
func startupRelay(t *testing.T, p *plan, public string) *adminClient {
	t.Helper()
	opts := []option{{"RetryTimes", "0"}}
	for key, values := range p.Options {
		current := object{}
		for alias, value := range values {
			if value != nil {
				current[alias] = value
			}
		}
		opts = append(opts, option{key, encode(current)})
	}
	var channels []channel
	for _, c := range p.Channels {
		c.ID = len(channels) + 1
		channels = append(channels, c)
	}
	var models []relayModel
	for alias, m := range p.Metadata {
		models = append(models, relayModel{ID: len(models) + 1, Name: alias, Status: 1, Endpoints: m.Endpoints, Tags: m.Tags})
	}
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := object{"success": true}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/setup":
			resp["data"] = object{"status": true}
		case "POST /api/user/login":
			resp["data"] = object{"access_token": "test", "user": object{"id": 1}}
		case "GET /api/channel/":
			resp["data"] = object{"total": len(channels), "items": channels}
		case "GET /api/models/":
			resp["data"] = object{"total": len(models), "items": models}
		case "GET /api/option/":
			resp["data"] = opts
		case "GET /api/pricing":
			n := reads.Add(1)
			tags := public
			if public == "transient" {
				tags = "cache:5"
				if n == 1 {
					tags = "offline"
				} else if n == 2 {
					tags = ""
				}
			}
			if tags == "offline" {
				w.WriteHeader(503)
				return
			}
			row := object{"model_name": "x@beta", "model_ratio": 1, "completion_ratio": 3, "quota_type": 0, "enable_groups": []string{"teetls"}, "supported_endpoint_types": []string{"openai"}}
			if tags != "" {
				row["tags"] = tags
			}
			resp["group_ratio"] = object{"teetls": 1}
			rows := []object{row}
			if public == "mixed" {
				row["tags"] = "cache:5"
				rows = append(rows, object{"model_name": "y@beta", "model_ratio": "malformed"})
			}
			resp["data"] = rows
		case "GET /api/token/":
			resp["data"] = object{"total": 1, "items": []object{{"id": 1, "name": "teetls", "group": "teetls", "status": 1, "unlimited_quota": true, "expired_time": -1}}}
		case "POST /api/token/1/key":
			resp["data"] = object{"key": "test-line"}
		case "GET /api/user/access_tokens":
			resp["data"] = object{"items": []object{{"name": "teetls-read", "scopes": []string{"log:read"}}}}
		case "GET /api/log/", "POST /api/user/auth/logout":
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(func() {
		srv.Close()
		want := 3
		if public == "cache:5" {
			want = 1
		}
		require.EqualValues(t, want, reads.Load())
	})
	a := newAdmin(srv.URL)
	a.rootDir = t.TempDir()
	for _, dir := range []string{"etc/teetls", "admin", "tokens"} {
		require.NoError(t, os.MkdirAll(filepath.Join(a.rootDir, dir), 0700))
	}
	data, err := os.ReadFile("../../deploy/profiles/staging/pricing.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(a.rootDir, "etc/teetls/pricing.json"), data, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(a.rootDir, "admin/root"), []byte("test-root"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(a.rootDir, "tokens/NEWAPI_READ_TOKEN"), []byte("test-read"), 0600))
	return a
}

func TestStartupPriceConfirmation(t *testing.T) {
	t.Setenv(teetls.ConfigEnv, "../../deploy/profiles/staging/line.json")
	const body = `{
		"vendors":{"beta":{"identity":"beta","origin":"https://beta.test","auth_type":"bearer","enabled":true}},
		"models":{"x@beta":{"channel":"beta","upstream_model":"x","enabled":true,"pricing":{"ratio":1,"completion":3,"cache_divisor":5}}}
	}`
	var input teetls.RelayUpdate
	require.NoError(t, json.Unmarshal([]byte(body), &input))
	chat, err := runtimePlan(input, "/reset")
	require.NoError(t, err)
	cfg, err := teetls.Load("../../deploy/line.example.json")
	require.NoError(t, err)
	cfg.Vendors = map[string]teetls.Vendor{"beta": {
		Auth:         &teetls.UpstreamAuth{Type: "bearer", KeyEnv: "TEETLS_UPSTREAM_BETA_KEY"},
		Models:       map[string]string{"x@beta": "x", "embed@beta": "embed"},
		Operations:   map[string]string{"/chat/completions": "/chat/completions", "/embeddings": "/embeddings"},
		Capabilities: map[string][]string{"x@beta": {"/chat/completions"}, "embed@beta": {"/embeddings"}},
	}}
	one, three, zero, divisor := 1.0, 3.0, 0.0, int64(5)
	prices := map[string]modelPlan{
		"x@beta":     {Ratio: &one, Completion: &three, ChatPricing: teetls.ChatPricing{CacheDivisor: &divisor}},
		"embed@beta": {Ratio: &one, Completion: &zero},
	}
	legacy, err := buildPlan(cfg, prices)
	require.NoError(t, err)
	require.Len(t, legacy.staticQuotes, 1)
	prices["x@beta"] = modelPlan{Ratio: &one, Completion: &zero, ChatPricing: teetls.ChatPricing{CacheDivisor: &divisor}}
	_, err = buildPlan(cfg, prices)
	require.ErrorContains(t, err, "nonzero Router")
	for _, tc := range []struct {
		name, tags string
		ok         bool
	}{
		{"exact", "cache:5", true}, {"missing", "", false}, {"stale", "cache:10", false}, {"unavailable", "offline", false},
		{"transient", "transient", true},
	} {
		for name, p := range map[string]*plan{"chat": chat, "legacy": legacy} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				a := startupRelay(t, p, tc.tags)
				err := a.provision(p)
				path := filepath.Join(a.rootDir, "tokens/NEWAPI_LINE_TOKEN")
				if tc.ok {
					require.NoError(t, err)
					require.FileExists(t, path)
				} else {
					require.ErrorContains(t, err, "pricing")
					require.NoFileExists(t, path)
				}
			})
		}
		t.Run("reset/"+tc.name, func(t *testing.T) {
			a := startupRelay(t, chat, tc.tags)
			w := httptest.NewRecorder()
			a.runtimeHandler().ServeHTTP(w, httptest.NewRequest("POST", "/reset", strings.NewReader(body)))
			require.Equal(t, 200, w.Code)
			expected := map[string]bool{}
			if tc.ok {
				expected["x@beta"] = true
			}
			require.JSONEq(t, encode(expected), w.Body.String())
			require.FileExists(t, filepath.Join(a.rootDir, "tokens/NEWAPI_LINE_TOKEN"))
		})
	}
	t.Run("reset/partial", func(t *testing.T) {
		sibling := input.Models["x@beta"]
		sibling.Upstream = "y"
		input.Models["y@beta"] = sibling
		plan, err := runtimePlan(input, "/reset")
		require.NoError(t, err)
		a := startupRelay(t, plan, "mixed")
		w := httptest.NewRecorder()
		a.runtimeHandler().ServeHTTP(w, httptest.NewRequest("POST", "/reset", strings.NewReader(encode(input))))
		require.Equal(t, 200, w.Code)
		require.JSONEq(t, `{"x@beta":true}`, w.Body.String())
	})
}

func TestPriceVerificationDiagnostics(t *testing.T) {
	p := &plan{Metadata: map[string]modelMetadata{"bad@beta": {Tags: "cache:5"}, "missing@beta": {}, "duplicate@beta": {}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"success":true,"group_ratio":{"teetls":1},"data":[
  {"model_name":"bad@beta","tags":"not-for-logs","enable_groups":["teetls"],"supported_endpoint_types":["openai"]},
  {"model_name":"duplicate@beta"},{"model_name":"duplicate@beta"}]}`))
	}))
	defer srv.Close()
	a := newAdmin(srv.URL)
	err := a.verifyPrices(p)
	require.ErrorContains(t, err, `metadata mismatch for "bad@beta"`)
	require.ErrorContains(t, err, `missing model for "missing@beta"`)
	require.ErrorContains(t, err, `duplicate model for "duplicate@beta"`)
	require.NotContains(t, err.Error(), "not-for-logs")
}
