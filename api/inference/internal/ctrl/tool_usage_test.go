package ctrl

import (
	"database/sql/driver"
	"fmt"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/0glabs/0g-serving-broker/inference/config"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
	"github.com/prometheus/client_golang/prometheus"
)

// usageTable stands in for hourly_usage_stat: it sums what is written by key,
// and fails while failing is set.
type usageTable struct {
	mu      sync.Mutex
	rows    map[toolUsageKey]model.HourlyUsageStat
	writes  int
	failing bool
}

func (u *usageTable) write(r model.HourlyUsageStat) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.writes++
	if u.failing {
		return &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}
	}
	if u.rows == nil {
		u.rows = map[toolUsageKey]model.HourlyUsageStat{}
	}
	k := keyOfUsage(r)
	sum := u.rows[k]
	if sum.RequestCount == 0 {
		sum = r
	} else {
		sum.RequestCount += r.RequestCount
		sum.OutputCount += r.OutputCount
	}
	u.rows[k] = sum
	return nil
}

func (u *usageTable) get(tool string) (requests, units int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, r := range u.rows {
		if k.model == tool {
			requests += r.RequestCount
			units += r.OutputCount
		}
	}
	return requests, units
}

type failureCount struct {
	mu                        sync.Mutex
	retried, dropped, stalled int
}

func (f *failureCount) count(rows int, outcome string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch outcome {
	case toolUsageRetried:
		f.retried += rows
	case toolUsageDropped:
		f.dropped += rows
	case toolUsageStalled:
		f.stalled += rows
	default:
		panic("unknown outcome " + outcome)
	}
}

func (f *failureCount) get() (retried, dropped, stalled int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retried, f.dropped, f.stalled
}

// pendingRows is how many rows are summed and not yet taken by a write.
func (u *toolUsage) pendingRows() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.pending)
}

func usageRow(hour time.Time, tool string, units int64) model.HourlyUsageStat {
	return model.HourlyUsageStat{Hour: hour, Upstream: "self", Model: tool, Unit: "units", IsWhitelisted: true, ServiceType: "tool", RequestCount: 1, OutputCount: units}
}

// Calls of one tool in one hour are summed into one row; another tool or hour is
// a row of its own.
func TestToolUsageSumsByKey(t *testing.T) {
	table := &usageTable{}
	u := newToolUsage(table.write, testLogger(), time.Hour)
	h := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		u.add(usageRow(h, "web-search", 1))
	}
	u.add(usageRow(h, "file-parse", 7))
	u.add(usageRow(h.Add(time.Hour), "web-search", 1))
	u.flushOnce()
	if table.writes != 3 {
		t.Errorf("%d writes, want 3 (one per tool and hour)", table.writes)
	}
	if r, n := table.get("web-search"); r != 6 || n != 6 {
		t.Errorf("web-search: %d requests, %d units; want 6, 6", r, n)
	}
	if r, n := table.get("file-parse"); r != 1 || n != 7 {
		t.Errorf("file-parse: %d requests, %d units; want 1, 7", r, n)
	}
	// Nothing is left to write twice.
	u.flushOnce()
	if table.writes != 3 {
		t.Errorf("a second flush wrote again: %d writes", table.writes)
	}
}

// A failed write is kept and added into the next one: each call is counted once,
// neither lost nor counted twice, and the failure is counted as retried.
func TestToolUsageKeepsAFailedWrite(t *testing.T) {
	table := &usageTable{failing: true}
	failures := &failureCount{}
	u := newToolUsage(table.write, testLogger(), time.Hour)
	u.setFailureCounter(failures.count)
	h := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	u.add(usageRow(h, "web-search", 1))
	u.flushOnce()
	u.add(usageRow(h, "web-search", 1)) // while the table is still failing
	u.flushOnce()
	if r, _ := table.get("web-search"); r != 0 {
		t.Fatalf("%d requests written while failing", r)
	}
	table.mu.Lock()
	table.failing = false
	table.mu.Unlock()
	u.add(usageRow(h, "web-search", 1))
	u.flushOnce()
	if r, n := table.get("web-search"); r != 3 || n != 3 {
		t.Errorf("%d requests, %d units written; want 3, 3", r, n)
	}
	if failures.retried != 2 || failures.dropped != 0 {
		t.Errorf("failures counted %+v, want 2 retried", failures)
	}
}

// The background write runs on its own, and close writes what is left.
func TestToolUsageWritesInTheBackgroundAndAtClose(t *testing.T) {
	table := &usageTable{}
	u := newToolUsage(table.write, testLogger(), 10*time.Millisecond)
	u.start()
	h := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	u.add(usageRow(h, "web-search", 1))
	deadline := time.Now().Add(2 * time.Second)
	for {
		if r, _ := table.get("web-search"); r == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the background write did not run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	u.add(usageRow(h, "web-fetch", 1))
	u.close(time.Second)
	if r, _ := table.get("web-fetch"); r != 1 {
		t.Errorf("close left %d web-fetch requests written, want 1", r)
	}
	u.close(time.Second) // a second close is harmless
}

// A last write at shutdown that the database refuses loses its rows: they are
// counted as dropped, not as retried (there is no next write).
func TestToolUsageCloseDropsARefusedLastWrite(t *testing.T) {
	table := &usageTable{failing: true}
	failures := &failureCount{}
	u := newToolUsage(table.write, testLogger(), time.Hour)
	u.setFailureCounter(failures.count)
	u.start()
	u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
	u.close(time.Second)
	if failures.dropped != 1 || failures.retried != 0 {
		t.Errorf("failures counted %+v, want 1 dropped", failures)
	}
}

// A write stuck on the database (a locked table can hold it for a year) does not
// hold shutdown: close returns within its bound, and counts as dropped both the
// rows being written and those summed since.
func TestToolUsageCloseIsBoundedByAStuckWrite(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var once sync.Once
	failures := &failureCount{}
	u := newToolUsage(func(model.HourlyUsageStat) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	}, testLogger(), 10*time.Millisecond)
	u.setFailureCounter(failures.count)
	u.start()
	h := time.Now().UTC().Truncate(time.Hour)
	u.add(usageRow(h, "web-search", 1))
	select {
	case <-entered: // the background write holds web-search
	case <-time.After(2 * time.Second):
		t.Fatal("the background write did not start")
	}
	u.add(usageRow(h, "web-fetch", 1))
	start := time.Now()
	u.close(50 * time.Millisecond)
	if d := time.Since(start); d > time.Second {
		t.Errorf("close waited %v behind a stuck write", d)
	}
	if failures.dropped != 2 {
		t.Errorf("failures counted %+v, want 2 dropped (the row being written and the one summed)", failures)
	}
}

// Usage added after close is dropped and counted, not left where nothing writes it.
func TestToolUsageAddAfterCloseIsDropped(t *testing.T) {
	table := &usageTable{}
	failures := &failureCount{}
	u := newToolUsage(table.write, testLogger(), time.Hour)
	u.setFailureCounter(failures.count)
	u.start()
	u.close(time.Second)
	u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
	if failures.dropped != 1 || table.writes != 0 {
		t.Errorf("after close: failures %+v, %d writes; want 1 dropped, 0 writes", failures, table.writes)
	}
}

// A row is written again only when its write certainly did not count: no live
// connection could be had (MySQL down or restarting, a connection broken during
// its handshake), the server refused the statement, or it was never sent. Any
// other failure came after the statement was sent, so the row may have counted:
// it is dropped rather than counted twice.
func TestToolUsageRetriesOnlyWhatWasNotCounted(t *testing.T) {
	notSent := func(err error) error { return fmt.Errorf("%w: %w", db.ErrHourlyUsageNotSent, err) }
	for name, tc := range map[string]struct {
		err     error
		retried bool
	}{
		"connection refused":      {notSent(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}), true},
		"host unknown":            {notSent(&net.DNSError{Err: "no such host", Name: "mysql", IsNotFound: true}), true},
		"broke in handshake":      {notSent(mysql.ErrInvalidConn), true},
		"server refused":          {fmt.Errorf("accumulate: %w", &mysql.MySQLError{Number: 1213, Message: "Deadlock found"}), true},
		"never sent":              {fmt.Errorf("accumulate: %w", driver.ErrBadConn), true},
		"broke after it was sent": {fmt.Errorf("accumulate: %w", mysql.ErrInvalidConn), false},
		"out of sync":             {fmt.Errorf("accumulate: %w", mysql.ErrPktSync), false},
		"anything else":           {fmt.Errorf("accumulate: %w", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}), false},
	} {
		t.Run(name, func(t *testing.T) {
			table := &usageTable{}
			failures := &failureCount{}
			fail := true
			u := newToolUsage(func(r model.HourlyUsageStat) error {
				if fail {
					return tc.err
				}
				return table.write(r)
			}, testLogger(), time.Hour)
			u.setFailureCounter(failures.count)
			u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
			u.flushOnce()
			fail = false
			u.flushOnce()
			written, _ := table.get("web-search")
			retried, dropped, _ := failures.get()
			if tc.retried && (written != 1 || retried != 1 || dropped != 0) {
				t.Errorf("written %d, retried %d, dropped %d; want written once on the retry", written, retried, dropped)
			}
			if !tc.retried && (written != 0 || dropped != 1 || retried != 0) {
				t.Errorf("written %d, retried %d, dropped %d; want dropped, not written again", written, retried, dropped)
			}
		})
	}
}

// When close gives up on a write stuck part way through a batch, it counts the
// stuck row and the rows not yet tried as dropped, writes none of them after, and
// a stuck write that returns later is not counted again.
func TestToolUsageCloseCountsOnlyWhatItCannotConfirm(t *testing.T) {
	release := make(chan struct{})
	stuck := make(chan struct{})
	var mu sync.Mutex
	writes := 0
	failures := &failureCount{}
	u := newToolUsage(func(model.HourlyUsageStat) error {
		mu.Lock()
		writes++
		first := writes == 1
		mu.Unlock()
		if first {
			close(stuck)
			<-release
			return mysql.ErrInvalidConn // would be counted dropped, a second time
		}
		return nil
	}, testLogger(), 10*time.Millisecond)
	u.setFailureCounter(failures.count)
	h := time.Now().UTC().Truncate(time.Hour)
	for _, tool := range []string{"web-search", "web-fetch", "file-parse"} {
		u.add(usageRow(h, tool, 1))
	}
	u.start() // the background write of the first row gets stuck
	select {
	case <-stuck:
	case <-time.After(2 * time.Second):
		t.Fatal("the write did not start")
	}
	u.close(50 * time.Millisecond)
	if retried, dropped, _ := failures.get(); dropped != 3 || retried != 0 {
		t.Errorf("at close: retried %d, dropped %d; want 3 dropped (the stuck row and the 2 not tried)", retried, dropped)
	}
	close(release)
	time.Sleep(50 * time.Millisecond) // let the stuck write return
	mu.Lock()
	defer mu.Unlock()
	if writes != 1 {
		t.Errorf("%d writes; want only the stuck one: close counted the rest as dropped", writes)
	}
	if retried, dropped, _ := failures.get(); dropped != 3 || retried != 0 {
		t.Errorf("after the stuck write returned: retried %d, dropped %d; want still 3 dropped", retried, dropped)
	}
}

// A write is counted as stalled for every slowAfter it waits on the database, so
// the counter keeps rising while it is stuck, and stops when it ends; a quick one
// is not counted.
func TestToolUsageReportsAStalledWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		wait     time.Duration
		min, max int
	}{"stuck": {wait: 230 * time.Millisecond, min: 3, max: 5}, "quick": {wait: 0, min: 0, max: 0}} {
		t.Run(name, func(t *testing.T) {
			failures := &failureCount{}
			u := newToolUsage(func(model.HourlyUsageStat) error { time.Sleep(tc.wait); return nil }, testLogger(), time.Hour)
			u.slowAfter = 50 * time.Millisecond
			u.setFailureCounter(failures.count)
			u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
			u.flushOnce()
			_, _, atEnd := failures.get()
			time.Sleep(150 * time.Millisecond) // a watcher left running would count on
			if _, _, stalled := failures.get(); stalled < tc.min || stalled > tc.max || stalled != atEnd {
				t.Errorf("stalled %d (at the write's end %d), want %d to %d and nothing after it ended", stalled, atEnd, tc.min, tc.max)
			}
		})
	}
}

// A tool service's Ctrl starts its background writer: at shutdown the writer
// stops at once and the last write reaches the database through the live-
// connection write. A writer never started would hold close for its whole bound
// and write nothing.
func TestToolServiceStartsItsUsageWriter(t *testing.T) {
	c := New(nil, nil, &config.Config{Service: config.Service{Type: "tool"}}, nil, nil, nil, testLogger())
	table := &mockReconciliationDB{}
	c.reconciliationDB = table
	c.toolUsage.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
	start := time.Now()
	c.ShutdownToolUsage()
	if d := time.Since(start); d > time.Second {
		t.Errorf("shutdown took %v: the background writer was not running", d)
	}
	table.mu.Lock()
	defer table.mu.Unlock()
	if len(table.calls) != 1 {
		t.Errorf("%d rows written at shutdown, want 1", len(table.calls))
	}
}

// Shutdown's budget: the server's 30s and the usage writes' bound fit in the
// broker container's 40s stop_grace_period.
func TestToolUsageCloseFitsTheGracePeriod(t *testing.T) {
	if toolUsageCloseTimeout <= 0 || 30*time.Second+toolUsageCloseTimeout >= 40*time.Second {
		t.Errorf("toolUsageCloseTimeout = %v, want above 0 and under 10s", toolUsageCloseTimeout)
	}
}

// A tool service's Ctrl writes usage in the background; other service types keep
// writing it as each request ends.
func TestToolUsageOnlyOnAToolService(t *testing.T) {
	for svcType, want := range map[string]bool{"tool": true, "chatbot": false, "text-to-image": false, "speech-to-text": false} {
		c := New(nil, nil, &config.Config{Service: config.Service{Type: svcType}}, nil, nil, nil, testLogger())
		if (c.toolUsage != nil) != want {
			t.Errorf("%s: background usage writes %t, want %t", svcType, c.toolUsage != nil, want)
		}
		c.ShutdownToolUsage()
	}
}

// The write-failure counter is exported on a tool service only, so other service
// types export the metrics they always did.
func TestToolUsageMetricOnlyOnAToolService(t *testing.T) {
	for svcType, want := range map[string]bool{"tool": true, "chatbot": false} {
		reg := prometheus.NewRegistry()
		c := New(nil, nil, &config.Config{Service: config.Service{Type: svcType}}, nil, nil, nil, testLogger())
		c.SetMetrics(monitor.NewMetrics("test", "0x0000000000000000000000000000000000000001", reg))
		if c.toolUsage != nil {
			// The writer counts its failures into this instance's metrics.
			c.toolUsage.countFailures(2, toolUsageRetried)
			c.toolUsage.countFailures(1, toolUsageDropped)
		} else {
			c.Metrics().CountToolUsageWriteFailures(2, toolUsageRetried)
		}
		c.ShutdownToolUsage()
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]float64
		for _, f := range families {
			if f.GetName() != "broker_tool_usage_write_failures_total" {
				continue
			}
			got = map[string]float64{}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "outcome" {
						got[l.GetValue()] = m.GetCounter().GetValue()
					}
				}
			}
		}
		// stalled is exported at 0 before any stall, so its first one is an increase.
		if st, ok := got["stalled"]; (got != nil) != want || (want && (got["retried"] != 2 || got["dropped"] != 1 || !ok || st != 0)) {
			t.Errorf("%s: broker_tool_usage_write_failures_total = %v, exported want %t", svcType, got, want)
		}
	}
}
