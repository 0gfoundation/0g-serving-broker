package ctrl

import (
	"sync"
	"time"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// toolUsageFlushInterval is how often a tool service writes the usage it has
// summed to the reconciliation table.
const toolUsageFlushInterval = 5 * time.Second

// toolUsageFinalFlushTimeout bounds the last write at shutdown.
const toolUsageFinalFlushTimeout = 10 * time.Second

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
// it needs no bound. A row whose write fails is kept and added into the next
// write: the database answered with the failure, so the row was not counted and
// writing it again cannot count it twice. The write has no client timeout for
// that reason (after a timeout it is unknown whether the row was counted);
// MySQL's own lock wait timeout ends a stuck one. Only rows still unwritten when
// the last write at shutdown fails or times out are lost; each is logged.
type toolUsage struct {
	mu      sync.Mutex
	pending map[toolUsageKey]model.HourlyUsageStat

	write    func(model.HourlyUsageStat) error
	failed   func(rows int, dropped bool) // may be nil
	logger   log.Logger
	interval time.Duration

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newToolUsage(write func(model.HourlyUsageStat) error, failed func(rows int, dropped bool), logger log.Logger, interval time.Duration) *toolUsage {
	return &toolUsage{
		pending:  map[toolUsageKey]model.HourlyUsageStat{},
		write:    write,
		failed:   failed,
		logger:   logger,
		interval: interval,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// add sums row into the usage still to be written. It never waits on the
// database.
func (u *toolUsage) add(row model.HourlyUsageStat) {
	u.mu.Lock()
	defer u.mu.Unlock()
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

// take empties the usage still to be written and returns it.
func (u *toolUsage) take() []model.HourlyUsageStat {
	u.mu.Lock()
	defer u.mu.Unlock()
	rows := make([]model.HourlyUsageStat, 0, len(u.pending))
	for _, r := range u.pending {
		rows = append(rows, r)
	}
	u.pending = map[toolUsageKey]model.HourlyUsageStat{}
	return rows
}

// flush writes rows one by one and returns those whose write failed.
func (u *toolUsage) flush(rows []model.HourlyUsageStat) []model.HourlyUsageStat {
	var failed []model.HourlyUsageStat
	var lastErr error
	for _, r := range rows {
		if err := u.write(r); err != nil {
			failed = append(failed, r)
			lastErr = err
		}
	}
	if len(failed) > 0 {
		u.logger.Errorf("tool usage: %d of %d reconciliation rows not written, kept for the next write: %v", len(failed), len(rows), lastErr)
		if u.failed != nil {
			u.failed(len(failed), false)
		}
	}
	return failed
}

// flushOnce writes what has been summed, keeping what fails for the next write.
func (u *toolUsage) flushOnce() {
	for _, r := range u.flush(u.take()) {
		u.add(r)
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

// close stops the background writes and writes what is left, waiting at most
// timeout for that last write; rows it does not write are logged as lost. Call
// it after the server has stopped serving, once start has been called.
func (u *toolUsage) close(timeout time.Duration) {
	u.stopOnce.Do(func() {
		close(u.stop)
		<-u.done // a write in progress finishes first
		rows := u.take()
		if len(rows) == 0 {
			return
		}
		result := make(chan []model.HourlyUsageStat, 1)
		go func() { result <- u.flush(rows) }()
		var lost []model.HourlyUsageStat
		select {
		case lost = <-result:
		case <-time.After(timeout):
			lost = rows // which of them were written is unknown
			u.logger.Errorf("tool usage: the last reconciliation write did not finish in %v", timeout)
		}
		for _, r := range lost {
			u.logger.Errorf("tool usage: reconciliation row lost at shutdown: hour=%s model=%s unit=%s requests=%d units=%d",
				r.Hour.Format(time.RFC3339), r.Model, r.Unit, r.RequestCount, r.OutputCount)
		}
		if len(lost) > 0 && u.failed != nil {
			u.failed(len(lost), true)
		}
	})
}
