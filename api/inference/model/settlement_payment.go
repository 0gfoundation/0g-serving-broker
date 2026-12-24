package model

import (
	"fmt"
	"math/big"
)

func (r *Request) OutstandingFee() (*big.Int, error) {
	raw := r.Fee
	if r.SettlementRemaining != nil {
		raw = *r.SettlementRemaining
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok || n.Sign() < 0 {
		return nil, fmt.Errorf("invalid outstanding fee for %s", r.RequestHash)
	}
	return n, nil
}

type SettlementPayment struct {
	Paid        []*Request
	Unpaid      []string
	PartialHash string
	Remaining   string
}

// Allocate a confirmed debit in signed request order. Only the boundary
// request can be partially paid; preserve its original fee separately.
func AllocateSettlement(rows []*Request, debit *big.Int) (SettlementPayment, error) {
	var p SettlementPayment
	if debit.Sign() < 0 {
		return p, fmt.Errorf("negative settlement debit")
	}
	left := new(big.Int).Set(debit)
	for _, r := range rows {
		fee, err := r.OutstandingFee()
		if err != nil {
			return p, err
		}
		if left.Cmp(fee) >= 0 {
			left.Sub(left, fee)
			p.Paid = append(p.Paid, r)
			continue
		}
		p.Unpaid = append(p.Unpaid, r.RequestHash)
		if left.Sign() > 0 {
			p.PartialHash = r.RequestHash
			p.Remaining = new(big.Int).Sub(fee, left).String()
			left.SetInt64(0)
		}
	}
	if left.Sign() != 0 {
		return p, fmt.Errorf("settlement debit exceeds outstanding fees")
	}
	return p, nil
}
