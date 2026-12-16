package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/olucasandrade/kaptanto/internal/actionstate"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
)

// RuntimeOptions configures pipeline-level runtime dependencies for actions.
type RuntimeOptions struct {
	Metrics          *observability.KaptantoMetrics
	Registry         *Registry
	PendingStore     actionstate.Store
	DLQ              dlq.Store
	NodeID           string
	LeaseEpoch       int64
	LeaseTTL         time.Duration
	TickInterval     time.Duration
	MaxAttempts      int
	Backoff          func(attempt int) time.Duration
	Now              func() time.Time
	IsPartitionOwned func(partition uint32) bool
	Logger           *slog.Logger
}

// Starter is implemented by action consumers that need a background scheduler.
type Starter interface {
	Start(ctx context.Context) error
}

func parseWindowPolicy(a *config.ActionConfig) (*actionstate.Policy, error) {
	deb := strings.TrimSpace(a.Debounce)
	coa := strings.TrimSpace(a.Coalesce)
	mw := strings.TrimSpace(a.MaxWait)
	if deb != "" && coa != "" {
		return nil, fmt.Errorf("action %q: debounce and coalesce are mutually exclusive", a.Name)
	}
	if deb == "" && coa == "" {
		if mw != "" {
			return nil, fmt.Errorf("action %q: max-wait requires debounce", a.Name)
		}
		return nil, nil
	}
	if coa != "" && mw != "" {
		return nil, fmt.Errorf("action %q: max-wait is only valid with debounce", a.Name)
	}
	var p actionstate.Policy
	if deb != "" {
		d, err := time.ParseDuration(deb)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("action %q: invalid debounce duration %q", a.Name, a.Debounce)
		}
		p.Mode = actionstate.ModeDebounce
		p.Window = d
		if mw != "" {
			m, err := time.ParseDuration(mw)
			if err != nil || m <= 0 {
				return nil, fmt.Errorf("action %q: invalid max-wait duration %q", a.Name, a.MaxWait)
			}
			p.MaxWait = m
		}
	} else {
		d, err := time.ParseDuration(coa)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("action %q: invalid coalesce duration %q", a.Name, a.Coalesce)
		}
		p.Mode = actionstate.ModeCoalesce
		p.Window = d
	}
	return &p, nil
}

// windowConsumer durably buffers matched events per (table, primary key) and
// dispatches the latest event to inner after the configured debounce/coalesce
// window. RUL-01: Ingest commits before Deliver returns so the router cursor
// can never advance past an unscheduled action.
type windowConsumer struct {
	id      string
	inner   router.Consumer
	policy  actionstate.Policy
	store   actionstate.Store
	dlq     dlq.Store
	m       *observability.KaptantoMetrics
	opts    RuntimeOptions
	now     func() time.Time
	backoff func(int) time.Duration
	maxAtt  int
	log     *slog.Logger
}

func newWindowConsumer(id string, inner router.Consumer, policy actionstate.Policy, store actionstate.Store, opts RuntimeOptions) *windowConsumer {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	backoff := opts.Backoff
	if backoff == nil {
		backoff = defaultWindowBackoff
	}
	maxAtt := opts.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = 5
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &windowConsumer{
		id: id, inner: inner, policy: policy, store: store, dlq: opts.DLQ, m: opts.Metrics,
		opts: opts, now: now, backoff: backoff, maxAtt: maxAtt, log: log,
	}
}

func defaultWindowBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Second << uint(attempt-1)
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

func (w *windowConsumer) ID() string { return w.id }

func (w *windowConsumer) Deliver(ctx context.Context, entry eventlog.LogEntry) error {
	if err := entry.MaterializeEvent(); err != nil {
		return &router.PermanentError{Cause: err.Error()}
	}
	raw := entry.Raw
	if len(raw) == 0 {
		b, err := json.Marshal(entry.Event)
		if err != nil {
			return &router.PermanentError{Cause: err.Error()}
		}
		raw = b
	}
	dup, coalesced, err := w.store.Ingest(ctx, w.id, entry.Event, raw, entry.PartitionID, entry.Seq, w.policy, w.now())
	if err != nil {
		return fmt.Errorf("action %s: persist window: %w", w.id, err)
	}
	if coalesced && w.m != nil {
		w.m.ActionCoalescedTotal.WithLabelValues(w.id).Inc()
	}
	_ = dup
	return nil
}

func (w *windowConsumer) FlushBatch(ctx context.Context, partitionID uint32) error {
	if bf, ok := w.inner.(router.BatchFlusher); ok {
		return bf.FlushBatch(ctx, partitionID)
	}
	return nil
}

func (w *windowConsumer) Start(ctx context.Context) error {
	interval := w.opts.TickInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	lastPrune := w.now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			w.tick(ctx)
			if w.now().Sub(lastPrune) > time.Minute {
				lastPrune = w.now()
				pruneCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = w.store.PruneReceipts(pruneCtx, w.now().Add(-24*time.Hour))
				cancel()
			}
		}
	}
}

func (w *windowConsumer) lease() actionstate.Lease {
	ttl := w.opts.LeaseTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	owner := w.opts.NodeID
	if owner == "" {
		owner = "local"
	}
	return actionstate.Lease{Owner: owner, Epoch: w.opts.LeaseEpoch, TTL: ttl}
}

// tick claims and dispatches due windows once. Exposed internally for tests.
func (w *windowConsumer) tick(ctx context.Context) {
	now := w.now()
	pending, err := w.store.ClaimDue(ctx, w.id, now, w.lease(), 64)
	if err != nil {
		if ctx.Err() == nil {
			w.log.Warn("action window: claim due failed", "consumer", w.id, "err", err)
		}
		return
	}
	if w.m != nil {
		if n, err := w.store.Count(ctx, w.id); err == nil {
			w.m.ActionPending.Set(float64(n))
		}
	}
	for _, p := range pending {
		if ctx.Err() != nil {
			_ = w.store.ReleaseLease(context.Background(), p)
			return
		}
		if w.opts.IsPartitionOwned != nil && !w.opts.IsPartitionOwned(p.PartitionID) {
			// Ownership moved to another node; release without dispatching so
			// the new owner picks the row up.
			_ = w.store.ReleaseLease(ctx, p)
			continue
		}
		ev, err := p.Event()
		if err != nil {
			w.deadLetter(ctx, p, nil, fmt.Sprintf("decode pending event: %v", err))
			continue
		}
		entry := eventlog.LogEntry{Seq: p.Seq, PartitionID: p.PartitionID, Event: ev, Raw: p.Payload}
		err = w.inner.Deliver(ctx, entry)
		if err == nil {
			if bf, ok := w.inner.(router.BatchFlusher); ok {
				err = bf.FlushBatch(ctx, p.PartitionID)
			}
		}
		if err == nil {
			if cerr := w.store.Complete(ctx, p); cerr != nil {
				w.log.Warn("action window: complete failed", "consumer", w.id, "err", cerr)
			}
			if w.m != nil {
				w.m.ActionWindowEmitted.WithLabelValues(w.id).Inc()
			}
			continue
		}
		if ctx.Err() != nil {
			_ = w.store.ReleaseLease(context.Background(), p)
			return
		}
		permanent := isPermanentActionError(err)
		attempt := p.Attempts + 1
		if permanent || attempt >= w.maxAtt {
			w.deadLetter(ctx, p, ev, err.Error())
			continue
		}
		next := w.now().Add(w.backoff(attempt))
		if ferr := w.store.Fail(ctx, p, next, err.Error()); ferr != nil {
			w.log.Warn("action window: fail update failed", "consumer", w.id, "err", ferr)
		}
	}
}

func isPermanentActionError(err error) bool {
	var pe router.PermanentDeliveryError
	var pfe *router.PermanentFlushError
	return errors.As(err, &pe) || errors.As(err, &pfe)
}

func (w *windowConsumer) deadLetter(ctx context.Context, p actionstate.Pending, ev *event.ChangeEvent, reason string) {
	if w.dlq != nil {
		entry := dlq.Entry{
			ConsumerID:  w.id,
			Table:       p.TableName,
			PartitionID: p.PartitionID,
			Seq:         p.Seq,
			Attempts:    p.Attempts + 1,
			Reason:      reason,
			Payload:     p.Payload,
		}
		if ev != nil {
			entry.EventID = ev.ID.String()
			entry.IdempotencyKey = ev.IdempotencyKey
		}
		if err := w.dlq.Write(ctx, entry); err != nil {
			// Keep the row retryable if DLQ write fails (DLQ-01).
			next := w.now().Add(w.backoff(p.Attempts + 1))
			_ = w.store.Fail(ctx, p, next, "dlq write: "+err.Error())
			return
		}
		if w.m != nil {
			w.m.DLQEventsTotal.WithLabelValues(w.id).Inc()
		}
	}
	_ = w.store.Complete(ctx, p)
	w.log.Error("action window: event dropped after retries", "consumer", w.id, "reason", reason)
}

func (w *windowConsumer) Ping() error {
	if p, ok := w.inner.(interface{ Ping() error }); ok {
		return p.Ping()
	}
	return nil
}

func (w *windowConsumer) Close() {
	if c, ok := w.inner.(interface{ Close() }); ok {
		c.Close()
	}
}
