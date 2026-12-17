// Command preview serves the embedded Kaptanto dashboard against a synthetic
// event log and metrics, for UI development without provisioning databases.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:17810", "admin listen address")
	authToken := flag.String("auth-token", "", "optional admin bearer token")
	flag.Parse()
	dir, err := os.MkdirTemp("", "kaptanto-dashboard-preview-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	el, err := eventlog.Open(filepath.Join(dir, "events"), 64, 24*time.Hour)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = el.Close() }()
	now := time.Now().UTC()
	for i := 0; i < 18; i++ {
		op := event.OpInsert
		before := json.RawMessage(nil)
		after := json.RawMessage(`{"id":"` + string(rune('1'+i%9)) + `","status":"paid","total":"129.00"}`)
		if i%5 == 0 {
			op = event.OpUpdate
			before = json.RawMessage(`{"id":"7","status":"pending","total":"99.00"}`)
		}
		ev := &event.ChangeEvent{
			ID:             ulid.Make(),
			IdempotencyKey: "preview:public.orders:" + string(rune('1'+i%9)) + ":" + string(op) + ":" + time.Now().String(),
			Timestamp:      now.Add(-time.Duration(i) * 37 * time.Second),
			Source:         "preview",
			Operation:      op,
			Schema:         "public",
			Table:          "orders",
			Key:            json.RawMessage(`{"id":"` + string(rune('1'+i%9)) + `"}`),
			Before:         before,
			After:          after,
			Metadata:       map[string]any{"lsn": "0/1A2B3C4", "snapshot": false},
		}
		if _, err := el.Append(ev); err != nil {
			log.Fatal(err)
		}
	}
	metrics := observability.NewKaptantoMetrics()
	metrics.EventsDelivered.WithLabelValues("sse", "orders", "insert").Add(1240)
	metrics.EventsDelivered.WithLabelValues("sse", "orders", "update").Add(318)
	metrics.EventsDelivered.WithLabelValues("sse", "payments", "insert").Add(77)
	metrics.EventsCapturedTotal.WithLabelValues("public.orders", "insert").Add(1240)
	metrics.EventsCapturedTotal.WithLabelValues("public.orders", "update").Add(318)
	metrics.EventsCapturedTotal.WithLabelValues("public.payments", "insert").Add(77)
	metrics.ConsumerLag.WithLabelValues("sse:console").Set(0)
	metrics.ConsumerLag.WithLabelValues("action:custom:order-paid").Set(3)
	metrics.SourceLagBytes.WithLabelValues("default").Set(2844)
	metrics.ActionPending.Set(1)
	metrics.ActionWindowEmitted.WithLabelValues("action:custom:order-paid").Add(64)
	metrics.ActionEventsMatched.WithLabelValues("action:custom:order-paid").Add(82)
	metrics.ActionEventsSkipped.WithLabelValues("action:custom:order-paid").Add(1480)
	metrics.MCPWaitActive.Set(1)
	metrics.MCPWaitCallsTotal.WithLabelValues("ok").Add(23)
	metrics.DLQDepth.Set(2)
	metrics.DLQEventsTotal.WithLabelValues("vector").Add(2)
	metrics.ErrorsTotal.WithLabelValues("webhook", "deliver").Add(1)

	dlqStore, err := dlq.Open(filepath.Join(dir, "dlq.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = dlqStore.Close() }()
	payload, _ := json.Marshal(&event.ChangeEvent{
		ID: ulid.Make(), IdempotencyKey: "preview:public.payments:999:insert:preview", Timestamp: now.Add(-4 * time.Minute),
		Source: "preview", Operation: event.OpInsert, Schema: "public", Table: "payments",
		Key: json.RawMessage(`{"id":"999"}`), After: json.RawMessage(`{"id":"999","order_id":"7","amount":"42.00"}`),
	})
	_ = dlqStore.Write(context.Background(), dlq.Entry{ConsumerID: "action:custom:dead-letter", Table: "public.payments", PartitionID: 55, Seq: 1, Attempts: 5, Reason: "webhook sink: POST http://hooks.internal/paid returned 404", Payload: payload, CreatedAt: now.Add(-4 * time.Minute)})

	cfg := &config.Config{
		Source: "postgres://preview@db.internal/app", Output: "sse", DataDir: dir,
		Tables:    map[string]config.TableConfig{"public.orders": {}, "public.payments": {}},
		Retention: "24h", SourceID: "preview",
		Actions: []config.ActionConfig{{Name: "order-paid", Type: "slack", Debounce: "30s", MaxWait: "2m",
			Match: config.MatchConfig{Tables: []string{"public.orders"}, Operations: []string{"update"}, Changed: []string{"status"}, Where: "status = 'paid'"}}},
		MCP: config.MCPConfig{Enabled: true, Port: 7655},
	}
	rtr := router.NewRouter(el, 64, nil)
	srv, err := admin.New(admin.Options{
		Addr: *addr, Insecure: true, AuthToken: *authToken, EventLog: el, NumPartitions: 64, Config: cfg,
		Router:  rtr,
		Metrics: metrics, DLQ: dlqStore, Retention: 24 * time.Hour, MaxReplayJobs: 1,
		Output: "sse", SourceType: "postgres", Version: "preview",
		HealthHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}),
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { _ = rtr.Run(ctx) }()
	log.Printf("dashboard preview: http://%s/dashboard", *addr)
	if err := srv.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
