package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/0glabs/0g-serving-broker/teetls"
	"github.com/stretchr/testify/require"
)

func TestEffectivePriceMismatch(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"success":true,"group_ratio":{"teetls":1},"data":[{"model_name":"x","enable_groups":["teetls"],"supported_endpoint_types":["openai"],"quota_type":0,"model_ratio":1,"completion_ratio":3}]}`))
	}))
	defer s.Close()
	p := &plan{Metadata: map[string]modelMetadata{"x": {}}, Options: map[string]object{"ModelRatio": {"x": 1.0}, "CompletionRatio": {"x": 2.0}}}
	a := newAdmin(s.URL)
	require.Error(t, a.verifyPrices(p))
	p.Options["CompletionRatio"]["x"] = 3.0
	require.NoError(t, a.verifyPrices(p))
}

// A failed public read or a partial New API write must never trigger
// compensating price writes or touch the channel catalog.
func TestOnlinePriceWrite(t *testing.T) {
	for _, mode := range []string{"ok", "partial", "stale", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			var writes, reads atomic.Int32
			state := map[string]string{"RetryTimes": "2", "ModelRatio": `{"x":1,"other":7}`, "CompletionRatio": `{"x":2,"other":8}`}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/option/":
					var data []option
					for k, v := range state {
						data = append(data, option{k, v})
					}
					json.NewEncoder(w).Encode(object{"success": true, "data": data})
				case "PUT /api/option/":
					var o option
					if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					n := writes.Add(1)
					if n == 2 && mode == "partial" {
						w.WriteHeader(500)
						return
					}
					var fields map[string]int
					if err := json.Unmarshal([]byte(o.Value), &fields); err != nil {
						t.Error(err)
					}
					if o.Key == "ModelRatio" && fields["other"] != 7 || o.Key == "CompletionRatio" && fields["other"] != 8 || len(fields) != 2 {
						t.Error("changed sibling price")
					}
					state[o.Key] = o.Value
					w.Write([]byte(`{"success":true}`))
				case "GET /api/models/":
					fmt.Fprint(w, `{"success":true,"data":{"total":1,"items":[{"id":1,"model_name":"x","status":1,"endpoints":"{}"}]}}`)
				case "GET /api/pricing":
					reads.Add(1)
					if mode == "unavailable" {
						w.WriteHeader(502)
						return
					}
					ratio := 3
					if mode == "stale" {
						ratio = 1
					}
					fmt.Fprintf(w, `{"success":true,"group_ratio":{"teetls":1},"data":[{"model_name":"x","enable_groups":["teetls"],"supported_endpoint_types":["openai"],"quota_type":0,"model_ratio":%d,"completion_ratio":4}]}`, ratio)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			p := &plan{Metadata: map[string]modelMetadata{"x": {Endpoints: "{}"}}, Options: map[string]object{"ModelRatio": {"x": 3.0}, "CompletionRatio": {"x": 4.0}}}
			err := newAdmin(srv.URL).updatePrice(p)
			if mode == "ok" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.EqualValues(t, 2, writes.Load())
			if mode == "partial" {
				require.Zero(t, reads.Load())
			} else {
				require.EqualValues(t, 1, reads.Load())
			}
		})
	}
}

func TestRelayPriceVisibility(t *testing.T) {
	const item = `{"model_name":"x","quota_type":0,"model_ratio":1,"completion_ratio":2,"enable_groups":["all"],"supported_endpoint_types":["openai"]}`
	for _, test := range []struct {
		name  string
		group float64
		row   string
		valid bool
	}{
		{"all", 1, item, true}, {"wrong multiplier", 2, item, false}, {"missing alias", 1, "", false},
		{"hidden", 1, strings.Replace(item, "all", "other", 1), false},
		{"stale discount", 1, strings.Replace(item, `"model_name"`, `"tags":"cache:5","model_name"`, 1), false},
		{"wrong billing mode", 1, strings.Replace(item, `"model_name"`, `"billing_mode":"tiered_expr","model_name"`, 1), false},
		{"wrong endpoint", 1, strings.Replace(item, "openai", "image", 1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"success":true,"group_ratio":{"teetls":%g},"data":[%s]}`, test.group, test.row)
			}))
			defer srv.Close()
			p := &plan{Metadata: map[string]modelMetadata{"x": {}}, Options: map[string]object{"ModelRatio": {"x": 1.0}, "CompletionRatio": {"x": 2.0}}}
			require.Equal(t, test.valid, newAdmin(srv.URL).verifyPrices(p) == nil)
		})
	}
}

// A stale public cache after a successful metadata PUT must not confirm an
// old tariff. A retry should only read back, with no second metadata write.
func TestPriceTagConfirmation(t *testing.T) {
	const tags = "cap:tools,cache:5,tiers:32000=1:1;0=2:2"
	const endpoints = `{"openai":"/v1/chat/completions"}`
	var writes, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/option/":
			fmt.Fprint(w, `{"success":true,"data":[{"key":"ModelRatio","value":"{\"x\":1}"},{"key":"CompletionRatio","value":"{\"x\":3}"}]}`)
		case "GET /api/models/":
			current := "cap:tools,cache:5"
			if writes.Load() != 0 {
				current = tags
			}
			json.NewEncoder(w).Encode(object{"success": true, "data": object{"total": 2, "items": []object{
				{"id": 1, "model_name": "sibling", "status": 1},
				{"id": 2, "model_name": "x", "tags": current, "status": 1, "endpoints": endpoints},
			}}})
		case "PUT /api/models/":
			var m relayModel
			if json.NewDecoder(r.Body).Decode(&m) != nil || m.ID != 2 || m.Name != "x" || m.Tags != tags || m.Endpoints != endpoints {
				t.Error("wrong alias or metadata")
			}
			writes.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		case "GET /api/pricing":
			visible := tags
			if reads.Add(1) == 1 {
				visible = "cap:tools,cache:5"
			}
			fmt.Fprintf(w, `{"success":true,"group_ratio":{"teetls":1},"data":[{"model_name":"x","enable_groups":["teetls"],"supported_endpoint_types":["openai"],"quota_type":0,"model_ratio":1,"completion_ratio":3,"tags":%q}]}`, visible)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	a := newAdmin(srv.URL)
	p := &plan{Metadata: map[string]modelMetadata{"x": {Tags: tags, Endpoints: endpoints}}, Options: map[string]object{"ModelRatio": {"x": 1.0}, "CompletionRatio": {"x": 3.0}}}
	require.ErrorContains(t, a.updatePrice(p), "metadata mismatch")
	require.NoError(t, a.updatePrice(p))
	require.EqualValues(t, 1, writes.Load())
}

// Exercise the actual /add and /price projections and inspect the shared
// option maps independently of the tags reported by /api/pricing.
func TestRuntimeCacheOptions(t *testing.T) {
	t.Setenv(teetls.ConfigEnv, "../../deploy/profiles/staging/line.json")
	const alias = "x@beta"
	const sibling = "y@beta"
	const endpoints = `{"openai":"/v1/chat/completions"}`
	var input teetls.RelayUpdate
	require.NoError(t, json.Unmarshal([]byte(`{
		"vendors":{"beta":{"identity":"beta","origin":"https://beta.test","auth_type":"bearer","enabled":true}},
		"models":{"x@beta":{"channel":"beta","upstream_model":"x","enabled":true,"pricing":{"ratio":1,"completion":3,"cache_divisor":5,"cache_write":"5/4"}}}
	}`), &input))
	m := input.Models[alias]
	m.Upstream = "y"
	input.Models[sibling] = m
	input.NewAlias = alias
	add, err := runtimePlan(input, "/add")
	require.NoError(t, err)
	require.Equal(t, object{alias: 0.2}, add.Options["CacheRatio"])
	require.Equal(t, object{alias: 1.25}, add.Options["CreateCacheRatio"])
	require.Equal(t, "cache:5,cachew:5/4", add.Metadata[alias].Tags)
	delete(input.Models, sibling)
	input.NewAlias = ""

	var mu sync.Mutex
	state := map[string]string{
		"ModelRatio": `{"x@beta":1}`, "CompletionRatio": `{"x@beta":3}`,
		"CacheRatio": `{"y@beta":0.1}`, "CreateCacheRatio": `{"y@beta":2}`,
	}
	model := relayModel{ID: 1, Name: alias, Status: 1, Endpoints: endpoints}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		resp := object{"success": true}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/option/":
			var opts []option
			for k, v := range state {
				opts = append(opts, option{k, v})
			}
			resp["data"] = opts
		case "PUT /api/option/":
			var o option
			if json.NewDecoder(r.Body).Decode(&o) != nil || (o.Key != "CacheRatio" && o.Key != "CreateCacheRatio") {
				t.Errorf("unexpected option: %q", o.Key)
				w.WriteHeader(400)
				return
			}
			state[o.Key] = o.Value
		case "GET /api/models/":
			resp["data"] = object{"total": 1, "items": []relayModel{model}}
		case "PUT /api/models/":
			if json.NewDecoder(r.Body).Decode(&model) != nil {
				t.Error("invalid metadata")
			}
		case "GET /api/pricing":
			resp["group_ratio"] = object{"teetls": 1}
			resp["data"] = []object{{"model_name": alias, "quota_type": 0, "model_ratio": 1, "completion_ratio": 3, "tags": model.Tags, "enable_groups": []string{"teetls"}, "supported_endpoint_types": []string{"openai"}}}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	a := newAdmin(srv.URL)
	for _, tc := range []struct{ fields, read, write, tags string }{
		{`"cache_divisor":5,"cache_write":"5/4"`, `{"x@beta":0.2,"y@beta":0.1}`, `{"x@beta":1.25,"y@beta":2}`, "cache:5,cachew:5/4"},
		{`"cache_read":"3/10","cache_write":"3/2","cache_write_1h":"2/1"`, `{"x@beta":0.3,"y@beta":0.1}`, `{"x@beta":1.5,"y@beta":2}`, "cache:3,cacher:3/10,cachew:3/2,cachew1h:2/1"},
		{"", `{"y@beta":0.1}`, `{"y@beta":2}`, ""},
	} {
		m := input.Models[alias]
		m.Pricing.ChatPricing = teetls.ChatPricing{}
		require.NoError(t, json.Unmarshal([]byte("{"+tc.fields+"}"), &m.Pricing.ChatPricing))
		input.Models[alias] = m
		p, err := runtimePlan(input, "/price")
		require.NoError(t, err)
		require.NoError(t, a.updatePrice(p))
		mu.Lock()
		read, write, tags := state["CacheRatio"], state["CreateCacheRatio"], model.Tags
		mu.Unlock()
		require.JSONEq(t, tc.read, read)
		require.JSONEq(t, tc.write, write)
		require.Equal(t, tc.tags, tags)
	}
}

func TestPriceEndpointDrift(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/models/" {
			t.Errorf("access after drift: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, `{"success":true,"data":{"total":1,"items":[{"id":1,"model_name":"x","status":1,"endpoints":"{}"}]}}`)
	}))
	defer s.Close()
	p := &plan{Metadata: map[string]modelMetadata{"x": {Endpoints: `{"openai":"/v1/chat/completions"}`, Tags: "cache:5"}}}
	require.ErrorContains(t, newAdmin(s.URL).updatePrice(p), "unexpected model metadata")
}

func TestTagRemovalRequiresPersistedChange(t *testing.T) {
	var writes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/models/":
			fmt.Fprint(w, `{"success":true,"data":{"total":1,"items":[{"id":1,"model_name":"x","status":1,"endpoints":"{}","tags":"cache:5"}]}}`)
		case "GET /api/option/":
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		case "PUT /api/models/":
			writes.Add(1)
			fmt.Fprint(w, `{"success":true}`) // accepted but the old tag persists
		default:
			t.Errorf("unexpected access %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer s.Close()
	p := &plan{Metadata: map[string]modelMetadata{"x": {Endpoints: "{}"}}}
	require.ErrorContains(t, newAdmin(s.URL).updatePrice(p), "tag removal unconfirmed")
	require.EqualValues(t, 1, writes.Load())
}
