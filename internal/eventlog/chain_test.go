package eventlog

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/oklog/ulid/v2"
	"github.com/olucasandrade/kaptanto/internal/event"
)

func mustULID(seed byte) ulid.ULID {
	var b [16]byte
	b[15] = seed
	return ulid.ULID(b)
}

func TestVerifyChain_OKAndTamper(t *testing.T) {
	dir := t.TempDir()
	el, err := Open(dir, 4, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = el.Close() }()
	for i := byte(1); i <= 5; i++ {
		ev := &event.ChangeEvent{
			IdempotencyKey: "k" + string(rune('a'+i)),
			Timestamp:      time.Now().UTC(),
			Operation:      event.OpInsert,
			Schema:         "public",
			Table:          "t",
			Key:            json.RawMessage(`{"id":` + string(rune('0'+i)) + `}`),
			After:          json.RawMessage(`{"id":` + string(rune('0'+i)) + `}`),
		}
		ev.ID = mustULID(byte(i))
		if _, err := el.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	// Duplicate append must not add a chain entry.
	dup := &event.ChangeEvent{IdempotencyKey: "kb", Operation: event.OpInsert, Key: json.RawMessage(`{"id":1}`), After: json.RawMessage(`{"id":1}`)}
	if _, err := el.Append(dup); err != nil {
		t.Fatal(err)
	}
	rep, err := el.VerifyChain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 5 {
		t.Fatalf("expected OK with 5 checked, got ok=%v checked=%d mismatches=%v", rep.OK, rep.Checked, rep.Mismatches)
	}
	tips, err := el.ChainTips(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, tip := range tips {
		total += tip.Seq
	}
	if total == 0 {
		t.Fatal("expected non-zero chain tips")
	}

	// Tamper one event value directly in Badger.
	if err := el.db.Update(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		it.Rewind()
		for it.Valid() {
			k := it.Item().KeyCopy(nil)
			if len(k) == 14 && k[0] == prefixPart {
				return txn.Set(k, []byte(`{"tampered":true}`))
			}
			it.Next()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep, err = el.VerifyChain(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.Mismatches) == 0 {
		t.Fatalf("expected tamper detection, got ok=%v mismatches=%v", rep.OK, rep.Mismatches)
	}
}
