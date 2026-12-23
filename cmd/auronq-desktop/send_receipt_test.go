package main

import (
	"os"
	"strings"
	"testing"
)

func TestReceiptRestartAndStaleAck(t *testing.T) {
	dir := t.TempDir()
	path := receiptPath(dir, "synthetic")
	id := strings.Repeat("a", 128)
	other := strings.Repeat("b", 128)
	if err := reserveReceipt(path, id); err != nil {
		t.Fatal(err)
	}
	if got, err := readReceipt(receiptPath(dir, "synthetic")); err != nil || got != id {
		t.Fatal("restart lost pending ID")
	}
	if reserveReceipt(path, other) == nil || acknowledgeReceipt(path, id, false) == nil || acknowledgeReceipt(path, other, true) == nil {
		t.Fatal("duplicate, unknown or mismatched acknowledgement accepted")
	}
	if err := acknowledgeReceipt(path, id, true); err != nil {
		t.Fatal(err)
	}
	if err := reserveReceipt(path, other); err != nil {
		t.Fatal(err)
	}
	if acknowledgeReceipt(path, id, true) == nil {
		t.Fatal("old acknowledgement cleared newer payment")
	}
	if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readReceipt(path); err == nil || reserveReceipt(path, id) == nil {
		t.Fatal("partial record did not fail closed")
	}
}

func TestReceiptConcurrentClaim(t *testing.T) {
	path := receiptPath(t.TempDir(), "synthetic")
	results := make(chan error, 8)
	for i := 0; i < cap(results); i++ {
		go func() { results <- reserveReceipt(path, strings.Repeat("c", 128)) }()
	}
	wins := 0
	for i := 0; i < cap(results); i++ {
		if <-results == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("got %d reservations, want 1", wins)
	}
}
