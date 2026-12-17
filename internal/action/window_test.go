package action

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/olucasandrade/kaptanto/internal/actionstate"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
)

type fakeInner struct {
	got   []string
	fail  func(attempt int) error
	calls int
}

func (f *fakeInner) ID() string { return "action:test:x" }
func (f *fakeInner) Deliver(_ context.Context, e eventlog.LogEntry) error {
	f.calls++
	if f.fail != nil {
		if err := f.fail(f.calls); err != nil {
			return err
		}
	}
	f.got = append(f.got, string(e.Event.After))
	return nil
}

func mkEntry(id byte, seq uint64, after string) eventlog.LogEntry {
	var b [16]byte
	b[15] = id
	ev := &event.ChangeEvent{
		ID:             ulid.ULID(b),
		IdempotencyKey: "k" + string(rune('a'+id)),
		Timestamp:      time.Now().UTC(),
		Operation:      event.OpUpdate,
		Schema:         "public",
		Table:          "orders",
		Key:            json.RawMessage(`{"id":1}`),
		Before:         json.RawMessage(`{"id":1,"status":"pending"}`),
		After:          json.RawMessage(after),
	}
	raw, _ := json.Marshal(ev)
	return eventlog.LogEntry{Seq: seq, PartitionID: 0, Event: ev, Raw: raw}
}

func TestParseWindowPolicy(t *testing.T) {
	if _, err := parseWindowPolicy(&config.ActionConfig{Name: "a", Debounce: "5s", Coalesce: "5s"}); err == nil {
		t.Fatal("expected mutual exclusion error")
	}
	if _, err := parseWindowPolicy(&config.ActionConfig{Name: "a", MaxWait: "5s"}); err == nil {
		t.Fatal("expected max-wait requires debounce")
	}
	if _, err := parseWindowPolicy(&config.ActionConfig{Name: "a", Coalesce: "5s", MaxWait: "5s"}); err == nil {
		t.Fatal("expected max-wait rejected with coalesce")
	}
	p, err := parseWindowPolicy(&config.ActionConfig{Name: "a", Debounce: "5s", MaxWait: "10s"})
	if err != nil || p.Mode != actionstate.ModeDebounce || p.Window != 5*time.Second || p.MaxWait != 10*time.Second {
		t.Fatalf("unexpected policy: %+v err=%v", p, err)
	}
}

func TestWindowConsumer_DebounceLatestAndDLO(t *testing.T) {
	dir := t.TempDir()
	st, err := actionstate.OpenSQLite(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	dstore, err := dlq.Open(filepath.Join(dir, "dlq.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dstore.Close() }()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	inner := &fakeInner{}
	opts := RuntimeOptions{Metrics: observability.NewKaptantoMetrics(), DLQ: dstore, NodeID: "n1", LeaseTTL: 30 * time.Second, Now: clock}
	w := newWindowConsumer("action:test:x", inner, actionstate.Policy{Mode: actionstate.ModeDebounce, Window: 10 * time.Second}, st, opts)
	ctx := context.Background()
	if err := w.Deliver(ctx, mkEntry(1, 1, `{"id":1,"status":"pending"}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * time.Second)
	if err := w.Deliver(ctx, mkEntry(2, 2, `{"id":1,"status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(9 * time.Second) // t=15, debounce reset due=16 -> not due
	w.tick(ctx)
	if len(inner.got) != 0 {
		t.Fatalf("expected no delivery before reset due, got %v", inner.got)
	}
	now = now.Add(1 * time.Second) // t=16 due
	w.tick(ctx)
	if len(inner.got) != 1 || inner.got[0] != `{"id":1,"status":"paid"}` {
		t.Fatalf("expected latest paid event, got %v", inner.got)
	}
	// Permanent failure goes to DLQ and removes pending row.
	inner.fail = func(int) error { return &router.PermanentError{Cause: "bad"} }
	if err := w.Deliver(ctx, mkEntry(3, 3, `{"id":1,"status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	w.tick(ctx)
	entries, err := dstore.List(ctx, dlq.Filter{})
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 DLQ entry, err=%v entries=%d", err, len(entries))
	}
	if entries[0].ConsumerID != "action:test:x" || entries[0].Table != "public.orders" {
		t.Fatalf("unexpected DLQ entry: %+v", entries[0])
	}
	if n, _ := st.Count(ctx, "action:test:x"); n != 0 {
		t.Fatalf("pending row should be removed after DLQ, count=%d", n)
	}
}

func TestWindowConsumer_TransientRetry(t *testing.T) {
	dir := t.TempDir()
	st, err := actionstate.OpenSQLite(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	inner := &fakeInner{}
	inner.fail = func(attempt int) error {
		if attempt == 1 {
			return context.DeadlineExceeded
		}
		return nil
	}
	opts := RuntimeOptions{
		Now:         func() time.Time { return now },
		MaxAttempts: 3,
		Backoff:     func(int) time.Duration { return 5 * time.Second },
		LeaseTTL:    30 * time.Second,
		NodeID:      "n1",
	}
	w := newWindowConsumer("action:test:x", inner, actionstate.Policy{Mode: actionstate.ModeCoalesce, Window: time.Second}, st, opts)
	ctx := context.Background()
	if err := w.Deliver(ctx, mkEntry(1, 1, `{"id":1,"status":"paid"}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	w.tick(ctx)
	if len(inner.got) != 0 {
		t.Fatal("expected transient failure first")
	}
	// Still in backoff at +4s.
	now = now.Add(4 * time.Second)
	w.tick(ctx)
	if inner.calls != 1 {
		t.Fatalf("expected no retry during backoff, calls=%d", inner.calls)
	}
	now = now.Add(2 * time.Second)
	w.tick(ctx)
	if len(inner.got) != 1 {
		t.Fatalf("expected delivery after backoff, got %v", inner.got)
	}
}

type winFakeType struct{}

func (winFakeType) Name() string { return "win-hook" }
func (winFakeType) ParamSpec() map[string]ParamSpec {
	return map[string]ParamSpec{"webhook-url": {Required: true, Secret: true}}
}
func (winFakeType) PinsBatch() bool               { return false }
func (winFakeType) ComputedAuthHeaders() []string { return nil }
func (winFakeType) Build(p ResolvedParams) (config.WebhookSinkConfig, config.TransformConfig, error) {
	return config.WebhookSinkConfig{URL: p["webhook-url"], Method: "POST"}, config.TransformConfig{}, nil
}

func TestBuildConsumersWithOptions_WindowValidation(t *testing.T) {
	reg := NewRegistry()
	reg.Register(winFakeType{})
	t.Setenv("TEST_URL", "https://example.com/hook")
	cfg := &config.Config{
		Actions: []config.ActionConfig{{
			Name: "a1", Type: "win-hook",
			Params:   map[string]string{"webhook-url": "${TEST_URL}"},
			Debounce: "2s", Coalesce: "2s",
		}},
	}
	_, err := BuildConsumersWithOptions(cfg, RuntimeOptions{Metrics: observability.NewKaptantoMetrics(), Registry: reg})
	if err == nil {
		t.Fatal("expected validation error for debounce+coalesce")
	}
	// changed matcher accepted
	cfg.Actions[0].Coalesce = ""
	cfg.Actions[0].Match.Changed = []string{"status"}
	st, err := actionstate.OpenSQLite(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	cs, err := BuildConsumersWithOptions(cfg, RuntimeOptions{Metrics: observability.NewKaptantoMetrics(), Registry: reg, PendingStore: st})
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 {
		t.Fatalf("expected one consumer")
	}
	if _, ok := cs[0].(Starter); !ok {
		t.Fatal("expected matchConsumer to implement Starter")
	}
}

func TestWindowConsumer_OwnershipLossReleasesWithoutDispatch(t *testing.T) {
	st, err := actionstate.OpenSQLite(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	inner := &fakeInner{}
	opts := RuntimeOptions{
		Now: func() time.Time { return now }, NodeID: "n1", LeaseTTL: 30 * time.Second,
		IsPartitionOwned: func(uint32) bool { return false },
	}
	w := newWindowConsumer("action:test:x", inner, actionstate.Policy{Mode: actionstate.ModeCoalesce, Window: time.Second}, st, opts)
	ctx := context.Background()
	if err := w.Deliver(ctx, mkEntry(1, 1, `{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	w.tick(ctx)
	if inner.calls != 0 {
		t.Fatalf("expected no dispatch after losing ownership, calls=%d", inner.calls)
	}
	rows, err := st.ClaimDue(ctx, "action:test:x", now.Add(time.Hour), actionstate.Lease{Owner: "n2", Epoch: 2, TTL: 30 * time.Second}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected released row to be claimable by new owner, err=%v rows=%d", err, len(rows))
	}
}
