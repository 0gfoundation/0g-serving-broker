package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRuntimeAdminSession(t *testing.T) {
	t.Setenv("NEWAPI_ADMIN_TOKEN", "")
	t.Setenv("NEWAPI_ADMIN_USER", "")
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
	require.Equal(t, "test-1", os.Getenv("NEWAPI_ADMIN_TOKEN"))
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
