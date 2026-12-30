package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRuntimeAdminSession(t *testing.T) {
	var logins, refreshes, writes, refreshStatus atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/setup":
			fmt.Fprint(w, `{"success":true,"data":{"status":true}}`)
			return
		case "/api/user/login":
			logins.Add(1)
		case "/api/user/auth/refresh":
			refreshes.Add(1)
			if cookie, err := r.Cookie("new_api_refresh"); err != nil || cookie.Value != "test-cookie" {
				t.Error("missing refresh cookie")
			}
			if status := refreshStatus.Load(); status != 0 {
				w.WriteHeader(int(status))
				return
			}
		case "/api/channel/":
			writes.Add(1)
			fmt.Fprint(w, `{"success":false,"message":"private diagnostic"}`)
			return
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "new_api_refresh", Value: "test-cookie", Path: "/api/user/auth"})
		fmt.Fprintf(w, `{"success":true,"data":{"access_token":"test-%d","access_expires_at":%d,"user":{"id":1}}}`, refreshes.Load(), time.Now().Add(15*time.Minute).Unix())
	}))
	defer server.Close()
	a := newAdmin(server.URL)
	require.NoError(t, a.ensureSession("test"))
	for range 3 {
		err := a.call("PUT", "channel/", object{}, nil)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private diagnostic")
		require.NoError(t, a.ensureSession("test"))
	}
	require.EqualValues(t, 3, writes.Load())
	require.EqualValues(t, 0, refreshes.Load())
	a.expiresAt = time.Now().Unix() + 30
	require.NoError(t, a.ensureSession("test"))
	require.Equal(t, "test-1", a.token)
	require.EqualValues(t, 1, logins.Load())
	a.expiresAt = 0
	refreshStatus.Store(503)
	require.Error(t, a.ensureSession("test"))
	require.EqualValues(t, 1, logins.Load())
	refreshStatus.Store(401)
	require.NoError(t, a.ensureSession("test"))
	require.EqualValues(t, 2, logins.Load())
	require.EqualValues(t, 3, writes.Load())
}

func TestRuntimeRefusedChannelUpdateKeepsOriginal(t *testing.T) {
	var updates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/option/":
			fmt.Fprint(w, `{"success":true,"data":[{"key":"RetryTimes","value":"0"}]}`)
		case "GET /api/channel/":
			fmt.Fprint(w, `{"success":true,"data":{"total":1,"items":[{"id":7,"name":"line-beta","type":1,"group":"teetls","status":1,"base_url":"http://egress:8080/beta","models":"m@beta","model_mapping":"{\"m@beta\":\"m\"}"}]}}`)
		case "GET /api/models/":
			fmt.Fprint(w, `{"success":true,"data":{"total":0,"items":[]}}`)
		case "PUT /api/channel/":
			updates.Add(1)
			var body object
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["id"] != float64(7) || body["model_mapping"] != `{"m@beta":"m","new@beta":"new"}` {
				t.Error("expected in-place addition")
			}
			for _, k := range []string{"status", "key"} {
				if _, exists := body[k]; exists {
					t.Errorf("unexpected %s", k)
				}
			}
			fmt.Fprint(w, `{"success":false}`)
		default:
			t.Errorf("unexpected mutation %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	t.Setenv("NEWAPI_URL", server.URL)
	p := &plan{adding: "new@beta", Channels: map[string]channel{"line-beta": {Name: "line-beta", Status: 1, Models: "m@beta,new@beta", Mapping: `{"m@beta":"m","new@beta":"new"}`, Type: 1, Group: "teetls", URL: "http://egress:8080/beta"}}}
	require.Error(t, newAdmin(server.URL).reconcile(p))
	require.EqualValues(t, 1, updates.Load())
}

func TestAddOnlyPreservesSiblingMappings(t *testing.T) {
	current := channel{Models: "first@a,last@a", Mapping: `{"first@a":"wire-a","last@a":"wire-z"}`}
	want := channel{Models: "first@a,insert@a,last@a", Mapping: `{"insert@a":"wire-i","first@a":"wire-a","last@a":"wire-z"}`}
	require.True(t, canAppend(current, want, "insert@a"))
	require.True(t, canAppend(want, want, "insert@a"))
	require.False(t, canAppend(current, want, "last@a"))
	want.Mapping = `{"insert@a":"wire-i","first@a":"other","last@a":"wire-z"}`
	require.False(t, canAppend(current, want, "insert@a"))
	require.True(t, canAppend(channel{Models: "first@a"}, channel{Models: "first@a,last@a", Mapping: `{"last@a":"wire"}`}, "last@a"))
}

// A rejected price write can already have taken effect. Invalidate the
// session immediately but leave any retry to the next management request.
func TestPrice401RefreshesWithoutReplay(t *testing.T) {
	var writes, refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/":
			fmt.Fprint(w, `{"success":true,"data":{"total":1,"items":[{"id":1,"model_name":"x","status":1,"endpoints":"{}"}]}}`)
		case "/api/option/":
			if r.Header.Get("Authorization") != "Bearer first" || r.Header.Get("New-Api-User") != "7" {
				t.Error("missing session")
			}
			if r.Method == "GET" {
				fmt.Fprint(w, `{"success":true,"data":[{"key":"ModelRatio","value":"{}"},{"key":"CompletionRatio","value":"{}"}]}`)
				return
			}
			writes.Add(1)
			w.WriteHeader(401)
		case "/api/user/auth/refresh":
			refreshes.Add(1)
			fmt.Fprint(w, `{"success":true,"data":{"access_token":"second","access_expires_at":4102444800,"user":{"id":7}}}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	a := newAdmin(srv.URL)
	a.token, a.user, a.expiresAt = "first", "7", time.Now().Add(time.Hour).Unix()
	err := a.updatePrice(&plan{Metadata: map[string]modelMetadata{"x": {Endpoints: "{}"}}, Options: map[string]object{"ModelRatio": {"x": 2.0}, "CompletionRatio": {"x": 3.0}}})
	require.ErrorIs(t, err, errUnauthorized)
	require.Zero(t, a.expiresAt)
	require.NoError(t, a.ensureSession("test"))
	require.Equal(t, "second", a.token)
	require.EqualValues(t, 1, writes.Load())
	require.EqualValues(t, 1, refreshes.Load())
}

func TestShutdownRefreshesExpiredSessionWithoutLogin(t *testing.T) {
	var refreshes, logouts atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/auth/refresh":
			refreshes.Add(1)
			fmt.Fprint(w, `{"success":true,"data":{"access_token":"refreshed","access_expires_at":4102444800,"user":{"id":1}}}`)
		case "/api/user/auth/logout":
			if r.Header.Get("Authorization") != "Bearer refreshed" {
				t.Error("unexpected logout credential")
			}
			logouts.Add(1)
			fmt.Fprint(w, `{"success":true}`)
		default:
			t.Errorf("unexpected request during shutdown: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer relay.Close()
	a := newAdmin(relay.URL)
	a.token, a.user = "expired", "1"
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	require.NoError(t, a.serve(ctx, l))
	require.EqualValues(t, 1, refreshes.Load())
	require.EqualValues(t, 1, logouts.Load())
}
