package cmd

import (
	"github.com/olucasandrade/kaptanto/internal/listen"
	"testing"
)

func TestListenSelectionAcrossDeliveries(t *testing.T) {
	u := listenTUI{failedOnly: true, detail: true}
	u.addRecord(listen.DeliveryRecord{ID: "selected"})
	u.addRecord(listen.DeliveryRecord{ID: "next"})
	u.addRecord(listen.DeliveryRecord{ID: "hidden", OK: true})
	if !u.detail || u.records[u.filtered()[u.sel]].ID != "selected" {
		t.Fatal("new delivery moved selection")
	}
	for i := 0; i < 200; i++ {
		u.addRecord(listen.DeliveryRecord{OK: true})
	}
	if u.detail || u.sel != 0 || len(u.filtered()) != 0 {
		t.Fatal("evicted selection retained")
	}
}
