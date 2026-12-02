package db

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Chunk SQL parameters, not the wallet balance used for gas eligibility.
const settlementSQLChunk = 8192

// ReserveSettlementBatch commits all the request reservations and their signed
// transaction hash together. Nothing in the batch may be broadcast on error.
func (d *DB) ReserveSettlementBatch(records []model.PendingSettlement, broadcast model.SettlementBroadcast) error {
	return d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&broadcast).Error; err != nil {
			return err
		}
		for i := range records {
			ps := &records[i]
			var hashes []string
			if err := json.Unmarshal([]byte(ps.RequestHashes), &hashes); err != nil {
				return err
			}
			if len(hashes) == 0 {
				return fmt.Errorf("no requests to reserve for %s", ps.UserAddress)
			}
			total := new(big.Int)
			for hashes := range slices.Chunk(hashes, settlementSQLChunk) {
				claim := tx.Model(&model.Request{}).
					Where("request_hash IN ? AND settling = ? AND processed = ?", hashes, false, false).
					Update("settling", true)
				if claim.Error != nil {
					return claim.Error
				}
				if claim.RowsAffected != int64(len(hashes)) {
					return fmt.Errorf("cannot reserve all settlement requests for %s", ps.UserAddress)
				}
				// A competing round may have partially paid and released these rows since preview.
				var rows []model.Request
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("fee", "settlement_remaining").Where("request_hash IN ?", hashes).Find(&rows).Error; err != nil {
					return err
				}

				for i := range rows {
					fee, err := rows[i].OutstandingFee()
					if err != nil {
						return err
					}
					total.Add(total, fee)
				}
			}
			if total.String() != ps.TotalFee {
				return fmt.Errorf("settlement balance changed for %s", ps.UserAddress)
			}
			if err := tx.Create(ps).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// CreatePendingSettlement creates a new pending settlement record
func (d *DB) CreatePendingSettlement(ps *model.PendingSettlement) error {
	return d.db.Create(ps).Error
}

// UpdatePendingSettlementTxHash sets the tx hash after the transaction is submitted
func (d *DB) UpdatePendingSettlementTxHash(id uint64, txHash string) error {
	return d.db.Model(&model.PendingSettlement{}).
		Where("id = ?", id).
		Update("tx_hash", txHash).Error
}

// FindPendingSettlementByTxHash finds a pending settlement by tx hash and user.
// Returns (nil, nil) if no matching record is found — this is expected for events
// already handled by the primary (Layer 1) settlement flow.
func (d *DB) FindPendingSettlementByTxHash(txHash string, userAddress string) (*model.PendingSettlement, error) {
	var ps model.PendingSettlement
	err := d.db.Session(&gorm.Session{Logger: d.db.Logger.LogMode(logger.Silent)}).
		Where("tx_hash = ? AND user_address = ? AND status = ?", txHash, userAddress, "pending").
		First(&ps).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("find pending settlement by tx hash %s user %s: %w", txHash, userAddress, err)
	}
	return &ps, nil
}

// FindStalePendingSettlements finds pending settlements submitted before the given block
func (d *DB) FindStalePendingSettlements(beforeBlock uint64) ([]model.PendingSettlement, error) {
	var results []model.PendingSettlement
	err := d.db.Where("status = ? AND submitted_block <= ?", "pending", beforeBlock).
		Where("NOT EXISTS (SELECT 1 FROM settlement_broadcast b WHERE b.tx_hash = pending_settlement.tx_hash)").
		Find(&results).Error
	if err != nil {
		return nil, fmt.Errorf("find stale pending settlements before block %d: %w", beforeBlock, err)
	}
	return results, nil
}

// ResolvePendingSettlement applies request changes only for the worker that
// transitions the pending row. Both changes roll back if either fails.
func (d *DB) ResolvePendingSettlement(id uint64, status string, apply func(*DB) error) error {
	return d.db.Transaction(func(tx *gorm.DB) error {
		update := tx.Model(&model.PendingSettlement{}).
			Where("id = ? AND status = ?", id, "pending").
			Updates(map[string]interface{}{"status": status, "resolved_at": time.Now()})
		if update.Error != nil || update.RowsAffected == 0 {
			return update.Error
		}
		return apply(&DB{db: tx})
	})
}

// UpdatePendingSettlementStatus updates the status of a pending settlement.
func (d *DB) UpdatePendingSettlementStatus(id uint64, status string) error {
	now := time.Now()
	return d.db.Model(&model.PendingSettlement{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"status":      status,
			"resolved_at": &now,
		}).Error
}

// ResetSettlementState clears stale skip_until throttles on requests and users
// so pending work can be retried immediately after restart.
//
// settling=true is deliberately NOT cleared here. The flag means a settlement
// transaction may have been submitted to the contract, and the contract has no
// replay protection — clearing it risks resubmitting the same fees and deducting
// the user's balance a second time. Settled-but-not-cleaned rows must be
// resolved by the reconciliation processor (or, as a stopgap, by a manual SQL
// cleanup once the on-chain status is confirmed).
func (d *DB) ResetSettlementState() error {
	if err := d.db.Model(&model.Request{}).
		Where("processed = ?", false).
		Where("skip_until IS NOT NULL").
		Update("skip_until", nil).Error; err != nil {
		return err
	}

	return d.db.Model(&model.User{}).
		Where("skip_until IS NOT NULL").
		Update("skip_until", nil).Error
}

// MarkRequestsSettling sets or clears the settling flag for requests
func (d *DB) MarkRequestsSettling(requestHashes []string, settling bool) error {
	for chunk := range slices.Chunk(requestHashes, settlementSQLChunk) {
		if err := d.db.Model(&model.Request{}).Where("request_hash IN ?", chunk).Update("settling", settling).Error; err != nil {
			return err
		}
	}
	return nil
}

// DeleteRequestsByHashesIfExist deletes requests, ignoring already-deleted rows.
func (d *DB) DeleteRequestsByHashesIfExist(requestHashes []string) error {
	if len(requestHashes) == 0 {
		return nil
	}
	return d.db.Where("request_hash IN ?", requestHashes).Delete(&model.Request{}).Error
}

// SpmlSettlementFinalization identifies an SPML settlement and its unpaid rows.
type SpmlSettlementFinalization struct {
	PendingID uint64
	Remainder []string
}

// ResolveSpmlSettlement atomically resolves a pending settlement, optionally
// deleting and accruing its paid rows, and releases its unpaid rows.
func (d *DB) ResolveSpmlSettlement(finalization SpmlSettlementFinalization, status string, paid []string, payout *SpmlPayoutOptions) error {
	return d.db.Transaction(func(tx *gorm.DB) error {
		return finalizeSpmlSettlement(tx, finalization, status, func() error {
			if len(paid) == 0 {
				return nil
			}
			return deleteSettledTx(tx, paid, payout)
		})
	})
}

func finalizeSpmlSettlement(tx *gorm.DB, finalization SpmlSettlementFinalization, status string, settle func() error) error {
	// Lock and claim the pending row first so the broker and reconciliation
	// cannot both finalize it. A failure below rolls the status back as well.
	result := tx.Model(&model.PendingSettlement{}).
		Where("id = ? AND status = ?", finalization.PendingID, "pending").
		Updates(map[string]interface{}{"status": status, "resolved_at": time.Now()})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}
	if err := settle(); err != nil {
		return err
	}
	return (&DB{db: tx}).MarkRequestsSettling(finalization.Remainder, false)
}

// GetReconciliationCursor returns the current reconciliation cursor
func (d *DB) GetReconciliationCursor() (*model.ReconciliationCursor, error) {
	var cursor model.ReconciliationCursor
	err := d.db.First(&cursor).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			// Create initial cursor
			cursor = model.ReconciliationCursor{LastBlockNumber: 0}
			if createErr := d.db.Create(&cursor).Error; createErr != nil {
				return nil, fmt.Errorf("create initial reconciliation cursor: %w", createErr)
			}
			return &cursor, nil
		}
		return nil, fmt.Errorf("get reconciliation cursor: %w", err)
	}
	return &cursor, nil
}

// UpdateReconciliationCursor updates the cursor to the given block number
func (d *DB) UpdateReconciliationCursor(blockNumber uint64) error {
	now := time.Now()
	return d.db.Model(&model.ReconciliationCursor{}).
		Where("1 = 1").
		Updates(map[string]interface{}{
			"last_block_number": blockNumber,
			"updated_at":        &now,
		}).Error
}

// GetRequestsByHashes returns requests matching the given hashes
func (d *DB) GetRequestsByHashes(requestHashes []string) ([]model.Request, error) {
	if len(requestHashes) == 0 {
		return nil, nil
	}
	var requests []model.Request
	for chunk := range slices.Chunk(requestHashes, settlementSQLChunk) {
		var batch []model.Request
		if err := d.db.Where("request_hash IN ?", chunk).Find(&batch).Error; err != nil {
			return nil, fmt.Errorf("get settlement requests: %w", err)
		}
		requests = append(requests, batch...)
	}
	return requests, nil
}

func (d *DB) StaleBroadcasts(before uint64) ([]model.SettlementBroadcast, error) {
	var result []model.SettlementBroadcast
	err := d.db.Where("submitted_block <= ?", before).Find(&result).Error
	return result, err
}
func (d *DB) PendingForBroadcast(hash string) ([]model.PendingSettlement, error) {
	var rows []model.PendingSettlement
	err := d.db.Where("status = 'pending' AND tx_hash = ?", hash).Find(&rows).Error
	return rows, err
}
func (d *DB) DeleteFinishedBroadcast(hash string) error {
	return d.db.Where("tx_hash = ? AND NOT EXISTS (SELECT 1 FROM pending_settlement p WHERE p.tx_hash = ? AND p.status = 'pending')", hash, hash).Delete(&model.SettlementBroadcast{}).Error
}

func (d *DB) ReleaseSettlementRemainder(payment model.SettlementPayment) error {
	if payment.PartialHash != "" {
		res := d.db.Model(&model.Request{}).Where("request_hash = ? AND settling = ?", payment.PartialHash, true).Update("settlement_remaining", payment.Remaining)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("missing partially paid request %s", payment.PartialHash)
		}
	}
	return d.MarkRequestsSettling(payment.Unpaid, false)
}

// DisjointSettlementRequests uses the replacement's own immutable reservation,
// including resolved rows. A different nonce alone does not prove disjoint fees.
func (d *DB) DisjointSettlementRequests(replacement string, original model.PendingSettlement) (bool, error) {
	var other model.PendingSettlement
	res := d.db.Where("tx_hash = ? AND user_address = ?", replacement, original.UserAddress).Limit(1).Find(&other)
	if res.Error != nil || res.RowsAffected != 1 {
		return false, res.Error
	}
	var a, b []string
	if err := json.Unmarshal([]byte(original.RequestHashes), &a); err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(other.RequestHashes), &b); err != nil {
		return false, err
	}
	if len(a) == 0 || len(b) == 0 {
		return false, nil
	}
	seen := make(map[string]bool, len(a))
	for _, h := range a {
		seen[h] = true
	}
	for _, h := range b {
		if seen[h] {
			return false, nil
		}
	}
	return true, nil
}
