package event

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/contract"
	"github.com/0glabs/0g-serving-broker/inference/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type missingReceiptChain struct {
	minedAt uint64
	mined   *types.Transaction
	sent    *types.Transaction
}

func TestUpgradePartialWithPreviouslyDeletedPaidRow(t *testing.T) {
	// Old primary collected 10 for [6, 6] and deleted the first row.
	survivors := []*model.Request{{RequestHash: "second", Fee: "6"}}
	payment, err := allocateSurvivingRequests(survivors, big.NewInt(2))
	if err != nil || len(payment.Paid) != 0 || payment.PartialHash != "second" || payment.Remaining != "2" {
		t.Fatalf("wrong recovered payment: %+v, err=%v", payment, err)
	}
}

func TestReplacementSubsetMatchesOnlyItsSignedItems(t *testing.T) {
	parsed, err := contract.InferenceServingMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	alice := contract.TEESettlementData{User: common.Address{1}, TotalFee: big.NewInt(5), Nonce: big.NewInt(1)}
	bob := alice
	bob.User = common.Address{2}
	to := common.Address{3}
	batch := func(items ...contract.TEESettlementData) *types.Transaction {
		data, err := parsed.Pack("settleFeesWithTEE", items)
		if err != nil {
			t.Fatal(err)
		}
		return types.NewTx(&types.LegacyTx{To: &to, Data: data})
	}
	original, replacement := batch(alice, bob), batch(alice)
	if !sameSettlementForUser(original, replacement, alice.User) || sameSettlementForUser(original, replacement, bob.User) {
		t.Fatal("replacement must match Alice only")
	}
	alice.Nonce = big.NewInt(2)
	if sameSettlementForUser(original, batch(alice), alice.User) {
		t.Fatal("different signed nonce matched")
	}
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
		{"receipt index lag", original, 300, true, false, false},
		{"repriced same debit", sign(2, 1), 300, true, false, false},
		{"different transaction consumed nonce", sign(2, 2), 300, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &missingReceiptChain{minedAt: 201, mined: tc.mined}
			replaced, err := recoverMissingReceipt(context.Background(), chain, original, 198, tc.safe, chain.SendTransaction)
			if (replaced != nil) != tc.wantReplacement || (err != nil) != tc.wantErr || (chain.sent != nil) != tc.wantSend {
				t.Fatalf("replaced=%v err=%v sent=%v", replaced, err, chain.sent)
			}
			if chain.sent != nil && chain.sent.Hash() != original.Hash() {
				t.Fatal("re-signed instead of retransmitting")
			}
		})
	}
}
