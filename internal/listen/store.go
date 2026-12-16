// Package listen implements the `kaptanto listen` local webhook debugger:
// pluggable stream sources, signed forwarding, delivery persistence, and replay.
package listen

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	_ "modernc.org/sqlite"

	"github.com/olucasandrade/kaptanto/internal/event"
)

// Record is one ChangeEvent paired with its exact wire bytes.
type Record struct {
	Event *event.ChangeEvent
	Raw   []byte
}

// ParseRecord parses raw ChangeEvent JSON.
func ParseRecord(raw []byte) (Record, error) {
	var ev event.ChangeEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return Record{}, err
	}
	return Record{Event: &ev, Raw: append([]byte(nil), raw...)}, nil
}

// DeliveryRecord is one forwarded webhook delivery result.
type DeliveryRecord struct {
	ID           string    `json:"id"`
	EventID      string    `json:"event_id"`
	Table        string    `json:"table"`
	Operation    string    `json:"operation"`
	URL          string    `json:"url"`
	StatusCode   int       `json:"status_code"`
	Attempts     int       `json:"attempts"`
	DurationMS   int64     `json:"duration_ms"`
	RequestBody  []byte    `json:"-"`
	ResponseBody string    `json:"response_body,omitempty"`
	Error        string    `json:"error,omitempty"`
	OK           bool      `json:"ok"`
	CreatedAt    time.Time `json:"created_at"`
}

const deliveriesSchema = `
CREATE TABLE IF NOT EXISTS listen_deliveries (
    id            TEXT PRIMARY KEY,
    event_id      TEXT NOT NULL,
    table_name    TEXT NOT NULL,
    operation     TEXT NOT NULL,
    url           TEXT NOT NULL,
    status_code   INTEGER NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    duration_ms   INTEGER NOT NULL DEFAULT 0,
    request_body  BLOB NOT NULL,
    response_body TEXT NOT NULL DEFAULT '',
    error         TEXT NOT NULL DEFAULT '',
    ok            INTEGER NOT NULL DEFAULT 0,
    created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_listen_deliveries_created ON listen_deliveries(created_at_ms DESC);`

// Store persists deliveries in SQLite (0600).
type Store struct {
	db *sql.DB
}

// OpenStore opens or creates the delivery log at path.
func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("listen store: create dir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("listen store: open: %w", err)
	}
	for _, p := range []string{"PRAGMA journal_mode=WAL;", "PRAGMA busy_timeout=5000;", "PRAGMA synchronous=NORMAL;"} {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(deliveriesSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("listen store: schema: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return &Store{db: db}, nil
}

// Write inserts a delivery record, minting an ID when empty.
func (s *Store) Write(ctx context.Context, r *DeliveryRecord) error {
	if r.ID == "" {
		r.ID = ulid.Make().String()
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.RequestBody == nil {
		r.RequestBody = []byte{}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO listen_deliveries
(id,event_id,table_name,operation,url,status_code,attempts,duration_ms,request_body,response_body,error,ok,created_at_ms)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET status_code=excluded.status_code, attempts=excluded.attempts, duration_ms=excluded.duration_ms, response_body=excluded.response_body, error=excluded.error, ok=excluded.ok`,
		r.ID, r.EventID, r.Table, r.Operation, r.URL, r.StatusCode, r.Attempts, r.DurationMS, r.RequestBody, r.ResponseBody, r.Error, boolInt(r.OK), r.CreatedAt.UTC().UnixMilli())
	if err != nil {
		return fmt.Errorf("listen store: write: %w", err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// List returns the most recent delivery records (newest first).
func (s *Store) List(ctx context.Context, limit int) ([]DeliveryRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,event_id,table_name,operation,url,status_code,attempts,duration_ms,request_body,response_body,error,ok,created_at_ms FROM listen_deliveries ORDER BY created_at_ms DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DeliveryRecord
	for rows.Next() {
		var r DeliveryRecord
		var okInt int
		var created int64
		if err := rows.Scan(&r.ID, &r.EventID, &r.Table, &r.Operation, &r.URL, &r.StatusCode, &r.Attempts, &r.DurationMS, &r.RequestBody, &r.ResponseBody, &r.Error, &okInt, &created); err != nil {
			return nil, err
		}
		r.OK = okInt != 0
		r.CreatedAt = time.UnixMilli(created).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get fetches one delivery record by ID.
func (s *Store) Get(ctx context.Context, id string) (DeliveryRecord, error) {
	var r DeliveryRecord
	var okInt int
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT id,event_id,table_name,operation,url,status_code,attempts,duration_ms,request_body,response_body,error,ok,created_at_ms FROM listen_deliveries WHERE id=?`, id).
		Scan(&r.ID, &r.EventID, &r.Table, &r.Operation, &r.URL, &r.StatusCode, &r.Attempts, &r.DurationMS, &r.RequestBody, &r.ResponseBody, &r.Error, &okInt, &created)
	if err != nil {
		return DeliveryRecord{}, err
	}
	r.OK = okInt != 0
	r.CreatedAt = time.UnixMilli(created).UTC()
	return r, nil
}

// Purge deletes all deliveries and returns rows removed.
func (s *Store) Purge(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM listen_deliveries`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Close closes the store.
func (s *Store) Close() error { return s.db.Close() }

// RedactHeaders helper used by UIs.
func RedactHeaders(h map[string]string) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "proxy-authorization" || lk == "x-api-key" {
			out[k] = "REDACTED"
			continue
		}
		out[k] = v
	}
	return out
}
