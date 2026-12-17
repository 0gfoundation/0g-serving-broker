package ctrl

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestSettlementEligibilityIncludesEntireWalletBacklog(t *testing.T) {
	rows := make([]model.Request, 10000)
	for i := range rows {
		rows[i] = model.Request{UserAddress: "alice", Fee: "400000000000"}
	}
	wallet := (&Ctrl{}).groupRequestsByUser(rows)[common.HexToAddress("alice")]
	if wallet.TotalFee.String() != "4000000000000000" || len(wallet.Requests) != len(rows) {
		t.Fatalf("selected %d rows with fee %s", len(wallet.Requests), wallet.TotalFee)
	}
}
