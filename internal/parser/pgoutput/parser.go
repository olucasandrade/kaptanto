package pgoutput

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/olucasandrade/kaptanto/internal/event"
)

// Parser converts raw pgoutput WAL bytes into *event.ChangeEvent values.
//
// It maintains a RelationCache (schema metadata) and a TOASTCache (for merging
// unchanged TOAST column values in UPDATE events).
//
// Parse returns (nil, nil) for Begin, Commit, Relation, and streaming control
// messages — these update internal state but do not produce ChangeEvents.
//
// Parse returns (nil, error) for DML messages referencing an unknown RelationID.
//
// The parser tracks streaming-transaction state internally: it sets inStream=true
// when a StreamStartMessageV2 is received and inStream=false on StreamStopMessageV2.
// This is required for correct decoding of proto_version '2' messages when
// streaming=true is enabled, because in-stream messages carry a 4-byte XID prefix
// that must be stripped before the payload is decoded.
type Parser struct {
	sourceID   string
	idGen      *event.IDGenerator
	relations  *RelationCache
	toast      *TOASTCache
	currentLSN pglogrepl.LSN
	changeSeq  uint64 // per-transaction monotonic counter, reset on Begin and first StreamStart
	inStream   bool   // true between StreamStartMessageV2 and StreamStopMessageV2

	// primaryKeys maps "schema.table" (or bare "table") to ordered PK column
	// names discovered from the catalog. Needed because with REPLICA IDENTITY
	// FULL pgoutput flags every column as part of the key; without this map
	// the event key would include non-PK columns and change between updates.
	primaryKeys map[string][]string
}

// SetPrimaryKeys installs catalog-discovered primary-key columns keyed by
// qualified ("schema.table") or bare table name. Safe to call before streaming;
// callers should set it after construction and before Run.
func (p *Parser) SetPrimaryKeys(keys map[string][]string) {
	cp := make(map[string][]string, len(keys))
	for k, v := range keys {
		if len(v) == 0 {
			continue
		}
		cp[k] = append([]string(nil), v...)
	}
	p.primaryKeys = cp
}

func (p *Parser) keyColumnsFor(rel *pglogrepl.RelationMessageV2) []string {
	if len(p.primaryKeys) == 0 {
		return nil
	}
	if cols, ok := p.primaryKeys[rel.Namespace+"."+rel.RelationName]; ok {
		return cols
	}
	if cols, ok := p.primaryKeys[rel.RelationName]; ok {
		return cols
	}
	return nil
}

// extractKey extracts the primary key map from a tuple. When catalog PK
// columns are known and the tuple covers the full relation column list, it
// selects only those columns (correct under REPLICA IDENTITY FULL); otherwise
// it falls back to pgoutput's key-column flags via extractPK.
func (p *Parser) extractKey(rel *pglogrepl.RelationMessageV2, cols []*pglogrepl.TupleDataColumn) map[string]any {
	pkCols := p.keyColumnsFor(rel)
	if len(pkCols) > 0 && len(cols) == len(rel.Columns) {
		wanted := make(map[string]struct{}, len(pkCols))
		for _, c := range pkCols {
			wanted[c] = struct{}{}
		}
		out := make(map[string]any, len(pkCols))
		for i, relCol := range rel.Columns {
			if _, ok := wanted[relCol.Name]; !ok {
				continue
			}
			col := cols[i]
			switch col.DataType {
			case pglogrepl.TupleDataTypeText:
				out[relCol.Name] = string(col.Data)
			case pglogrepl.TupleDataTypeNull:
				out[relCol.Name] = nil
			case pglogrepl.TupleDataTypeBinary:
				out[relCol.Name] = fmt.Sprintf("\\x%x", col.Data)
			}
		}
		if len(out) == len(pkCols) {
			return out
		}
	}
	return extractPK(rel, cols)
}

// New creates a Parser for the given source identifier.
// sourceID is embedded in every ChangeEvent's Source and IdempotencyKey fields.
func New(sourceID string, idGen *event.IDGenerator) *Parser {
	return &Parser{
		sourceID:  sourceID,
		idGen:     idGen,
		relations: NewRelationCache(),
		toast:     NewTOASTCache(),
	}
}

// Parse decodes a raw pgoutput WAL message and returns a ChangeEvent.
//
// The inStream parameter is ignored; the parser tracks streaming state
// internally by watching StreamStartMessageV2 / StreamStopMessageV2 messages.
// Callers may always pass false.
func (p *Parser) Parse(walData []byte, _ bool) (*event.ChangeEvent, error) {
	msg, err := pglogrepl.ParseV2(walData, p.inStream)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: parse WAL bytes: %w", err)
	}

	switch m := msg.(type) {
	case *pglogrepl.BeginMessage:
		p.currentLSN = m.FinalLSN
		// Reset the per-transaction change counter. pgoutput emits one message
		// per row change and reuses the commit LSN for every change in the
		// transaction, so the counter is what makes each change's idempotency
		// key unique. It is deterministic across restart/resend because Postgres
		// re-streams the transaction in the same order from the same LSN.
		p.changeSeq = 0
		return nil, nil

	case *pglogrepl.CommitMessage:
		return nil, nil

	case *pglogrepl.RelationMessageV2:
		p.relations.Set(m)
		return nil, nil

	case *pglogrepl.InsertMessageV2:
		return p.handleInsert(m)

	case *pglogrepl.UpdateMessageV2:
		return p.handleUpdate(m)

	case *pglogrepl.DeleteMessageV2:
		return p.handleDelete(m)

	case *pglogrepl.StreamStartMessageV2:
		p.inStream = true
		// FirstSegment==1 is the streamed equivalent of Begin: reset the
		// per-transaction counter so crash replay mints the same keys.
		// Later segments of the same XID must not reset — that would collide
		// changeSeq across segments of one transaction.
		if m.FirstSegment == 1 {
			p.changeSeq = 0
		}
		return nil, nil

	case *pglogrepl.StreamStopMessageV2:
		p.inStream = false
		return nil, nil

	case *pglogrepl.StreamCommitMessageV2:
		// Analogous to Begin.FinalLSN: CommitLSN is the durable identity of
		// this transaction. DML already parsed in this stream still carries
		// the previous currentLSN; the connector rewrites those keys before
		// AppendBatch (CHK-01: streamed rows stay in walBuf until now).
		p.currentLSN = m.CommitLSN
		p.inStream = false
		return nil, nil

	case *pglogrepl.StreamAbortMessageV2:
		p.inStream = false
		return nil, nil

	default:
		// Truncate, Type, Origin, and other control messages — no ChangeEvent.
		return nil, nil
	}
}

// handleInsert processes an InsertMessageV2.
func (p *Parser) handleInsert(m *pglogrepl.InsertMessageV2) (*event.ChangeEvent, error) {
	rel, ok := p.relations.Get(m.RelationID)
	if !ok {
		return nil, fmt.Errorf("pgoutput: unknown relation ID %d", m.RelationID)
	}

	if m.Tuple == nil {
		return nil, fmt.Errorf("pgoutput: insert for relation %d has no tuple", m.RelationID)
	}

	pkMap := p.extractKey(rel, m.Tuple.Columns)
	pkStr := marshalPK(pkMap)
	tk := toastKey{RelationID: m.RelationID, PK: pkStr}
	row, afterJSON, err := decodeSerializeAndRow(rel, m.Tuple.Columns, nil)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: decode/serialize after-row (insert): %w", err)
	}
	if row != nil {
		p.toast.Set(tk, row)
	}

	keyJSON, err := json.Marshal(pkMap)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: marshal key: %w", err)
	}

	ev := p.newEvent(rel, event.OpInsert, pkStr, keyJSON, nil, afterJSON)
	return ev, nil
}

// handleUpdate processes an UpdateMessageV2.
func (p *Parser) handleUpdate(m *pglogrepl.UpdateMessageV2) (*event.ChangeEvent, error) {
	rel, ok := p.relations.Get(m.RelationID)
	if !ok {
		return nil, fmt.Errorf("pgoutput: unknown relation ID %d", m.RelationID)
	}

	if m.NewTuple == nil {
		return nil, fmt.Errorf("pgoutput: update for relation %d has no new tuple", m.RelationID)
	}

	// For TOAST merge: look up the cached row by primary key from new tuple.
	pkMap := p.extractKey(rel, m.NewTuple.Columns)
	pkStr := marshalPK(pkMap)
	tk := toastKey{RelationID: m.RelationID, PK: pkStr}

	var prevRow map[string]any
	if cached, found := p.toast.Get(tk); found {
		prevRow = cached
	}

	row, afterJSON, err := decodeSerializeAndRow(rel, m.NewTuple.Columns, prevRow)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: decode/serialize after-row (update): %w", err)
	}
	if row != nil {
		p.toast.Set(tk, row)
	}

	keyJSON, err := json.Marshal(pkMap)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: marshal key: %w", err)
	}

	var beforeJSON json.RawMessage
	if m.OldTuple != nil {
		oldRow := decodeColumns(rel, m.OldTuple.Columns, nil)
		var merr error
		beforeJSON, merr = json.Marshal(oldRow)
		if merr != nil {
			return nil, fmt.Errorf("pgoutput: marshal before-row (update): %w", merr)
		}
	}
	ev := p.newEvent(rel, event.OpUpdate, pkStr, keyJSON, beforeJSON, afterJSON)
	return ev, nil
}

// handleDelete processes a DeleteMessageV2.
func (p *Parser) handleDelete(m *pglogrepl.DeleteMessageV2) (*event.ChangeEvent, error) {
	rel, ok := p.relations.Get(m.RelationID)
	if !ok {
		return nil, fmt.Errorf("pgoutput: unknown relation ID %d", m.RelationID)
	}

	if m.OldTuple == nil {
		return nil, fmt.Errorf("pgoutput: delete for relation %d has no old tuple (REPLICA IDENTITY NOTHING?)", m.RelationID)
	}

	pkMap := p.extractKey(rel, m.OldTuple.Columns)
	pkStr := marshalPK(pkMap)
	tk := toastKey{RelationID: m.RelationID, PK: pkStr}
	p.toast.Delete(tk)

	keyJSON, err := json.Marshal(pkMap)
	if err != nil {
		return nil, fmt.Errorf("pgoutput: marshal key: %w", err)
	}

	oldRow := decodeColumns(rel, m.OldTuple.Columns, nil)
	beforeJSON, merr := json.Marshal(oldRow)
	if merr != nil {
		return nil, fmt.Errorf("pgoutput: marshal before-row (delete): %w", merr)
	}
	ev := p.newEvent(rel, event.OpDelete, pkStr, keyJSON, beforeJSON, nil)
	return ev, nil
}

// newEvent builds a ChangeEvent with the idempotency key and metadata.
func (p *Parser) newEvent(
	rel *pglogrepl.RelationMessageV2,
	op event.Operation,
	pkStr string,
	keyJSON json.RawMessage,
	beforeJSON json.RawMessage,
	afterJSON json.RawMessage,
) *event.ChangeEvent {
	lsn := p.currentLSN
	lsnStr := lsn.String()

	// changeSeq disambiguates multiple changes to the same (pk, op) within one
	// transaction, which all share the commit LSN. Without it the second such
	// change would dedup against the first in the EventLog and be silently lost.
	// It is deterministic across restart/resend because Postgres re-streams the
	// transaction in the same order from the same LSN.
	changeSeq := p.changeSeq
	p.changeSeq++
	changeSeqStr := strconv.FormatUint(changeSeq, 10)

	// Build the idempotency key by concatenation rather than fmt.Sprintf — all
	// parts are already strings, so a strings.Builder avoids the reflection and
	// per-arg boxing cost on the source-parse hot path. Format:
	//   sourceID:namespace.relationName:pkStr:op:lsn:changeSeq
	var sb strings.Builder
	opStr := string(op)
	sb.Grow(len(p.sourceID) + len(rel.Namespace) + len(rel.RelationName) +
		len(pkStr) + len(opStr) + len(lsnStr) + len(changeSeqStr) + 6)
	sb.WriteString(p.sourceID)
	sb.WriteByte(':')
	sb.WriteString(rel.Namespace)
	sb.WriteByte('.')
	sb.WriteString(rel.RelationName)
	sb.WriteByte(':')
	sb.WriteString(pkStr)
	sb.WriteByte(':')
	sb.WriteString(opStr)
	sb.WriteByte(':')
	sb.WriteString(lsnStr)
	sb.WriteByte(':')
	sb.WriteString(changeSeqStr)
	idempotencyKey := sb.String()

	return &event.ChangeEvent{
		ID:             p.idGen.New(),
		IdempotencyKey: idempotencyKey,
		Timestamp:      time.Now(),
		Source:         p.sourceID,
		Operation:      op,
		Schema:         rel.Namespace,
		Table:          rel.RelationName,
		Key:            keyJSON,
		Before:         beforeJSON,
		After:          afterJSON,
		Metadata: map[string]any{
			"lsn":      lsnStr,
			"snapshot": false,
		},
	}
}

// CurrentLSN returns the commit LSN of the current (or just-completed)
// transaction. For streamed transactions this is 0 until StreamCommit, then
// StreamCommit.CommitLSN.
func (p *Parser) CurrentLSN() pglogrepl.LSN {
	return p.currentLSN
}

// ClearRelationCache resets the relation cache and streaming state. It must be
// called at the start of every new replication session — Postgres re-sends
// RelationMessages at the beginning of each session, so stale OID → schema
// mappings must be evicted and the inStream flag reset to false.
func (p *Parser) ClearRelationCache() {
	p.relations = NewRelationCache()
	p.inStream = false
	p.changeSeq = 0
	p.currentLSN = 0
}

// RelationCache returns the live relation metadata cache. Callers must not
// retain the pointer across ClearRelationCache — always re-fetch.
func (p *Parser) RelationCache() *RelationCache {
	return p.relations
}

// marshalPK JSON-marshals the primary key map into a compact string.
// Returns "{}" on marshal failure (should not happen with string/nil values).
func marshalPK(pkMap map[string]any) string {
	b, err := json.Marshal(pkMap)
	if err != nil {
		return "{}"
	}
	return string(b)
}
