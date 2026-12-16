package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/rewindapply"
)

const tapePageSize = 512

// scanAll streams every retained event from all partitions in partition order.
func scanAll(ctx context.Context, el eventlog.EventLog, n uint32, fn func(eventlog.LogEntry, *event.ChangeEvent) error) error {
	for p := uint32(0); p < n; p++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fromSeq := uint64(1)
		for {
			entries, err := el.ReadPartition(ctx, p, fromSeq, tapePageSize)
			if err != nil {
				return fmt.Errorf("read partition %d: %w", p, err)
			}
			for _, entry := range entries {
				m := entry
				if err := m.MaterializeEvent(); err != nil {
					return fmt.Errorf("partition %d seq %d: %w", p, entry.Seq, err)
				}
				if err := fn(m, m.Event); err != nil {
					return err
				}
			}
			if len(entries) < tapePageSize {
				break
			}
			fromSeq = entries[len(entries)-1].Seq + 1
		}
	}
	return nil
}

// TableCoverage summarizes retained tape coverage for one table.
type TableCoverage struct {
	Events           uint64    `json:"events"`
	SnapshotRows     uint64    `json:"snapshot_rows"`
	SnapshotComplete bool      `json:"snapshot_complete"`
	Earliest         time.Time `json:"earliest,omitempty"`
	Latest           time.Time `json:"latest,omitempty"`
}

// TapeSummary is the response of GET /admin/v1/tape.
type TapeSummary struct {
	Events         uint64                    `json:"events"`
	Earliest       time.Time                 `json:"earliest,omitempty"`
	Latest         time.Time                 `json:"latest,omitempty"`
	Tables         map[string]*TableCoverage `json:"tables"`
	HashChain      bool                      `json:"hash_chain"`
	ChainRootHash  string                    `json:"chain_root_hash,omitempty"`
	Partitions     uint32                    `json:"partitions"`
	Retention      string                    `json:"retention,omitempty"`
	CheckpointFile string                    `json:"checkpoint_file,omitempty"`
}

func eventQualifiedTable(ev *event.ChangeEvent) string {
	if ev.Schema == "" {
		return ev.Table
	}
	return ev.Schema + "." + ev.Table
}

func matchesTable(ev *event.ChangeEvent, table string) bool {
	if table == "" {
		return true
	}
	if eventQualifiedTable(ev) == table || ev.Table == table {
		return true
	}
	if ev.Schema != "" && ev.Schema+"."+ev.Table == table {
		return true
	}
	// Control events (e.g. snapshot_complete) historically carry an
	// unqualified table name even when the configured table is schema-qualified.
	if ev.Schema == "" && strings.HasSuffix(table, "."+ev.Table) {
		return true
	}
	return false
}

func isSnapshotEvent(ev *event.ChangeEvent) bool {
	if ev.Operation == event.OpRead {
		return true
	}
	if ev.Metadata != nil {
		if b, ok := ev.Metadata["snapshot"].(bool); ok && b {
			return true
		}
	}
	return false
}

func metaUint64(ev *event.ChangeEvent, key string) (uint64, bool) {
	if ev.Metadata == nil {
		return 0, false
	}
	v, ok := ev.Metadata[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case json.Number:
		u, err := n.Int64()
		if err != nil || u < 0 {
			return 0, false
		}
		return uint64(u), true
	case uint64:
		return n, true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	default:
		return 0, false
	}
}

func metaString(ev *event.ChangeEvent, key string) string {
	if ev.Metadata == nil {
		return ""
	}
	s, _ := ev.Metadata[key].(string)
	return s
}

func eventLSN(ev *event.ChangeEvent) (uint64, bool) {
	s := metaString(ev, "lsn")
	if s == "" {
		return 0, false
	}
	lsn, err := pglogrepl.ParseLSN(s)
	if err != nil {
		return 0, false
	}
	return uint64(lsn), true
}

func isControl(ev *event.ChangeEvent) bool {
	return ev.Operation == event.OpControl
}

func isSnapshotCompleteControl(ev *event.ChangeEvent) bool {
	if ev.Operation != event.OpControl {
		return false
	}
	ct := strings.ToLower(metaString(ev, "control_type"))
	if ct == "" {
		ct = strings.ToLower(metaString(ev, "event"))
	}
	return ct == "snapshot_complete"
}

//nolint:gocyclo // tape coverage aggregation has many independent metric branches
func (s *Server) buildTapeSummary(ctx context.Context) (*TapeSummary, error) {
	sum := &TapeSummary{
		Tables:         make(map[string]*TableCoverage),
		Partitions:     s.opts.NumPartitions,
		Retention:      s.opts.Retention.String(),
		CheckpointFile: s.opts.CheckpointFile,
	}
	var snapshotCompleteControls []string
	err := scanAll(ctx, s.opts.EventLog, s.opts.NumPartitions, func(_ eventlog.LogEntry, ev *event.ChangeEvent) error {
		sum.Events++
		ts := ev.Timestamp
		if !ts.IsZero() {
			if sum.Earliest.IsZero() || ts.Before(sum.Earliest) {
				sum.Earliest = ts
			}
			if sum.Latest.IsZero() || ts.After(sum.Latest) {
				sum.Latest = ts
			}
		}
		if ev.Operation == event.OpControl {
			if isSnapshotCompleteControl(ev) {
				snapshotCompleteControls = append(snapshotCompleteControls, ev.Table)
			}
			return nil
		}
		name := eventQualifiedTable(ev)
		if ev.Schema == "" {
			name = ev.Table
		}
		if name == "" || name == "." {
			return nil
		}
		tc := sum.Tables[name]
		if tc == nil {
			tc = &TableCoverage{}
			sum.Tables[name] = tc
		}
		tc.Events++
		if isSnapshotEvent(ev) && ev.Operation == event.OpRead {
			tc.SnapshotRows++
		}
		if !ts.IsZero() {
			if tc.Earliest.IsZero() || ts.Before(tc.Earliest) {
				tc.Earliest = ts
			}
			if tc.Latest.IsZero() || ts.After(tc.Latest) {
				tc.Latest = ts
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, ctlTable := range snapshotCompleteControls {
		for name, tc := range sum.Tables {
			if name == ctlTable || strings.HasSuffix(name, "."+ctlTable) {
				tc.SnapshotComplete = true
			}
		}
	}
	type chainVerifier interface {
		VerifyChain(ctx context.Context) (*eventlog.ChainReport, error)
	}
	if cv, ok := s.opts.EventLog.(chainVerifier); ok {
		sum.HashChain = true
		if rep, err := cv.VerifyChain(ctx); err == nil {
			sum.ChainRootHash = rep.RootHash
		}
	}
	return sum, nil
}

func (s *Server) handleTape(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	sum, err := s.buildTapeSummary(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// parseAt accepts RFC3339 timestamps, a duration relative to now (e.g. 10m
// means now-10m), or "now".
func parseAt(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, errors.New("time is required")
	}
	if strings.EqualFold(raw, "now") {
		return now, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	if d, err := time.ParseDuration(strings.TrimPrefix(raw, "-")); err == nil {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q (use RFC3339, e.g. 2026-12-14T09:55:00Z, or a duration like 10m)", raw)
}

func canonicalJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// keysEquivalent compares two canonical key JSON strings, treating numeric
// JSON values and their Postgres text forms as equal (WAL keys store primary
// key values as text strings: {"id":"1"} vs user-supplied {"id":1}).
func keysEquivalent(a, b string) bool {
	if a == b {
		return true
	}
	am, aerr := decodeObject([]byte(a))
	bm, berr := decodeObject([]byte(b))
	if aerr != nil || berr != nil || len(am) != len(bm) {
		return false
	}
	for k, av := range am {
		bv, ok := bm[k]
		if !ok {
			return false
		}
		if !keyValueEquivalent(av, bv) {
			return false
		}
	}
	return true
}

func keyValueEquivalent(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	as, aok := scalarKeyString(a)
	bs, bok := scalarKeyString(b)
	if aok && bok {
		return as == bs
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

func scalarKeyString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case float64:
		return fmt.Sprintf("%v", x), true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	default:
		return "", false
	}
}

type rewindLine struct {
	Key    json.RawMessage `json:"key"`
	Row    json.RawMessage `json:"row"`
	Exists bool            `json:"exists"`
}

type rowState struct {
	key    []byte
	row    []byte
	exists bool
}

//nolint:gocyclo // HTTP handler validates inputs, computes coverage, folds state and writes output
type rewindComputation struct {
	sum              *TapeSummary
	snapshotComplete bool
	states           map[string]*rowState
	keys             []string
	hasKey           bool
}

func (c *rewindComputation) lines() []rewindLine {
	out := make([]rewindLine, 0, len(c.keys))
	for _, k := range c.keys {
		st := c.states[k]
		if !c.hasKey && !st.exists {
			continue
		}
		line := rewindLine{Key: json.RawMessage(st.key), Exists: st.exists}
		if st.exists && len(st.row) > 0 {
			line.Row = json.RawMessage(st.row)
		}
		out = append(out, line)
	}
	return out
}

// computeRewind folds the retained tape into reconstructed row state at at.
// It returns an HTTP status code when the request should be rejected.
//
//nolint:gocyclo // coverage pass + state fold + snapshot/LSN cutoff logic
func (s *Server) computeRewind(ctx context.Context, table string, at time.Time, rawKey string, allowPartial bool) (*rewindComputation, int, error) {
	if strings.TrimSpace(table) == "" {
		return nil, http.StatusBadRequest, errors.New("table is required")
	}
	var keyFilter string
	hasKey := false
	if strings.TrimSpace(rawKey) != "" {
		var err error
		keyFilter, err = canonicalJSON([]byte(rawKey))
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid key JSON: %v", err)
		}
		hasKey = true
	}

	// Pass 1: tape coverage + cutoff LSN at target time.
	sum := &TapeSummary{Tables: make(map[string]*TableCoverage)}
	var cutoffLSN uint64
	hasLSN := false
	var tableEvents uint64
	var snapshotComplete bool
	err := scanAll(ctx, s.opts.EventLog, s.opts.NumPartitions, func(_ eventlog.LogEntry, ev *event.ChangeEvent) error {
		sum.Events++
		ts := ev.Timestamp
		if !ts.IsZero() {
			if sum.Earliest.IsZero() || ts.Before(sum.Earliest) {
				sum.Earliest = ts
			}
			if sum.Latest.IsZero() || ts.After(sum.Latest) {
				sum.Latest = ts
			}
		}
		if isSnapshotCompleteControl(ev) && matchesTable(ev, table) {
			snapshotComplete = true
		}
		if isControl(ev) || isSnapshotEvent(ev) {
			return nil
		}
		if lsn, ok := eventLSN(ev); ok {
			hasLSN = true
			if !ts.After(at) && lsn > cutoffLSN {
				cutoffLSN = lsn
			}
		}
		if matchesTable(ev, table) {
			tableEvents++
		}
		return nil
	})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if sum.Events == 0 {
		return nil, http.StatusNotFound, errors.New("tape is empty (no retained events)")
	}
	if !allowPartial && at.Before(sum.Earliest) {
		return nil, http.StatusUnprocessableEntity, fmt.Errorf("requested time %s is before earliest retained tape event %s; pass allow_partial=1 to proceed",
			at.Format(time.RFC3339), sum.Earliest.Format(time.RFC3339))
	}
	if !allowPartial && tableEvents == 0 {
		return nil, http.StatusNotFound, fmt.Errorf("no retained events for table %q in tape coverage", table)
	}

	// Pass 2: fold state per key in partition-seq order.
	states := make(map[string]*rowState)
	seenKeys := make(map[string]bool)
	err = scanAll(ctx, s.opts.EventLog, s.opts.NumPartitions, func(_ eventlog.LogEntry, ev *event.ChangeEvent) error {
		if isControl(ev) || !matchesTable(ev, table) {
			return nil
		}
		ck, err := canonicalJSON(ev.Key)
		if err != nil {
			ck = string(ev.Key)
		}
		if hasKey && !keysEquivalent(ck, keyFilter) {
			return nil
		}
		seenKeys[ck] = true
		include := false
		if isSnapshotEvent(ev) {
			if hasLSN && cutoffLSN > 0 {
				if sl, ok := metaUint64(ev, "snapshot_lsn"); ok {
					include = sl <= cutoffLSN
				} else {
					include = !ev.Timestamp.After(at)
				}
			} else {
				include = !ev.Timestamp.After(at)
			}
		} else if !ev.Timestamp.After(at) {
			if lsn, ok := eventLSN(ev); ok && hasLSN && cutoffLSN > 0 {
				include = lsn <= cutoffLSN
			} else {
				include = true
			}
		}
		if !include {
			return nil
		}
		st := states[ck]
		if st == nil {
			st = &rowState{key: append([]byte(nil), ev.Key...)}
			states[ck] = st
		}
		switch ev.Operation {
		case event.OpDelete:
			st.exists = false
			st.row = nil
		case event.OpInsert, event.OpUpdate, event.OpRead:
			if len(ev.After) > 0 && string(ev.After) != "null" {
				st.exists = true
				st.row = append(st.row[:0], ev.After...)
			}
		}
		return nil
	})
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	if hasKey {
		if len(seenKeys) == 0 && !allowPartial {
			return nil, http.StatusNotFound, errors.New("key not present in retained tape coverage; pass allow_partial=1 to emit an absent state")
		}
		if len(states) == 0 {
			states[keyFilter] = &rowState{key: json.RawMessage(keyFilter), exists: false}
		}
	}
	keys := make([]string, 0, len(states))
	for k := range states {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return &rewindComputation{
		sum:              sum,
		snapshotComplete: snapshotComplete,
		states:           states,
		keys:             keys,
		hasKey:           hasKey,
	}, http.StatusOK, nil
}

func (s *Server) handleRewind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	table := strings.TrimSpace(q.Get("table"))
	if table == "" {
		writeError(w, http.StatusBadRequest, "table is required")
		return
	}
	now := time.Now().UTC()
	at, err := parseAt(q.Get("at"), now)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	format := strings.ToLower(q.Get("format"))
	if format == "" {
		format = "jsonl"
	}
	if format != "jsonl" && format != "sql" {
		writeError(w, http.StatusBadRequest, "format must be jsonl or sql")
		return
	}
	allowPartial := q.Get("allow_partial") == "1" || strings.EqualFold(q.Get("allow_partial"), "true")
	comp, status, err := s.computeRewind(r.Context(), table, at, q.Get("key"), allowPartial)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if format == "sql" {
		w.Header().Set("Content-Type", "application/sql")
	} else {
		w.Header().Set("Content-Type", "application/x-ndjson")
	}
	w.Header().Set("X-Kaptanto-Tape-Earliest", comp.sum.Earliest.UTC().Format(time.RFC3339Nano))
	w.Header().Set("X-Kaptanto-Tape-Latest", comp.sum.Latest.UTC().Format(time.RFC3339Nano))
	w.Header().Set("X-Kaptanto-Table-Snapshot-Complete", fmt.Sprintf("%t", comp.snapshotComplete))
	w.WriteHeader(http.StatusOK)
	lines := comp.lines()
	if format == "jsonl" {
		enc := json.NewEncoder(w)
		for _, line := range lines {
			if err := enc.Encode(line); err != nil {
				return
			}
		}
		return
	}
	for _, line := range lines {
		st := &rowState{key: line.Key, row: line.Row, exists: line.Exists}
		stmt, err := buildRewindSQL(table, st)
		if err != nil {
			_, _ = fmt.Fprintf(w, "-- error generating SQL: %v\n", err)
			continue
		}
		_, _ = fmt.Fprintln(w, stmt)
	}
}

// handleRewindApply reconstructs state server-side and applies it to a target
// Postgres DSN in one transaction (admin API action for dashboard/TUI apply).
func (s *Server) handleRewindApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req RewindApplyRequest
	if err := jsonDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.TargetDSN) == "" {
		writeError(w, http.StatusBadRequest, "target_dsn is required")
		return
	}
	if req.SyncDeletes && !req.Yes {
		writeError(w, http.StatusBadRequest, "sync_deletes requires yes=true")
		return
	}
	at, err := parseAt(req.At, time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	comp, status, err := s.computeRewind(r.Context(), req.Table, at, req.Key, req.AllowPartial)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if req.SyncDeletes && !comp.snapshotComplete {
		writeError(w, http.StatusUnprocessableEntity, "sync_deletes refused: tape has no complete snapshot baseline for this table")
		return
	}
	lines := comp.lines()
	applyLines := make([]rewindapply.Line, len(lines))
	for i, l := range lines {
		applyLines[i] = rewindapply.Line{Key: l.Key, Row: l.Row, Exists: l.Exists}
	}
	summary, err := rewindapply.Apply(r.Context(), req.TargetDSN, req.Table, applyLines, req.SyncDeletes)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, RewindApplyResponse{
		OK:               true,
		Table:            req.Table,
		SnapshotComplete: comp.snapshotComplete,
		Lines:            len(applyLines),
		Summary:          RewindApplySummary{Upserts: summary.Upserts, Deletes: summary.Deletes},
	})
}

// RewindApplyRequest is the body of POST /admin/v1/rewind/apply.
type RewindApplyRequest struct {
	Table        string `json:"table"`
	At           string `json:"at"`
	Key          string `json:"key,omitempty"`
	AllowPartial bool   `json:"allow_partial,omitempty"`
	SyncDeletes  bool   `json:"sync_deletes,omitempty"`
	Yes          bool   `json:"yes,omitempty"`
	TargetDSN    string `json:"target_dsn"`
}

// RewindApplySummary reports rows changed by rewind apply.
type RewindApplySummary struct {
	Upserts int `json:"upserts"`
	Deletes int `json:"deletes"`
}

// RewindApplyResponse is returned by /admin/v1/rewind/apply.
type RewindApplyResponse struct {
	OK               bool               `json:"ok"`
	Table            string             `json:"table"`
	SnapshotComplete bool               `json:"snapshot_complete"`
	Lines            int                `json:"lines"`
	Summary          RewindApplySummary `json:"summary"`
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func qualifiedSQLTable(table string) string {
	if i := strings.IndexByte(table, '.'); i > 0 {
		return quoteIdent(table[:i]) + "." + quoteIdent(table[i+1:])
	}
	return quoteIdent(table)
}

func sqlLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	case json.Number:
		return x.String()
	case float64:
		return fmt.Sprintf("%v", x)
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		return "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
	default:
		b, _ := json.Marshal(x)
		return "'" + strings.ReplaceAll(string(b), "'", "''") + "'"
	}
}

func decodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func buildRewindSQL(table string, st *rowState) (string, error) {
	keyObj, err := decodeObject(st.key)
	if err != nil {
		return "", fmt.Errorf("decode key: %w", err)
	}
	pkCols := make([]string, 0, len(keyObj))
	for c := range keyObj {
		pkCols = append(pkCols, c)
	}
	sort.Strings(pkCols)
	qt := qualifiedSQLTable(table)
	if !st.exists || len(st.row) == 0 {
		conds := make([]string, 0, len(pkCols))
		for _, c := range pkCols {
			conds = append(conds, quoteIdent(c)+" = "+sqlLiteral(keyObj[c]))
		}
		if len(conds) == 0 {
			return "", errors.New("cannot delete without primary key columns")
		}
		return "DELETE FROM " + qt + " WHERE " + strings.Join(conds, " AND ") + ";", nil
	}
	rowObj, err := decodeObject(st.row)
	if err != nil {
		return "", fmt.Errorf("decode row: %w", err)
	}
	cols := make([]string, 0, len(rowObj))
	for c := range rowObj {
		cols = append(cols, c)
	}
	sort.Strings(cols)
	idents := make([]string, len(cols))
	vals := make([]string, len(cols))
	for i, c := range cols {
		idents[i] = quoteIdent(c)
		vals[i] = sqlLiteral(rowObj[c])
	}
	pkIdents := make([]string, len(pkCols))
	for i, c := range pkCols {
		pkIdents[i] = quoteIdent(c)
	}
	var updates []string
	for _, c := range cols {
		found := false
		for _, pk := range pkCols {
			if pk == c {
				found = true
				break
			}
		}
		if !found {
			updates = append(updates, quoteIdent(c)+" = EXCLUDED."+quoteIdent(c))
		}
	}
	stmt := "INSERT INTO " + qt + " (" + strings.Join(idents, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")"
	if len(pkIdents) > 0 {
		stmt += " ON CONFLICT (" + strings.Join(pkIdents, ", ") + ")"
		if len(updates) > 0 {
			stmt += " DO UPDATE SET " + strings.Join(updates, ", ")
		} else {
			stmt += " DO NOTHING"
		}
	}
	return stmt + ";", nil
}
