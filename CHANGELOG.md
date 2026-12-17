# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.1.0] - 2026-12-17

### Added

#### Database DVR and audit
- Enable the live admin API with `--admin-addr` to inspect retained history, stream changes, and manage dead-letter entries alongside any output.
- Use `kaptanto rewind` to reconstruct a row or table at a point in time. Export JSONL or SQL, or apply the result to Postgres. Deleting rows absent from the snapshot requires a complete baseline and explicit confirmation.
- Preview a replay with `kaptanto replay --dry-run` or deliver events to the primary sink or selected actions. Replay preserves event IDs and idempotency keys and leaves live cursors and source checkpoints untouched.
- Run `kaptanto verify` to check per-partition SHA-256 chains against signed Ed25519 checkpoints. The first startup creates a signing key under the data directory by default.

#### Operations and troubleshooting
- Inspect the running pipeline in the embedded browser dashboard at `/dashboard` or in the terminal with `kaptanto top` and `kaptanto tui`.
- Check source readiness with `kaptanto doctor`, generate starter configurations with `recipes` and `init`, and debug webhook deliveries with `kaptanto listen`.
- Try multiple databases and sinks in the [local lab](lab/). The [DVR and automation guide](docs/dvr-automation.md) covers setup, retention limits, and recovery examples.

#### Automation and agents
- Filter updates by `changed` columns and group events per key with `debounce` (wait for a quiet period) or `coalesce` (use a fixed window).
- Trigger OpenBot agents and Grok Bot routines with the new `openbot` and `grokbot` actions. MCP clients can wait for a matching event with `wait_for_change`.

### Fixed

- Hash oversized Badger deduplication keys so long idempotency keys no longer block appends and prevent Postgres from recycling WAL. Existing short keys keep their original format.
- Omit probe errors from `/healthz` responses and logs to prevent disclosure of connection details.
- Correct the documentation sitemap, Postgres replication grants, and idempotency key examples.

## [1.0.0] - 2026-08-19

### Added

#### Actions engine
- **Actions** (`actions:` in YAML, `output: none` for a pure action processor): each type is a function from params + secrets to a webhook sink config and transform (ACT-01). Events that match no rule are acknowledged and the cursor advances (ACT-03)
- Built-in types: `slack`, `discord`, `email`, `cache-invalidate`, `vector-upsert`, `inngest`, `triggerdev`, `http-request`, `custom`, `lambda`, `cloudflare-worker`, `vercel`
- **Routing rules** (`match:`) compile at startup (RTG-01): table globs, operation bitmasks, and row-level `where` expressions; miss-path matching allocates nothing (RTG-02)
- Secret params must be `${VAR}` env-var references — never logged, never in OpenAPI, never stored as literals (ACT-02)

#### Webhook sink & transforms
- **`output: webhook`** — HTTP sink with HMAC, optional AWS SigV4 (`auth.aws-sigv4`), batching, and ping templates
- **Transform engines** — `go-template` and `jq` (gojq) with a runtime timeout; missing template keys and long-running jq filters are execution errors

#### Dead-letter queue
- SQLite-backed **DLQ** with configurable retention; permanent delivery errors skip poison events and advance the cursor instead of blocking the key forever
- Prometheus metrics for DLQ and transform failures

#### OpenAPI discovery
- Deterministic OpenAPI 3.0.3 spec at `/openapi.json` (OAS-01), reflecting configured actions and omitting secret params

#### Vector sink
- **`output: vector`** — extract text → embed → upsert/delete into pgvector, Pinecone, or Qdrant
- SHA-256 hash cache skips re-embed of unchanged text (VEC-01); embedders return order-preserving vectors (VEC-02); stable IDs are `<schema.table>:<canonical-key-JSON>` (VEC-03)

#### MCP server
- Optional **MCP** server (disabled by default, MCP-04): streamable HTTP, per-key ACL + redaction on every tool result (MCP-01), session-scoped ring subscriptions (MCP-02), and a complete audit log that never contains row data or key material (MCP-03)
- Tools include `list_tables`, `get_table_schema`, ring drain, and a recent-event index (`get_event_by_id`)

#### AI enrichment
- Fail-open HTTP **`ai_context`** stage before EventLog.Append (AIC-01); response bodies must be JSON objects ≤ 16 KiB (AIC-02). Enrichment failure never blocks durability

#### SDKs & integrations
- `@kaptanto/events` TypeScript SSE client (`KaptantoStream`) and `n8n-nodes-kaptanto` community trigger node
- `@kaptanto/mastra` adapter (`kaptantoTrigger`, `toAgentContext`)
- `kaptanto` Python SDK (pydantic `ChangeEvent` + httpx SSE client, optional `langchain` extra)
- Published `@kaptanto/events` 0.1.0, `@kaptanto/mastra` 0.1.0, `n8n-nodes-kaptanto` 0.1.0 to npm; `kaptanto` 0.1.0 to PyPI

### Changed

- **Breaking:** broker-sink observability endpoints (`/metrics`, `/healthz`, `/openapi.json`) and the gRPC observability port now require TLS unless `--insecure` is set. Previously these endpoints started in plaintext. To migrate, either configure `server-tls` or pass `--insecure` for local development

### Fixed

#### Pipeline wiring
- DLQ is now wired into the production pipeline
- Webhook sink URLs are redacted in errors and DLQ reason strings; non-HTTP(S) URLs are rejected at startup or dead-lettered after rendering
- Resolved action secrets are no longer expanded a second time by the webhook sink
- Inngest events use the event timestamp instead of send-time; Inngest supports a configurable `api-url`
- Shared event-name template validation between Inngest and Trigger.dev
- `cache-invalidate` url-template supports `{{.After.<col>}}` and `{{.Before.<col>}}`

#### Source / checkpoint / backfill
- Streamed Postgres WAL commits are checkpointed and aborted transactions are discarded
- A completed backfill is reset when the replication slot is lost
- Quoted Postgres identifiers parse correctly in snapshot SQL
- Standby heartbeat acknowledgements cap at the last saved LSN
- MongoDB uses per-collection resume tokens and resumes across reconnect; decode failures skip-and-advance with a metric
- SnapshotID stays stable across crash-resume; cluster backfill watermarks are indexed via NATS observers

#### EventLog / router / auth
- `AppendBatch` chunks wide rows so Badger does not return `ErrTxnTooBig`
- Cluster EventLog reuses long-lived NATS pull consumers in `ReadPartition`
- `BatchFlusher` cursor save is capped at the retry floor (RTR-04)
- SSE/gRPC consumer IDs are bound to the bearer principal

#### Enrichment / MCP / vector
- Enricher dials a vetted IP (SSRF TOCTOU closed), uses keep-alives, and half-opens the circuit breaker after cool-down
- MCP requires `MCP_API_KEY`; Cloudflare Worker actions require auth opt-in
- Vector hash-skip tracks pending IDs, isolates delete poison, and tolerates concurrent `CREATE TABLE IF NOT EXISTS` unique-violation races

### Performance

- TOAST cache capped with LRU eviction
- NATS EventLog: async `AppendBatch` and partition notify; Badger `ReadPartition` lazy-decodes via raw bytes
- Router persists cursors after releasing `Router.mu`
- Vector: LRU hash cache, batched writes, fewer extract allocations
- SQS: per-partition batch ID collision map persisted across flushes

### Infrastructure

- Tag-triggered npm (`events-v*` / `mastra-v*` / `n8n-v*`) and PyPI (`python-v*`) publish workflows with OIDC provenance
- Landing homepage refreshed for ten outputs and AI-native features; crawlable `/docs/[slug]` routes render full HTML
- CI: mutation-test floors ratcheted for enrich/vector/action/mcp; zizmor cache-poisoning and impostor-commit alerts cleared; Go, GitHub Actions, and Rust dependency groups bumped

## [0.3.0] - 2026-07-04

### Added

#### Data-plane security
- **Bearer-token authentication** for the SSE and gRPC data plane (`auth-token` config field or `KAPTANTO_AUTH_TOKEN` env var); enforced at startup for every network output, including sink-mode observability endpoints — `--insecure` opts out with a loud warning
- **Server-side TLS / mTLS** for the inbound SSE and gRPC servers (`server-tls` YAML block), distinct from per-sink outbound TLS; incomplete client-CA-only configs are rejected at startup
- Case-insensitive `Bearer` scheme handling; sink observability endpoints protected by the same middleware

#### Source safety
- Postgres source now **fails closed when no tables are configured**; capturing the whole database requires an explicit `--all-tables` opt-in

### Fixed

#### Router / delivery correctness
- Consumer cursor persists only up to the lowest blocked-group floor, and follow-on events for blocked message groups are queued and drained inline instead of dropped or re-read (RTR-04)
- `BatchFlusher` cursor advance deferred until the flush actually succeeds
- Delivery gated by each consumer's own cursor; pending buffer scoped per partition to prevent cross-partition data loss
- Retries delivered outside the scheduler lock

#### Backfill / snapshot correctness
- Snapshot discovers the table's real primary-key columns instead of assuming a column named `id`
- Schema, table, and PK identifiers quoted in keyset snapshot SQL
- Snapshot PK values normalized to WAL text form so watermark hashes match (BKF-02); watermark check pages through partitions instead of loading them whole
- Cursor advances from the last scanned PK; sends to a nil EventLog block instead of silently dropping rows

#### Parsing / key correctness
- Unique idempotency key per change within a transaction (previously collided)
- Primary-key canonicalization for `pgtype.Numeric`, `bytea`, UUID `[16]byte`, bool, and `timestamptz` values so WAL and snapshot forms agree
- Nil-tuple guards in pgoutput insert/update/delete handlers
- `--tables` splits on commas as documented

#### Security hardening
- DSN passwords — including query-parameter form — redacted from startup logs and HA errors
- Raw primary-key values and idempotency keys removed from delivery-failure and dead-letter logs
- Data directory created with `0700`; HTTP server timeouts set on SSE and observability endpoints; SSE CORS locked down by default with a configurable allowed origin

### Performance

- Raw-bytes passthrough on fan-out: events are no longer re-marshaled per consumer (EventLog → outputs)
- Router dispatch: 10 ms poll loop replaced with event-driven notify (500 ms fallback); per-event allocations eliminated
- Backfill: snapshot row appends batched to amortise fsync cost; watermark scan replaced with an indexed lookup (was O(rows × events)); per-row field/PK work hoisted out of the loop
- MongoDB: change-stream appends batched into the EventLog
- Queue sinks: publishes batched via the `BatchFlusher` interface; SSE consumer drops redundant cursor persistence; column-filter allow-set precomputed per consumer

### Infrastructure

- CI strictness: golangci-lint standard suite with gocyclo 25, dedicated race-detector job, 70% coverage gate with per-package floors, mutation-test efficacy ratchet at 60%
- Security scanning is now blocking: CodeQL, zizmor, cargo-audit; GitHub Actions SHA-pinned; dependency bumps for CVEs (`golang.org/x/net`, `pgx/v5`)
- New e2e crash/restart durability, backfill race, and SSE coverage; Rust FFI tests wired into CI; integration suite skip-detection canaries and RabbitMQ round-trip
- Landing page CI gate (lint/typecheck/build + smoke tests), site-wide security headers, live GitHub star count, benchmark report refreshed from the July 2026 clean runs
- Benchmark harness fixes: idempotent NATS stream pre-creation, statsd RSS collection, stack lifecycle owned by `cmd/scenarios`

## [0.2.0] - 2026-05-30

### Added

#### New sink outputs
- **NATS JetStream sink** (`--output nats`) — publishes CDC events to a NATS JetStream subject; configurable subject prefix and per-table routing
- **AWS SQS sink** (`--output sqs`) — delivers events to SQS FIFO queues with per-table `QueueURLTemplate` routing and a validated queue pool
- **Apache Kafka sink** (`--output kafka`) — produces events to Kafka topics via franz-go; per-table topic routing
- **GCP Pub/Sub sink** (`--output pubsub`) — publishes to Pub/Sub topics with lazy publisher pool and per-table topic routing
- **RabbitMQ sink** (`--output rabbitmq`) — AMQP 0-9-1 publish with publisher confirms and automatic reconnect loop

#### Sink hardening
- mTLS / TLS support for all sinks (`tls.ca_file`, `tls.cert_file`, `tls.key_file`)
- Per-table routing via `QueueURLTemplate` for SQS
- Sink-level output metrics (published events, errors, latency)

#### HA cluster mode (`--cluster`)
- **NATS-backed EventLog** — replaces local Badger with a distributed JetStream stream; embeds a NATS server per node
- **PartitionManager** — claims/steals/releases the 64 FNV-1a partitions across nodes using epoch fencing (SRCC-01)
- **Epoch fencing** — `WalLeaderElector` prevents split-brain WAL writes across epochs
- **NodeHeartbeater** — liveness heartbeat written to Postgres; stale nodes have partitions stolen
- **PostgresCursorStore / PostgresBackfillStore** — shared cursor and backfill state for multi-node deployments
- `--cluster-peers` and `--cluster-nats-port` CLI flags for peer discovery

#### Config & observability
- New YAML fields: `sinks.*` (all five sink types), `cluster.*`, `tls.*`
- Extended Prometheus metrics for sink outputs and cluster partition ownership
- `--output` flag usage string updated to list all 8 modes

#### Examples
- `examples/audit-trail` — event-sourced audit log
- `examples/cursor-resume` — consumer cursor persistence across restarts
- `examples/fanout` — broadcasting a single stream to multiple consumers

### Changed

- `internal/cmd/root.go` split into `filters.go`, `mongo.go`, and `output.go` for maintainability
- Landing page revamped: new component structure, realistic benchmark numbers, docs content, use-cases section, changelog timeline
- Existing examples refreshed to match current API

### Infrastructure

- **Benchmark harness** (`bench/`) — end-to-end comparison of kaptanto, Debezium, Sequin, PeerDB across five scenarios: `steady`, `burst`, `large-batch`, `crash-recovery`, `idle`
- Kafka and NATS sink collector adapters added to the benchmark harness
- Two-node cluster scenario (`--scenario cluster`) in the benchmark
- CI benchmark workflow (`benchmark.yml`) — runs on push to `main` and on release tags; uploads `REPORT.md` + raw metrics as a 90-day artifact
- Goreleaser publishes multi-platform binaries (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64) and Docker Hub images on every `v*` tag

## [0.1.0] - 2025-01-01

Initial release.

- Postgres WAL logical replication source (pgoutput)
- MongoDB Change Streams source
- stdout NDJSON, SSE (`/events`), and gRPC (`CdcStream`) outputs
- Durable Badger EventLog with 64-partition FNV-1a fan-out and TTL dedup
- Keyset-cursor snapshot backfill with WatermarkChecker
- SQLite checkpoints (source LSN + consumer cursors)
- Per-key delivery ordering in the Router (RTR-04)
- Postgres advisory-lock leader election (~5 s failover)
- Prometheus metrics + `/healthz` endpoint
- Single static CGO-free binary (`CGO_ENABLED=0`)
