package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
			t.Setenv("NEWAPI_URL", srv.URL)
			t.Setenv("NEWAPI_ADMIN_TOKEN", "test")
			p := &plan{Metadata: map[string]modelMetadata{"x": {}}, Options: map[string]object{"ModelRatio": {"x": 3.0}, "CompletionRatio": {"x": 4.0}}}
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
