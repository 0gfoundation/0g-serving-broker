//go:build integration

package db

import (
	"testing"

	"github.com/0glabs/0g-serving-broker/inference/model"
)

func TestReserveSignedSettlementBatch(t *testing.T) {
	d := setupTestDB(t)
	if err := d.db.AutoMigrate(&model.Request{}, &model.PendingSettlement{}); err != nil {
		t.Fatal(err)
	}
	request := model.Request{RequestHash: "first", UserAddress: "alice", Nonce: "1", Fee: "100"}
	if err := d.db.Create(&request).Error; err != nil {
		t.Fatal(err)
	}
	first := model.PendingSettlement{UserAddress: "alice", Nonce: "1", TotalFee: "100", TxHash: "signed", Status: "pending", RequestHashes: `["first"]`}
	missing := model.PendingSettlement{UserAddress: "bob", Nonce: "1", TotalFee: "50", TxHash: "signed", Status: "pending", RequestHashes: `["missing"]`}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first, missing}); err == nil {
		t.Fatal("reserved a batch with a missing request")
	}
	if rec, err := d.FindPendingSettlementByTxHash("signed", "alice"); err != nil || rec != nil {
		t.Fatalf("partial journal survived rollback: %v, %v", rec, err)
	}
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}); err != nil {
		t.Fatal(err)
	}
	// This is the lookup reconciliation uses after the sending process dies.
	if rec, err := d.FindPendingSettlementByTxHash("signed", "alice"); err != nil || rec == nil || rec.RequestHashes != first.RequestHashes {
		t.Fatalf("signed batch not recoverable: %v, %v", rec, err)
	}
	first.TxHash = "second"
	if err := d.ReserveSettlementBatch([]model.PendingSettlement{first}); err == nil {
		t.Fatal("another transaction claimed the same request")
	}
}
