package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRetryConfiguration(t *testing.T) {
	var result atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/option/" || r.Header.Get("Authorization") != "Bearer test-only" || r.Header.Get("New-Api-User") != "1" {
			t.Error("invalid admin request")
		}
		if r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			if strings.TrimSpace(string(b)) != `{"key":"RetryTimes","value":"0"}` {
				t.Error("unexpected option")
			}
			fmt.Fprint(w, `{"success":true}`)
			return
		}
		fmt.Fprint(w, result.Load())
	}))
	defer server.Close()
	a := newAdmin(server.URL)
	a.token, a.user = "test-only", "1"
	if err := a.setOption(option{"RetryTimes", "0"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`{"success":false}`, `{"success":true,"data":123}`, `{`} {
		result.Store(s)
		if _, err := a.options(); err == nil {
			t.Fatal("invalid readback accepted")
		}
	}
	result.Store(`{"success":true,"data":[{"key":"RetryTimes","value":"0"}]}`)
	values, err := a.options()
	if err != nil || len(values) != 1 || values[0] != (option{"RetryTimes", "0"}) {
		t.Fatal(values, err)
	}
	server.Close()
	if _, err := a.options(); err == nil {
		t.Fatal("accepted unavailable admin endpoint")
	}
}
