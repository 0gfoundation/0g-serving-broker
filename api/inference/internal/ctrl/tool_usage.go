package ctrl

import (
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
// progress and a last one. With the server's own 30s it stays under the 40s
// stop_grace_period the broker container needs.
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
// it needs no bound. A row whose write failed is kept and added into the next
// write, with one exception: the driver's ErrInvalidConn, which it returns when
// the connection broke during the statement, so the row may have been counted.
// That row is dropped rather than risk counting it twice. Every other failure
// (the server refused the statement, or the connection could not be made or
// broke before it was sent) left the row uncounted. The write has no client
// timeout, which would leave the outcome unknown as well.
//
// close bounds the whole shutdown. Rows still summed when it gives up were not
// written; rows a write was still on may or may not have been. Both, and usage
// added after close, are logged and counted as dropped.
type toolUsage struct {
	mu       sync.Mutex
	pending  map[toolUsageKey]model.HourlyUsageStat
	inflight map[toolUsageKey]model.HourlyUsageStat // taken by a write, not yet written
	closed   bool                                   // close has begun: no new usage
	gaveUp   bool                                   // close has accounted for everything
	failed   func(rows int, dropped bool)           // nil until setFailureCounter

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
		inflight: map[toolUsageKey]model.HourlyUsageStat{},
		write:    write,
		logger:   logger,
		interval: interval,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// setFailureCounter sets what counts rows not written: retried ones, and dropped
// ones (not confirmed written).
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
		u.logDropped("added after shutdown, not written", []model.HourlyUsageStat{row})
		u.countFailures(1, true)
		return
	}
	defer u.mu.Unlock()
	merge(u.pending, row)
}

// merge adds row into rows by key.
func merge(rows map[toolUsageKey]model.HourlyUsageStat, row model.HourlyUsageStat) {
	k := keyOfUsage(row)
	sum, ok := rows[k]
	if !ok {
		rows[k] = row
		return
	}
	sum.RequestCount += row.RequestCount
	sum.InputCount += row.InputCount
	sum.OutputCount += row.OutputCount
	sum.CachedInputTokens += row.CachedInputTokens
	sum.CacheWriteInputTokens += row.CacheWriteInputTokens
	rows[k] = sum
}

// take moves the usage still to be written to inflight and returns it.
func (u *toolUsage) take() []model.HourlyUsageStat {
	u.mu.Lock()
	defer u.mu.Unlock()
	rows := make([]model.HourlyUsageStat, 0, len(u.pending))
	for k, r := range u.pending {
		rows = append(rows, r)
		u.inflight[k] = r
	}
	u.pending = map[toolUsageKey]model.HourlyUsageStat{}
	return rows
}

// outcomeUnknown reports whether a failed write may have been counted: the
// connection broke while the statement was running.
func outcomeUnknown(err error) bool {
	return errors.Is(err, mysql.ErrInvalidConn)
}

// flushOnce writes what has been summed. A failed row is added back for the next
// write, unless its outcome is unknown: then it is dropped. Once close has given
// up, whatever a write still returns is already accounted for.
func (u *toolUsage) flushOnce() {
	var retried, unknown int
	var retryErr, unknownErr error
	for _, r := range u.take() {
		u.mu.Lock()
		gaveUp := u.gaveUp
		u.mu.Unlock()
		if gaveUp {
			break // close has counted the rest as dropped: do not write them now
		}
		err := u.write(r)
		u.mu.Lock()
		if u.gaveUp {
			u.mu.Unlock()
			continue
		}
		delete(u.inflight, keyOfUsage(r))
		switch {
		case err == nil:
		case outcomeUnknown(err):
			unknown++
			unknownErr = err
		default:
			merge(u.pending, r) // after close begins too: close takes what is left
			retried++
			retryErr = err
		}
		u.mu.Unlock()
		if err != nil && outcomeUnknown(err) {
			u.logDropped("the connection broke during the write: it may or may not have been written", []model.HourlyUsageStat{r})
		}
	}
	u.mu.Lock()
	closing := u.closed
	u.mu.Unlock()
	if retried > 0 && !closing {
		u.logger.Errorf("tool usage: %d reconciliation rows not written, kept for the next write: %v", retried, retryErr)
		u.countFailures(retried, false)
	}
	if unknown > 0 {
		u.logger.Errorf("tool usage: %d reconciliation rows dropped, the connection broke during their write: %v", unknown, unknownErr)
		u.countFailures(unknown, true)
	}
}

func (u *toolUsage) logDropped(why string, rows []model.HourlyUsageStat) {
	for _, r := range rows {
		u.logger.Errorf("tool usage: reconciliation row dropped (%s): hour=%s upstream=%s model=%s unit=%s requests=%d units=%d",
			why, r.Hour.Format(time.RFC3339), r.Upstream, r.Model, r.Unit, r.RequestCount, r.OutputCount)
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
// What is not written by then is logged and counted as dropped: rows still
// summed (not written) and rows a write is still on (may or may not be written).
// Call it after the server has stopped serving, once start has been called.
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
		u.gaveUp = true
		var notWritten, maybeWritten []model.HourlyUsageStat
		for _, r := range u.pending {
			notWritten = append(notWritten, r)
		}
		for _, r := range u.inflight {
			maybeWritten = append(maybeWritten, r)
		}
		u.pending, u.inflight = nil, nil
		u.mu.Unlock()
		u.logDropped("shutdown, not written", notWritten)
		u.logDropped("shutdown, its write had not finished: it may or may not be written", maybeWritten)
		u.countFailures(len(notWritten)+len(maybeWritten), true)
	})
}
