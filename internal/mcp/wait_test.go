package mcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/router"
)

type waitFakeLog struct{}

func (waitFakeLog) Append(*event.ChangeEvent) (uint64, error)          { return 1, nil }
func (waitFakeLog) AppendBatch([]*event.ChangeEvent) ([]uint64, error) { return nil, nil }
func (waitFakeLog) ReadPartition(context.Context, uint32, uint64, int) ([]eventlog.LogEntry, error) {
	return nil, nil
}
func (waitFakeLog) Close() error { return nil }

func newWaitTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("TEST_MCP_KEY_1", "secret-1")
	t.Setenv("TEST_MCP_KEY_2", "secret-2")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(Options{
		Config: config.MCPConfig{
			Enabled: true,
			APIKeys: []config.MCPAPIKey{
				{Name: "k1", Key: "${TEST_MCP_KEY_1}", Tables: []string{"*"}},
				{Name: "k2", Key: "${TEST_MCP_KEY_2}", Tables: []string{"*"}},
			},
		},
		DataDir: t.TempDir(),
		Auditor: NewAuditorWriter(io.Discard, log),
		Logger:  log,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.SetRouter(router.NewRouter(waitFakeLog{}, 8, nil))
	return s
}

func waitTestEvent() (eventlog.LogEntry, *event.ChangeEvent) {
	ev := &event.ChangeEvent{
		ID:             ulid.Make(),
		IdempotencyKey: "src:public.orders:1:insert:lsn",
		Timestamp:      time.Now().UTC(),
		Operation:      event.OpInsert,
		Schema:         "public",
		Table:          "orders",
		Key:            json.RawMessage(`{"id":1}`),
		After:          json.RawMessage(`{"id":1,"status":"paid"}`),
	}
	raw, _ := json.Marshal(ev)
	return eventlog.LogEntry{Seq: 1, PartitionID: 0, Event: ev, Raw: raw}, ev
}

func TestWaitForChange_ReceivesAndTimeout(t *testing.T) {
	s := newWaitTestServer(t)
	key := s.Keys()[0]
	ctx := context.Background()
	subOut, _, outcome, err := s.subscribeToChanges(key, "sess1", subscribeInput{Tables: []string{"public.orders"}})
	if err != nil || outcome != OutcomeOK {
		t.Fatalf("subscribe: %v outcome=%s", err, outcome)
	}
	s.subsMu.RLock()
	sub := s.subs[subOut.SubscriptionID]
	s.subsMu.RUnlock()
	if sub == nil {
		t.Fatal("subscription missing")
	}
	// Timeout path.
	out, _, outcome, err := s.waitForChange(ctx, key, "sess1", waitForChangeInput{
		SubscriptionID: subOut.SubscriptionID, TimeoutMS: 25,
	})
	if err != nil || !out.TimedOut || len(out.Events) != 0 || outcome != OutcomeTimeout {
		t.Fatalf("expected timeout: out=%+v outcome=%s err=%v", out, outcome, err)
	}
	// Event path.
	type res struct {
		out     waitForChangeOutput
		outcome string
		err     error
	}
	ch := make(chan res, 1)
	go func() {
		o, _, oc, e := s.waitForChange(ctx, key, "sess1", waitForChangeInput{
			SubscriptionID: subOut.SubscriptionID, TimeoutMS: 2000, MaxEvents: 5,
		})
		ch <- res{o, oc, e}
	}()
	time.Sleep(30 * time.Millisecond)
	entry, ev := waitTestEvent()
	if err := sub.Deliver(ctx, entry); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-ch:
		if r.err != nil || r.outcome != OutcomeOK || len(r.out.Events) != 1 || r.out.TimedOut {
			t.Fatalf("unexpected wait result: %+v outcome=%s err=%v", r.out, r.outcome, r.err)
		}
		if r.out.Events[0]["id"] != ev.ID.String() {
			t.Fatalf("unexpected event: %+v", r.out.Events[0])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wait did not return")
	}
}

func TestWaitForChange_ForeignDeniedConcurrentRejected(t *testing.T) {
	s := newWaitTestServer(t)
	key1 := s.Keys()[0]
	key2 := s.Keys()[1]
	ctx := context.Background()
	subOut, _, _, err := s.subscribeToChanges(key1, "sess1", subscribeInput{Tables: []string{"public.orders"}})
	if err != nil {
		t.Fatal(err)
	}
	// Foreign key gets not-found denial.
	_, _, outcome, err := s.waitForChange(ctx, key2, "sess2", waitForChangeInput{SubscriptionID: subOut.SubscriptionID, TimeoutMS: 10})
	if err == nil || outcome != OutcomeDenied || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected denied not found, outcome=%s err=%v", outcome, err)
	}
	// Start one active wait; a second concurrent wait must error.
	done := make(chan struct{})
	go func() {
		_, _, _, _ = s.waitForChange(ctx, key1, "sess1", waitForChangeInput{SubscriptionID: subOut.SubscriptionID, TimeoutMS: 200})
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	_, _, _, err = s.waitForChange(ctx, key1, "sess1", waitForChangeInput{SubscriptionID: subOut.SubscriptionID, TimeoutMS: 20})
	if err == nil || !strings.Contains(err.Error(), "already active") {
		t.Fatalf("expected concurrent wait error, got %v", err)
	}
	<-done
}

func TestWaitForChange_AutoCreatesReusableSubscription(t *testing.T) {
	s := newWaitTestServer(t)
	key := s.Keys()[0]
	ctx := context.Background()
	out, _, _, err := s.waitForChange(ctx, key, "sessA", waitForChangeInput{Tables: []string{"public.orders"}, TimeoutMS: 10})
	if err != nil {
		t.Fatal(err)
	}
	if out.SubscriptionID == "" || !out.TimedOut {
		t.Fatalf("expected subscription id and timeout: %+v", out)
	}
	out2, _, _, err := s.waitForChange(ctx, key, "sessA", waitForChangeInput{Tables: []string{"public.orders"}, TimeoutMS: 10})
	if err != nil {
		t.Fatal(err)
	}
	if out2.SubscriptionID != out.SubscriptionID {
		t.Fatalf("expected filter subscription reuse: %s != %s", out2.SubscriptionID, out.SubscriptionID)
	}
	// Cancel path returns ctx error and frees waiter.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, _, _, err = s.waitForChange(cctx, key, "sessA", waitForChangeInput{SubscriptionID: out.SubscriptionID, TimeoutMS: 1000})
	if err == nil {
		t.Fatal("expected context error")
	}
	_ = filepath.Join
}
