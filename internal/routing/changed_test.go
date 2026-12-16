package routing

import (
	"encoding/json"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/event"
)

func TestMatch_ChangedColumns(t *testing.T) {
	m, err := Compile(MatchConfig{Tables: []string{"public.orders"}, Changed: []string{"status"}})
	if err != nil {
		t.Fatal(err)
	}
	upd := func(before, after string) *event.ChangeEvent {
		return &event.ChangeEvent{
			Operation: event.OpUpdate, Schema: "public", Table: "orders",
			Key:    json.RawMessage(`{"id":1}`),
			Before: json.RawMessage(before), After: json.RawMessage(after),
		}
	}
	if ok, err := m.Match(upd(`{"status":"pending","total":1}`, `{"status":"pending","total":2}`)); err != nil || ok {
		t.Fatalf("unchanged status should not match: ok=%v err=%v", ok, err)
	}
	if ok, err := m.Match(upd(`{"status":"pending","total":1}`, `{"status":"paid","total":1}`)); err != nil || !ok {
		t.Fatalf("changed status should match: ok=%v err=%v", ok, err)
	}
	ins := &event.ChangeEvent{Operation: event.OpInsert, Schema: "public", Table: "orders", Key: json.RawMessage(`{"id":1}`), After: json.RawMessage(`{"status":"new"}`)}
	if ok, err := m.Match(ins); err != nil || !ok {
		t.Fatalf("insert with column should match: ok=%v err=%v", ok, err)
	}
	del := &event.ChangeEvent{Operation: event.OpDelete, Schema: "public", Table: "orders", Key: json.RawMessage(`{"id":1}`), Before: json.RawMessage(`{"status":"x"}`)}
	if ok, err := m.Match(del); err != nil || !ok {
		t.Fatalf("delete with column should match: ok=%v err=%v", ok, err)
	}
	noCol := &event.ChangeEvent{Operation: event.OpInsert, Schema: "public", Table: "orders", Key: json.RawMessage(`{"id":1}`), After: json.RawMessage(`{"total":1}`)}
	if ok, err := m.Match(noCol); err != nil || ok {
		t.Fatalf("missing column should not match: ok=%v err=%v", ok, err)
	}
	if _, err := Compile(MatchConfig{Changed: []string{" "}}); err == nil {
		t.Fatal("expected blank column error")
	}
}
