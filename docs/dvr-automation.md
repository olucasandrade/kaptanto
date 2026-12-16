# Database DVR, Automation, and Agent Change Feed

This guide covers the live admin API, point-in-time rewind, replay, tamper-evident
verification, stateful action rules, `kaptanto listen`, `kaptanto top`, and the
MCP `wait_for_change` tool.

## Live admin API

Enable the admin control plane alongside any output mode:

```bash
kaptanto --source "$DATABASE_URL" --tables public.orders \
  --output sse --port 7654 --insecure \
  --admin-addr 127.0.0.1:7656
```

Loopback plaintext requires `--insecure` (development only). Non-loopback binds require
`admin.allow-remote: true`, TLS (`server-tls` / `--tls-cert` / `--tls-key`), and an auth
token (`--auth-token` or `KAPTANTO_AUTH_TOKEN`).

| Endpoint | Purpose |
|---|---|
| `GET /admin/v1/status` | Version, output, retention, replay job counts, chain tips |
| `GET /admin/v1/tape` | Retained tape coverage: time range, per-table counts, snapshot completeness, chain root hash |
| `GET /admin/v1/rewind` | Stream reconstructed rows at `?table=&at=&key=&format=jsonl|sql` |
| `POST /admin/v1/replay` | Submit a replay job (dry-run or deliver to primary/actions) |
| `GET /admin/v1/replays[/{id}]` | List/inspect replay jobs |
| `POST /admin/v1/replays/{id}/cancel` | Cancel a replay job |
| `GET /admin/v1/verify` | Verify hash chain + signed checkpoints |
| `GET /admin/v1/stream` | Universal live SSE event tap (works with any primary output) |
| `GET /admin/v1/dlq`, `GET/DELETE /admin/v1/dlq/{id}` | Inspect/delete dead-letter entries |

The admin API never mutates source checkpoints or live consumer cursors. Replay jobs
use isolated consumers and preserve original event IDs and idempotency keys.

## Database DVR

### Rewind (point-in-time reconstruction)

```bash
# Print rows at a point in time (JSONL)
kaptanto rewind --url http://127.0.0.1:7656 --token "$TOKEN" \
  --table public.orders --at 10m

# Reconstruct a single key (numeric/text forms are normalized)
kaptanto rewind --url http://127.0.0.1:7656 --token "$TOKEN" \
  --table public.orders --key '{"id":42}' --at '2026-12-14T09:55:00Z'

# Generate SQL or apply to a Postgres target in one transaction
kaptanto rewind --url ... --table public.orders --at 10m --format sql
kaptanto rewind --url ... --table public.orders --at 10m --apply "$DATABASE_URL"

# Whole-table sync including deletion of rows created after --at (opt-in)
kaptanto rewind --url ... --table public.orders --at 10m \
  --apply "$DATABASE_URL" --sync-deletes --yes
```

Safety rules:

- `--at` accepts RFC3339 timestamps, `now`, or a duration ago (`10m`).
- Postgres uses a cutoff LSN resolved from WAL event metadata; snapshot rows carry
  `metadata.snapshot_lsn` and are included only when the snapshot baseline predates the cutoff.
- Requests before the earliest retained event or nonexistent keys are refused unless
  `--allow-partial` is passed.
- `--sync-deletes` requires a complete snapshot baseline for the table and `--yes`.
- Delete restoration needs full before-images or earlier tape state (`REPLICA IDENTITY FULL`).

### Replay

```bash
# Preview matched events without delivering
kaptanto replay --url http://127.0.0.1:7656 --from 1h --to now --dry-run

# Deliver to the pipeline's primary sink, all actions, or one action
kaptanto replay --url ... --from 1h --to now --target primary
kaptanto replay --url ... --from 1h --to now --target actions
kaptanto replay --url ... --from 1h --to now --tables public.orders --target action:order-paid
```

Replay scans retained tape partitions in per-key order, retries transient sink errors,
preserves `IdempotencyKey`, and respects `--continue-on-error`. Ctrl-C cancels the job.

### Always-on tamper-evident audit chain

Every Badger event-log append computes a SHA-256 sidecar chain
(`hash_n = SHA-256(prev_hash || partition || seq || raw_event_bytes)`). An Ed25519
key pair is generated at `<data-dir>/audit.key` (0600, public key `.pub`) on first start
and signed checkpoints are written to `<data-dir>/checkpoints.ndjson` every 5 minutes
(and on shutdown). Override with `audit.sign-key`, `audit.checkpoint-interval`,
`audit.checkpoint-file`.

```bash
kaptanto verify --url http://127.0.0.1:7656 --token "$TOKEN"
kaptanto verify --url ... --json
kaptanto verify keygen --out ./audit.key
```

`verify` detects modified events, missing chain entries, broken links, and truncated
tails anchored by checkpoints; exit code 1 means verification failed.

## Automation

### Recipes and doctor

```bash
kaptanto doctor --source "$DATABASE_URL"
kaptanto recipes
kaptanto init --source "$DATABASE_URL" --recipe slack-on-paid --out kaptanto.yaml
```

Recipes: `local-webhook`, `slack-on-paid`, `audit-trail`, `mcp-agent`.

### Stateful action rules (`debounce`, `coalesce`, `changed`)

```yaml
actions:
  - name: order-paid
    type: slack
    params:
      webhook-url: ${SLACK_WEBHOOK_URL}
    match:
      tables: [public.orders]
      operations: [update]
      changed: [status]
      where: "status = 'paid'"
    debounce: 30s
    max-wait: 2m        # optional cap under continuous updates
```

- `debounce`: per-key quiet window; resets on each matching event.
- `coalesce`: fixed per-key window from the first matching event.
- `changed`: only matches when at least one listed column differs before vs after.
- Pending windows commit durably **before** the router cursor advances (SQLite
  `<data-dir>/actions.db` single-node; shared Postgres tables on `--cluster-dsn` in
  cluster mode with lease/ownership checks and receipt deduplication).
- Failures retry with exponential backoff and dead-letter after 5 attempts.

### `kaptanto listen` — attach to any stream

```bash
# Universal admin tap (works with stdout, Kafka, NATS, SSE, gRPC, webhook, vector, ...)
kaptanto listen --tap http://127.0.0.1:7656 --token "$TOKEN" \
  --consumer dev --forward http://localhost:3000/webhooks --secret "$WEBHOOK_SECRET"

# Direct stream adapters
kaptanto listen --stream sse --url http://127.0.0.1:7654 --token "$TOKEN" --forward ...
kaptanto listen --stream grpc --url http://127.0.0.1:7654 --forward ...
kaptanto listen --stream kafka --config kaptanto.yaml --topic cdc.public.orders --forward ...
kaptanto listen --stream nats --config kaptanto.yaml --forward ...
kaptanto listen --stream sqs --config kaptanto.yaml --forward ...
kaptanto listen --stream pubsub --config kaptanto.yaml --subscription cdc-sub --forward ...
kaptanto listen --stream rabbitmq --config kaptanto.yaml --queue kaptanto-listen --forward ...
kaptanto --source ... --output stdout | kaptanto listen --stream stdin --forward ...
```

Direct queue adapters can compete with real consumers; prefer `--tap` for debugging a
production pipeline. Forwards carry `X-Kaptanto-Idempotency-Key`, `X-Kaptanto-Event-ID`,
and `X-Kaptanto-Signature` (`t=<unix>,v1=<hmac-sha256>` over `t.body`). Deliveries are stored
in `--db` (default `.kaptanto/listen.db`) and can be inspected/replayed:

```bash
kaptanto deliveries list
kaptanto deliveries show <id>
kaptanto deliveries replay <id> --secret "$WEBHOOK_SECRET"
kaptanto deliveries purge
```

### Interactive TUI (`kaptanto tui` / `kaptanto top`)

With the admin API running, the terminal UI is a full control plane:

```bash
kaptanto tui --url http://127.0.0.1:7656 --token "$TOKEN"
# or: kaptanto top --url http://127.0.0.1:7656 --token "$TOKEN"
```

Use `1`–`9` or ←/→ to switch views. Wide terminals show a navigation rail.
From 120 columns, you can inspect records beside the list. At smaller widths,
Enter opens the selected record and Esc returns to the list. Use PgUp/PgDn
to scroll, `r` to refresh and `q` or Ctrl-C to quit.

| Key | View | Controls |
| --- | --- | --- |
| 1 | Overview | Monitor capture, delivery, errors and consumer lag |
| 2 | Stream | `P` start/stop, `C` clear, ↑/↓ select, Enter inspect |
| 3 | Tape | Check retention, coverage and snapshot completion |
| 4 | Rewind | Enter previews rows, Ctrl-S previews SQL, Ctrl-A requests apply |
| 5 | Replay | Enter submits, `j`/`k` select a job, `c` requests cancellation |
| 6 | Verify | Enter checks the chain and signed checkpoints |
| 7 | Dead letters | ↑/↓ select, Enter inspect, `t` switch target, `p` replay, `d` request deletion |
| 8 | Actions | Inspect matching conditions and pending windows |
| 9 | Doctor | Enter runs source readiness checks |

On forms, Tab and Shift-Tab move between fields. Press `i` to type, then Enter
or Esc to finish editing. While editing, digits and shortcut letters are ordinary
text. Space toggles a focused checkbox outside edit mode. Replay starts in
dry-run mode. Check the target before enabling delivery. For rewind apply,
job cancellation and deletion, review the prompt and press `y` to confirm or
Esc to cancel. Set `NO_COLOR=1` for monochrome output.

`kaptanto top --once`, `--json`, `--plain`, and non-TTY invocations remain a metrics-only
snapshot viewer against `/metrics` + `/healthz` (point `--url` at `--metrics-addr` for
stdout pipelines).

### Browser dashboard

The admin server embeds a branded operations dashboard (no external assets or build step):

```
http://<admin-addr>/dashboard        # default http://127.0.0.1:7656/dashboard
```

The UI shell is public, but it opens on a **sign-in screen** and every data/action API
call requires the admin bearer token (the token is stored in the browser's
localStorage and sent as `Authorization: Bearer ...`). If the admin API was started
with `--insecure` on loopback, it can be used without a token.

Open Commands with ⌘K or Ctrl+K. Type to filter, use the arrow keys to choose
a page or command, and press Enter to open it. Esc closes the palette, an
inspector drawer or a confirmation. A local instance with authentication
disabled opens directly on Overview. After signing out, sign in with an empty
token to reconnect to that instance.

- **Overview** — health narrative, source → Kaptanto tape → output topology,
  live throughput chart, delivered/captured/lag/DLQ/actions/MCP/errors cards,
  per-table activity, consumer lag, and a “needs attention” panel.
- **Live events** — universal event tap with consumer cursor, table/operation
  filters, pause/resume, column differences and copyable JSON. Apply filters
  restarts the tap. The inspector stays on the same event as new rows arrive.
- **Tape & rewind** — a table-aware time slider, point-in-time preview (JSONL/SQL), and
  server-side rewind apply with explicit destructive confirmation.
- **Replay** — dry-run by default, watch scanned/matched/delivered counters, and cancel.
- **Audit & verify** — run chain/checkpoint verification and inspect mismatches.
- **Action rules** — configured rules, matching conditions, debounce/coalesce
  windows, pending/matched/skipped/emitted counters.
- **Dead letters** — filter by ID, consumer, table or reason, inspect payloads, replay to the primary sink/actions, or
  delete with a confirmation modal.
- **Doctor** — run source/pipeline readiness checks and copy fix SQL.

All mutating actions show loading states, toasts, and confirmation dialogs where
destructive. The UI polls the active page every few seconds; Live events uses a
streaming fetch so it also works when the admin server is behind auth headers
(EventSource cannot set an Authorization header).

### `kaptanto listen` interactive TUI

In a terminal `kaptanto listen` opens an interactive delivery screen: ↑/↓ select,
Enter inspect request and response, PgUp/PgDn scroll, Esc close, `r` replay selected, `R` replay all failed,
`f` failed-only filter, `g`/`G` top/bottom, `c` clear view, `q` quit. Use `--no-tui`
for line output.

### `kaptanto top` (classic metrics snapshot)

```bash
# stdout pipelines: expose metrics on an extra listener
kaptanto --source ... --output stdout --metrics-addr 127.0.0.1:7657
kaptanto top --url http://127.0.0.1:7657

# SSE/broker pipelines already serve /metrics on --port
kaptanto top --url http://127.0.0.1:7654
kaptanto top --url ... --once --json
```

## Agent-native MCP: `wait_for_change`

Enable MCP (`mcp.enabled` + API keys). Agents call `wait_for_change` to block until a
matching event arrives instead of polling:

```json
{
  "subscription_id": "...",
  "tables": ["public.orders"],
  "operations": ["update"],
  "where": "status = 'paid'",
  "timeout_ms": 30000,
  "max_events": 10
}
```

The first call without `subscription_id` creates (or reuses) a session/filter subscription
and returns its ID; pass it on later calls so events arriving between calls are buffered.
Outputs include `events`, `dropped`, `remaining`, and `timed_out`. ACL filtering and
redaction apply to every drained event; audit lines never contain row data.
