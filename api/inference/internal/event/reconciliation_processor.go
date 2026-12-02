package event

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/0glabs/0g-serving-broker/common/log"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

const (
	// DefaultConfirmationBlocks is the number of blocks to wait before considering a block finalized.
	DefaultConfirmationBlocks = uint64(12)
	// DefaultExpiryBlocks is the number of blocks after which a pending settlement without a matching
	// on-chain event is considered expired and its requests are released.
	DefaultExpiryBlocks = uint64(200)
	// MaxScanBlockRange caps the block window passed to a single FilterTEESettlementResult call.
	// Public RPC nodes typically reject queries whose result set exceeds 10,000 logs; this
	// value must be small enough that no single window can produce that many events even on
	// high-traffic days. At ~1000 settlements/day across ~90,000 blocks/day, 50k blocks bounds
	// any single call to a few hundred logs with comfortable headroom.
	MaxScanBlockRange = uint64(50000)
)

// ReconciliationProcessor scans on-chain TEESettlementResult events and reconciles
// them against pending_settlement records. This acts as a safety net behind the
// primary receipt-based settlement flow.
type ReconciliationProcessor struct {
	settlementBlocked func() (bool, string)
	usage             db.AccumulateOptions
	db                *db.DB
	contract          *providercontract.ProviderContract
	logger            log.Logger

	receiptOnly        bool
	interval           time.Duration
	confirmationBlocks uint64 // blocks to wait for finality
	expiryBlocks       uint64 // blocks after which a pending settlement is expired
	// spmlPayout, for an SPML provider, accrues a confirmed settlement's
	// fees onto the serving nodes' payout cumulatives in the same transaction
	// that deletes the rows. This path runs when the broker died between the
	// receipt and its own accrual, so without it those fees were lost.
	spmlPayout *db.SpmlPayoutOptions
	spml       bool
}

// NewReconciliationProcessor creates a processor that periodically scans on-chain settlement
// events and reconciles them against local pending_settlement records. spmlPayout is nil
// for providers without SPML payout.
func NewReconciliationProcessor(
	db *db.DB,
	contract *providercontract.ProviderContract,
	interval time.Duration,
	usage db.AccumulateOptions,
	blocked func() (bool, string),
	logger log.Logger,
) *ReconciliationProcessor {
	receiptOnly := interval <= 0
	if receiptOnly {
		interval = 60 * time.Second
	}
	return &ReconciliationProcessor{usage: usage, settlementBlocked: blocked,
		db:       db,
		contract: contract,
		logger:   logger,
		interval: interval, receiptOnly: receiptOnly,
		confirmationBlocks: DefaultConfirmationBlocks,
		expiryBlocks:       DefaultExpiryBlocks,
	}
}

// Start implements the controller-runtime Runnable interface
func (r *ReconciliationProcessor) Start(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			r.reconcile(ctx)
		}
	}
}

func (r *ReconciliationProcessor) reconcile(ctx context.Context) {
	// 2. Get current block
	currentBlock, err := r.contract.Contract.Client.Client.BlockNumber(ctx)
	if err != nil {
		r.logger.Errorf("Reconciliation: failed to get current block: %v", err)
		return
	}

	// 3. Calculate safe block (with confirmation buffer)
	if currentBlock <= r.confirmationBlocks {
		return
	}
	safeBlock := currentBlock - r.confirmationBlocks
	r.recoverBroadcasts(ctx, safeBlock)
	if r.receiptOnly {
		return
	}
	// 1. Get cursor
	cursor, err := r.db.GetReconciliationCursor()
	if err != nil {
		r.logger.Errorf("Reconciliation: failed to get cursor: %v", err)
		return
	}

	if safeBlock <= cursor.LastBlockNumber {
		return // Nothing new to process
	}

	// 4-5. Scan and process events in chunks bounded by MaxScanBlockRange so a
	// single call cannot exceed the RPC's per-query log limit. Advance the cursor
	// after every successful chunk so progress survives mid-loop failures.
	err = walkBlockRange(ctx, cursor.LastBlockNumber+1, safeBlock, MaxScanBlockRange,
		r.scanEvents,
		func(events []settlementEvent, fromBlock, toBlock uint64) error {
			if len(events) > 0 {
				r.logger.Infof("Reconciliation: processing %d events from block %d to %d", len(events), fromBlock, toBlock)
			}
			for _, evt := range events {
				if err := r.processEvent(evt); err != nil {
					return fmt.Errorf("reconcile tx %s for %s: %w", evt.TxHash, evt.User, err)
				}
			}
			if err := r.db.UpdateReconciliationCursor(toBlock); err != nil {
				return fmt.Errorf("update cursor to block %d: %w", toBlock, err)
			}
			return nil
		})
	if err != nil {
		r.logger.Errorf("Reconciliation: %v", err)
		return
	}

	// 6. Expire stale pending settlements once per tick, after all chunks scanned.
	if safeBlock > r.expiryBlocks {
		r.expireStaleSettlements(safeBlock - r.expiryBlocks)
	}
}

// walkBlockRange scans [fromBlock, toBlock] in windows of at most maxSpan blocks
// and hands each scanned window to commit, in order. A failed scan halves the
// window and retries it: a fixed window that holds more logs than the RPC returns
// per query ("result set exceeds the max limit of 10000 logs") would otherwise
// fail every tick and pin the cursor forever. It gives up only when a single-block
// window fails, or when commit fails. The shrunken window is kept for the rest of
// the walk; the next tick starts again from maxSpan.
func walkBlockRange(
	ctx context.Context,
	fromBlock, toBlock, maxSpan uint64,
	scan func(ctx context.Context, fromBlock, toBlock uint64) ([]settlementEvent, error),
	commit func(events []settlementEvent, fromBlock, toBlock uint64) error,
) error {
	span := maxSpan
	for fromBlock <= toBlock {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		end := fromBlock + span - 1
		if end > toBlock {
			end = toBlock
		}
		events, err := scan(ctx, fromBlock, end)
		if err != nil {
			if end == fromBlock {
				return fmt.Errorf("failed to scan events from block %d to %d: %w", fromBlock, end, err)
			}
			span = (end - fromBlock + 1) / 2
			continue
		}
		if err := commit(events, fromBlock, end); err != nil {
			return err
		}
		fromBlock = end + 1
	}
	return nil
}

func (r *ReconciliationProcessor) scanEvents(ctx context.Context, fromBlock, toBlock uint64) ([]settlementEvent, error) {
	filterOpts := &bind.FilterOpts{
		Start:   fromBlock,
		End:     &toBlock,
		Context: ctx,
	}

	iter, err := r.contract.Contract.FilterTEESettlementResult(filterOpts, nil)
	if err != nil {
		return nil, fmt.Errorf("filter TEESettlementResult events from block %d to %d: %w", fromBlock, toBlock, err)
	}
	defer iter.Close()

	var events []settlementEvent
	for iter.Next() {
		events = append(events, settlementEvent{
			User:            iter.Event.User,
			Status:          iter.Event.Status,
			UnsettledAmount: iter.Event.UnsettledAmount,
			TxHash:          iter.Event.Raw.TxHash,
		})
	}
	return events, iter.Error()
}

type settlementEvent struct {
	User            common.Address
	Status          uint8
	UnsettledAmount *big.Int
	TxHash          common.Hash
}

func (r *ReconciliationProcessor) processEvent(evt settlementEvent) error {
	pending, err := r.db.FindPendingSettlementByTxHash(evt.TxHash.Hex(), evt.User.Hex())
	if err != nil || pending == nil {
		return err
	}
	var hashes []string
	if err := json.Unmarshal([]byte(pending.RequestHashes), &hashes); err != nil {
		return err
	}
	status := "confirmed"
	if evt.Status > 1 {
		status = "failed"
	}
	return r.db.ResolvePendingSettlement(pending.ID, status, func(tx *db.DB) error {
		if evt.Status > 1 {
			return tx.MarkRequestsSettling(hashes, false)
		}
		rows, err := tx.GetRequestsByHashes(hashes)
		if err != nil {
			return err
		}
		byHash := make(map[string]*model.Request, len(rows))
		for i := range rows {
			byHash[rows[i].RequestHash] = &rows[i]
		}
		ordered := make([]*model.Request, 0, len(rows))
		for _, h := range hashes {
			if row := byHash[h]; row != nil {
				ordered = append(ordered, row)
			}
		}
		paid := ordered
		var payment model.SettlementPayment
		if evt.Status == 1 {
			payment, err = allocateSurvivingRequests(ordered, evt.UnsettledAmount)
			if err != nil {
				return err
			}
			paid = payment.Paid
		}
		if err := tx.AccumulateAndDeleteRequests(paid, r.usage); err != nil {
			return err
		}
		return tx.ReleaseSettlementRemainder(payment)
	})
}

// The receipt states the amount still owed, even if an older primary has
// already deleted fully paid rows. Allocate only the debit not yet reflected
// by the surviving rows. A negative debit indicates inconsistent evidence.
func allocateSurvivingRequests(rows []*model.Request, unsettled *big.Int) (model.SettlementPayment, error) {
	total := new(big.Int)
	for _, row := range rows {
		fee, err := row.OutstandingFee()
		if err != nil {
			return model.SettlementPayment{}, err
		}
		total.Add(total, fee)
	}
	if unsettled == nil || unsettled.Sign() < 0 {
		return model.SettlementPayment{}, fmt.Errorf("invalid unsettled amount")
	}
	return model.AllocateSettlement(rows, total.Sub(total, unsettled))
}

func (r *ReconciliationProcessor) expireStaleSettlements(beforeBlock uint64) {
	stale, err := r.db.FindStalePendingSettlements(beforeBlock)
	if err != nil {
		r.logger.Errorf("Reconciliation: failed to find stale settlements: %v", err)
		return
	}

	for _, ps := range stale {
		var requestHashes []string
		if err := json.Unmarshal([]byte(ps.RequestHashes), &requestHashes); err != nil {
			r.logger.Errorf("Reconciliation: failed to unmarshal hashes for stale pending %d: %v", ps.ID, err)
			continue
		}

		if err := r.db.ResolvePendingSettlement(ps.ID, "expired", func(tx *db.DB) error {
			return tx.MarkRequestsSettling(requestHashes, false)
		}); err != nil {
			r.logger.Errorf("Reconciliation: failed to update status for stale pending %d: %v", ps.ID, err)
			continue
		}
		r.logger.Warnf("Reconciliation: expired stale settlement for user %s (submitted block %d, threshold %d)",
			ps.UserAddress, ps.SubmittedBlock, beforeBlock)
	}
}
