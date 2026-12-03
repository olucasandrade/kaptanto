# Examples

Runnable stacks grouped by intent. Both primary demos are meant to make the downstream effects of CDC obvious on screen, not just prove that events exist.

## Primary Demos (`demos/`)

- `demos/fanout`: a search-and-cache control room where a single product change becomes searchable and cache-consistent almost immediately.
- `demos/audit-trail`: a user-facing recent changes feed where raw row updates become readable product activity.

If you only want to understand what Kaptanto looks like in a real application, start with these two.

These examples include:

- `api/`: the application backend that writes source data and consumes Kaptanto SSE
- `web/`: a React + Vite frontend that renders CDC-derived product state
- `docker-compose.yml`: the source database, Kaptanto, app API, and web app
- `kaptanto.yaml`: example-specific Kaptanto configuration

## AI-Native Examples (`ai/`)

- `ai/mcp-agent`: Postgres + `mcp.enabled` with a Claude Desktop / agent config JSON. Agent flow: `list_tables` → `subscribe_to_changes` → `get_recent_events` (drain).
- `ai/rag-pgvector`: Postgres + pgvector + local Ollama + `output: vector` — zero-cloud RAG. Run `./similarity.sh` after seed/backfill.
- `ai/langchain`: Python reactive SSE agent via `pip install 'kaptanto[langchain]'` (`KaptantoStream` → `agent.ainvoke`).
- `ai/lambda`: Minimal Lambda Function URL (SAM or terraform-lite) invoked with the `lambda` action (`invocation: async`) and SigV4 credentials.
- `ai/mastra`: Mastra workflows react to `public.orders` CDC via `@kaptanto/mastra` (`kaptantoTrigger` + `toAgentContext`) over SSE.
- `ai/enricher-spacy`: FastAPI + spaCy reference sidecar that stamps matching CDC events with `ai_context` (entities + naive intent) via Kaptanto's fail-open enrichment HTTP contract.

## Integration Examples (`integrations/`)

- `integrations/inngest`: Postgres CDC events trigger Inngest functions with automatic deduplication via `idempotency_key → id` mapping.
- `integrations/trigger-dev`: Trigger.dev v3 tasks react to CDC events with durable execution and `wait.forEvent`; covers cloud and self-hosted API URLs.
- `integrations/n8n-trigger`: n8n workflows triggered by CDC events via the `n8n-nodes-kaptanto` community node and Kaptanto's SSE output.
- `integrations/openbot`: allowlisted Postgres outbox tasks trigger signed OpenBot webhook routines, or native `openbot` actions use the local companion adapter with rotating credentials and retry-safe message IDs.
- `integrations/grokbot`: filtered order failures trigger an authenticated Grok Bot routine with one raw CDC event per request.

## Supporting Examples (`supporting/`)

- `supporting/entitlements-sync`: a billing API writes subscription and payment changes to Postgres, and a separate sync API consumes Kaptanto SSE to update an entitlements API automatically.
- `supporting/notifications`: Postgres comments, mentions, and follows become a live notification inbox.
- `supporting/orders-dashboard`: Postgres order, payment, and shipment writes become a live operations board.
- `supporting/analytics-feed`: MongoDB activity documents become a live admin feed and rollup counters.
- `supporting/cursor-resume`: consumer cursor persistence across restarts.

Shared TypeScript helpers used by several stacks live in `shared/` (not a runnable example).

These remain useful for narrower patterns, but they are no longer the main visual entry point.

## Common Flow

1. A source API writes normal transactional data.
2. Kaptanto watches the source database and emits change events.
3. A consumer service subscribes with a stable consumer ID.
4. The consumer updates projections, calls another API, or drives live UI state.

Start any example from its own folder with:

```bash
docker compose up --build
```

Read the example-local `README.md` for ports, sample requests, and the specific CDC behavior it demonstrates.
