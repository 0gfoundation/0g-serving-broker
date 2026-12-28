package ctrl

import (
	"database/sql/driver"
	"errors"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// toolUsageFlushInterval is how often a tool service writes the usage it has
// summed to the reconciliation table.
const toolUsageFlushInterval = 5 * time.Second

// toolUsageCloseTimeout bounds shutdown's wait for the usage writes: the one in
// progress and the last one. With the server's own 30s it stays under the
// container's 40s stop_grace_period.
const toolUsageCloseTimeout = 5 * time.Second

// toolUsageKey is a reconciliation row's key: rows with the same key add up.
type toolUsageKey struct {
	hour                                          time.Time
	upstream, model, unit, rateClass, serviceType string
	whitelisted                                   bool
}

func keyOfUsage(r model.HourlyUsageStat) toolUsageKey {
	return toolUsageKey{r.Hour, r.Upstream, r.Model, r.Unit, r.RateClass, r.ServiceType, r.IsWhitelisted}
}

// toolUsage sums a tool service's usage in memory and writes it to the
// reconciliation table in the background, so a call never waits on the database.
// A handler that waited would hold its slot, and the next request on the same
// connection (net/http reads it only once the handler returns), for as long as
// the database is slow.
//
// It holds one row per key, a handful an hour however many calls there are, so
// it needs no bound. A row whose write the server refused (a MySQL error) or that
// was never sent (driver.ErrBadConn) was not counted: it is kept and added into
// the next write. Any other error leaves unknown whether the row was counted (the
// connection broke after the statement was sent), so the row is dropped rather
// than risk counting it twice; it is logged and counted. The write has no client
// timeout for the same reason.
//
// close bounds the whole shutdown: rows it cannot confirm written in time, those
// summed and those being written, are logged and counted as dropped, as is any
// usage added after it.
type toolUsage struct {
	mu       sync.Mutex
	pending  map[toolUsageKey]model.HourlyUsageStat
	inflight []model.HourlyUsageStat // the rows a write is on, until it ends
	closed   bool
	failed   func(rows int, dropped bool) // nil until setFailureCounter

	write    func(model.HourlyUsageStat) error
	logger   log.Logger
	interval time.Duration

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newToolUsage(write func(model.HourlyUsageStat) error, logger log.Logger, interval time.Duration) *toolUsage {
	return &toolUsage{
		pending:  map[toolUsageKey]model.HourlyUsageStat{},
		write:    write,
		logger:   logger,
		interval: interval,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// setFailureCounter sets what counts rows not written: retried ones, and dropped
// ones (lost, or not confirmed written).
func (u *toolUsage) setFailureCounter(f func(rows int, dropped bool)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed = f
}

func (u *toolUsage) countFailures(rows int, dropped bool) {
	u.mu.Lock()
	f := u.failed
	u.mu.Unlock()
	if f != nil && rows > 0 {
		f(rows, dropped)
	}
}

// add sums row into the usage still to be written. It never waits on the
// database. After close the row is dropped and logged.
func (u *toolUsage) add(row model.HourlyUsageStat) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		u.logDropped("added after shutdown", []model.HourlyUsageStat{row})
		u.countFailures(1, true)
		return
	}
	defer u.mu.Unlock()
	u.merge(row)
}

// merge adds row into pending. Call with mu held.
func (u *toolUsage) merge(row model.HourlyUsageStat) {
	k := keyOfUsage(row)
	sum, ok := u.pending[k]
	if !ok {
		u.pending[k] = row
		return
	}
	sum.RequestCount += row.RequestCount
	sum.InputCount += row.InputCount
	sum.OutputCount += row.OutputCount
	sum.CachedInputTokens += row.CachedInputTokens
	sum.CacheWriteInputTokens += row.CacheWriteInputTokens
	u.pending[k] = sum
}

// take moves the usage still to be written to inflight and returns it.
func (u *toolUsage) take() []model.HourlyUsageStat {
	u.mu.Lock()
	defer u.mu.Unlock()
	rows := make([]model.HourlyUsageStat, 0, len(u.pending))
	for _, r := range u.pending {
		rows = append(rows, r)
	}
	u.pending = map[toolUsageKey]model.HourlyUsageStat{}
	u.inflight = rows
	return rows
}

// retryable reports whether a failed write was certainly not counted, so the row
// can be written again without counting it twice.
func retryable(err error) bool {
	var serverErr *mysql.MySQLError
	return errors.As(err, &serverErr) || errors.Is(err, driver.ErrBadConn)
}

// flushOnce writes what has been summed. A row refused by the server is added
// back for the next write; a row whose outcome is unknown is dropped.
func (u *toolUsage) flushOnce() {
	rows := u.take()
	var retry, unknown []model.HourlyUsageStat
	var lastErr error
	for _, r := range rows {
		if err := u.write(r); err != nil {
			lastErr = err
			if retryable(err) {
				retry = append(retry, r)
			} else {
				unknown = append(unknown, r)
			}
		}
	}
	u.mu.Lock()
	u.inflight = nil
	for _, r := range retry {
		u.merge(r) // after close too: close takes what is left and counts it dropped
	}
	closed := u.closed
	u.mu.Unlock()
	if len(retry) > 0 && !closed {
		u.logger.Errorf("tool usage: %d of %d reconciliation rows not written, kept for the next write: %v", len(retry), len(rows), lastErr)
		u.countFailures(len(retry), false)
	}
	if len(unknown) > 0 {
		u.logger.Errorf("tool usage: %d of %d reconciliation rows may or may not have been written (the connection broke): %v", len(unknown), len(rows), lastErr)
		u.logDropped("write outcome unknown", unknown)
		u.countFailures(len(unknown), true)
	}
}

func (u *toolUsage) logDropped(why string, rows []model.HourlyUsageStat) {
	for _, r := range rows {
		u.logger.Errorf("tool usage: reconciliation row not confirmed written (%s): hour=%s model=%s unit=%s requests=%d units=%d",
			why, r.Hour.Format(time.RFC3339), r.Model, r.Unit, r.RequestCount, r.OutputCount)
	}
}

// start writes the summed usage every interval until close.
func (u *toolUsage) start() {
	go func() {
		defer close(u.done)
		t := time.NewTicker(u.interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				u.flushOnce()
			case <-u.stop:
				return
			}
		}
	}()
}

// close stops the background writes and writes what is left, all within timeout.
// Rows not confirmed written by then, summed or being written, are logged and
// counted as dropped. Call it after the server has stopped serving, once start
// has been called.
func (u *toolUsage) close(timeout time.Duration) {
	u.stopOnce.Do(func() {
		u.mu.Lock()
		u.closed = true
		u.mu.Unlock()
		close(u.stop)

		finished := make(chan struct{})
		go func() {
			defer close(finished)
			<-u.done // a write in progress ends first
			u.flushOnce()
		}()
		select {
		case <-finished:
		case <-time.After(timeout):
			u.logger.Errorf("tool usage: the reconciliation writes did not finish in %v at shutdown", timeout)
		}

		u.mu.Lock()
		lost := append([]model.HourlyUsageStat(nil), u.inflight...)
		for _, r := range u.pending {
			lost = append(lost, r)
		}
		u.pending = map[toolUsageKey]model.HourlyUsageStat{}
		u.inflight = nil
		u.mu.Unlock()
		if len(lost) > 0 {
			u.logDropped("shutdown", lost)
			u.countFailures(len(lost), true)
		}
	})
}
