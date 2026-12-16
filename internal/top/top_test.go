package top

import (
	"strings"
	"testing"
	"time"
)

const fixture = `# HELP x
kaptanto_events_delivered_total{consumer="stdout",table="public.orders",operation="insert"} 10
kaptanto_events_delivered_total{consumer="stdout",table="public.orders",operation="update"} 5
kaptanto_events_captured_total{table="public.orders",operation="insert"} 20
kaptanto_consumer_lag_events{consumer="action:slack:paid"} 3
kaptanto_source_lag_bytes{source="default"} 4096
kaptanto_errors_total{consumer="sink",kind="deliver"} 2
kaptanto_dlq_events_total{consumer="sink"} 1
kaptanto_dlq_depth 4
kaptanto_action_pending 2
kaptanto_action_window_emitted_total{consumer="action:slack:paid"} 7
mcp_wait_active 1
mcp_wait_calls_total{outcome="ok"} 9
kaptanto_backfill_rows_total{table="public.orders"} 100
`

func TestParseAggregateRender(t *testing.T) {
	samples, err := ParseMetrics(strings.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	snap := Aggregate(samples, now, nil)
	if snap.EventsTotal != 15 || snap.CapturedTotal != 20 || snap.Tables["public.orders"] != 15 {
		t.Fatalf("bad totals: %+v", snap)
	}
	if snap.ConsumerLag["action:slack:paid"] != 3 || snap.SourceLag["default"] != 4096 {
		t.Fatalf("bad lags: %+v", snap)
	}
	if snap.DLQDepth != 4 || snap.ActionPending != 2 || snap.ActionEmitted != 7 || snap.MCPWaitActive != 1 || snap.Errors["sink:deliver"] != 2 {
		t.Fatalf("bad gauges: %+v", snap)
	}
	prev := snap
	later := now.Add(5 * time.Second)
	samples2 := append([]Sample(nil), samples...)
	for i := range samples2 {
		if samples2[i].Name == "kaptanto_events_delivered_total" {
			samples2[i].Value *= 2
		}
	}
	snap2 := Aggregate(samples2, later, &prev)
	if snap2.EventsPerSec <= 0 {
		t.Fatalf("expected positive events/sec, got %v", snap2.EventsPerSec)
	}
	var b strings.Builder
	Render(&b, snap2, false)
	out := b.String()
	if !strings.Contains(out, "events delivered: 30") || !strings.Contains(out, "public.orders") || !strings.Contains(out, "dlq depth: 4") {
		t.Fatalf("unexpected render: %s", out)
	}
}
