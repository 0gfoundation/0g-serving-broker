package ctrl

import (
	"database/sql/driver"
	"errors"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// toolUsageFlushInterval is how often a tool service writes the usage it has
// summed to the reconciliation table.
const toolUsageFlushInterval = 5 * time.Second

// toolUsageCloseTimeout bounds shutdown's wait for the usage writes: the one in
// progress and a last one. With the server's own 30s it stays under the 40s
// stop_grace_period the broker container needs (one tool service per process).
const toolUsageCloseTimeout = 5 * time.Second

// toolUsageSlowWrite is how long a usage write may wait on the database before it
// is reported as stalled. A locked table holds a write for as long as the lock is
// held (lock_wait_timeout, a year by default), and the write has no client
// timeout, so without this nothing would show it until shutdown.
const toolUsageSlowWrite = 30 * time.Second

// Outcomes counted by the failure counter.
const (
	toolUsageRetried = "retried" // not written; kept and written again with the next write
	toolUsageDropped = "dropped" // not confirmed written; logged with its counts
	toolUsageStalled = "stalled" // once for every toolUsageSlowWrite a write waits
)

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
// it needs no bound. A row whose write certainly did not count is kept and added
// into the next write: no live connection could be had (db.ErrHourlyUsageNotSent:
// MySQL down or restarting, a connection broken during its handshake or dead in
// the pool), the server refused the statement (a MySQL error; the statement is
// one autocommit upsert, so nothing of it applied), or it was never sent
// (driver.ErrBadConn). Any other failure leaves unknown whether the row counted,
// and the row is dropped rather than risk counting it twice. The write has no
// client timeout, which would leave the outcome unknown as well; a write is
// logged and counted as stalled for every toolUsageSlowWrite it waits.
//
// close bounds its own wait at shutdown. Rows not yet tried when it gives up were not
// written; the row a write was still on may or may not have been. Both, and usage
// added after close, are logged and counted as dropped.
type toolUsage struct {
	mu      sync.Mutex
	pending map[toolUsageKey]model.HourlyUsageStat // summed since the last take
	queued  []model.HourlyUsageStat                // taken by a flush, not yet tried
	writing *model.HourlyUsageStat                 // the row a write is on
	closed  bool                                   // close has begun: no new usage
	gaveUp  bool                                   // close has accounted for everything
	failed  func(rows int, outcome string)         // nil until setFailureCounter

	write     func(model.HourlyUsageStat) error
	logger    log.Logger
	interval  time.Duration
	slowAfter time.Duration

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newToolUsage(write func(model.HourlyUsageStat) error, logger log.Logger, interval time.Duration) *toolUsage {
	return &toolUsage{
		pending:   map[toolUsageKey]model.HourlyUsageStat{},
		write:     write,
		logger:    logger,
		interval:  interval,
		slowAfter: toolUsageSlowWrite,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// setFailureCounter sets what counts rows not written, by outcome.
func (u *toolUsage) setFailureCounter(f func(rows int, outcome string)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed = f
}

func (u *toolUsage) countFailures(rows int, outcome string) {
	u.mu.Lock()
	f := u.failed
	u.mu.Unlock()
	if f != nil && rows > 0 {
		f(rows, outcome)
	}
}

// add sums row into the usage still to be written. It never waits on the
// database. After close the row is dropped and logged.
func (u *toolUsage) add(row model.HourlyUsageStat) {
	u.mu.Lock()
	if u.closed {
		u.mu.Unlock()
		u.logDropped("added after shutdown, not written", []model.HourlyUsageStat{row})
		u.countFailures(1, toolUsageDropped)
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

// take moves the usage summed so far to queued.
func (u *toolUsage) take() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, r := range u.pending {
		u.queued = append(u.queued, r)
	}
	u.pending = map[toolUsageKey]model.HourlyUsageStat{}
}

// next moves the first queued row to writing and returns it; false when none is
// left (none is once close has given up: it takes them all).
func (u *toolUsage) next() (model.HourlyUsageStat, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.queued) == 0 {
		return model.HourlyUsageStat{}, false
	}
	r := u.queued[0]
	u.queued = u.queued[1:]
	u.writing = &r
	return r, true
}

// retryable reports whether a failed write certainly did not count.
func retryable(err error) bool {
	var refused *mysql.MySQLError
	return errors.Is(err, db.ErrHourlyUsageNotSent) || errors.As(err, &refused) || errors.Is(err, driver.ErrBadConn)
}

// writeWatched writes r. Every slowAfter the write is still waiting on the
// database, it is logged and counted as stalled, so the counter keeps rising for
// as long as the write is stuck; when a stalled write ends, that is logged too.
func (u *toolUsage) writeWatched(r model.HourlyUsageStat) error {
	ended := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(u.slowAfter)
		defer t.Stop()
		var waited time.Duration
		for {
			select {
			case <-ended:
				if waited > 0 {
					u.logger.Infof("tool usage: a reconciliation write stalled over %v has ended", waited)
				}
				return
			case <-t.C:
				waited += u.slowAfter
				u.logger.Errorf("tool usage: a reconciliation write has waited over %v on the database (a locked table?); usage is kept in memory meanwhile", waited)
				u.countFailures(1, toolUsageStalled)
			}
		}
	}()
	err := u.write(r)
	close(ended)
	<-watched
	return err
}

// flushOnce writes what has been summed. A row whose write certainly did not
// count is added back for the next write; one whose outcome is unknown is
// dropped. Once close has given up, it writes nothing more, and what a write
// still returns is already accounted for.
func (u *toolUsage) flushOnce() {
	u.take()
	var retried, unknown int
	var retryErr, unknownErr error
	for {
		r, ok := u.next()
		if !ok {
			break
		}
		err := u.writeWatched(r)
		u.mu.Lock()
		if u.gaveUp {
			u.mu.Unlock()
			break
		}
		u.writing = nil
		switch {
		case err == nil:
		case retryable(err):
			merge(u.pending, r) // after close begins too: close takes what is left
			retried++
			retryErr = err
		default:
			unknown++
			unknownErr = err
		}
		u.mu.Unlock()
		if err != nil && !retryable(err) {
			u.logDropped("its write failed after it was sent: it may or may not have been written", []model.HourlyUsageStat{r})
		}
	}
	u.mu.Lock()
	closing := u.closed
	u.mu.Unlock()
	switch {
	case retried > 0 && closing: // there is no next write: close logs and counts them as dropped
		u.logger.Errorf("tool usage: %d reconciliation rows not written at shutdown: %v", retried, retryErr)
	case retried > 0:
		u.logger.Errorf("tool usage: %d reconciliation rows not written, kept for the next write: %v", retried, retryErr)
		u.countFailures(retried, toolUsageRetried)
	}
	if unknown > 0 {
		u.logger.Errorf("tool usage: %d reconciliation rows dropped, their write failed after it was sent: %v", unknown, unknownErr)
		u.countFailures(unknown, toolUsageDropped)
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
// What is not written by then is logged and counted as dropped: rows not yet
// tried (not written) and the row a write is still on (may or may not be).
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
		notWritten := append([]model.HourlyUsageStat(nil), u.queued...)
		for _, r := range u.pending {
			notWritten = append(notWritten, r)
		}
		var maybeWritten []model.HourlyUsageStat
		if u.writing != nil {
			maybeWritten = append(maybeWritten, *u.writing)
		}
		u.pending, u.queued, u.writing = nil, nil, nil
		u.mu.Unlock()
		u.logDropped("shutdown, not written", notWritten)
		u.logDropped("shutdown, its write had not finished: it may or may not be written", maybeWritten)
		u.countFailures(len(notWritten)+len(maybeWritten), toolUsageDropped)
	})
}
