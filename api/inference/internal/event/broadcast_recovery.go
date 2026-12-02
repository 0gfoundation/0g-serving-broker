package event

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/0glabs/0g-serving-broker/inference/contract"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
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
	mined := &signed
	if errors.Is(err, ethereum.NotFound) {
		mined, err = recoverMissingReceipt(ctx, client, &signed, row.SubmittedBlock, safe, func(ctx context.Context, tx *types.Transaction) error {
			if blocked, why := r.settlementBlocked(); blocked {
				return fmt.Errorf("settlement broadcast blocked: %s", why)
			}
			return r.contract.Contract.ResubmitSettlement(ctx, tx)
		})
		if err != nil || mined == nil {
			return err
		}
		receipt, err = client.TransactionReceipt(ctx, mined.Hash())
	}
	if err != nil {
		return err
	}
	if receipt.TxHash != mined.Hash() || receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(new(big.Int).SetUint64(safe)) > 0 {
		return nil
	}
	if receipt.Status == types.ReceiptStatusSuccessful {
		results := map[common.Address]settlementEvent{}
		for _, log := range receipt.Logs {
			if log.Address != common.HexToAddress(r.contract.ContractAddress) {
				continue
			}
			result, err := r.contract.Contract.ParseTEESettlementResult(*log)
			if err != nil {
				continue
			}
			if _, ok := results[result.User]; ok {
				return fmt.Errorf("multiple settlement results for %s", result.User)
			}
			results[result.User] = settlementEvent{result.User, result.Status, result.UnsettledAmount, signed.Hash()}
		}
		for _, ps := range pending {
			user := common.HexToAddress(ps.UserAddress)
			evt, ok := results[user]
			if ok {
				if !sameSettlementForUser(&signed, mined, user) {
					disjoint, err := r.db.DisjointSettlementRequests(mined.Hash().Hex(), ps)
					if err != nil {
						return err
					}
					if !disjoint {
						r.logger.Errorf("retaining ambiguous replacement for %s, pending %d", user, ps.ID)
						continue
					}
					evt = settlementEvent{User: user, Status: 2, TxHash: signed.Hash()}
				}
			} else {
				if sameSettlementForUser(&signed, mined, user) {
					r.logger.Errorf("missing expected settlement event for %s, pending %d", user, ps.ID)
					continue
				}
				evt = settlementEvent{User: user, Status: 2, TxHash: signed.Hash()}
			}
			if err := r.processEvent(evt); err != nil {
				return err
			}
		}
		return r.db.DeleteFinishedBroadcast(row.TxHash)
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
}

func recoverMissingReceipt(ctx context.Context, client recoveryChain, signed *types.Transaction, submitted, safe uint64, resend func(context.Context, *types.Transaction) error) (*types.Transaction, error) {
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), signed)
	if err != nil {
		return nil, err
	}
	nonce, err := client.NonceAt(ctx, sender, new(big.Int).SetUint64(safe))
	if err != nil {
		return nil, err
	}
	if nonce <= signed.Nonce() {
		// A lost reply, dropped mempool entry or crash before the first
		// send are indistinguishable. Preserve the nonce and payment intent.
		return nil, resend(ctx, signed)
	}
	// Find the canonical tx which consumed this nonce. A missing receipt
	// alone is insufficient proof of replacement (e.g. indexing lag).
	lo, hi := submitted, safe
	// Usually the consumer of this nonce was mined after preparation. If a
	// competing transaction won earlier, expand backwards from that point.
	for step := uint64(1); lo > 0; step *= 2 {
		n, err := client.NonceAt(ctx, sender, new(big.Int).SetUint64(lo))
		if err != nil {
			return nil, err
		}
		if n <= signed.Nonce() {
			break
		}
		hi = lo
		if step >= lo {
			lo = 0
		} else {
			lo -= step
		}
	}
	for lo < hi {
		mid := lo + (hi-lo)/2
		n, err := client.NonceAt(ctx, sender, new(big.Int).SetUint64(mid))
		if err != nil {
			return nil, err
		}
		if n <= signed.Nonce() {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	block, err := client.BlockByNumber(ctx, new(big.Int).SetUint64(lo))
	if err != nil {
		return nil, err
	}
	for _, tx := range block.Transactions() {
		if tx.Nonce() != signed.Nonce() {
			continue
		}
		from, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), tx)
		if err == nil && from == sender {
			return tx, nil
		}
	}
	return nil, fmt.Errorf("confirmed nonce consumed but transaction unavailable")
}

func sameSettlementForUser(original, mined *types.Transaction, user common.Address) bool {
	if original.Hash() == mined.Hash() {
		return true
	}
	if original.To() == nil || mined.To() == nil || *original.To() != *mined.To() {
		return false
	}
	if bytes.Equal(original.Data(), mined.Data()) {
		return true
	}
	a := settlementItem(original, user)
	b := settlementItem(mined, user)
	return a != nil && b != nil && a.Nonce.Cmp(b.Nonce) == 0 && a.TotalFee.Cmp(b.TotalFee) == 0 && a.RequestsHash == b.RequestsHash && a.Provider == b.Provider
}

func settlementItem(tx *types.Transaction, user common.Address) *contract.TEESettlementData {
	parsed, err := contract.InferenceServingMetaData.GetAbi()
	if err != nil {
		return nil
	}
	method := parsed.Methods["settleFeesWithTEE"]
	data := tx.Data()
	if !bytes.HasPrefix(data, method.ID) {
		return nil
	}
	args, err := method.Inputs.Unpack(data[len(method.ID):])
	if err != nil {
		return nil
	}
	items := *abi.ConvertType(args[0], new([]contract.TEESettlementData)).(*[]contract.TEESettlementData)
	for i := range items {
		if items[i].User == user {
			return &items[i]
		}
	}
	return nil
}
