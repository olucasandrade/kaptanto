package actionstate

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/olucasandrade/kaptanto/internal/event"
)

const postgresSchema = `
CREATE TABLE IF NOT EXISTS kaptanto_action_windows (
    consumer_id      TEXT    NOT NULL,
    table_name       TEXT    NOT NULL,
    pk_json          TEXT    NOT NULL,
    payload          BYTEA   NOT NULL,
    partition_id     INTEGER NOT NULL,
    seq              BIGINT  NOT NULL,
    first_seen_ms    BIGINT  NOT NULL,
    due_at_ms        BIGINT  NOT NULL,
    max_wait_ms      BIGINT  NOT NULL DEFAULT 0,
    attempts         INTEGER NOT NULL DEFAULT 0,
    next_attempt_ms  BIGINT  NOT NULL DEFAULT 0,
    last_error       TEXT    NOT NULL DEFAULT '',
    lease_owner      TEXT    NOT NULL DEFAULT '',
    lease_epoch      BIGINT  NOT NULL DEFAULT 0,
    lease_until_ms   BIGINT  NOT NULL DEFAULT 0,
    PRIMARY KEY (consumer_id, table_name, pk_json)
);
CREATE INDEX IF NOT EXISTS idx_kaptanto_action_windows_due
    ON kaptanto_action_windows(consumer_id, due_at_ms);
CREATE TABLE IF NOT EXISTS kaptanto_action_receipts (
    consumer_id   TEXT   NOT NULL,
    event_id      TEXT   NOT NULL,
    created_at_ms BIGINT NOT NULL,
    PRIMARY KEY (consumer_id, event_id)
);`

// PostgresStore is the cluster-wide durable pending-window store.
type PostgresStore struct {
	conn *pgx.Conn
	mu   sync.Mutex
}

// OpenPostgres connects to dsn and creates the action state tables.
func OpenPostgres(ctx context.Context, dsn string) (*PostgresStore, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("actionstate: connect postgres: %w", err)
	}
	for _, stmt := range strings.Split(postgresSchema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := conn.Exec(ctx, stmt); err != nil {
			_ = conn.Close(ctx)
			return nil, fmt.Errorf("actionstate: create schema: %w", err)
		}
	}
	return &PostgresStore{conn: conn}, nil
}

func (s *PostgresStore) Ingest(ctx context.Context, consumerID string, ev *event.ChangeEvent, raw []byte, partitionID uint32, seq uint64, policy Policy, now time.Time) (bool, bool, error) {
	if len(raw) == 0 {
		b, err := json.Marshal(ev)
		if err != nil {
			return false, false, err
		}
		raw = b
	}
	table := qualifiedEventTable(ev)
	pk := string(ev.Key)
	nowMs := ms(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `INSERT INTO kaptanto_action_receipts (consumer_id, event_id, created_at_ms) VALUES ($1,$2,$3) ON CONFLICT (consumer_id, event_id) DO NOTHING`,
		consumerID, ev.ID.String(), nowMs)
	if err != nil {
		return false, false, fmt.Errorf("actionstate: insert receipt: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return true, false, tx.Commit(ctx)
	}

	var origDue, origMaxWait int64
	err = tx.QueryRow(ctx, `SELECT due_at_ms, max_wait_ms FROM kaptanto_action_windows WHERE consumer_id=$1 AND table_name=$2 AND pk_json=$3 FOR UPDATE`,
		consumerID, table, pk).Scan(&origDue, &origMaxWait)
	exists := err == nil
	if err != nil && err != pgx.ErrNoRows {
		return false, false, fmt.Errorf("actionstate: select pending: %w", err)
	}
	due := now.Add(policy.Window)
	if policy.Mode == ModeCoalesce && exists {
		due = msTime(origDue)
	} else if policy.Mode == ModeDebounce && policy.MaxWait > 0 {
		maxWaitAt := origMaxWait
		if maxWaitAt == 0 {
			maxWaitAt = now.Add(policy.MaxWait).UnixMilli()
		}
		if due.UnixMilli() > maxWaitAt {
			due = msTime(maxWaitAt)
		}
	}
	maxWaitMs := origMaxWait
	if maxWaitMs == 0 && policy.MaxWait > 0 {
		maxWaitMs = now.Add(policy.MaxWait).UnixMilli()
	}
	if exists {
		_, err = tx.Exec(ctx, `UPDATE kaptanto_action_windows SET payload=$1, partition_id=$2, seq=$3, due_at_ms=$4, max_wait_ms=$5, attempts=0, next_attempt_ms=0, last_error='' WHERE consumer_id=$6 AND table_name=$7 AND pk_json=$8`,
			raw, partitionID, seq, due.UnixMilli(), maxWaitMs, consumerID, table, pk)
		if err != nil {
			return false, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, false, err
		}
		return false, true, nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO kaptanto_action_windows (consumer_id, table_name, pk_json, payload, partition_id, seq, first_seen_ms, due_at_ms, max_wait_ms) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		consumerID, table, pk, raw, partitionID, seq, nowMs, due.UnixMilli(), maxWaitMs)
	if err != nil {
		return false, false, fmt.Errorf("actionstate: insert pending: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, err
	}
	return false, false, nil
}

func (s *PostgresStore) ClaimDue(ctx context.Context, consumerID string, now time.Time, lease Lease, limit int) ([]Pending, error) {
	if limit <= 0 {
		limit = 16
	}
	if lease.TTL <= 0 {
		lease.TTL = 30 * time.Second
	}
	nowMs := ms(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `
SELECT consumer_id, table_name, pk_json, payload, partition_id, seq, first_seen_ms, due_at_ms, max_wait_ms, attempts, next_attempt_ms, last_error, lease_owner, lease_epoch, lease_until_ms
FROM kaptanto_action_windows
WHERE consumer_id=$1 AND due_at_ms <= $2 AND next_attempt_ms <= $2 AND lease_until_ms <= $2
ORDER BY due_at_ms ASC
LIMIT $3
FOR UPDATE SKIP LOCKED`, consumerID, nowMs, limit)
	if err != nil {
		return nil, err
	}
	var out []Pending
	for rows.Next() {
		var p Pending
		if err := rows.Scan(&p.ConsumerID, &p.TableName, &p.PKJSON, &p.Payload, &p.PartitionID, &p.Seq,
			&p.FirstSeenMs, &p.DueAtMs, &p.MaxWaitMs, &p.Attempts, &p.NextAttemptMs, &p.LastError,
			&p.LeaseOwner, &p.LeaseEpoch, &p.LeaseUntilMs); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	until := now.Add(lease.TTL).UnixMilli()
	for i := range out {
		p := &out[i]
		if _, err := tx.Exec(ctx, `UPDATE kaptanto_action_windows SET lease_owner=$1, lease_epoch=$2, lease_until_ms=$3 WHERE consumer_id=$4 AND table_name=$5 AND pk_json=$6 AND seq=$7`,
			lease.Owner, lease.Epoch, until, p.ConsumerID, p.TableName, p.PKJSON, p.Seq); err != nil {
			return nil, err
		}
		p.LeaseOwner = lease.Owner
		p.LeaseEpoch = lease.Epoch
		p.LeaseUntilMs = until
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) Complete(ctx context.Context, p Pending) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(ctx, `DELETE FROM kaptanto_action_windows WHERE consumer_id=$1 AND table_name=$2 AND pk_json=$3 AND seq=$4 AND lease_owner=$5 AND lease_epoch=$6`,
		p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *PostgresStore) Fail(ctx context.Context, p Pending, nextAttempt time.Time, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(ctx, `UPDATE kaptanto_action_windows SET attempts=attempts+1, next_attempt_ms=$1, last_error=$2, lease_owner='', lease_epoch=0, lease_until_ms=0 WHERE consumer_id=$3 AND table_name=$4 AND pk_json=$5 AND seq=$6 AND lease_owner=$7 AND lease_epoch=$8`,
		ms(nextAttempt), errMsg, p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *PostgresStore) ReleaseLease(ctx context.Context, p Pending) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(ctx, `UPDATE kaptanto_action_windows SET lease_owner='', lease_epoch=0, lease_until_ms=0 WHERE consumer_id=$1 AND table_name=$2 AND pk_json=$3 AND seq=$4 AND lease_owner=$5 AND lease_epoch=$6`,
		p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *PostgresStore) Count(ctx context.Context, consumerID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	err := s.conn.QueryRow(ctx, `SELECT COUNT(*) FROM kaptanto_action_windows WHERE consumer_id=$1`, consumerID).Scan(&n)
	return n, err
}

func (s *PostgresStore) PruneReceipts(ctx context.Context, before time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(ctx, `DELETE FROM kaptanto_action_receipts WHERE created_at_ms < $1`, ms(before))
	return err
}

// Conn exposes the underlying connection for tests/health probes.
func (s *PostgresStore) Conn() *pgx.Conn { return s.conn }

func (s *PostgresStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.conn.Close(ctx)
}
