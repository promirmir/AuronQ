package auronq

import (
	"strings"
	"testing"
)

func TestDesktopPendingInputSnapshot(t *testing.T) {
	const network byte = 1
	addr := AddressFromPub(make([]byte, MLDSA87PublicKeySize), SchemeMLDSA87, network)
	_, scheme, key, err := DecodeAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	op := OutPoint{TxID: Hash{1}, Index: 3}
	c := &Chain{
		network: &NetworkConfig{NetworkByte: network},
		utxos: map[string]UTXO{
			op.Key(): {Out: TxOutput{Value: Coin, Scheme: scheme, KeyHash: key}},
		},
		mempool: make(map[string]MempoolEntry),
	}
	check := func(blocked bool) {
		t.Helper()
		us, err := c.DesktopPaymentInputs(addr)
		if blocked {
			if err == nil || !strings.Contains(err.Error(), "pending wallet") || len(us) != 0 {
				t.Fatalf("expected pending refusal: %v %v", us, err)
			}
		} else if err != nil || len(us) != 1 || us[0].OutPoint != op {
			t.Fatalf("unexpected snapshot: %v %v", us, err)
		}
	}
	check(false)
	tx := Transaction{Inputs: []TxInput{{PrevTx: op.TxID, PrevIndex: 2}}}
	c.mempool["pending"] = MempoolEntry{Tx: tx}
	check(false)
	tx.Inputs = append(tx.Inputs, TxInput{PrevTx: op.TxID, PrevIndex: op.Index})
	c.mempool["pending"] = MempoolEntry{Tx: tx}
	check(true)
	if us, err := c.UTXOsForAddress(addr, false); err != nil || len(us) != 1 {
		t.Fatal("public UTXO view must remain unchanged")
	}
	delete(c.mempool, "pending")
	check(false)
}
