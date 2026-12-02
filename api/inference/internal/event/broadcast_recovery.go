package event

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

// recoverBroadcasts consults only locally signed transactions; it needs no log
// scan or global cursor. Age triggers an investigation, never a fresh debit.
func (r *ReconciliationProcessor) recoverBroadcasts(ctx context.Context, safe uint64) {
	if safe < r.expiryBlocks {
		return
	}
	rows, err := r.db.StaleBroadcasts(safe - r.expiryBlocks)
	if err != nil {
		r.logger.Errorf("list signed settlement broadcasts: %v", err)
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		lookup, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := r.recoverBroadcast(lookup, row, safe)
		cancel()
		if err != nil {
			r.logger.Errorf("recover signed settlement %s: %v", row.TxHash, err)
		}
	}
}

func (r *ReconciliationProcessor) recoverBroadcast(ctx context.Context, row model.SettlementBroadcast, safe uint64) error {
	pending, err := r.db.PendingForBroadcast(row.TxHash)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return r.db.DeleteFinishedBroadcast(row.TxHash)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(row.Signed); err != nil {
		return err
	}
	if signed.Hash().Hex() != row.TxHash {
		return fmt.Errorf("stored signed transaction does not match journal hash")
	}
	client := r.contract.Contract.Client.Client
	receipt, err := client.TransactionReceipt(ctx, signed.Hash())
	switch {
	case err == nil:
		if receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(new(big.Int).SetUint64(safe)) > 0 {
			return nil // not confirmed yet
		}
		if receipt.Status == types.ReceiptStatusSuccessful {
			for _, log := range receipt.Logs {
				if log.Address != common.HexToAddress(r.contract.ContractAddress) {
					continue
				}
				result, err := r.contract.Contract.ParseTEESettlementResult(*log)
				if err != nil {
					continue
				}
				if err := r.processEvent(settlementEvent{result.User, result.Status, result.UnsettledAmount, signed.Hash()}); err != nil {
					return err
				}
			}
			return r.db.DeleteFinishedBroadcast(row.TxHash)
		}
	case errors.Is(err, ethereum.NotFound):
		replaced, err := recoverMissingReceipt(ctx, client, &signed, safe)
		if err != nil || !replaced {
			return err
		}
	default:
		return err
	}
	// A confirmed revert or a confirmed replacement cannot later debit the
	// user with this signed transaction.
	for _, ps := range pending {
		if err := r.processEvent(settlementEvent{User: common.HexToAddress(ps.UserAddress), Status: 2, TxHash: signed.Hash()}); err != nil {
			return err
		}
	}
	return r.db.DeleteFinishedBroadcast(row.TxHash)
}

type recoveryChain interface {
	NonceAt(context.Context, common.Address, *big.Int) (uint64, error)
	BlockByNumber(context.Context, *big.Int) (*types.Block, error)
	SendTransaction(context.Context, *types.Transaction) error
}

func recoverMissingReceipt(ctx context.Context, client recoveryChain, signed *types.Transaction, safe uint64) (bool, error) {
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), signed)
	if err != nil {
		return false, err
	}
	nonce, err := client.NonceAt(ctx, sender, new(big.Int).SetUint64(safe))
	if err != nil {
		return false, err
	}
	if nonce <= signed.Nonce() {
		// A lost reply, dropped mempool entry or crash before the first
		// send are indistinguishable. Resend identical signed bytes.
		return false, client.SendTransaction(ctx, signed)
	}
	// Find the canonical tx which consumed this nonce. A missing receipt
	// alone is insufficient proof of replacement (e.g. indexing lag).
	lo, hi := uint64(0), safe
	for lo < hi {
		mid := lo + (hi-lo)/2
		n, err := client.NonceAt(ctx, sender, new(big.Int).SetUint64(mid))
		if err != nil {
			return false, err
		}
		if n <= signed.Nonce() {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	block, err := client.BlockByNumber(ctx, new(big.Int).SetUint64(lo))
	if err != nil {
		return false, err
	}
	if !hasReplacement(block.Transactions(), sender, signed) {
		return false, fmt.Errorf("no confirmed replacement found; retaining reservation")
	}
	return true, nil
}

func hasReplacement(txs types.Transactions, sender common.Address, signed *types.Transaction) bool {
	for _, tx := range txs {
		if tx.Nonce() != signed.Nonce() || tx.Hash() == signed.Hash() {
			continue
		}
		from, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), tx)
		if err == nil && from == sender {
			// A manually repriced copy can execute the same debit.
			if tx.To() != nil && signed.To() != nil && *tx.To() == *signed.To() && bytes.Equal(tx.Data(), signed.Data()) {
				return false
			}
			return true
		}
	}
	return false
}
