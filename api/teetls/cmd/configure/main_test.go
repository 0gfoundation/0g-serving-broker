package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRetryConfiguration(t *testing.T) {
	t.Setenv("NEWAPI_ADMIN_TOKEN", "test-only")
	t.Setenv("NEWAPI_ADMIN_USER", "1")
	var result atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/option/" || r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("New-Api-User") != "1" {
			t.Error("invalid admin request")
		}
		if r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			if string(b) != `{"key":"RetryTimes","value":"0"}` {
				t.Error("unexpected option")
			}
			fmt.Fprint(w, `{"success":true}`)
			return
		}
		fmt.Fprint(w, result.Load())
	}))
	defer server.Close()
	t.Setenv("NEWAPI_URL", server.URL)
	if _, err := options("PUT"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`{"success":false}`, `{"success":true,"data":123}`, `{`} {
		result.Store(s)
		if _, err := options("GET"); err == nil {
			t.Fatal("invalid readback accepted")
		}
	}
	result.Store(`{"success":true,"data":[{"key":"RetryTimes","value":"0"}]}`)
	values, err := options("GET")
	if err != nil || len(values) != 1 || values[0] != (option{"RetryTimes", "0"}) {
		t.Fatal(values, err)
	}
	server.Close()
	if _, err := options("GET"); err == nil {
		t.Fatal("accepted unavailable admin endpoint")
	}
}
