//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
)

// While hourly_usage_stat is locked, a tool service keeps answering: calls on one
// kept-alive connection do not wait for the table, and calls past the global cap,
// one after another on new connections (as behind a proxy that opens one per
// request), are never refused, because no call holds its slot on the table. Once
// the table is free, every call is counted exactly once.
func TestTool_LockedUsageTableHoldsNoConnectionOrSlot(t *testing.T) {
	const globalCap = 4
	te := setupToolsEnvWith(t, true, func(cfg *config.Config) {
		cfg.ConcurrencyLimit.MaxGlobalConcurrent = globalCap
	}, "web-search")
	beforeReq, beforeUnits := hourlyUnits(t, te.testEnv)

	conn, err := sql.Open("mysql", sharedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := context.Background()
	locker, err := conn.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	if _, err := locker.ExecContext(ctx, "LOCK TABLES hourly_usage_stat WRITE"); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			if _, err := locker.ExecContext(ctx, "UNLOCK TABLES"); err != nil {
				t.Error(err)
			}
		}
	}

	srv := httptest.NewServer(te.engine)
	defer srv.Close()
	defer unlock() // before srv.Close, which waits for any handler stuck on the lock
	call := func(client *http.Client) (status int, reused bool, took time.Duration) {
		t.Helper()
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
		req := sealedRequestTo(t, te.testEnv, "/v1/proxy/tools/run", te.seal(t))
		out, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), "POST", srv.URL+req.URL.Path, req.Body)
		if err != nil {
			t.Fatal(err)
		}
		out.Header = req.Header
		start := time.Now()
		resp, err := client.Do(out)
		if err != nil {
			t.Fatalf("a call waited on the locked usage table: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode, reused, time.Since(start)
	}

	// 1. One kept-alive connection; a write of the first call's usage is stuck on
	// the lock meanwhile.
	keepAlive := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}, Timeout: 5 * time.Second}
	defer keepAlive.CloseIdleConnections()
	if status, _, _ := call(keepAlive); status != http.StatusOK {
		t.Fatalf("first call: status %d", status)
	}
	stuck := make(chan struct{})
	go func() {
		defer close(stuck)
		te.ctrl.FlushToolUsageForTest()
	}()
	time.Sleep(200 * time.Millisecond) // let the write reach the lock
	for i := 0; i < 3; i++ {
		status, reused, took := call(keepAlive)
		if status != http.StatusOK || !reused || took > 2*time.Second {
			t.Errorf("call %d on the kept-alive connection: status %d, reused %t, took %v", i+2, status, reused, took)
		}
	}

	// 2. Past the global cap, one after another, each on a new connection.
	fresh := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	const many = 30
	for i := 0; i < many; i++ {
		if status, _, _ := call(fresh); status != http.StatusOK {
			t.Fatalf("call %d of %d past a global cap of %d: status %d", i+1, many, globalCap, status)
		}
	}

	// The write was held by the lock all along, so the calls above really ran
	// against a locked table.
	select {
	case <-stuck:
		t.Fatal("the usage write finished while the table was locked: the lock did not hold")
	default:
	}

	unlock()
	select {
	case <-stuck:
	case <-time.After(30 * time.Second):
		t.Fatal("the stuck usage write did not finish once the table was unlocked")
	}
	// The background writer may be part way through a write of its own: wait for
	// the count to settle, then check nothing was counted twice.
	want := int64(1 + 3 + many)
	var req, units int64
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		req, units = hourlyUnits(t, te.testEnv)
		if req-beforeReq >= want || time.Now().After(deadline) {
			break
		}
	}
	time.Sleep(200 * time.Millisecond)
	req, units = hourlyUnits(t, te.testEnv)
	if req-beforeReq != want || units-beforeUnits != want {
		t.Errorf("counted %d requests and %d units, want %d each", req-beforeReq, units-beforeUnits, want)
	}
}
