package auronq

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWalletBoundedSelection(t *testing.T) {
	seed, pub, err := GenerateMLDSA87()
	if err != nil {
		t.Fatal(err)
	}
	const network byte = 1
	addr := AddressFromPub(pub, SchemeMLDSA87, network)
	w := &Wallet{File: WalletFile{NetworkByte: network, Scheme: SchemeMLDSA87, Address: addr}, seed: seed, pub: pub}
	defer w.Close()
	_, scheme, kh, err := DecodeAddress(addr)
	if err != nil {
		t.Fatal(err)
	}
	us := make([]UTXORecord, 101)
	for i := range us {
		us[i].OutPoint.Index = uint32(i)
		us[i].UTXO.Out = TxOutput{Value: Coin, Scheme: scheme, KeyHash: kh}
	}
	us[100].UTXO.Out.Value = 101 * Coin
	tx, fee, err := w.BuildTransaction(us, addr, 100*Coin, network)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Inputs) != 1 || tx.Inputs[0].PrevIndex != 100 || us[0].OutPoint.Index != 0 {
		t.Fatal("expected one large input without mutating caller order")
	}
	if len(tx.Outputs) != 2 || tx.Outputs[0].Value != 100*Coin || tx.Outputs[1].Value+fee != Coin || fee != EstimateFee(1, 2) {
		t.Fatal("wrong amount, change or fee")
	}
	tx, _, err = w.BuildTransaction(us[:17], addr, 16*Coin, network)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(tx)
	if err != nil || len(tx.Inputs) != 17 || tx.BaseSize() > MaxTxBytes || len(body) > 2*MaxTxBytes {
		t.Fatalf("boundary transaction: size=%d JSON=%d err=%v", tx.BaseSize(), len(body), err)
	}
	if _, _, err = w.BuildTransaction(us[:18], addr, 17*Coin, network); err == nil || !strings.Contains(err.Error(), "transaction too large") {
		t.Fatalf("expected size error, got %v", err)
	}
	if _, _, err = w.BuildTransaction(us[:1], addr, Coin, network); err == nil || !strings.Contains(err.Error(), "insufficient funds") {
		t.Fatalf("expected insufficient funds including fee, got %v", err)
	}
}
