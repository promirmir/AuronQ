package auronq

import (
	"errors"
	"sort"
)

// PaymentPlan is a quote, never an authorization. Each self-payment must
// confirm before obtaining a fresh snapshot. Only the final payment pays To.
type PaymentPlan struct {
	Merges   int
	Fees     uint64
	FirstNet uint64
	FirstFee uint64
	FirstN   int
}

func PlanWalletPayment(us []UTXORecord, amount uint64) (PaymentPlan, error) {
	var plan PaymentPlan
	if amount == 0 || amount > MaxSupplyAtoms {
		return plan, errors.New("invalid payment amount")
	}
	values := make([]uint64, len(us))
	seen := make(map[OutPoint]bool, len(us))
	var total uint64
	for i, u := range us {
		v := u.UTXO.Out.Value
		if seen[u.OutPoint] || v == 0 || v > MaxSupplyAtoms-total {
			return plan, errors.New("invalid or duplicate wallet input")
		}
		seen[u.OutPoint] = true
		total += v
		values[i] = v
	}
	sort.Slice(values, func(i, j int) bool { return values[i] > values[j] })
	fees := []uint64{0}
	for n := 1; n <= len(values) && walletSignedSize(n, 2) <= MaxTxBytes; n++ {
		fees = append(fees, EstimateFee(n, 2))
	}
	// A profitable merged output is at least as large as the largest
	// remaining input. Keep it as a carry rather than sorting each round.
	var carry uint64
	for {
		var sum, best uint64
		k := 0
		offset := 0
		if carry != 0 {
			offset = 1
		}
		for n := 1; n < len(fees) && n <= len(values)+offset; n++ {
			if n == 1 && offset == 1 {
				sum = carry
			} else {
				sum += values[n-1-offset]
			}
			if sum <= fees[n] {
				continue
			}
			net := sum - fees[n]
			if net >= amount {
				plan.Fees += fees[n]
				return plan, nil
			}
			if net > best {
				best, k = net, n
			}
		}
		if k < 2 || best <= carry || (offset == 0 && best <= values[0]) {
			return PaymentPlan{}, errors.New("insufficient spendable funds after fees")
		}
		if plan.Merges == 0 {
			plan.FirstNet, plan.FirstFee, plan.FirstN = best, fees[k], k
		}
		plan.Merges++
		plan.Fees += fees[k]
		values = values[k-offset:]
		carry = best
	}
}
