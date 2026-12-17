package actionstate

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestPostgresStore_ClusterLifecycle(t *testing.T) {
	dsn := os.Getenv("KAPTANTO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("KAPTANTO_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	st, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	// Isolate consumer id per run.
	cid := "test-" + time.Now().Format("150405.000000000")
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pol := Policy{Mode: ModeDebounce, Window: 10 * time.Second, MaxWait: 15 * time.Second}
	ev1 := evAt(1, `{"id":1}`, `{"v":1}`)
	if dup, coal, err := st.Ingest(ctx, cid, ev1, nil, 0, 1, pol, now); err != nil || dup || coal {
		t.Fatalf("ingest1: dup=%v coal=%v err=%v", dup, coal, err)
	}
	if dup, _, err := st.Ingest(ctx, cid, ev1, nil, 0, 1, pol, now); err != nil || !dup {
		t.Fatalf("dup: %v %v", dup, err)
	}
	ev2 := evAt(2, `{"id":1}`, `{"v":2}`)
	if _, coal, err := st.Ingest(ctx, cid, ev2, nil, 0, 2, pol, now.Add(6*time.Second)); err != nil || !coal {
		t.Fatalf("coalesce: %v %v", coal, err)
	}
	// Second store instance simulates another node racing on claims.
	st2, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	if rows, _ := st.ClaimDue(ctx, cid, now.Add(15*time.Second), Lease{Owner: "n1", Epoch: 1, TTL: 30 * time.Second}, 10); len(rows) != 1 {
		t.Fatalf("expected 1 claimed row, got %d", len(rows))
	}
	if rows, _ := st2.ClaimDue(ctx, cid, now.Add(15*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10); len(rows) != 0 {
		t.Fatalf("expected lease to block second node, got %d", len(rows))
	}
	rows, err := st2.ClaimDue(ctx, cid, now.Add(50*time.Second), Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10)
	if err != nil || len(rows) != 1 || rows[0].Seq != 2 {
		t.Fatalf("expected take-over after lease expiry, err=%v rows=%+v", err, rows)
	}
	p := rows[0]
	// Ownership loss releases lease without dispatch; old node can't complete after new claim.
	if err := st2.ReleaseLease(ctx, p); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.ClaimDue(ctx, cid, now.Add(51*time.Second), Lease{Owner: "n1", Epoch: 3, TTL: 30 * time.Second}, 10)
	if len(rows) != 1 {
		t.Fatal("expected reclaim after release")
	}
	if err := st2.Complete(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Count(ctx, cid); n != 1 {
		t.Fatalf("stale Complete should leave newer lease pending, count=%d", n)
	}
	if err := st.Complete(ctx, rows[0]); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Count(ctx, cid); n != 0 {
		t.Fatalf("count=%d", n)
	}
}
