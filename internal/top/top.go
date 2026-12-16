// Package top parses Prometheus metrics and renders the `kaptanto top` view.
package top

import (
	"bufio"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Sample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// ParseMetrics parses Prometheus text exposition format into samples.
func ParseMetrics(r io.Reader) ([]Sample, error) {
	var out []Sample
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		var metricPart, valPart string
		if sp < 0 {
			sp = strings.LastIndexByte(line, '\t')
			if sp < 0 {
				continue
			}
		}
		metricPart = line[:sp]
		valPart = strings.TrimSpace(line[sp+1:])
		if i := strings.IndexByte(valPart, ' '); i > 0 {
			valPart = valPart[:i]
		}
		v, err := strconv.ParseFloat(valPart, 64)
		if err != nil {
			continue
		}
		name := metricPart
		var labels map[string]string
		if i := strings.IndexByte(metricPart, '{'); i >= 0 {
			name = metricPart[:i]
			labels = parseLabels(metricPart[i+1:])
		}
		out = append(out, Sample{Name: name, Labels: labels, Value: v})
	}
	return out, sc.Err()
}

func parseLabels(s string) map[string]string {
	s = strings.TrimSuffix(strings.TrimSpace(s), "}")
	out := map[string]string{}
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ',' || s[i] == ' ') {
			i++
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(s[i : i+eq])
		i += eq + 1
		if i >= len(s) || s[i] != '"' {
			break
		}
		i++
		var b strings.Builder
		for i < len(s) && s[i] != '"' {
			if s[i] == '\\' && i+1 < len(s) {
				i++
			}
			b.WriteByte(s[i])
			i++
		}
		if i < len(s) {
			i++
		}
		out[key] = b.String()
	}
	return out
}

// Snapshot is the aggregated state shown by top.
type Snapshot struct {
	At            time.Time          `json:"at"`
	HealthOK      bool               `json:"health_ok"`
	EventsTotal   float64            `json:"events_total"`
	EventsPerSec  float64            `json:"events_per_sec"`
	CapturedTotal float64            `json:"captured_total"`
	Tables        map[string]float64 `json:"tables"`
	ConsumerLag   map[string]float64 `json:"consumer_lag"`
	SourceLag     map[string]float64 `json:"source_lag_bytes"`
	Errors        map[string]float64 `json:"errors"`
	DLQEvents     float64            `json:"dlq_events"`
	DLQDepth      float64            `json:"dlq_depth"`
	ActionPending float64            `json:"action_pending"`
	ActionEmitted float64            `json:"action_emitted"`
	MCPWaitActive float64            `json:"mcp_wait_active"`
	MCPWaitCalls  float64            `json:"mcp_wait_calls"`
	BackfillRows  map[string]float64 `json:"backfill_rows"`
	PrevEvents    float64            `json:"-"`
	PrevAt        time.Time          `json:"-"`
}

// Aggregate folds raw samples into a Snapshot.
func Aggregate(samples []Sample, now time.Time, prev *Snapshot) Snapshot {
	s := Snapshot{
		At:           now,
		Tables:       map[string]float64{},
		ConsumerLag:  map[string]float64{},
		SourceLag:    map[string]float64{},
		Errors:       map[string]float64{},
		BackfillRows: map[string]float64{},
	}
	for _, sm := range samples {
		switch sm.Name {
		case "kaptanto_events_delivered_total":
			s.EventsTotal += sm.Value
			key := sm.Labels["table"]
			if key == "" {
				key = sm.Labels["consumer"]
			}
			s.Tables[key] += sm.Value
		case "kaptanto_events_captured_total":
			s.CapturedTotal += sm.Value
		case "kaptanto_consumer_lag_events":
			s.ConsumerLag[sm.Labels["consumer"]] = sm.Value
		case "kaptanto_source_lag_bytes":
			s.SourceLag[sm.Labels["source"]] = sm.Value
		case "kaptanto_errors_total":
			key := sm.Labels["consumer"] + ":" + sm.Labels["kind"]
			s.Errors[key] += sm.Value
		case "kaptanto_dlq_events_total":
			s.DLQEvents += sm.Value
		case "kaptanto_dlq_depth":
			s.DLQDepth = sm.Value
		case "kaptanto_action_pending":
			s.ActionPending = sm.Value
		case "kaptanto_action_window_emitted_total":
			s.ActionEmitted += sm.Value
		case "mcp_wait_active":
			s.MCPWaitActive = sm.Value
		case "mcp_wait_calls_total":
			s.MCPWaitCalls += sm.Value
		case "kaptanto_backfill_rows_total":
			s.BackfillRows[sm.Labels["table"]] += sm.Value
		}
	}
	if prev != nil && !now.Equal(prev.At) {
		dt := now.Sub(prev.At).Seconds()
		if dt > 0 {
			s.EventsPerSec = (s.EventsTotal - prev.EventsTotal) / dt
		}
		s.PrevEvents = prev.EventsTotal
		s.PrevAt = prev.At
	}
	return s
}

// Render writes a human dashboard snapshot. tui adds ANSI clear-screen.
func Render(w io.Writer, s Snapshot, tui bool) {
	var b strings.Builder
	if tui {
		b.WriteString("\033[H\033[2J")
	}
	health := "DOWN"
	if s.HealthOK {
		health = "healthy"
	}
	fmt.Fprintf(&b, "kaptanto top  %s  health=%s\n", s.At.Format("15:04:05"), health)
	fmt.Fprintf(&b, "events delivered: %.0f  (%.1f/s)   captured: %.0f   errors: %.0f\n", s.EventsTotal, s.EventsPerSec, s.CapturedTotal, sumMap(s.Errors))
	fmt.Fprintf(&b, "dlq depth: %.0f  dlq total: %.0f   action pending: %.0f  emitted: %.0f\n", s.DLQDepth, s.DLQEvents, s.ActionPending, s.ActionEmitted)
	fmt.Fprintf(&b, "mcp waits active: %.0f  total: %.0f\n", s.MCPWaitActive, s.MCPWaitCalls)
	writeSortedMap(&b, "consumer lag", s.ConsumerLag)
	writeSortedMap(&b, "source lag bytes", s.SourceLag)
	writeSortedMap(&b, "tables (delivered)", s.Tables)
	writeSortedMap(&b, "backfill rows", s.BackfillRows)
	if len(s.Errors) > 0 {
		writeSortedMap(&b, "errors", s.Errors)
	}
	_, _ = io.WriteString(w, b.String())
}

func sumMap(m map[string]float64) float64 {
	var t float64
	for _, v := range m {
		t += v
	}
	return t
}

func writeSortedMap(b *strings.Builder, title string, m map[string]float64) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(b, "%s:\n", title)
	for i, k := range keys {
		if i >= 8 {
			fmt.Fprintf(b, "  ... and %d more\n", len(keys)-i)
			break
		}
		name := k
		if name == "" {
			name = "(unlabeled)"
		}
		fmt.Fprintf(b, "  %-32s %.0f\n", name, m[k])
	}
}
