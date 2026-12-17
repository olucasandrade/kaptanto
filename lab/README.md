# Kaptanto Lab — multi-database / multi-sink end-to-end test bed

This directory provisions a complete local lab that exercises every Kaptanto
source, output sink, automation, DVR/admin, dashboard, MCP, and `listen`
adapter in one run.

## What is provisioned

**Databases / sources**

| Source | Details |
|---|---|
| Postgres `appdb` (Docker `postgres:17-alpine`) | `public.orders`, `public.payments`, `wal_level=logical`, `REPLICA IDENTITY FULL` |
| Postgres `billing` (same server, second database) | `public.invoices` |
| MongoDB replica set `rs0` (host `mongod` v8, port `27018`) | database `crm` → `customers`, database `analytics` → `events` |

**Sinks / outputs (all 10 primary outputs + actions)**

| Output | Backing service in lab |
|---|---|
| `stdout` | NDJSON capture at `lab/.runtime/out/stdout.ndjson` |
| `sse` | Main pipeline at `http://127.0.0.1:17701/events` |
| `grpc` | Main gRPC on `127.0.0.1:17702` (JSON stub codec forced locally) |
| `webhook` | Fake receiver `http://127.0.0.1:19090` (HMAC signed path tested) |
| `kafka` | Redpanda `127.0.0.1:19092` (topic `cdc.public.orders`) |
| `nats` | NATS JetStream `nats://127.0.0.1:14222` stream `lab_cdc` |
| `sqs` | Local SQS JSON-protocol fake `http://127.0.0.1:19324` (FIFO) |
| `pubsub` | In-memory gRPC Pub/Sub emulator `127.0.0.1:18085` (state HTTP `:18086`) |
| `rabbitmq` | Host RabbitMQ node `lab@localhost` on `127.0.0.1:15673` |
| `vector` | Fake OpenAI-compatible embedder `:19100` + fake Qdrant `:19333` |
| actions | `custom` webhook with `debounce`/`changed`/`where`, plus failing action → DLQ → replay |

**Product surface exercised**

- Embedded browser dashboard + admin API (`http://127.0.0.1:17710/dashboard`)
- Always-on hash chain + Ed25519 signed checkpoints (`verify` via API and CLI)
- Tape coverage, rewind preview, server-side rewind apply restoring a deleted row, replay job (dry-run)
- Stateful action debounce/coalesce semantics with coalescing to the latest matching event
- DLQ capture and replay to the primary webhook sink
- MCP `wait_for_change` receiving a live event
- `kaptanto listen` adapters: universal admin tap, sse, grpc, kafka, nats, rabbitmq, sqs, pubsub, stdin
- `kaptanto top --once` on live metrics, direct SSE `/events`

## Prerequisites

- Docker (only `postgres:17-alpine`, `nats:2.10-alpine`, `redpandadata/redpanda:v24.3.10` images)
- Go 1.25+
- Host `mongod` (MongoDB 8) + `psql`
- Host RabbitMQ (`rabbitmq-server` / Homebrew `rabbitmq`)
- Python 3.9+

## Usage

```bash
python3 lab/scripts/lab.py up       # provision everything, seed, start pipelines + listeners
python3 lab/scripts/lab.py status   # show processes and endpoints
python3 lab/scripts/lab.py test     # run 35-check end-to-end verification suite
python3 lab/scripts/lab.py down     # stop all lab processes + docker containers
```

Logs live in `lab/.runtime/logs/`, generated configs in `lab/.runtime/configs/`,
and listener delivery logs in `lab/.runtime/listen/*.db`.

## Files

- `docker-compose.yml` — Postgres, NATS, Redpanda containers
- `scripts/lab.py` — provision/start/stop/status orchestrator
- `scripts/verify.py` — end-to-end checks (35 assertions)
- `scripts/fakes.py` — webhook receiver, embedder, Qdrant HTTP, SQS JSON fake
- `probe/main.go` — Mongo seed/write, Kafka/NATS/RabbitMQ setup+consume, Pub/Sub emulator, MCP wait client

## Notes

- SQS, Pub/Sub, vector store, and embedder are protocol-level local fakes/emulators
  (no cloud credentials or external network needed); Kafka, NATS, RabbitMQ,
  Postgres, and MongoDB are real servers.
- Host RabbitMQ runs an isolated node `lab@localhost` with its own mnesia dir and
  only AMQP listener on `15673`.
- Cluster mode (`--cluster` with multi-node NATS) is not part of this lab; the
  shared Postgres action-state store is covered by `internal/actionstate` tests.

## Explore the running console

After verification, open [Overview](http://127.0.0.1:17710/dashboard). The lab
uses insecure local mode. In separate terminals at the repository root, run
the admin console, metrics-only monitor and interactive listener as needed.

```sh
lab/.runtime/kaptanto tui --url http://127.0.0.1:17710
lab/.runtime/kaptanto top --url http://127.0.0.1:17743
lab/.runtime/kaptanto listen --tap http://127.0.0.1:17710 --consumer console-demo \
  --forward http://127.0.0.1:19090/hook/console-demo --db lab/.runtime/listen/console-demo.db
```

Open Live events before generating a change. This command increments a seeded
order in the local lab and can be repeated.

```sh
psql 'postgres://lab:lab@127.0.0.1:15432/appdb?sslmode=disable' \
  -c 'UPDATE public.orders SET total = total + 1 WHERE id = 1 RETURNING *;'
```

See [console shortcuts](../docs/dvr-automation.md) for keyboard controls.
Use `python3 lab/scripts/lab.py status` to inspect the lab. The `down`
command stops processes and removes Compose volumes. Running `up` again
resets lab runtime data and reseeds the databases.
