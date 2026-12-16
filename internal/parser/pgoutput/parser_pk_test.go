package pgoutput

import (
	"testing"

	"github.com/jackc/pglogrepl"
	"github.com/olucasandrade/kaptanto/internal/event"
)

func TestExtractKey_ReplicaIdentityFullUsesCatalogPK(t *testing.T) {
	rel := &pglogrepl.RelationMessageV2{RelationMessage: pglogrepl.RelationMessage{
		RelationID:   1,
		Namespace:    "public",
		RelationName: "orders",
		Columns: []*pglogrepl.RelationMessageColumn{
			{Flags: 1, Name: "id", DataType: 23},
			{Flags: 1, Name: "status", DataType: 25},
			{Flags: 1, Name: "total", DataType: 25},
		},
	}}
	p := New("src", event.NewIDGenerator())
	p.SetPrimaryKeys(map[string][]string{"public.orders": {"id"}})
	cols := []*pglogrepl.TupleDataColumn{
		{DataType: pglogrepl.TupleDataTypeText, Data: []byte("1")},
		{DataType: pglogrepl.TupleDataTypeText, Data: []byte("paid")},
		{DataType: pglogrepl.TupleDataTypeText, Data: []byte("10.00")},
	}
	got := p.extractKey(rel, cols)
	if len(got) != 1 || got["id"] != "1" {
		t.Fatalf("expected key only id=1, got %#v", got)
	}
	// Without catalog PK config fallback uses pgoutput flags (legacy behavior).
	p2 := New("src", event.NewIDGenerator())
	got2 := p2.extractKey(rel, cols)
	if len(got2) != 3 {
		t.Fatalf("expected fallback all flagged cols, got %#v", got2)
	}
}
