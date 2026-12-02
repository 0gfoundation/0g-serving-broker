package ctrl

import (
	"context"
	"encoding/json"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/common/util"
	"github.com/0glabs/0g-serving-broker/inference/config"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
	"github.com/0glabs/0g-serving-broker/inference/contract"
	providercontract "github.com/0glabs/0g-serving-broker/inference/internal/contract"
	"github.com/0glabs/0g-serving-broker/inference/internal/db"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// SettlementStatus represents the different states of settlement
// Must match the enum in InferenceServing.sol
type SettlementStatus uint8

const (
	SettlementSuccess          SettlementStatus = 0 // Full settlement success
	SettlementPartial          SettlementStatus = 1 // Partial settlement (insufficient balance)
	SettlementProviderMismatch SettlementStatus = 2 // Provider mismatch
	SettlementNoSigner         SettlementStatus = 3 // TEE signer not acknowledged
	SettlementInvalidNonce     SettlementStatus = 4 // Invalid or duplicate nonce
	SettlementInvalidSig       SettlementStatus = 5 // Signature verification failed
)

// String returns the string representation of SettlementStatus
func (s SettlementStatus) String() string {
	switch s {
	case SettlementSuccess:
		return "SUCCESS"
	case SettlementPartial:
		return "PARTIAL"
	case SettlementProviderMismatch:
		return "PROVIDER_MISMATCH"
	case SettlementNoSigner:
		return "NO_TEE_SIGNER"
	case SettlementInvalidNonce:
		return "INVALID_NONCE"
	case SettlementInvalidSig:
		return "INVALID_SIGNATURE"
	default:
		return "UNKNOWN"
	}
}

// UserRequests groups requests for a single user
type UserRequests struct {
	Requests []*model.Request
	TotalFee *big.Int
}

// PreviewResult represents the result of previewing a single settlement
type PreviewResult struct {
	Status          SettlementStatus
	UnsettledAmount *big.Int
}

// SettlementOutcome represents the result for a single user's settlement
type SettlementOutcome struct {
	User            common.Address
	Status          SettlementStatus
	OriginalRequest contract.TEESettlementData
	AdjustedRequest *contract.TEESettlementData // nil if failed completely
	SettledRequests []*model.Request            // requests that were actually settled
	UnsettledAmount *big.Int                    // amount that couldn't be settled (for partial)
	PendingID       uint64                      // pending_settlement row for this user's tx (0 = none)
	Remainder       []*model.Request            // PARTIAL: rows the chain did not pay for; released after the settled ones are deleted
}

// SettlementBatch represents a complete settlement operation
type SettlementBatch struct {
	Outcomes        []*SettlementOutcome
	ExecutableItems []contract.TEESettlementData // items that can be sent to contract
}

func (c *Ctrl) ProcessSettlement(ctx context.Context) error {
	// Get service price from cache/contract instead of config
	service, err := c.GetCachedService(ctx)
	if err != nil {
		return errors.Wrap(err, "get cached service for settlement")
	}

	priceSum, err := util.Add(service.InputPrice, service.OutputPrice)
	if err != nil {
		return errors.Wrap(err, "calculate price sum")
	}
	threshold := big.NewInt(constant.SettleTriggerThreshold)
	settleTriggerThreshold := new(big.Int).Mul(priceSum, threshold).String()

	// Use the optimized method that calculates unsettled fees with a single query
	accounts, err := c.db.ListUsersWithUnsettledFees(&model.UserListOptions{
		LowBalanceRisk:         model.PtrOf(time.Now().Add(-c.contract.LockTime + c.autoSettleBufferTime)),
		MinUnsettledFee:        model.PtrOf(int64(0)),
		SettleTriggerThreshold: &settleTriggerThreshold,
	})
	if err != nil {
		return errors.Wrap(err, "list accounts that need to be settled in db")
	}
	if len(accounts) == 0 {
		return nil
	}

	// Extract user addresses that need to be synced
	userAddresses := make([]string, len(accounts))
	for i, acc := range accounts {
		userAddresses[i] = acc.User
	}

	// Verify the available balance in the contract - only sync accounts that need settlement
	if err := c.SyncUserAccountsByAddresses(ctx, userAddresses); err != nil {
		return errors.Wrap(err, "synchronize accounts from the contract to the database")
	}

	// Re-check accounts after sync with current time using optimized query
	accounts, err = c.db.ListUsersWithUnsettledFees(&model.UserListOptions{
		MinUnsettledFee:        model.PtrOf(int64(0)),
		LowBalanceRisk:         model.PtrOf(time.Now()),
		SettleTriggerThreshold: &settleTriggerThreshold,
	})
	if err != nil {
		return errors.Wrap(err, "list accounts that need to be settled in db after sync")
	}
	if len(accounts) == 0 {
		return nil
	}

	c.logger.Info("Accounts at risk of having insufficient funds and will be settled immediately with TEE.")
	return errors.Wrap(c.SettleFeesWithTEE(ctx), "settle fees with TEE")
}

// ResetSettlementState clears skip_until throttles on requests and users
// so pending work can be retried immediately after restart. The settling
// flag is intentionally left untouched; see db.ResetSettlementState for
// why (clearing it risks double-charging via contract replay).
func (c *Ctrl) ResetSettlementState() error {
	return c.db.ResetSettlementState()
}

// IsTeeSignerAcknowledged checks whether the TEE signer is acknowledged
// on-chain for this provider's service.
func (c *Ctrl) IsTeeSignerAcknowledged(ctx context.Context) bool {
	svc, err := c.contract.GetService(ctx)
	if err != nil {
		c.logger.Warnf("Failed to check TEE signer status: %v", err)
		return false
	}
	return svc.TeeSignerAcknowledged
}

// SettleFeesWithTEE implements the optimized settlement logic.
func (c *Ctrl) SettleFeesWithTEE(ctx context.Context) error {
	// First, before any pruning or listing: a blocked round must leave every row as it is.
	if blocked, why := c.providerHooks().settlementBlocked(); blocked {
		c.logger.Errorf("Settlement skipped this round: %s", why)
		return nil
	}
	// Once per round, on every exit path below (empty round, error, success): for spml
	// this is the invoice retry, and it must not depend on the round having settled
	// anything or on the round having succeeded.
	defer c.providerHooks().afterSettlement(ctx)

	// Clear expired skipUntil flags for both requests and users
	if err := c.db.ClearExpiredSkipUntil(); err != nil {
		c.logger.Warnf("Failed to clear expired skipUntil for requests: %v", err)
	}
	if err := c.db.ClearExpiredUserSkipUntil(); err != nil {
		c.logger.Warnf("Failed to clear expired skipUntil for users: %v", err)
	}

	// Prune old requests with zero output. Safe for a still in-flight video-poll job's
	// placeholder Request row regardless of how large VideoPollConfig.MaxPollDuration is set:
	// db.PruneRequest excludes any row referenced by a pending/polling VideoPollJob
	// unconditionally, not by comparing ages against this threshold — see its doc comment.
	if err := c.db.PruneRequest(config.ZeroOutputRequestPruneThreshold); err != nil {
		c.logger.Warnf("Failed to prune old zero-output requests: %v", err)
	}

	// Prune old video job ownership records (see model.VideoJobOwner and issue #591).
	// Unconditional — NOT gated on VideoPoll.Enabled: these rows are written for every
	// video-generation create response regardless of whether the poll scheduler is running
	// (sync-completed jobs never touch VideoPollJob at all), so tying cleanup to that
	// scheduler's own enablement would leave this table unbounded on a broker that has no
	// genuinely async video providers and disables polling.
	if err := c.videoJobOwnerDB.DeleteExpiredVideoJobOwners(config.VideoJobOwnerRetention); err != nil {
		c.logger.Warnf("Failed to prune old video job owner records: %v", err)
	}

	// Main settlement loop with limited iterations
	const maxSettlementRounds = 1
	for round := 1; round <= maxSettlementRounds; round++ {
		c.logger.Infof("Settlement round %d/%d", round, maxSettlementRounds)

		// Get unprocessed requests (excluding those with active skipUntil)
		reqs, _, err := c.db.ListRequest(model.RequestListOptions{
			Processed:         false,
			Sort:              model.PtrOf("created_at ASC"),
			ExcludeZeroOutput: true,
			IncludeSkipped:    false,
		})
		if err != nil {
			return errors.Wrap(err, "list request from db")
		}

		reqs = c.providerHooks().filterSettlement(ctx, reqs)

		if len(reqs) == 0 {
			c.logger.Infof("No more requests to settle after %d rounds", round)
			return nil
		}

		c.logger.Infof("Processing settlement for %d requests", len(reqs))

		// Process settlement batch
		batch, err := c.createSettlementBatch(reqs)
		if err != nil {
			return errors.Wrap(err, "create settlement batch")
		}

		// Execute settlements if we have any
		var execErr error
		if len(batch.ExecutableItems) > 0 {
			execErr = c.executeAndProcessResults(ctx, batch)
			// Don't return immediately — always process outcomes for completed batches
		}

		// Process outcomes (delete/skip requests) — runs even if execution had partial errors.
		// For SPML the delete also accrues the payout, in one transaction (db.deleteSettledTx).
		c.processOutcomes(batch.Outcomes)

		// Sync user balances from contract AFTER settlement execution.
		// Settlement deducts fees on-chain, so the DB lockBalance is now stale
		// (it was synced before settlement). Without this sync, the balance check
		// in ValidateRequestWithEstimatedFee uses the pre-settlement balance,
		// allowing users to accumulate more unsettled fees than their actual balance.
		if len(batch.ExecutableItems) > 0 {
			settledUsers := make([]string, 0)
			for _, outcome := range batch.Outcomes {
				if outcome.AdjustedRequest != nil && (outcome.Status == SettlementSuccess || outcome.Status == SettlementPartial) {
					settledUsers = append(settledUsers, outcome.User.Hex())
				}
			}
			if len(settledUsers) > 0 {
				if err := c.SyncUserAccountsByAddresses(ctx, settledUsers); err != nil {
					c.logger.Warnf("Failed to sync user balances after settlement: %v", err)
				} else {
					c.logger.Infof("Synced %d user balances after settlement", len(settledUsers))
				}
			}
		}

		if execErr != nil {
			return errors.Wrap(execErr, "execute settlement batch")
		}

		// If no executable items, we're done
		if len(batch.ExecutableItems) == 0 {
			c.logger.Infof("No executable settlements remaining after %d rounds", round)
			break
		}
	}

	return nil
}

// createSettlementBatch creates a batch with preview and adjustment
func (c *Ctrl) createSettlementBatch(reqs []model.Request) (*SettlementBatch, error) {
	// Group requests by user
	userRequestsMap := c.groupRequestsByUser(reqs)

	// Create initial settlements for all users
	var settlements []contract.TEESettlementData
	userSettlementMap := make(map[common.Address]*UserRequests)

	for userAddr, userReqs := range userRequestsMap {
		settlement, err := c.createUserSettlement(userAddr, userReqs)
		if err != nil {
			c.logger.Infof("Error creating settlement for user %s: %v", userAddr, err)
			continue
		}
		settlements = append(settlements, settlement)
		userSettlementMap[settlement.User] = userReqs
	}

	// Batch preview all settlements at once
	previewResults, err := c.batchPreviewSettlements(settlements)
	if err != nil {
		return nil, errors.Wrap(err, "batch preview settlements")
	}

	// Process results and create outcomes
	outcomes := make([]*SettlementOutcome, 0, len(settlements))

	for i, settlement := range settlements {
		userReqs := userSettlementMap[settlement.User]
		result := previewResults[i]

		outcome := &SettlementOutcome{
			User:            settlement.User,
			OriginalRequest: settlement,
			Status:          result.Status,
		}

		switch result.Status {
		case SettlementSuccess:
			// Full settlement - all requests will be settled
			outcome.AdjustedRequest = &settlement
			outcome.SettledRequests = userReqs.Requests

		case SettlementPartial:
			// Partial settlement - adjust and split requests
			adjustedSettlement, settledRequests := c.adjustForPartialSettlement(settlement, userReqs, result.UnsettledAmount)

			// Set user-level skip_until since user will have insufficient balance after this settlement
			userSkipUntil := time.Now().Add(constant.SkipUntilDuration)
			if err := c.db.UpdateUserSkipUntil(settlement.User.Hex(), &userSkipUntil); err != nil {
				c.logger.Infof("Error setting skip_until for user %s: %v", settlement.User.Hex(), err)
			} else {
				c.logger.Infof("User %s will have insufficient balance after settlement, skipping until %v",
					settlement.User.Hex(), userSkipUntil)
			}

			// Set outcome based on settlement result
			outcome.AdjustedRequest = adjustedSettlement
			outcome.SettledRequests = settledRequests
			outcome.UnsettledAmount = result.UnsettledAmount

			// Mark unsettled requests with skipUntil for forceSettlement
			unsettledRequests := c.getUnsettledRequests(userReqs.Requests, settledRequests)
			c.markRequestsWithSkipUntil(c.getRequestHashes(unsettledRequests), constant.SkipUntilDuration)

		default:
			// Failed settlement - no adjustment needed
			outcome.UnsettledAmount = settlement.TotalFee
		}

		outcomes = append(outcomes, outcome)
	}

	// Create executable items (only successful and partial settlements)
	var executableItems []contract.TEESettlementData
	for _, outcome := range outcomes {
		if outcome.AdjustedRequest != nil {
			executableItems = append(executableItems, *outcome.AdjustedRequest)
		}
	}

	return &SettlementBatch{
		Outcomes:        outcomes,
		ExecutableItems: executableItems,
	}, nil
}

// batchPreviewSettlements previews multiple settlements using batching to avoid gas limit issues
func (c *Ctrl) batchPreviewSettlements(settlements []contract.TEESettlementData) ([]*PreviewResult, error) {
	if len(settlements) == 0 {
		return []*PreviewResult{}, nil
	}

	// Use the contract's preview function for accurate prediction
	callOpts := &bind.CallOpts{
		Context: context.Background(),
		From:    common.HexToAddress(c.contract.ProviderAddress),
	}

	c.logger.Infof("Batch previewing %d settlements", len(settlements))

	// Initialize results for all settlements
	results := make([]*PreviewResult, len(settlements))

	// Process in batches to avoid gas limit issues (same as executeBatches)
	for i := 0; i < len(settlements); i += constant.TEESettlementBatchSize {
		end := i + constant.TEESettlementBatchSize
		if end > len(settlements) {
			end = len(settlements)
		}

		batch := settlements[i:end]
		c.logger.Infof("Previewing settlement batch %d-%d (size: %d)", i+1, end, len(batch))

		result, err := c.contract.Contract.InferenceServing.PreviewSettlementResults(callOpts, batch)
		if err != nil {
			c.logger.Infof("Batch preview settlements failed for batch %d-%d: %v", i+1, end, err)
			// Default this batch to failure on error
			for j := i; j < end; j++ {
				results[j] = &PreviewResult{
					Status:          SettlementPartial,
					UnsettledAmount: settlements[j].TotalFee,
				}
			}
			continue // Continue with next batch even if this one fails
		}

		// Create result maps for easier lookup for this batch
		failureMap := make(map[common.Address]SettlementStatus)
		for idx, user := range result.FailedUsers {
			if idx < len(result.FailureReasons) {
				c.logger.Infof("User %s failed with reason %s", user.Hex(), SettlementStatus(result.FailureReasons[idx]).String())
				failureMap[user] = SettlementStatus(result.FailureReasons[idx])
			}
		}

		partialMap := make(map[common.Address]*big.Int)
		for idx, user := range result.PartialUsers {
			if idx < len(result.PartialAmounts) {
				partialMap[user] = result.PartialAmounts[idx]
			}
		}

		// Process results for each settlement in this batch
		for j := 0; j < len(batch); j++ {
			settlementIdx := i + j
			settlement := settlements[settlementIdx]

			if status, isFailed := failureMap[settlement.User]; isFailed {
				results[settlementIdx] = &PreviewResult{
					Status:          status,
					UnsettledAmount: settlement.TotalFee,
				}
			} else if unsettledAmount, isPartial := partialMap[settlement.User]; isPartial {
				results[settlementIdx] = &PreviewResult{
					Status:          SettlementPartial,
					UnsettledAmount: unsettledAmount,
				}
			} else {
				results[settlementIdx] = &PreviewResult{
					Status:          SettlementSuccess,
					UnsettledAmount: big.NewInt(0),
				}
			}
		}
	}

	return results, nil
}

// adjustForPartialSettlement adjusts settlement for partial payment
func (c *Ctrl) adjustForPartialSettlement(settlement contract.TEESettlementData, userReqs *UserRequests, unsettledAmount *big.Int) (*contract.TEESettlementData, []*model.Request) {
	settleableAmount := new(big.Int).Sub(settlement.TotalFee, unsettledAmount)
	settledRequests, actualTotalFee := c.getRequestsWithinBudget(userReqs.Requests, settleableAmount)

	// If no actual fee can be settled, return nil to indicate failure
	if actualTotalFee.Cmp(big.NewInt(0)) == 0 {
		return nil, nil
	}

	// Re-create settlement with fresh nonce and signature for the adjusted subset
	adjustedUserReqs := &UserRequests{
		Requests: settledRequests,
		TotalFee: actualTotalFee,
	}
	adjustedSettlement, err := c.createUserSettlement(settlement.User.Hex(), adjustedUserReqs)
	if err != nil {
		c.logger.Errorf("Error re-signing adjusted settlement for user %s: %v", settlement.User.Hex(), err)
		return nil, nil
	}

	return &adjustedSettlement, settledRequests
}

// executeAndProcessResults executes the settlement batch
func (c *Ctrl) executeAndProcessResults(ctx context.Context, batch *SettlementBatch) error {
	if len(batch.ExecutableItems) == 0 {
		return nil
	}

	// Pre-flight: filter out users whose accumulated fee is below minSettlementFee.
	if c.filterByGasProfitability(batch) {
		return nil // All users filtered — requests stay unprocessed for next round
	}

	// Record pending settlements and mark requests as settling BEFORE sending tx
	pendingIDs := c.recordPendingSettlements(ctx, batch)

	// Execute settlements in contract batches
	execResult, execErr := c.executeBatches(ctx, batch.ExecutableItems)

	// Update pending_settlement records with tx hashes
	c.updatePendingTxHashes(pendingIDs, execResult.TxHashes)

	if c.Service.IsSPML() {
		c.applyExecutionResults(batch, pendingIDs, execResult, execErr)
	} else {
		c.applyLegacyExecutionResults(batch, pendingIDs, execResult, execErr)
	}
	return execErr
}

// applyLegacyExecutionResults keeps non-SPML providers on the existing
// reconciliation state machine; a change to that behavior needs its own rollout.
func (c *Ctrl) applyLegacyExecutionResults(batch *SettlementBatch, pendingIDs []pendingSettlementRecord, exec *executeBatchesResult, execErr error) {
	if len(exec.TxHashes) == 0 && execErr != nil {
		c.logger.Warnf("No transactions submitted, clearing settling state for immediate retry")
		for _, outcome := range batch.Outcomes {
			if outcome.AdjustedRequest == nil {
				continue
			}
			if err := c.db.MarkRequestsSettling(c.getRequestHashes(outcome.SettledRequests), false); err != nil {
				c.logger.Warnf("Failed to clear settling flag for user %s: %v", outcome.User.Hex(), err)
			}
		}
		for _, rec := range pendingIDs {
			if err := c.db.UpdatePendingSettlementStatus(rec.ID, "expired"); err != nil {
				c.logger.Warnf("Failed to expire pending settlement %d: %v", rec.ID, err)
			}
		}
	}

	for _, outcome := range batch.Outcomes {
		if outcome.AdjustedRequest == nil {
			continue
		}
		result, ok := exec.Results[outcome.User]
		if !ok {
			continue
		}
		outcome.Status = SettlementStatus(result.Status)
		if outcome.Status == SettlementPartial {
			settledAmount := new(big.Int).Sub(outcome.AdjustedRequest.TotalFee, result.UnsettledAmount)
			if settledAmount.Sign() > 0 && len(outcome.SettledRequests) > 0 {
				outcome.SettledRequests, _ = c.getRequestsWithinBudget(outcome.SettledRequests, settledAmount)
				outcome.UnsettledAmount = result.UnsettledAmount
				continue
			}
		}
		outcome.AdjustedRequest = nil
		outcome.SettledRequests = nil
	}
}

// applyExecutionResults folds what the chain said into the outcomes. What
// happens to a user's pending_settlement row and its settling rows depends
// only on what is KNOWN about the tx:
//
//	full success / PARTIAL with some fit   rows deleted+accrued by processOutcomes, then "confirmed"
//	PARTIAL with nothing fit, FAILURE      rows released here, row "failed" (receipt is final)
//	reverted receipt                       same: released, "failed"
//	receipt timeout (tx hash, fate unknown) rows stay settling, row stays "pending" → Layer 2 / expiry
//	batch never sent (no tx hash)          rows released here, row "expired"
//
// Only processOutcomes confirms, and only after its delete succeeded: a row
// confirmed with its requests still settling is invisible to Layer 2 and to
// expiry, so those requests would never be released or accrued.
func (c *Ctrl) applyExecutionResults(batch *SettlementBatch, pendingIDs []pendingSettlementRecord, execResult *executeBatchesResult, execErr error) {
	// Batches after the failed one were never sent: no tx exists for them.
	unsent := make(map[uint64]bool)
	if execErr != nil {
		for _, rec := range pendingIDs {
			if rec.BatchIndex >= len(execResult.TxHashes) {
				unsent[rec.ID] = true
			}
		}
	}

	for _, outcome := range batch.Outcomes {
		if outcome.AdjustedRequest == nil {
			continue // Already marked as failed
		}
		if outcome.PendingID != 0 && unsent[outcome.PendingID] {
			c.logger.Warnf("User %s: settlement never submitted, releasing for the next round", outcome.User.Hex())
			c.releasePending(outcome, "expired")
			continue
		}
		if execResult.Unresolved[outcome.User] {
			// The tx is out and its receipt did not come back: leave the row
			// pending and the requests settling. Layer 2 settles it from the
			// on-chain event, or expiry releases it.
			outcome.AdjustedRequest = nil
			outcome.SettledRequests = nil
			outcome.PendingID = 0
			continue
		}

		result, hasResult := execResult.Results[outcome.User]
		if !hasResult {
			continue // No failure event — settlement fully succeeded
		}

		switch result.Status {
		case uint8(SettlementPartial):
			// PARTIAL: some funds were deducted on-chain
			settledAmount := new(big.Int).Sub(outcome.AdjustedRequest.TotalFee, result.UnsettledAmount)
			var settledReqs []*model.Request
			if settledAmount.Cmp(big.NewInt(0)) > 0 && len(outcome.SettledRequests) > 0 {
				settledReqs, _ = c.getRequestsWithinBudget(outcome.SettledRequests, settledAmount)
			}
			outcome.Status = SettlementPartial
			outcome.UnsettledAmount = result.UnsettledAmount
			if len(settledReqs) == 0 {
				c.releasePending(outcome, "failed")
				continue
			}
			// The remainder was not paid for. It is released by
			// processOutcomes AFTER the settled rows are deleted: released
			// earlier, a failed delete would leave the settled rows behind
			// while the remainder re-settles under a new tx, and Layer 2
			// (seeing rows gone) would then release the charged ones too.
			outcome.Remainder = diffRequests(outcome.SettledRequests, settledReqs)
			outcome.SettledRequests = settledReqs
		default:
			// Complete failure, known from the receipt: nothing to wait for.
			outcome.Status = SettlementStatus(result.Status)
			c.releasePending(outcome, "failed")
		}
	}
}

// releasePending puts an outcome's requests back for the next round and
// closes its pending_settlement row with status (nothing was settled, so
// there is nothing for processOutcomes to delete or confirm).
func (c *Ctrl) releasePending(outcome *SettlementOutcome, status string) {
	hashes := c.getRequestHashes(outcome.SettledRequests)
	if outcome.PendingID != 0 {
		if err := c.db.ResolveSpmlSettlement(db.SpmlSettlementFinalization{PendingID: outcome.PendingID, Remainder: hashes}, status, nil, nil); err != nil {
			c.logger.Warnf("Failed to resolve pending settlement %d as %s: %v", outcome.PendingID, status, err)
		}
	} else if err := c.db.MarkRequestsSettling(hashes, false); err != nil {
		c.logger.Warnf("Failed to clear settling flag for user %s: %v", outcome.User.Hex(), err)
	}
	outcome.AdjustedRequest = nil
	outcome.SettledRequests = nil
	outcome.PendingID = 0
}

// filterByGasProfitability removes users whose accumulated fee is below
// minSettlementFee from the batch. Returns true if all users were filtered
// (entire batch deferred, requests stay for next round).
func (c *Ctrl) filterByGasProfitability(batch *SettlementBatch) bool {
	if len(batch.ExecutableItems) == 0 || c.minSettlementFee.Sign() <= 0 {
		return len(batch.ExecutableItems) == 0
	}

	c.logger.Infof("Per-user filter: minSettlementFee=%s, users=%d",
		c.minSettlementFee.String(), len(batch.ExecutableItems))

	filteredOutUsers := make(map[common.Address]bool)
	var keptItems []contract.TEESettlementData
	for _, item := range batch.ExecutableItems {
		if item.TotalFee.Cmp(c.minSettlementFee) < 0 {
			filteredOutUsers[item.User] = true
			c.logger.Infof("Deferred user %s: fee=%s < minSettlementFee=%s",
				item.User.Hex(), item.TotalFee.String(), c.minSettlementFee.String())
		} else {
			keptItems = append(keptItems, item)
		}
	}

	if len(filteredOutUsers) > 0 {
		c.logger.Infof("Deferred %d users below fee threshold, %d remaining", len(filteredOutUsers), len(keptItems))
		// Clear outcomes for filtered users so processOutcomes won't delete their requests
		for _, outcome := range batch.Outcomes {
			if filteredOutUsers[outcome.User] {
				outcome.AdjustedRequest = nil
				outcome.SettledRequests = nil
			}
		}
		batch.ExecutableItems = keptItems
	}

	if len(batch.ExecutableItems) == 0 {
		c.logger.Warnf("All %d users deferred (minSettlementFee=%s)", len(filteredOutUsers), c.minSettlementFee.String())
		batch.Outcomes = nil
		return true
	}

	return false
}

// pendingSettlementRecord tracks a pending settlement ID and which batch index it belongs to
type pendingSettlementRecord struct {
	ID         uint64
	BatchIndex int // which TEESettlementBatchSize chunk this belongs to
}

// recordPendingSettlements creates pending_settlement records and marks requests as settling
func (c *Ctrl) recordPendingSettlements(ctx context.Context, batch *SettlementBatch) []pendingSettlementRecord {
	currentBlock, err := c.contract.Contract.Client.Client.BlockNumber(ctx)
	if err != nil {
		c.logger.Warnf("Failed to get block number for pending settlement, using 1 as fallback: %v", err)
		currentBlock = 1 // Use 1 instead of 0 so expiry logic still works
	}

	// Map each executable item to its batch index
	executableUserBatch := make(map[common.Address]int)
	for i, item := range batch.ExecutableItems {
		batchIdx := i / constant.TEESettlementBatchSize
		executableUserBatch[item.User] = batchIdx
	}

	var records []pendingSettlementRecord
	for _, outcome := range batch.Outcomes {
		if outcome.AdjustedRequest == nil {
			continue
		}

		requestHashes := c.getRequestHashes(outcome.SettledRequests)
		hashesJSON, err := json.Marshal(requestHashes)
		if err != nil {
			c.logger.Errorf("Failed to marshal request hashes for user %s: %v", outcome.User.Hex(), err)
			continue
		}

		ps := &model.PendingSettlement{
			UserAddress:    outcome.User.Hex(),
			TotalFee:       outcome.AdjustedRequest.TotalFee.String(),
			Nonce:          outcome.AdjustedRequest.Nonce.String(),
			RequestHashes:  string(hashesJSON),
			Status:         "pending",
			SubmittedBlock: currentBlock,
		}
		if err := c.db.CreatePendingSettlement(ps); err != nil {
			c.logger.Warnf("Failed to record pending settlement for user %s: %v", outcome.User.Hex(), err)
			continue
		}

		batchIdx := executableUserBatch[outcome.User]
		records = append(records, pendingSettlementRecord{ID: ps.ID, BatchIndex: batchIdx})
		if c.Service.IsSPML() {
			outcome.PendingID = ps.ID
		}

		// Mark requests as settling so they won't be picked up by the next settlement cycle
		if err := c.db.MarkRequestsSettling(requestHashes, true); err != nil {
			c.logger.Warnf("Failed to mark requests as settling for user %s: %v", outcome.User.Hex(), err)
		}
	}
	return records
}

// updatePendingTxHashes updates pending_settlement records with the correct tx hash per batch
func (c *Ctrl) updatePendingTxHashes(records []pendingSettlementRecord, txHashes []common.Hash) {
	if len(records) == 0 || len(txHashes) == 0 {
		return
	}
	for _, rec := range records {
		if rec.BatchIndex < len(txHashes) {
			txHash := txHashes[rec.BatchIndex].Hex()
			if err := c.db.UpdatePendingSettlementTxHash(rec.ID, txHash); err != nil {
				// Layer 2 matches the on-chain event by this hash. Without it a
				// receipt timeout or a crash before processOutcomes leaves the
				// row unmatched until expiry, which releases its requests to be
				// settled again — so log the hash for an operator to set by hand.
				c.logger.Errorf("Failed to update tx hash %s for pending settlement %d (set it by hand before expiry): %v", txHash, rec.ID, err)
			}
		}
	}
}

// processOutcomes handles the final outcome processing
func (c *Ctrl) processOutcomes(outcomes []*SettlementOutcome) {
	for _, outcome := range outcomes {
		switch outcome.Status {
		case SettlementSuccess, SettlementPartial:
			if len(outcome.SettledRequests) == 0 {
				continue // nothing settled for this user (see applyExecutionResults)
			}
			if err := c.deleteRequests(outcome.SettledRequests, outcome); err != nil {
				c.logger.Errorf("User %s: failed to delete %d settled requests: %v",
					outcome.User.Hex(), len(outcome.SettledRequests), err)
				continue
			}
			c.logger.Infof("User %s: deleted %d settled requests",
				outcome.User.Hex(), len(outcome.SettledRequests))
		case SettlementNoSigner:
			// Permanent failure - delete all requests for this user
			userReqs, err := c.getUserRequestsForAddress(outcome.User.Hex())
			if err != nil {
				c.logger.Infof("Error getting requests for permanent failure user %s: %v", outcome.User.Hex(), err)
			} else if userReqs != nil {
				if err := c.deleteRequests(userReqs.Requests, nil); err != nil {
					c.logger.Errorf("User %s: failed to delete requests for permanent failure: %v",
						outcome.User.Hex(), err)
				} else {
					c.logger.Infof("User %s: deleted %d requests due to permanent failure",
						outcome.User.Hex(), len(userReqs.Requests))
				}
			}

		default:
			// Temporary failure - already handled by skipUntil logic
			c.logger.Infof("User %s: temporary failure %s", outcome.User.Hex(), outcome.Status.String())
		}
	}
}

// diffRequests returns the requests in all that are not in sub (by hash).
func diffRequests(all, sub []*model.Request) []*model.Request {
	in := make(map[string]bool, len(sub))
	for _, r := range sub {
		in[r.RequestHash] = true
	}
	var out []*model.Request
	for _, r := range all {
		if !in[r.RequestHash] {
			out = append(out, r)
		}
	}
	return out
}

// Helper functions (simplified and consolidated)

func (c *Ctrl) groupRequestsByUser(reqs []model.Request) map[string]*UserRequests {
	userRequestsMap := make(map[string]*UserRequests)

	for _, req := range reqs {
		fee, err := util.ConvertToBigInt(req.Fee)
		if err != nil {
			c.logger.Infof("Error parsing fee for request %s: %v", req.RequestHash, err)
			continue
		}

		reqCopy := req
		if userReqs, exists := userRequestsMap[req.UserAddress]; exists {
			userReqs.Requests = append(userReqs.Requests, &reqCopy)
			userReqs.TotalFee = new(big.Int).Add(userReqs.TotalFee, fee)
		} else {
			userRequestsMap[req.UserAddress] = &UserRequests{
				Requests: []*model.Request{&reqCopy},
				TotalFee: fee,
			}
		}
	}

	return userRequestsMap
}

func (c *Ctrl) createUserSettlement(userAddr string, userReqs *UserRequests) (contract.TEESettlementData, error) {
	requestsHash := c.hashUserRequests(userReqs.Requests)
	nonce := big.NewInt(time.Now().Unix())
	nonce.Mul(nonce, big.NewInt(10000000))

	settlementData := contract.TEESettlementData{
		User:         common.HexToAddress(userAddr),
		Provider:     common.HexToAddress(c.contract.ProviderAddress),
		TotalFee:     userReqs.TotalFee,
		RequestsHash: requestsHash,
		Nonce:        nonce,
	}

	// Create EIP-712 signature
	digest, err := c.createEIP712Digest(settlementData)
	if err != nil {
		return settlementData, errors.Wrap(err, "create EIP-712 digest failed")
	}

	// Use SignEIP712 for EIP-712 typed data (not Sign which is for personal_sign)
	signature, err := c.teeService.SignEIP712(digest)
	if err != nil {
		return settlementData, errors.Wrap(err, "TEE signing failed")
	}

	settlementData.Signature = signature
	return settlementData, nil
}

func (c *Ctrl) getRequestsWithinBudget(requests []*model.Request, budget *big.Int) ([]*model.Request, *big.Int) {
	var result []*model.Request
	remaining := new(big.Int).Set(budget)
	actualTotalFee := big.NewInt(0)

	for _, req := range requests {
		fee, err := util.ConvertToBigInt(req.Fee)
		if err != nil {
			continue
		}

		if remaining.Cmp(fee) >= 0 {
			result = append(result, req)
			remaining.Sub(remaining, fee)
			actualTotalFee.Add(actualTotalFee, fee)
		} else {
			break
		}
	}

	return result, actualTotalFee
}

func (c *Ctrl) getUnsettledRequests(allRequests, settledRequests []*model.Request) []*model.Request {
	settledMap := make(map[string]bool)
	for _, req := range settledRequests {
		settledMap[req.RequestHash] = true
	}

	var unsettled []*model.Request
	for _, req := range allRequests {
		if !settledMap[req.RequestHash] {
			unsettled = append(unsettled, req)
		}
	}

	return unsettled
}

func (c *Ctrl) getRequestHashes(requests []*model.Request) []string {
	hashes := make([]string, len(requests))
	for i, req := range requests {
		hashes[i] = req.RequestHash
	}
	return hashes
}

// deleteRequests removes request rows. A non-nil outcome means the rows were
// paid on-chain: for SPML their fees then accrue to the serving nodes'
// payout cumulatives in the same transaction. A permanent-failure purge is not
// settled and must not accrue.
func (c *Ctrl) deleteRequests(requests []*model.Request, outcome *SettlementOutcome) error {
	if len(requests) == 0 {
		return nil
	}
	var payout *db.SpmlPayoutOptions
	var finalization *db.SpmlSettlementFinalization
	if outcome != nil && c.Service.IsSPML() {
		payout = c.spmlPayoutOptions()
		if outcome.PendingID != 0 {
			finalization = &db.SpmlSettlementFinalization{
				PendingID: outcome.PendingID,
				Remainder: c.getRequestHashes(outcome.Remainder),
			}
		}
	}

	// Atomically accumulate stats and delete requests in a single transaction
	// to prevent double-counting if deletion fails after accumulation.
	// Pass the broker's configured service type so STT rows (where input_count
	// is seconds, not tokens) skip the token-named columns in daily_stat.
	// See AccumulateAndDeleteRequests doc + #530.
	//
	// Assumption: a single broker process proxies exactly one service type
	// (cfg.Service is a singular struct, not a list). Every row in `requests`
	// at settlement time therefore shares c.Service.Type, so a function-wide
	// skip is safe. If we ever multiplex services in one broker, this needs
	// to partition `requests` by per-row service type instead — track in #530.
	if err := c.db.AccumulateAndDeleteRequests(requests, db.AccumulateOptions{
		ServiceType:      c.Service.Type,
		RecordPerWallet:  c.userUsageStats.Enabled,
		FallbackModel:    c.Service.ModelType,
		SpmlPayout:       payout,
		SpmlFinalization: finalization,
	}); err != nil {
		c.logger.Errorf("CRITICAL: failed to accumulate stats and delete settled requests: %v", err)
		return err
	}
	return nil
}

// executeBatchesResult holds the results of executing settlement batches
type executeBatchesResult struct {
	Results  map[common.Address]*providercontract.SettlementResult
	TxHashes []common.Hash
	// Unresolved: the batch's tx was sent but its receipt never came back,
	// so these users' fate is unknown (not a failure, not a success).
	Unresolved map[common.Address]bool
}

func (c *Ctrl) executeBatches(ctx context.Context, settlements []contract.TEESettlementData) (*executeBatchesResult, error) {
	result := &executeBatchesResult{
		Results:    make(map[common.Address]*providercontract.SettlementResult),
		Unresolved: make(map[common.Address]bool),
	}
	var batchErr error

	for i := 0; i < len(settlements); i += constant.TEESettlementBatchSize {
		end := i + constant.TEESettlementBatchSize
		if end > len(settlements) {
			end = len(settlements)
		}

		batch := settlements[i:end]
		c.logger.Infof("Executing settlement batch %d-%d", i+1, end)

		txHash, batchResults, err := c.contract.SettleFeesWithTEE(ctx, batch, c.Service.IsSPML())
		if txHash != (common.Hash{}) {
			result.TxHashes = append(result.TxHashes, txHash)
		}
		if err != nil {
			// Mark all users in this and remaining batches as unsettled.
			// A tx hash with a non-revert error is a receipt timeout: this
			// batch's fate is unknown and is left to Layer 2 (Unresolved).
			// A reverted receipt or a send failure is final.
			inFlight := c.Service.IsSPML() && txHash != (common.Hash{}) && !errors.Is(err, providercontract.ErrTxReverted)
			for j := i; j < len(settlements); j++ {
				result.Results[settlements[j].User] = &providercontract.SettlementResult{
					User:            settlements[j].User,
					Status:          uint8(SettlementPartial),
					UnsettledAmount: settlements[j].TotalFee,
				}
				if inFlight && j < end {
					result.Unresolved[settlements[j].User] = true
				}
			}
			batchErr = errors.Wrapf(err, "settlement batch %d-%d failed", i, end-1)
			break // Stop sending more batches, but return results so far
		}

		for _, r := range batchResults {
			rCopy := r
			result.Results[r.User] = &rCopy
		}
	}

	return result, batchErr
}

// getUserRequestsForAddress gets all unprocessed requests for a specific user
func (c *Ctrl) getUserRequestsForAddress(userAddress string) (*UserRequests, error) {
	// Query database for all unprocessed requests for this user
	reqs, _, err := c.db.ListRequest(model.RequestListOptions{
		Processed:      false,
		IncludeSkipped: true, // Include skipped requests for permanent failures
		Sort:           model.PtrOf("created_at ASC"),
	})
	if err != nil {
		return nil, errors.Wrap(err, "list requests for user")
	}

	// Filter for this specific user and calculate total fee
	var userRequests []*model.Request
	totalFee := big.NewInt(0)

	for _, req := range reqs {
		if req.UserAddress == userAddress {
			reqCopy := req
			userRequests = append(userRequests, &reqCopy)

			fee, err := util.ConvertToBigInt(req.Fee)
			if err != nil {
				c.logger.Infof("Error parsing fee for request %s: %v", req.RequestHash, err)
				continue
			}
			totalFee.Add(totalFee, fee)
		}
	}

	if len(userRequests) == 0 {
		return nil, nil
	}

	return &UserRequests{
		Requests: userRequests,
		TotalFee: totalFee,
	}, nil
}

// Other required methods (from original file)

func (c *Ctrl) hashUserRequests(requests []*model.Request) [32]byte {
	var requestData []byte
	for _, req := range requests {
		requestData = append(requestData, []byte(req.RequestHash)...)
		requestData = append(requestData, []byte(req.UserAddress)...)
		requestData = append(requestData, []byte(req.Fee)...)
		requestData = append(requestData, []byte(req.InputFee)...)
		requestData = append(requestData, []byte(req.OutputFee)...)
	}
	return crypto.Keccak256Hash(requestData)
}

func (c *Ctrl) isPermanentFailure(status SettlementStatus) bool {
	return status == SettlementNoSigner
}

func (c *Ctrl) markRequestsWithSkipUntil(requestHashes []string, skipDuration time.Duration) error {
	if len(requestHashes) == 0 {
		return nil
	}

	skipUntil := time.Now().Add(skipDuration)
	err := c.db.UpdateRequestsSkipUntil(requestHashes, &skipUntil)
	if err != nil {
		return errors.Wrap(err, "update requests skipUntil")
	}

	c.logger.Infof("Marked %d requests to skip until %v", len(requestHashes), skipUntil)
	return nil
}

// domainSeparator calculates the EIP-712 domain separator
func (c *Ctrl) domainSeparator() (common.Hash, error) {
	chainID, err := c.contract.Contract.Client.Client.ChainID(context.Background())
	if err != nil {
		return common.Hash{}, errors.Wrap(err, "get chain ID")
	}

	// Calculate domain separator: keccak256(abi.encode(DOMAIN_TYPEHASH, keccak256(name), keccak256(version), chainId, verifyingContract))
	domainSep := crypto.Keccak256Hash(
		constant.DomainTypehash.Bytes(),
		crypto.Keccak256([]byte(constant.DomainName)),
		crypto.Keccak256([]byte(constant.DomainVersion)),
		common.LeftPadBytes(chainID.Bytes(), 32),
		common.LeftPadBytes(common.HexToAddress(c.contract.ContractAddress).Bytes(), 32),
	)

	return domainSep, nil
}

// createEIP712Digest creates the EIP-712 digest for a settlement
// Returns: Keccak256(\x19\x01 || domainSeparator || structHash)
func (c *Ctrl) createEIP712Digest(settlement contract.TEESettlementData) ([]byte, error) {
	// Calculate domain separator
	domainSep, err := c.domainSeparator()
	if err != nil {
		return nil, errors.Wrap(err, "calculate domain separator")
	}

	// Calculate struct hash: keccak256(abi.encode(SETTLEMENT_TYPEHASH, requestsHash, nonce, provider, user, totalFee))
	structHash := crypto.Keccak256Hash(
		constant.SettlementTypehash.Bytes(),
		settlement.RequestsHash[:],
		common.LeftPadBytes(settlement.Nonce.Bytes(), 32),
		common.LeftPadBytes(settlement.Provider.Bytes(), 32),
		common.LeftPadBytes(settlement.User.Bytes(), 32),
		common.LeftPadBytes(settlement.TotalFee.Bytes(), 32),
	)

	// Calculate EIP-712 digest: keccak256("\x19\x01" || domainSeparator || structHash)
	digest := crypto.Keccak256(
		[]byte("\x19\x01"),
		domainSep.Bytes(),
		structHash.Bytes(),
	)

	return digest, nil
}
