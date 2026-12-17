package actionstate

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/olucasandrade/kaptanto/internal/event"
)

func evAt(id byte, key, after string) *event.ChangeEvent {
	var b [16]byte
	b[15] = id
	return &event.ChangeEvent{
		ID:             ulid.ULID(b),
		IdempotencyKey: "k" + string(rune('a'+id)),
		Operation:      event.OpUpdate,
		Schema:         "public",
		Table:          "orders",
		Key:            json.RawMessage(key),
		After:          json.RawMessage(after),
	}
}

func TestSQLite_DebounceCoalesceLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "actions.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pol := Policy{Mode: ModeDebounce, Window: 10 * time.Second, MaxWait: 15 * time.Second}
	ev1 := evAt(1, `{"id":1}`, `{"id":1,"v":1}`)
	dup, coal, err := st.Ingest(ctx, "c1", ev1, nil, 0, 1, pol, now)
	if err != nil || dup || coal {
		t.Fatalf("ingest1 dup=%v coal=%v err=%v", dup, coal, err)
	}
	// duplicate redelivery
	dup, _, err = st.Ingest(ctx, "c1", ev1, nil, 0, 1, pol, now)
	if err != nil || !dup {
		t.Fatalf("expected duplicate, dup=%v err=%v", dup, err)
	}
	// new event at +6s resets due to +16s capped at max-wait +15s
	ev2 := evAt(2, `{"id":1}`, `{"id":1,"v":2}`)
	_, coal, err = st.Ingest(ctx, "c1", ev2, nil, 0, 2, pol, now.Add(6*time.Second))
	if err != nil || !coal {
		t.Fatalf("expected coalesced, coal=%v err=%v", coal, err)
	}
	if rows, _ := st.ClaimDue(ctx, "c1", now.Add(14*time.Second), Lease{Owner: "n1", Epoch: 1, TTL: 30 * time.Second}, 10); len(rows) != 0 {
		t.Fatalf("expected not due before max-wait cap, got %d", len(rows))
	}
	rows, err := st.ClaimDue(ctx, "c1", now.Add(15*time.Second), Lease{Owner: "n1", Epoch: 1, TTL: 30 * time.Second}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("claim: %v rows=%d", err, len(rows))
	}
	p := rows[0]
	decoded, _ := p.Event()
	if string(decoded.After) != `{"id":1,"v":2}` {
		t.Fatalf("expected latest payload, got %s", decoded.After)
	}
	// New event while leased updates payload/seq, old completion must not delete it.
	ev3 := evAt(3, `{"id":1}`, `{"id":1,"v":3}`)
	if _, _, err := st.Ingest(ctx, "c1", ev3, nil, 0, 3, pol, now.Add(16*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := st.Complete(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Count(ctx, "c1"); n != 1 {
		t.Fatalf("expected new pending row to survive stale completion, count=%d", n)
	}
	// Lease still held by n1 until expiry; claim after expiry gets ev3.
	if rowsOther, err := st.ClaimDue(ctx, "c2", now.Add(100*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10); err != nil || len(rowsOther) != 0 {
		t.Fatalf("unrelated consumer should get nothing: err=%v rows=%d", err, len(rowsOther))
	}
	rows, err = st.ClaimDue(ctx, "c1", now.Add(100*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10)
	if err != nil || len(rows) != 1 || rows[0].Seq != 3 {
		t.Fatalf("expected ev3 claimed, err=%v rows=%+v", err, rows)
	}
	// Fail schedules next attempt; release clears lease.
	p2 := rows[0]
	if err := st.Fail(ctx, p2, now.Add(105*time.Second), "boom"); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ClaimDue(ctx, "c1", now.Add(104*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10)
	if len(rows) != 0 {
		t.Fatalf("expected backoff hold, got %d", len(rows))
	}
	rows, _ = st.ClaimDue(ctx, "c1", now.Add(105*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10)
	if len(rows) != 1 || rows[0].Attempts != 1 {
		t.Fatalf("expected retry with attempts=1, rows=%+v", rows)
	}
	p3 := rows[0]
	if err := st.ReleaseLease(ctx, p3); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ClaimDue(ctx, "c1", now.Add(106*time.Second), Lease{Owner: "n3", Epoch: 3, TTL: 30 * time.Second}, 10)
	if len(rows) != 1 {
		t.Fatal("expected row reclaimable after release")
	}
	if err := st.Complete(ctx, rows[0]); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Count(ctx, "c1"); n != 0 {
		t.Fatalf("expected empty, count=%d", n)
	}
	if err := st.PruneReceipts(ctx, now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func TestSQLite_CoalesceFixedWindow(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pol := Policy{Mode: ModeCoalesce, Window: 10 * time.Second}
	if _, _, err := st.Ingest(ctx, "c", evAt(1, `{"id":1}`, `{"v":1}`), nil, 0, 1, pol, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Ingest(ctx, "c", evAt(2, `{"id":1}`, `{"v":2}`), nil, 0, 2, pol, now.Add(9*time.Second)); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ClaimDue(ctx, "c", now.Add(10*time.Second), Lease{Owner: "n", TTL: 30 * time.Second}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("coalesce due should stay at first+window, err=%v len=%d", err, len(rows))
	}
	ev, _ := rows[0].Event()
	if string(ev.After) != `{"v":2}` {
		t.Fatalf("latest payload expected, got %s", ev.After)
	}
}
