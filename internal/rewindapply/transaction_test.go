package rewindapply

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type recordingTx struct {
	pgx.Tx
	statements []string
	args       [][]any
	failAt     int
	committed  bool
	keys       []any
	live       []any
}

func (tx *recordingTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.statements = append(tx.statements, sql)
	tx.args = append(tx.args, args)
	if len(tx.statements) == tx.failAt {
		return pgconn.CommandTag{}, errors.New("write failed")
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (tx *recordingTx) Commit(context.Context) error { tx.committed = true; return nil }

type keyRows struct {
	pgx.Rows
	data []any
	pos  int
}

func (r *keyRows) Next() bool             { r.pos++; return r.pos <= len(r.data) }
func (r *keyRows) Scan(dst ...any) error  { *dst[0].(*string) = r.data[r.pos-1].(string); return nil }
func (r *keyRows) Values() ([]any, error) { return []any{r.data[r.pos-1]}, nil }
func (r *keyRows) Close()                 {}
func (r *keyRows) Err() error             { return nil }
func (tx *recordingTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "i.indisprimary") && len(args) == 1 && args[0] == "public.orders":
		return &keyRows{data: tx.keys}, nil
	case sql == `SELECT "id" FROM "public"."orders"`:
		return &keyRows{data: tx.live}, nil
	default:
		return nil, errors.New("unexpected query: " + sql)
	}
}

func TestTransactionalWrites(t *testing.T) {
	lines, err := DecodeLines(strings.NewReader(`{"key":{"id":1},"row":{"id":1,"price":4.5,"info":{"paid":true}},"exists":true}
{"key":{"id":2},"row":{"id":2},"exists":true}
{"key":{"id":3,"region":"North"}}`))
	if err != nil {
		t.Fatal(err)
	}
	tx := &recordingTx{}
	result, err := applyTx(t.Context(), tx, `public.or"ders`, lines, false)
	if err != nil || result != (Summary{Upserts: 2, Deletes: 1}) || !tx.committed {
		t.Fatal(result, err, tx.committed)
	}
	want := []string{
		`INSERT INTO "public"."or""ders" ("id", "info", "price") VALUES ($1, $2, $3) ON CONFLICT ("id") DO UPDATE SET "info" = EXCLUDED."info", "price" = EXCLUDED."price"`,
		`INSERT INTO "public"."or""ders" ("id") VALUES ($1) ON CONFLICT ("id") DO NOTHING`,
		`DELETE FROM "public"."or""ders" WHERE "id" = $1 AND "region" = $2`,
	}
	mode := pgx.QueryExecModeSimpleProtocol
	args := [][]any{{mode, int64(1), []byte(`{"paid":true}`), 4.5}, {mode, int64(2)}, {mode, int64(3), "North"}}
	if !reflect.DeepEqual(tx.statements, want) || !reflect.DeepEqual(tx.args, args) {
		t.Fatalf("unexpected writes: %v %v", tx.statements, tx.args)
	}
	for i := range lines {
		tx = &recordingTx{failAt: i + 1}
		if result, err := applyTx(t.Context(), tx, "orders", lines, false); err == nil || tx.committed || result != (Summary{}) || len(tx.statements) != i+1 {
			t.Errorf("failure at %d: %v %v", i, result, err)
		}
	}
}

func TestSyncDeletesPreservesEquivalentKeys(t *testing.T) {
	lines := []Line{{Key: []byte(`{"id":"42"}`), Row: []byte(`{"id":"42"}`), Exists: true}}
	tx := &recordingTx{keys: []any{"id"}, live: []any{int32(42), int32(7)}}
	result, err := applyTx(t.Context(), tx, "public.orders", lines, true)
	if err != nil || !tx.committed || result != (Summary{Upserts: 1, Deletes: 1}) || len(tx.args) != 2 || tx.args[1][1] != int32(7) || tx.statements[1] != `DELETE FROM "public"."orders" WHERE "id" = $1` {
		t.Fatal(result, tx.args, err)
	}
	tx = &recordingTx{}
	if _, err := applyTx(t.Context(), tx, "public.orders", lines, true); err == nil || !strings.Contains(err.Error(), "primary key") || tx.committed {
		t.Fatal("sync without primary key", err)
	}
}

func TestInvalidReconstructionAbortsWrites(t *testing.T) {
	for _, line := range []Line{{Key: []byte("{")}, {Key: []byte("3")}, {Key: []byte(`{"id":1}`), Row: []byte("["), Exists: true}, {Key: []byte(`{"id":1}`), Row: []byte("[]"), Exists: true}} {
		tx := &recordingTx{}
		if _, err := applyTx(t.Context(), tx, "orders", []Line{line}, false); err == nil || tx.committed || len(tx.args) != 0 {
			t.Errorf("invalid row accepted: %s", line.Key)
		}
	}
}
