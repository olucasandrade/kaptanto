package actionstate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/olucasandrade/kaptanto/internal/event"
	_ "modernc.org/sqlite"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

const sqliteSchema = `
CREATE TABLE IF NOT EXISTS action_windows (
    consumer_id      TEXT    NOT NULL,
    table_name       TEXT    NOT NULL,
    pk_json          TEXT    NOT NULL,
    payload          BLOB    NOT NULL,
    partition_id     INTEGER NOT NULL,
    seq              INTEGER NOT NULL,
    first_seen_ms    INTEGER NOT NULL,
    due_at_ms        INTEGER NOT NULL,
    max_wait_ms      INTEGER NOT NULL DEFAULT 0,
    attempts         INTEGER NOT NULL DEFAULT 0,
    next_attempt_ms  INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT    NOT NULL DEFAULT '',
    lease_owner      TEXT    NOT NULL DEFAULT '',
    lease_epoch      INTEGER NOT NULL DEFAULT 0,
    lease_until_ms   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (consumer_id, table_name, pk_json)
);
CREATE INDEX IF NOT EXISTS idx_action_windows_consumer_due
    ON action_windows(consumer_id, due_at_ms);
CREATE TABLE IF NOT EXISTS action_receipts (
    consumer_id   TEXT    NOT NULL,
    event_id      TEXT    NOT NULL,
    created_at_ms INTEGER NOT NULL,
    PRIMARY KEY (consumer_id, event_id)
);`

// SQLiteStore is the single-node durable pending-window store.
type SQLiteStore struct {
	db *sql.DB
}

// OpenSQLite opens/creates the SQLite pending-window store.
func OpenSQLite(path string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("actionstate: open sqlite: %w", err)
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=10000;",
		"PRAGMA synchronous=FULL;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("actionstate: pragma %q: %w", pragma, err)
		}
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(sqliteSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("actionstate: create schema: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Ingest(ctx context.Context, consumerID string, ev *event.ChangeEvent, raw []byte, partitionID uint32, seq uint64, policy Policy, now time.Time) (bool, bool, error) {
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, fmt.Errorf("actionstate: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `INSERT INTO action_receipts (consumer_id, event_id, created_at_ms) VALUES (?, ?, ?) ON CONFLICT(consumer_id, event_id) DO NOTHING`,
		consumerID, ev.ID.String(), nowMs)
	if err != nil {
		return false, false, fmt.Errorf("actionstate: insert receipt: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return true, false, tx.Commit()
	}

	var origDue, origMaxWait int64
	err = tx.QueryRowContext(ctx, `SELECT due_at_ms, max_wait_ms FROM action_windows WHERE consumer_id=? AND table_name=? AND pk_json=?`,
		consumerID, table, pk).Scan(&origDue, &origMaxWait)
	exists := err == nil
	if err != nil && err != sql.ErrNoRows {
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
		_, err = tx.ExecContext(ctx, `UPDATE action_windows SET payload=?, partition_id=?, seq=?, due_at_ms=?, max_wait_ms=?, attempts=0, next_attempt_ms=0, last_error='' WHERE consumer_id=? AND table_name=? AND pk_json=?`,
			raw, partitionID, seq, due.UnixMilli(), maxWaitMs, consumerID, table, pk)
		if err != nil {
			return false, false, fmt.Errorf("actionstate: update pending: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, false, err
		}
		return false, true, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO action_windows (consumer_id, table_name, pk_json, payload, partition_id, seq, first_seen_ms, due_at_ms, max_wait_ms) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		consumerID, table, pk, raw, partitionID, seq, nowMs, due.UnixMilli(), maxWaitMs)
	if err != nil {
		return false, false, fmt.Errorf("actionstate: insert pending: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, false, err
	}
	return false, false, nil
}

func (s *SQLiteStore) ClaimDue(ctx context.Context, consumerID string, now time.Time, lease Lease, limit int) ([]Pending, error) {
	if limit <= 0 {
		limit = 16
	}
	if lease.TTL <= 0 {
		lease.TTL = 30 * time.Second
	}
	nowMs := ms(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
SELECT consumer_id, table_name, pk_json, payload, partition_id, seq, first_seen_ms, due_at_ms, max_wait_ms, attempts, next_attempt_ms, last_error, lease_owner, lease_epoch, lease_until_ms
FROM action_windows
WHERE consumer_id=? AND due_at_ms <= ? AND next_attempt_ms <= ? AND lease_until_ms <= ?
ORDER BY due_at_ms ASC LIMIT ?`, consumerID, nowMs, nowMs, nowMs, limit)
	if err != nil {
		return nil, err
	}
	var out []Pending
	for rows.Next() {
		var p Pending
		var part int64
		var seq int64
		if err := rows.Scan(&p.ConsumerID, &p.TableName, &p.PKJSON, &p.Payload, &part, &seq,
			&p.FirstSeenMs, &p.DueAtMs, &p.MaxWaitMs, &p.Attempts, &p.NextAttemptMs, &p.LastError,
			&p.LeaseOwner, &p.LeaseEpoch, &p.LeaseUntilMs); err != nil {
			_ = rows.Close()
			return nil, err
		}
		p.PartitionID = uint32(part)
		p.Seq = uint64(seq)
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	until := now.Add(lease.TTL).UnixMilli()
	for i := range out {
		p := &out[i]
		if _, err := tx.ExecContext(ctx, `UPDATE action_windows SET lease_owner=?, lease_epoch=?, lease_until_ms=? WHERE consumer_id=? AND table_name=? AND pk_json=? AND seq=?`,
			lease.Owner, lease.Epoch, until, p.ConsumerID, p.TableName, p.PKJSON, p.Seq); err != nil {
			return nil, err
		}
		p.LeaseOwner = lease.Owner
		p.LeaseEpoch = lease.Epoch
		p.LeaseUntilMs = until
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLiteStore) Complete(ctx context.Context, p Pending) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM action_windows WHERE consumer_id=? AND table_name=? AND pk_json=? AND seq=? AND lease_owner=? AND lease_epoch=?`,
		p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *SQLiteStore) Fail(ctx context.Context, p Pending, nextAttempt time.Time, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE action_windows SET attempts=attempts+1, next_attempt_ms=?, last_error=?, lease_owner='', lease_epoch=0, lease_until_ms=0 WHERE consumer_id=? AND table_name=? AND pk_json=? AND seq=? AND lease_owner=? AND lease_epoch=?`,
		ms(nextAttempt), errMsg, p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *SQLiteStore) ReleaseLease(ctx context.Context, p Pending) error {
	_, err := s.db.ExecContext(ctx, `UPDATE action_windows SET lease_owner='', lease_epoch=0, lease_until_ms=0 WHERE consumer_id=? AND table_name=? AND pk_json=? AND seq=? AND lease_owner=? AND lease_epoch=?`,
		p.ConsumerID, p.TableName, p.PKJSON, p.Seq, p.LeaseOwner, p.LeaseEpoch)
	return err
}

func (s *SQLiteStore) Count(ctx context.Context, consumerID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM action_windows WHERE consumer_id=?`, consumerID).Scan(&n)
	return n, err
}

func (s *SQLiteStore) PruneReceipts(ctx context.Context, before time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM action_receipts WHERE created_at_ms < ?`, ms(before))
	return err
}

func (s *SQLiteStore) Close() error { return s.db.Close() }
