package ctrl

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/0glabs/0g-serving-broker/inference/contract"
	"github.com/0glabs/0g-serving-broker/inference/model"
)

// With SPML payout on, minSettlementFee does not defer the remainder of a partly
// paid request: the node's share waits for it. Every other small fee is still
// deferred, including another user's in the same batch, and with payout off so is
// a remainder.
func TestMinSettlementFeeDoesNotDeferARemainderUnderSPMLPayout(t *testing.T) {
	user, other := common.HexToAddress("0x1"), common.HexToAddress("0x2")
	for _, tc := range []struct {
		name               string
		payout, partlyPaid bool
		kept               bool
	}{
		{"remainder", true, true, true},
		{"small new fee", true, false, false},
		{"remainder, payout off", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Ctrl{logger: testLogger(), minSettlementFee: big.NewInt(4000), spmlPayoutEnabled: tc.payout}
			req := &model.Request{RequestHash: "a", Fee: "5000"}
			if tc.partlyPaid {
				req.SettlementRemaining = model.PtrOf("500")
			}
			mine := contract.TEESettlementData{User: user, TotalFee: big.NewInt(500)}
			theirs := contract.TEESettlementData{User: other, TotalFee: big.NewInt(500)}
			batch := &SettlementBatch{
				ExecutableItems: []contract.TEESettlementData{mine, theirs},
				Outcomes: []*SettlementOutcome{
					{User: user, AdjustedRequest: &mine, SettledRequests: []*model.Request{req}},
					{User: other, AdjustedRequest: &theirs, SettledRequests: []*model.Request{{RequestHash: "b", Fee: "500"}}},
				},
			}
			if deferred := c.filterByGasProfitability(batch); deferred == tc.kept {
				t.Fatalf("whole batch deferred = %v, want %v", deferred, !tc.kept)
			}
			if tc.kept && (len(batch.ExecutableItems) != 1 || batch.ExecutableItems[0].User != user || batch.Outcomes[0].AdjustedRequest == nil || batch.Outcomes[1].AdjustedRequest != nil) {
				t.Fatalf("items %+v, want only the remainder's user", batch.ExecutableItems)
			}
		})
	}
}
