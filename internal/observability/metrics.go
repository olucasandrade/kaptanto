package observability

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// KaptantoMetrics holds all Prometheus metric vectors for kaptanto.
// Uses a custom registry (not global DefaultRegisterer) to prevent
// duplicate-registration panics in tests.
type KaptantoMetrics struct {
	reg                     *prometheus.Registry
	EventsDelivered         *prometheus.CounterVec   // kaptanto_events_delivered_total{consumer,table,operation}
	ConsumerLag             *prometheus.GaugeVec     // kaptanto_consumer_lag_events{consumer}
	ErrorsTotal             *prometheus.CounterVec   // kaptanto_errors_total{consumer,kind}
	SourceLagBytes          *prometheus.GaugeVec     // kaptanto_source_lag_bytes{source}
	CheckpointFlushes       prometheus.Counter       // kaptanto_checkpoint_flushes_total
	QueuePublishTotal       *prometheus.CounterVec   // queue_publish_total{sink}
	QueuePublishErrors      *prometheus.CounterVec   // queue_publish_errors_total{sink}
	QueuePublishLatency     *prometheus.HistogramVec // queue_publish_latency_seconds{sink}
	DLQEventsTotal          *prometheus.CounterVec   // kaptanto_dlq_events_total{consumer}
	DLQWriteFailuresTotal   *prometheus.CounterVec   // kaptanto_dlq_write_failures_total{consumer}
	TransformDroppedTotal   *prometheus.CounterVec   // kaptanto_transform_dropped_total{consumer}
	TransformErrorsTotal    *prometheus.CounterVec   // kaptanto_transform_errors_total{consumer}
	ActionEventsMatched     *prometheus.CounterVec   // kaptanto_action_events_matched_total{consumer}
	ActionEventsSkipped     *prometheus.CounterVec   // kaptanto_action_events_skipped_total{consumer}
	MCPToolCallsTotal       *prometheus.CounterVec   // mcp_tool_calls_total{tool,outcome}
	EnrichmentFailuresTotal *prometheus.CounterVec   // enrichment_failures_total{reason}
	MCPSubscriptionsActive  prometheus.Gauge         // mcp_subscriptions_active
	MCPEventsBufferedTotal  prometheus.Counter       // mcp_events_buffered_total
	MCPEventsDroppedTotal   *prometheus.CounterVec   // mcp_events_dropped_total{key}
	MCPNudgesTotal          prometheus.Counter       // mcp_nudges_total
	VectorEmbeddedTotal     prometheus.Counter       // vector_embedded_total
	VectorUpsertsTotal      prometheus.Counter       // vector_upserts_total
	VectorDeletesTotal      prometheus.Counter       // vector_deletes_total
	VectorSkippedTotal      *prometheus.CounterVec   // vector_skipped_total{reason}
	VectorEmbedLatency      prometheus.Histogram     // vector_embed_latency_seconds
	MongoSkippedDocsTotal   *prometheus.CounterVec   // mongodb_skipped_docs_total{reason}
	EventsCapturedTotal     *prometheus.CounterVec   // kaptanto_events_captured_total{table,operation}
	BackfillRowsTotal       *prometheus.CounterVec   // kaptanto_backfill_rows_total{table}
	DLQDepth                prometheus.Gauge         // kaptanto_dlq_depth
	ActionPending           prometheus.Gauge         // kaptanto_action_pending
	ActionCoalescedTotal    *prometheus.CounterVec   // kaptanto_action_debounce_coalesced_total{consumer}
	ActionWindowEmitted     *prometheus.CounterVec   // kaptanto_action_window_emitted_total{consumer}
	MCPWaitCallsTotal       *prometheus.CounterVec   // mcp_wait_calls_total{outcome}
	MCPWaitActive           prometheus.Gauge         // mcp_wait_active
	MCPWaitDuration         prometheus.Histogram     // mcp_wait_duration_seconds
}

// NewKaptantoMetrics creates a KaptantoMetrics with a fresh custom Prometheus
// registry. Calling it multiple times in the same process never panics because
// each call allocates its own prometheus.Registry instead of using the global
// DefaultRegisterer.
func NewKaptantoMetrics() *KaptantoMetrics {
	reg := prometheus.NewRegistry()
	m := &KaptantoMetrics{
		reg: reg,
		EventsDelivered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_events_delivered_total",
			Help: "Total events delivered, labeled by consumer, table, and operation.",
		}, []string{"consumer", "table", "operation"}),
		ConsumerLag: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kaptanto_consumer_lag_events",
			Help: "Number of events the consumer is behind the Event Log head.",
		}, []string{"consumer"}),
		ErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_errors_total",
			Help: "Total errors, labeled by consumer and kind (deliver, flush, grpc).",
		}, []string{"consumer", "kind"}),
		SourceLagBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "kaptanto_source_lag_bytes",
			Help: "WAL lag in bytes between source write LSN and flush LSN.",
		}, []string{"source"}),
		CheckpointFlushes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kaptanto_checkpoint_flushes_total",
			Help: "Total number of consumer cursor flush operations to SQLite.",
		}),
		QueuePublishTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "queue_publish_total",
			Help: "Total events published to queue sinks, labeled by sink type.",
		}, []string{"sink"}),
		QueuePublishErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "queue_publish_errors_total",
			Help: "Total publish errors to queue sinks, labeled by sink type.",
		}, []string{"sink"}),
		QueuePublishLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "queue_publish_latency_seconds",
			Help:    "Publish round-trip latency to queue sinks in seconds, labeled by sink type.",
			Buckets: prometheus.DefBuckets,
		}, []string{"sink"}),
		DLQEventsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_dlq_events_total",
			Help: "Total events written to the dead-letter queue, labeled by consumer.",
		}, []string{"consumer"}),
		DLQWriteFailuresTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_dlq_write_failures_total",
			Help: "Total failed writes to the dead-letter queue, labeled by consumer.",
		}, []string{"consumer"}),
		TransformDroppedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_transform_dropped_total",
			Help: "Total events dropped by transform filters, labeled by consumer.",
		}, []string{"consumer"}),
		TransformErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_transform_errors_total",
			Help: "Total transform evaluation errors, labeled by consumer.",
		}, []string{"consumer"}),
		ActionEventsMatched: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_action_events_matched_total",
			Help: "Total events matched by action routing, labeled by consumer.",
		}, []string{"consumer"}),
		ActionEventsSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_action_events_skipped_total",
			Help: "Total events skipped by action routing, labeled by consumer.",
		}, []string{"consumer"}),
		MCPToolCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_tool_calls_total",
			Help: "Total MCP tool calls, labeled by tool name and outcome (ok|denied|error).",
		}, []string{"tool", "outcome"}),
		EnrichmentFailuresTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "enrichment_failures_total",
			Help: "Total fail-open enrichment failures, labeled by reason (timeout, status, error, invalid, oversize, non_object).",
		}, []string{"reason"}),
		MCPSubscriptionsActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mcp_subscriptions_active",
			Help: "Number of active MCP ring-buffer subscriptions.",
		}),
		MCPEventsBufferedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mcp_events_buffered_total",
			Help: "Total events appended to MCP subscription ring buffers.",
		}),
		MCPEventsDroppedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_events_dropped_total",
			Help: "Total events evicted from MCP subscription rings due to capacity, labeled by API key name.",
		}, []string{"key"}),
		MCPNudgesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mcp_nudges_total",
			Help: "Total MCP notifications/resources/updated nudges sent for subscriptions.",
		}),
		VectorEmbeddedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vector_embedded_total",
			Help: "Total texts successfully embedded by the vector sink.",
		}),
		VectorUpsertsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vector_upserts_total",
			Help: "Total vectors successfully upserted by the vector sink.",
		}),
		VectorDeletesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "vector_deletes_total",
			Help: "Total vector IDs successfully deleted by the vector sink.",
		}),
		VectorSkippedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "vector_skipped_total",
			Help: "Total vector sink events skipped, labeled by reason (empty|unchanged).",
		}, []string{"reason"}),
		VectorEmbedLatency: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "vector_embed_latency_seconds",
			Help:    "Latency of vector sink Embed calls in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
		MongoSkippedDocsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mongodb_skipped_docs_total",
			Help: "Total MongoDB change stream documents skipped after decode/normalize failure, labeled by reason.",
		}, []string{"reason"}),
		EventsCapturedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_events_captured_total",
			Help: "Total events captured into the event log, labeled by table and operation.",
		}, []string{"table", "operation"}),
		BackfillRowsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_backfill_rows_total",
			Help: "Total snapshot rows emitted by backfill, labeled by table.",
		}, []string{"table"}),
		DLQDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kaptanto_dlq_depth",
			Help: "Number of entries currently waiting in the dead-letter queue.",
		}),
		ActionPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kaptanto_action_pending",
			Help: "Number of durable pending action windows waiting to fire.",
		}),
		ActionCoalescedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_action_debounce_coalesced_total",
			Help: "Total matching events coalesced into an existing action window, labeled by consumer.",
		}, []string{"consumer"}),
		ActionWindowEmitted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kaptanto_action_window_emitted_total",
			Help: "Total action windows dispatched after their debounce/coalesce delay, labeled by consumer.",
		}, []string{"consumer"}),
		MCPWaitCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mcp_wait_calls_total",
			Help: "Total MCP wait_for_change calls, labeled by outcome (ok|timeout|error|denied).",
		}, []string{"outcome"}),
		MCPWaitActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mcp_wait_active",
			Help: "Number of MCP wait_for_change calls currently blocked waiting for events.",
		}),
		MCPWaitDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "mcp_wait_duration_seconds",
			Help:    "Duration of MCP wait_for_change calls in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
	}
	reg.MustRegister(
		m.EventsDelivered,
		m.ConsumerLag,
		m.ErrorsTotal,
		m.SourceLagBytes,
		m.CheckpointFlushes,
		m.QueuePublishTotal,
		m.QueuePublishErrors,
		m.QueuePublishLatency,
		m.DLQEventsTotal,
		m.DLQWriteFailuresTotal,
		m.TransformDroppedTotal,
		m.TransformErrorsTotal,
		m.ActionEventsMatched,
		m.ActionEventsSkipped,
		m.MCPToolCallsTotal,
		m.EnrichmentFailuresTotal,
		m.MCPSubscriptionsActive,
		m.MCPEventsBufferedTotal,
		m.MCPEventsDroppedTotal,
		m.MCPNudgesTotal,
		m.VectorEmbeddedTotal,
		m.VectorUpsertsTotal,
		m.VectorDeletesTotal,
		m.VectorSkippedTotal,
		m.VectorEmbedLatency,
		m.MongoSkippedDocsTotal,
		m.EventsCapturedTotal,
		m.BackfillRowsTotal,
		m.DLQDepth,
		m.ActionPending,
		m.ActionCoalescedTotal,
		m.ActionWindowEmitted,
		m.MCPWaitCallsTotal,
		m.MCPWaitActive,
		m.MCPWaitDuration,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler returns an http.Handler that exposes the /metrics endpoint
// using the custom registry. Mount this at /metrics on the observability mux.
func (m *KaptantoMetrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Registry exposes the underlying prometheus.Registry for test verification.
func (m *KaptantoMetrics) Registry() *prometheus.Registry {
	return m.reg
}
