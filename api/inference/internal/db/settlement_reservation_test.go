//go:build integration

package db

import (
	"errors"
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestReserveSignedSettlementBatch(t *testing.T) {
	d := setupTestDB(t)
	if err := d.db.AutoMigrate(&model.Request{}, &model.PendingSettlement{}, &model.SettlementBroadcast{}); err != nil {
		t.Fatal(err)
	}
	request := model.Request{RequestHash: "first", UserAddress: "alice", Nonce: "1", Fee: "100"}
	if err := d.db.Create(&request).Error; err != nil {
		t.Fatal(err)
	}
	first := model.PendingSettlement{UserAddress: "alice", Nonce: "1", TotalFee: "100", TxHash: "signed", Status: "pending", RequestHashes: `["first"]`}
	missing := model.PendingSettlement{UserAddress: "bob", Nonce: "1", TotalFee: "50", TxHash: "signed", Status: "pending", RequestHashes: `["missing"]`}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first, missing}, model.SettlementBroadcast{TxHash: first.TxHash, Signed: []byte{1}}); err == nil {
		t.Fatal("reserved a batch with a missing request")
	}
	if rec, err := d.FindPendingSettlementByTxHash("signed", "alice"); err != nil || rec != nil {
		t.Fatalf("partial journal survived rollback: %v, %v", rec, err)
	}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}, model.SettlementBroadcast{TxHash: first.TxHash, Signed: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	// This is the lookup reconciliation uses after the sending process dies.
	if stale, err := d.FindStalePendingSettlements(99999); err != nil || len(stale) != 0 {
		t.Fatalf("age alone exposed signed reservations to expiry: %v, %v", stale, err)
	}
	if broadcasts, err := d.StaleBroadcasts(99999); err != nil || len(broadcasts) != 1 || broadcasts[0].TxHash != first.TxHash {
		t.Fatalf("local broadcast not recoverable independently of log scanning: %v, %v", broadcasts, err)
	}
	if rec, err := d.FindPendingSettlementByTxHash("signed", "alice"); err != nil || rec == nil || rec.RequestHashes != first.RequestHashes {
		t.Fatalf("signed batch not recoverable: %v, %v", rec, err)
	}
	first.TxHash = "second"
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}, model.SettlementBroadcast{TxHash: first.TxHash, Signed: []byte{1}}); err == nil {
		t.Fatal("another transaction claimed the same request")
	}
	rec, err := d.FindPendingSettlementByTxHash("signed", "alice")
	if err != nil || rec == nil {
		t.Fatalf("missing pending record: %v", err)
	}
	release := func(tx *DB) error {
		return tx.MarkRequestsSettling([]string{"first"}, false)
	}
	failure := errors.New("interrupted resolution")
	if err := d.ResolvePendingSettlement(rec.ID, "expired", func(tx *DB) error {
		if err := release(tx); err != nil {
			return err
		}
		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("unexpected resolution error: %v", err)
	}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}, model.SettlementBroadcast{TxHash: first.TxHash, Signed: []byte{1}}); err == nil {
		t.Fatal("failed resolution released the original reservation")
	}
	if err := d.ResolvePendingSettlement(rec.ID, "expired", release); err != nil {
		t.Fatal(err)
	}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}, model.SettlementBroadcast{TxHash: first.TxHash, Signed: []byte{1}}); err != nil {
		t.Fatal(err)
	}
	if err := d.ResolvePendingSettlement(rec.ID, "expired", func(*DB) error {
		t.Fatal("replayed expiry can touch a later reservation")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
