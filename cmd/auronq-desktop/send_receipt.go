package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	aq "auronq/internal/auronq"
)

// One Desktop process owns the data directory. O_EXCL additionally refuses
// concurrent claims. Never persist passwords, signed bytes or destinations.
var receiptMu sync.Mutex

func receiptPath(dir, address string) string {
	return filepath.Join(dir, "send-"+aq.Hash512([]byte(address)).String()+".pending")
}

func readReceipt(path string) (string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(b) != 128 {
		return "", errors.New("incomplete payment record; check history, do not resend")
	}
	if _, err := hex.DecodeString(string(b)); err != nil {
		return "", errors.New("invalid payment record; check history, do not resend")
	}
	return string(b), nil
}

func reserveReceipt(path, id string) error {
	receiptMu.Lock()
	defer receiptMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if os.IsExist(err) {
			return errors.New("check previous payment before sending again")
		}
		return err
	}
	_, err = f.WriteString(id)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func acknowledgeReceipt(path, expected string, confirmed bool) error {
	receiptMu.Lock()
	defer receiptMu.Unlock()
	id, err := readReceipt(path)
	if err != nil {
		return err
	}
	if !confirmed || expected == "" || expected != id {
		return errors.New("payment not confirmed or record changed")
	}
	return os.Remove(path)
}

// No submission or signing here. A missing transaction is not evidence of failure.
func (a *App) handleReceipt(w http.ResponseWriter, r *http.Request) {
	var q struct{ Wallet, Ack string }
	if err := readBody(r, &q); err != nil {
		apiError(w, 400, err)
		return
	}
	_, p, err := a.exactWalletPath(q.Wallet)
	if err != nil {
		apiError(w, 400, err)
		return
	}
	b, err := os.ReadFile(p)
	var wf aq.WalletFile
	if err != nil || json.Unmarshal(b, &wf) != nil || wf.Address == "" {
		apiError(w, 400, errors.New("cannot read wallet address"))
		return
	}
	path := receiptPath(a.baseDir, wf.Address)
	id, err := readReceipt(path)
	if err != nil {
		apiError(w, 409, err)
		return
	}
	if id == "" && q.Ack == "" {
		writeJSON(w, map[string]any{"status": "none"})
		return
	}
	a.mu.RLock()
	chain, running := a.chain, a.nodeRun
	a.mu.RUnlock()
	if !running || chain == nil || id == "" {
		apiError(w, 409, errors.New("node unavailable or receipt changed"))
		return
	}
	tx, found, err := chain.ExplorerTransaction(id)
	if err != nil {
		apiError(w, 409, err)
		return
	}
	status := "unknown"
	if found {
		status = tx.Status
	}
	if q.Ack != "" {
		if err := acknowledgeReceipt(path, q.Ack, found && id == q.Ack && tx.TXID == id && tx.Height != nil && status == "confirmed"); err != nil {
			apiError(w, 409, err)
			return
		}
		status = "acknowledged"
	}
	writeJSON(w, map[string]any{"status": status, "txid": id})
}

func pendingError(id string) error {
	return fmt.Errorf("check previous payment; do not resend: %s", id)
}
