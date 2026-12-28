package ctrl

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/config"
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
		return errors.New("lock wait timeout")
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
	mu               sync.Mutex
	retried, dropped int
}

func (f *failureCount) count(rows int, dropped bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dropped {
		f.dropped += rows
	} else {
		f.retried += rows
	}
}

func usageRow(hour time.Time, tool string, units int64) model.HourlyUsageStat {
	return model.HourlyUsageStat{Hour: hour, Upstream: "self", Model: tool, Unit: "units", IsWhitelisted: true, ServiceType: "tool", RequestCount: 1, OutputCount: units}
}

// Calls of one tool in one hour are summed into one row; another tool or hour is
// a row of its own.
func TestToolUsageSumsByKey(t *testing.T) {
	table := &usageTable{}
	u := newToolUsage(table.write, nil, testLogger(), time.Hour)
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
	u := newToolUsage(table.write, failures.count, testLogger(), time.Hour)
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
	u := newToolUsage(table.write, nil, testLogger(), 10*time.Millisecond)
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

// A last write at shutdown that fails, or does not finish in time, loses its
// rows: close returns anyway and counts them as dropped.
func TestToolUsageCloseDropsWhatItCannotWrite(t *testing.T) {
	t.Run("fails", func(t *testing.T) {
		table := &usageTable{failing: true}
		failures := &failureCount{}
		u := newToolUsage(table.write, failures.count, testLogger(), time.Hour)
		u.start()
		u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
		u.close(time.Second)
		if failures.dropped != 1 {
			t.Errorf("failures counted %+v, want 1 dropped", failures)
		}
	})
	t.Run("hangs", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		failures := &failureCount{}
		u := newToolUsage(func(model.HourlyUsageStat) error { <-release; return nil }, failures.count, testLogger(), time.Hour)
		u.start()
		u.add(usageRow(time.Now().UTC().Truncate(time.Hour), "web-search", 1))
		start := time.Now()
		u.close(50 * time.Millisecond)
		if d := time.Since(start); d > time.Second {
			t.Errorf("close waited %v on a hung write", d)
		}
		if failures.dropped != 1 {
			t.Errorf("failures counted %+v, want 1 dropped", failures)
		}
	})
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
		c.Metrics().CountToolUsageWriteFailures(2, false)
		c.Metrics().CountToolUsageWriteFailures(1, true)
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
		if (got != nil) != want || (want && (got["retried"] != 2 || got["dropped"] != 1)) {
			t.Errorf("%s: broker_tool_usage_write_failures_total = %v, exported want %t", svcType, got, want)
		}
	}
}
