package event

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/0glabs/0g-serving-broker/common/log"
	"github.com/0glabs/0g-serving-broker/inference/internal/ctrl"
	"github.com/0glabs/0g-serving-broker/inference/monitor"
)

type SettlementProcessor struct {
	ctrl   *ctrl.Ctrl
	logger log.Logger

	checkSettleInterval time.Duration
	forceSettleInterval time.Duration

	metrics  *monitor.EventMetrics // nil when monitoring is off
	settleMu sync.Mutex
}

func NewSettlementProcessor(ctrl *ctrl.Ctrl, checkSettleInterval, forceSettleInterval time.Duration, metrics *monitor.EventMetrics, logger log.Logger) *SettlementProcessor {
	s := &SettlementProcessor{
		ctrl:                ctrl,
		logger:              logger,
		checkSettleInterval: checkSettleInterval,
		forceSettleInterval: forceSettleInterval,
		metrics:             metrics,
	}
	return s
}

// Start implements controller-runtime/pkg/manager.Runnable interface
func (s *SettlementProcessor) Start(ctx context.Context) error {
	// Clear skip_until throttles so pending requests are eligible for immediate
	// settlement after restart. The settling flag is intentionally preserved —
	// see db.ResetSettlementState for the replay-protection rationale.
	if err := s.ctrl.ResetSettlementState(); err != nil {
		s.logger.Errorf("Failed to reset settlement state on startup: %s", err.Error())
	}

	checkSettleTicker := time.NewTicker(s.checkSettleInterval)
	forceSettleTicker := time.NewTicker(s.forceSettleInterval)
	defer checkSettleTicker.Stop()
	defer forceSettleTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-checkSettleTicker.C:
			s.handleCheckSettle(ctx)
		case <-forceSettleTicker.C:
			s.handleForceSettle(ctx)
		}
	}
}

// teeSignerReady reports whether the TEE signer is acknowledged on-chain. While it
// is not, no settlement can succeed, so the round is skipped and the requests
// wait. It is asked every round because any service update resets the
// acknowledgement. A failed read skips the round too, and counts as an error.
func (s *SettlementProcessor) teeSignerReady(ctx context.Context, errCounter func(*monitor.EventMetrics) prometheus.Counter) bool {
	ready, err := s.ctrl.IsTeeSignerAcknowledged(ctx)
	if err != nil {
		s.incrementMonitorCounter(errCounter, "Settlement skipped: %s", err)
		return false
	}
	if !ready {
		s.logger.Warn("TEE signer not acknowledged, skipping settlement; requests are kept")
	}
	return ready
}

func (s *SettlementProcessor) handleCheckSettle(ctx context.Context) {
	s.settleMu.Lock()
	defer s.settleMu.Unlock()

	if !s.teeSignerReady(ctx, func(m *monitor.EventMetrics) prometheus.Counter { return m.EventSettleErrorCount }) {
		return
	}
	if err := s.ctrl.ProcessSettlement(ctx); err != nil {
		s.incrementMonitorCounter(func(m *monitor.EventMetrics) prometheus.Counter { return m.EventSettleErrorCount }, "Process settlement: %s", err)
	} else {
		s.incrementMonitorCounter(func(m *monitor.EventMetrics) prometheus.Counter { return m.EventSettleCount }, "", nil)
	}
}

func (s *SettlementProcessor) handleForceSettle(ctx context.Context) {
	s.settleMu.Lock()
	defer s.settleMu.Unlock()

	if !s.teeSignerReady(ctx, func(m *monitor.EventMetrics) prometheus.Counter { return m.EventForceSettleErrorCount }) {
		return
	}
	s.logger.Info("Force Settlement")
	if err := s.ctrl.SettleFeesWithTEE(ctx); err != nil {
		s.incrementMonitorCounter(func(m *monitor.EventMetrics) prometheus.Counter { return m.EventForceSettleErrorCount }, "Process settlement: %s", err)
	} else {
		s.incrementMonitorCounter(func(m *monitor.EventMetrics) prometheus.Counter { return m.EventForceSettleCount }, "", nil)
	}
}

func (s *SettlementProcessor) incrementMonitorCounter(counter func(*monitor.EventMetrics) prometheus.Counter, logMsg string, err error) {
	if s.metrics != nil {
		counter(s.metrics).Inc()
	}
	if err != nil {
		s.logger.Errorf(logMsg, err.Error())
	}
}
