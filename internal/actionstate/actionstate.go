// Package actionstate provides the durable pending-window store for stateful
// action rules (debounce / coalesce). SQLite is used in single-node mode and
// Postgres (on --cluster-dsn) in cluster mode so pending windows survive node
// failover and partition rebalancing.
package actionstate

import (
	"context"
	"errors"
	"time"

	"github.com/olucasandrade/kaptanto/internal/event"
)

// Window modes.
const (
	ModeDebounce = "debounce"
	ModeCoalesce = "coalesce"
)

// Policy describes how matched events are folded per (consumer, table, key).
type Policy struct {
	Mode    string
	Window  time.Duration
	MaxWait time.Duration
}

// Lease identifies the scheduler claiming pending rows.
type Lease struct {
	Owner string
	Epoch int64
	TTL   time.Duration
}

// Pending is one durable window row.
type Pending struct {
	ConsumerID    string
	TableName     string
	PKJSON        string
	Payload       []byte
	PartitionID   uint32
	Seq           uint64
	FirstSeenMs   int64
	DueAtMs       int64
	MaxWaitMs     int64
	Attempts      int
	NextAttemptMs int64
	LastError     string
	LeaseOwner    string
	LeaseEpoch    int64
	LeaseUntilMs  int64
}

// Event decodes the stored payload into a ChangeEvent.
func (p Pending) Event() (*event.ChangeEvent, error) {
	var ev event.ChangeEvent
	if err := jsonUnmarshal(p.Payload, &ev); err != nil {
		return nil, err
	}
	return &ev, nil
}

// Store is the durable pending-window contract. Ingest MUST commit before
// returning so the router can safely advance its cursor (RUL-01).
type Store interface {
	// Ingest records ev durably, coalescing into an existing pending window
	// when one exists. duplicate is true when (consumer,event) was already
	// ingested (router redelivery); coalesced is true when an existing pending
	// row was updated.
	Ingest(ctx context.Context, consumerID string, ev *event.ChangeEvent, raw []byte, partitionID uint32, seq uint64, policy Policy, now time.Time) (duplicate bool, coalesced bool, err error)

	// ClaimDue leases up to limit rows whose window is due and retryable.
	ClaimDue(ctx context.Context, consumerID string, now time.Time, lease Lease, limit int) ([]Pending, error)

	// Complete removes p if it is still the same seq and lease holder.
	Complete(ctx context.Context, p Pending) error

	// Fail bumps attempts and schedules a retry for p (same seq/lease).
	Fail(ctx context.Context, p Pending, nextAttempt time.Time, errMsg string) error

	// ReleaseLease clears p's lease without changing attempts (ownership lost
	// or cancelled dispatch).
	ReleaseLease(ctx context.Context, p Pending) error

	// Count returns the number of pending rows for consumerID.
	Count(ctx context.Context, consumerID string) (int, error)

	// PruneReceipts removes idempotency receipts older than before.
	PruneReceipts(ctx context.Context, before time.Time) error

	Close() error
}

var (
	// ErrLeaseLost is returned when a lease-conditioned mutation matched no row.
	ErrLeaseLost = errors.New("actionstate: lease lost or row superseded")
)

func ms(t time.Time) int64     { return t.UTC().UnixMilli() }
func msTime(v int64) time.Time { return time.UnixMilli(v).UTC() }

func qualifiedEventTable(ev *event.ChangeEvent) string {
	if ev.Schema == "" {
		return ev.Table
	}
	return ev.Schema + "." + ev.Table
}
