package auronq

import "testing"

func TestStagedPaymentPlan(t *testing.T) {
	us := make([]UTXORecord, 749)
	for i := range us {
		us[i].OutPoint.Index = uint32(i)
		us[i].UTXO.Out.Value = Coin
	}
	for _, tc := range []struct {
		n, merges int
		amount    uint64
	}{
		{17, 0, 17*Coin - EstimateFee(17, 2)},
		{18, 1, 17 * Coin},
		{34, 2, 33 * Coin},
		{749, 46, 748 * Coin},
	} {
		snapshot := append([]UTXORecord(nil), us[:tc.n]...)
		p, err := PlanWalletPayment(snapshot, tc.amount)
		if err != nil || p.Merges != tc.merges {
			t.Fatalf("n=%d: %+v %v", tc.n, p, err)
		}
		want := uint64(tc.merges)*EstimateFee(17, 2) + EstimateFee(tc.n-16*tc.merges, 2)
		if p.Fees != want {
			t.Fatalf("fees %d want %d", p.Fees, want)
		}
		if p.Merges > 0 {
			max, fee, count := MaxWalletSend(snapshot)
			if p.FirstNet != max || p.FirstFee != fee || p.FirstN != count {
				t.Fatal("first step differs from builder limit")
			}
			snapshot = snapshot[count-1:]
			snapshot[0].UTXO.Out.Value = max
			next, err := PlanWalletPayment(snapshot, tc.amount)
			if err != nil || next.Merges+1 != p.Merges || next.Fees+fee != p.Fees {
				t.Fatal("recalculation after confirmation disagrees")
			}
		}
	}
	if _, err := PlanWalletPayment(us, 749*Coin); err == nil {
		t.Fatal("unfunded fees")
	}
	us[1] = us[0]
	if _, err := PlanWalletPayment(us, Coin); err == nil {
		t.Fatal("duplicate input")
	}
}
