package event

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type missingReceiptChain struct {
	minedAt uint64
	mined   *types.Transaction
	sent    *types.Transaction
}

func (c *missingReceiptChain) NonceAt(_ context.Context, _ common.Address, height *big.Int) (uint64, error) {
	if c.mined != nil && height.Uint64() >= c.minedAt {
		return c.mined.Nonce() + 1, nil
	}
	return 0, nil
}

func (c *missingReceiptChain) BlockByNumber(_ context.Context, height *big.Int) (*types.Block, error) {
	if height.Uint64() != c.minedAt {
		return nil, errors.New("wrong replacement block")
	}
	return types.NewBlockWithHeader(&types.Header{Number: height}).WithBody(types.Body{Transactions: []*types.Transaction{c.mined}}), nil
}

func (c *missingReceiptChain) SendTransaction(_ context.Context, tx *types.Transaction) error {
	c.sent = tx
	return nil
}

func TestMissingReceiptRecovery(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.Address{1}
	sign := func(price int64, data byte) *types.Transaction {
		tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(42)), &types.LegacyTx{To: &to, Nonce: 7, GasPrice: big.NewInt(price), Data: []byte{data}})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	original := sign(1, 1)
	for _, tc := range []struct {
		name                               string
		mined                              *types.Transaction
		safe                               uint64
		wantReplacement, wantSend, wantErr bool
	}{
		{"lost send response", nil, 300, false, true, false},
		{"mined beyond safe height", original, 200, false, true, false},
		{"receipt index lag", original, 300, false, false, true},
		{"repriced same debit", sign(2, 1), 300, false, false, true},
		{"different transaction consumed nonce", sign(2, 2), 300, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &missingReceiptChain{minedAt: 201, mined: tc.mined}
			replaced, err := recoverMissingReceipt(context.Background(), chain, original, tc.safe)
			if replaced != tc.wantReplacement || (err != nil) != tc.wantErr || (chain.sent != nil) != tc.wantSend {
				t.Fatalf("replaced=%v err=%v sent=%v", replaced, err, chain.sent)
			}
			if chain.sent != nil && chain.sent.Hash() != original.Hash() {
				t.Fatal("re-signed instead of retransmitting")
			}
		})
	}
}
