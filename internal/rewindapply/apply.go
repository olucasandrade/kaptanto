// Package rewindapply applies reconstructed rewind rows to a target Postgres
// in a single transaction. Used by the CLI and the admin API apply endpoint.
package rewindapply

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Summary reports rows written and deleted by Apply.
type Summary struct {
	Upserts int `json:"upserts"`
	Deletes int `json:"deletes"`
}

// Line is one reconstructed row state from the rewind API.
type Line struct {
	Key    json.RawMessage `json:"key"`
	Row    json.RawMessage `json:"row"`
	Exists bool            `json:"exists"`
}

// DecodeLines parses NDJSON rewind output from /admin/v1/rewind.
func DecodeLines(r io.Reader) ([]Line, error) {
	var out []Line
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var l Line
		if err := json.Unmarshal(line, &l); err != nil {
			return nil, fmt.Errorf("decode rewind line: %w", err)
		}
		out = append(out, l)
	}
	return out, sc.Err()
}

func decodeJSONValue(raw json.RawMessage) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func pgArg(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err == nil {
			return b
		}
		return nil
	default:
		return x
	}
}

func cmdQuoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func cmdQuoteTable(table string) string {
	if i := strings.IndexByte(table, '.'); i > 0 {
		return cmdQuoteIdent(table[:i]) + "." + cmdQuoteIdent(table[i+1:])
	}
	return cmdQuoteIdent(table)
}

// normalizedKeyString canonicalizes a key object so text-form WAL keys
// ({"id":"1"}) compare equal to native live-table values ({"id":1}).
func normalizedKeyString(obj map[string]any) string {
	norm := make(map[string]any, len(obj))
	for k, v := range obj {
		switch x := v.(type) {
		case nil:
			norm[k] = nil
		case string:
			norm[k] = x
		case json.Number:
			norm[k] = x.String()
		case bool:
			norm[k] = x
		default:
			b, _ := json.Marshal(x)
			var s string
			if err := json.Unmarshal(b, &s); err == nil {
				norm[k] = s
			} else {
				norm[k] = string(b)
			}
		}
	}
	b, _ := json.Marshal(norm)
	return string(b)
}

// Apply executes the reconstructed state against dsn in one transaction.
func Apply(ctx context.Context, dsn, table string, lines []Line, syncDeletes bool) (Summary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return Summary{}, fmt.Errorf("apply: connect target: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return Summary{}, fmt.Errorf("apply: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	return applyTx(ctx, tx, table, lines, syncDeletes)
}

//nolint:gocyclo // single-transaction upsert/delete/sync-deletes SQL builder
func applyTx(ctx context.Context, tx pgx.Tx, table string, lines []Line, syncDeletes bool) (Summary, error) {
	var summary Summary
	qt := cmdQuoteTable(table)
	upserts, deletes := 0, 0
	reconstructedKeys := make(map[string]struct{})
	for _, l := range lines {
		keyVal, err := decodeJSONValue(l.Key)
		if err != nil {
			return Summary{}, fmt.Errorf("apply: decode key: %w", err)
		}
		keyObj, ok := keyVal.(map[string]any)
		if !ok {
			return Summary{}, errors.New("apply: key must be a JSON object")
		}
		pkCols := sortedKeys(keyObj)
		reconstructedKeys[normalizedKeyString(keyObj)] = struct{}{}
		if !l.Exists || len(l.Row) == 0 || string(l.Row) == "null" {
			conds := make([]string, len(pkCols))
			args := make([]any, len(pkCols))
			for i, c := range pkCols {
				conds[i] = fmt.Sprintf("%s = $%d", cmdQuoteIdent(c), i+1)
				args[i] = pgArg(keyObj[c])
			}
			if _, err := tx.Exec(ctx, "DELETE FROM "+qt+" WHERE "+strings.Join(conds, " AND "), append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...); err != nil {
				return Summary{}, fmt.Errorf("apply: delete: %w", err)
			}
			deletes++
			continue
		}
		rowVal, err := decodeJSONValue(l.Row)
		if err != nil {
			return Summary{}, fmt.Errorf("apply: decode row: %w", err)
		}
		rowObj, ok := rowVal.(map[string]any)
		if !ok {
			return Summary{}, errors.New("apply: row must be a JSON object")
		}
		cols := sortedKeys(rowObj)
		idents := make([]string, len(cols))
		ph := make([]string, len(cols))
		args := make([]any, len(cols))
		for i, c := range cols {
			idents[i] = cmdQuoteIdent(c)
			ph[i] = fmt.Sprintf("$%d", i+1)
			args[i] = pgArg(rowObj[c])
		}
		var updates []string
		for _, c := range cols {
			isPK := false
			for _, pk := range pkCols {
				if pk == c {
					isPK = true
					break
				}
			}
			if !isPK {
				updates = append(updates, cmdQuoteIdent(c)+" = EXCLUDED."+cmdQuoteIdent(c))
			}
		}
		var pkIdents []string
		for _, c := range pkCols {
			pkIdents = append(pkIdents, cmdQuoteIdent(c))
		}
		stmt := "INSERT INTO " + qt + " (" + strings.Join(idents, ", ") + ") VALUES (" + strings.Join(ph, ", ") + ")"
		if len(pkIdents) > 0 {
			stmt += " ON CONFLICT (" + strings.Join(pkIdents, ", ") + ")"
			if len(updates) > 0 {
				stmt += " DO UPDATE SET " + strings.Join(updates, ", ")
			} else {
				stmt += " DO NOTHING"
			}
		}
		if _, err := tx.Exec(ctx, stmt, append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...); err != nil {
			return Summary{}, fmt.Errorf("apply: upsert: %w", err)
		}
		upserts++
	}

	if syncDeletes {
		pkCols, err := queryPKColumns(ctx, tx, table)
		if err != nil {
			return Summary{}, fmt.Errorf("apply: sync-deletes: discover primary key: %w", err)
		}
		if len(pkCols) == 0 {
			return Summary{}, errors.New("apply: sync-deletes requires a table with a primary key")
		}
		conds := make([]string, len(pkCols))
		sel := make([]string, len(pkCols))
		for i, c := range pkCols {
			sel[i] = cmdQuoteIdent(c)
			conds[i] = fmt.Sprintf("%s = $%d", cmdQuoteIdent(c), i+1)
		}
		rows, err := tx.Query(ctx, "SELECT "+strings.Join(sel, ", ")+" FROM "+qt)
		if err != nil {
			return Summary{}, fmt.Errorf("apply: sync-deletes scan: %w", err)
		}
		type liveRow struct {
			vals []any
			key  map[string]any
		}
		var extras []liveRow
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				rows.Close()
				return Summary{}, err
			}
			keyObj := make(map[string]any, len(pkCols))
			for i, c := range pkCols {
				keyObj[c] = vals[i]
			}
			ck := normalizedKeyString(normalizeViaJSON(keyObj))
			if _, ok := reconstructedKeys[ck]; !ok {
				extras = append(extras, liveRow{vals: vals, key: keyObj})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Summary{}, err
		}
		rows.Close()
		for _, ex := range extras {
			args := make([]any, len(pkCols))
			for i := range pkCols {
				args[i] = ex.vals[i]
			}
			if _, err := tx.Exec(ctx, "DELETE FROM "+qt+" WHERE "+strings.Join(conds, " AND "), append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...); err != nil {
				return Summary{}, fmt.Errorf("apply: sync-deletes delete: %w", err)
			}
			deletes++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return Summary{}, fmt.Errorf("apply: commit: %w", err)
	}
	summary.Upserts = upserts
	summary.Deletes = deletes
	return summary, nil
}

func normalizeViaJSON(obj map[string]any) map[string]any {
	b, _ := json.Marshal(obj)
	var norm map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	_ = dec.Decode(&norm)
	return norm
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func queryPKColumns(ctx context.Context, tx pgx.Tx, table string) ([]string, error) {
	rows, err := tx.Query(ctx, `
SELECT a.attname
FROM pg_index i
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
WHERE i.indrelid = $1::regclass AND i.indisprimary
ORDER BY array_position(i.indkey, a.attnum)`, table)
	if err != nil {
		return nil, err
	}
	defer func() { rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}
