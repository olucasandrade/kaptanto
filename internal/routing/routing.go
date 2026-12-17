// Package routing provides compiled match-rule evaluation for the kaptanto
// action/routing layer. Each MatchConfig compiles into a Matcher at startup
// (RTG-01); Match calls on the hot path are allocation-free on miss (RTG-02).
package routing

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/output"
)

// MatchConfig declares a single match rule in YAML/JSON configuration.
type MatchConfig struct {
	Tables     []string `yaml:"tables"`     // globs: "public.orders", "public.*", "*"; empty = all
	Operations []string `yaml:"operations"` // insert|update|delete|read; empty = all
	Where      string   `yaml:"where"`      // existing WHERE grammar; empty = always true
	Changed    []string `yaml:"changed"`    // only match when at least one listed column changed
}

// opBitmask encodes a set of operations as bitflags for O(1) membership check.
type opBitmask uint8

const (
	opInsert opBitmask = 1 << iota
	opUpdate
	opDelete
	opRead
	opAll = opInsert | opUpdate | opDelete | opRead
)

var canonicalOps = map[string]opBitmask{
	"insert": opInsert,
	"update": opUpdate,
	"delete": opDelete,
	"read":   opRead,
}

// Matcher is the compiled form of a MatchConfig. Its Match method is safe for
// concurrent use and performs no allocations on the miss path.
type Matcher struct {
	tables    []tableGlob
	matchAll  bool // true when Tables is empty (match all tables)
	ops       opBitmask
	rowFilter *output.RowFilter
	changed   []string
}

// Compile validates and compiles mc into a Matcher. It returns a descriptive
// error naming the offending field and value on any validation failure.
// Compile must be called at startup; any error should abort the process (RTG-01).
func Compile(mc MatchConfig) (*Matcher, error) {
	m := &Matcher{}

	if len(mc.Tables) == 0 {
		m.matchAll = true
	} else {
		m.tables = make([]tableGlob, len(mc.Tables))
		for i, pat := range mc.Tables {
			g, err := compileTableGlob(pat)
			if err != nil {
				return nil, fmt.Errorf("compile match rule: %w", err)
			}
			m.tables[i] = g
		}
	}

	if len(mc.Operations) == 0 {
		m.ops = opAll
	} else {
		for _, raw := range mc.Operations {
			op := strings.ToLower(strings.TrimSpace(raw))
			bit, ok := canonicalOps[op]
			if !ok {
				return nil, fmt.Errorf("compile match rule: operations: unknown operation %q", raw)
			}
			m.ops |= bit
		}
	}

	rf, err := output.ParseRowFilter(mc.Where)
	if err != nil {
		return nil, fmt.Errorf("compile match rule: where: %w", err)
	}
	m.rowFilter = rf

	if len(mc.Changed) > 0 {
		m.changed = make([]string, 0, len(mc.Changed))
		for _, col := range mc.Changed {
			col = strings.TrimSpace(col)
			if col == "" {
				return nil, fmt.Errorf("compile match rule: changed: column name must not be empty")
			}
			m.changed = append(m.changed, col)
		}
	}

	return m, nil
}

// Match reports whether ev satisfies this matcher's tables AND operations AND
// where clause. It performs no heap allocation on the miss path and no I/O ever.
// A non-nil error means the row data is malformed and the caller must treat it
// as a permanent delivery failure.
func (m *Matcher) Match(ev *event.ChangeEvent) (bool, error) {
	// Fast-path: operation bitmask check.
	if !m.matchOp(ev.Operation) {
		return false, nil
	}

	// Table glob check.
	if !m.matchAll {
		name := qualifiedName(ev.Schema, ev.Table)
		if !m.matchTable(name) {
			return false, nil
		}
	}

	// WHERE row filter (always true for nil/empty filter).
	ok, err := m.rowFilter.Match(ev)
	if err != nil || !ok {
		return ok, err
	}
	if len(m.changed) == 0 {
		return true, nil
	}
	before, after, err := decodedRows(ev)
	if err != nil {
		return false, err
	}
	for _, col := range m.changed {
		bv, bok := before[col]
		av, aok := after[col]
		if bok != aok || !reflect.DeepEqual(bv, av) {
			return true, nil
		}
	}
	return false, nil
}

func (m *Matcher) matchOp(op event.Operation) bool {
	switch op {
	case event.OpInsert:
		return m.ops&opInsert != 0
	case event.OpUpdate:
		return m.ops&opUpdate != 0
	case event.OpDelete:
		return m.ops&opDelete != 0
	case event.OpRead:
		return m.ops&opRead != 0
	default:
		return false
	}
}

func (m *Matcher) matchTable(name string) bool {
	for i := range m.tables {
		if m.tables[i].match(name) {
			return true
		}
	}
	return false
}

func decodedRows(ev *event.ChangeEvent) (before, after map[string]any, err error) {
	if len(ev.Before) > 0 && string(ev.Before) != "null" {
		if err := json.Unmarshal(ev.Before, &before); err != nil {
			return nil, nil, err
		}
	}
	if len(ev.After) > 0 && string(ev.After) != "null" {
		if err := json.Unmarshal(ev.After, &after); err != nil {
			return nil, nil, err
		}
	}
	return before, after, nil
}

func qualifiedName(schema, table string) string {
	if schema == "" {
		return table
	}
	return schema + "." + table
}
