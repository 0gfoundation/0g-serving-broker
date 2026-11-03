package providercontract

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/0glabs/0g-serving-broker/common/errors"
	"github.com/0glabs/0g-serving-broker/inference/contract"
)

type TEESettlementData struct {
	User         common.Address
	Provider     common.Address
	TotalFee     *big.Int
	RequestsHash [32]byte
	Nonce        *big.Int
	Signature    []byte
}

// ErrTxReverted marks a settlement tx that was mined but reverted (out of
// gas, any revert): nothing moved on chain, so the caller must treat every
// user in the batch as unsettled. A reverted receipt carries no logs, and
// "no failure event" must never be read as success.
var ErrTxReverted = errors.New("settlement transaction reverted")

// receiptError is nil for a successful receipt and wraps ErrTxReverted otherwise.
func receiptError(receipt *types.Receipt) error {
	if receipt.Status == types.ReceiptStatusSuccessful {
		return nil
	}
	return errors.Wrapf(ErrTxReverted, "tx %s status %d in block %d", receipt.TxHash.Hex(), receipt.Status, receipt.BlockNumber)
}

// SettlementResult represents the on-chain result for a single user settlement
type SettlementResult struct {
	User            common.Address
	Status          uint8
	UnsettledAmount *big.Int
}

func (c *ProviderContract) SettleFeesWithTEE(ctx context.Context, settlements []contract.TEESettlementData, record func(context.Context, *types.Transaction) error) (common.Hash, []SettlementResult, error) {
	// Limit submission RPCs independently of the manager's lifetime and the
	// longer receipt wait that follows.
	submitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	opts, err := c.Contract.CreateTransactOptsContext(submitCtx, nil)
	if err != nil {
		return common.Hash{}, nil, err
	}
	opts.Context = submitCtx
	opts.GasLimit = 0 // estimate gas for this batch
	opts.NoSend = true
	tx, err := c.Contract.InferenceServing.SettleFeesWithTEE(opts, settlements)
	if err != nil {
		wrappedErr := WrapContractError(err)
		c.logger.Errorf("[SettleFeesWithTEE] Contract error calling settleFeesWithTEE: %v", wrappedErr)
		return common.Hash{}, nil, errors.Wrap(wrappedErr, "call settleFeesWithTEE")
	}

	if err := record(submitCtx, tx); err != nil {
		return common.Hash{}, nil, errors.Wrap(err, "record signed settlement before broadcast")
	}
	if err := c.Contract.Client.Client.SendTransaction(submitCtx, tx); err != nil {
		// An RPC error does not establish that the node rejected the tx.
		return tx.Hash(), nil, errors.Wrap(err, "broadcast recorded settlement")
	}
	// Wait for transaction receipt
	c.logger.Infof("Settlement transaction submitted with hash: %s", tx.Hash().Hex())
	receipt, err := c.Contract.WaitForReceipt(ctx, tx.Hash())
	if err != nil {
		// WaitForReceipt timed out — but the tx may have been mined.
		// Do one final check with a fresh context.
		freshCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		finalReceipt, finalErr := c.Contract.Client.Client.TransactionReceipt(freshCtx, tx.Hash())
		if finalErr != nil || finalReceipt == nil {
			wrappedErr := WrapContractError(err)
			c.logger.Errorf("[SettleFeesWithTEE] Contract error waiting for receipt: %v", wrappedErr)
			return tx.Hash(), nil, errors.Wrapf(wrappedErr, "wait for receipt (txHash=%s, may still be pending)", tx.Hash().Hex())
		}
		// Tx was actually mined! Use this receipt.
		receipt = finalReceipt
		c.logger.Warnf("Transaction %s was mined despite WaitForReceipt timeout (block %d)",
			tx.Hash().Hex(), receipt.BlockNumber.Uint64())
	}

	if receipt.Status != types.ReceiptStatusSuccessful {
		return tx.Hash(), nil, fmt.Errorf("settlement transaction reverted: %s", tx.Hash())
	}
	// Parse TEESettlementResult events from logs to determine per-user results
	var results []SettlementResult
	expected := make(map[common.Address]bool, len(settlements))
	for _, item := range settlements {
		expected[item.User] = true
	}
	for _, vLog := range receipt.Logs {
		if vLog.Address != common.HexToAddress(c.ContractAddress) {
			continue
		}
		// Try to parse the log as a TEESettlementResult event
		event, err := c.Contract.InferenceServing.ParseTEESettlementResult(*vLog)
		if err != nil {
			// Not a TEESettlementResult event, skip
			continue
		}

		if !expected[event.User] {
			return tx.Hash(), nil, fmt.Errorf("unexpected or duplicate settlement result for %s", event.User)
		}
		delete(expected, event.User)
		if event.Status != 0 {
			results = append(results, SettlementResult{
				User:            event.User,
				Status:          event.Status,
				UnsettledAmount: event.UnsettledAmount,
			})
			c.logger.Infof("Settlement for user %s: status=%d, unsettledAmount=%s",
				event.User.Hex(), event.Status, event.UnsettledAmount.String())
		}
	}
	if len(expected) != 0 {
		return tx.Hash(), nil, fmt.Errorf("missing %d settlement results", len(expected))
	}
	return tx.Hash(), results, nil
}
