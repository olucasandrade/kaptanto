#!/usr/bin/env python3
"""End-to-end verification for the provisioned Kaptanto lab."""
import json, subprocess, sys, time, urllib.request, urllib.error, socket, datetime
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
RT = ROOT / "lab" / ".runtime"
KAPTANTO = str(RT / "kaptanto")
PROBE = str(RT / "probe")

APP_DSN = "postgres://lab:lab@127.0.0.1:15432/appdb?sslmode=disable"
BILLING_DSN = "postgres://lab:lab@127.0.0.1:15432/billing?sslmode=disable"
ADMIN = "http://127.0.0.1:17710"
ACTIONS_ADMIN = "http://127.0.0.1:17732"
RECEIVER = "http://127.0.0.1:19090"
MCP_KEY = "lab-mcp-secret"
NATS_URL = "nats://127.0.0.1:14222"
KAFKA_BROKERS = "127.0.0.1:19092"
RABBIT_URL = "amqp://guest:guest@127.0.0.1:15673/"

RESULTS = []


def record(name, ok, detail=""):
    RESULTS.append((name, ok, detail))
    mark = "PASS" if ok else "FAIL"
    print(f"[{mark}] {name}" + (f" — {detail}" if detail else ""), flush=True)


def check(name, fn):
    try:
        detail = fn()
        record(name, True, detail or "")
        return True
    except Exception as e:
        record(name, False, str(e)[:500])
        return False


def http_req(url, method="GET", body=None, timeout=15):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read().decode("utf-8", "replace")
            return r.status, raw
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace")


def http_json(url, method="GET", body=None, timeout=15):
    st, raw = http_req(url, method, body, timeout)
    if st < 200 or st >= 300:
        raise AssertionError(f"{method} {url}: HTTP {st}: {raw[:300]}")
    return json.loads(raw) if raw.strip() else {}


def psql(dsn, *statements):
    args = ["psql", dsn, "-v", "ON_ERROR_STOP=1", "-tA"]
    for sql in statements:
        args.extend(["-c", sql])
    p = subprocess.run(args,
                       capture_output=True, text=True, timeout=20)
    if p.returncode != 0:
        raise RuntimeError(f"psql failed: {p.stderr[-500:]}")
    return p.stdout.strip()


def wait_until(desc, pred, timeout=30, interval=0.4):
    end = time.time() + timeout
    last = None
    while time.time() < end:
        try:
            v = pred()
            if v:
                return v
        except Exception as e:
            last = e
        time.sleep(interval)
    raise AssertionError(f"timeout waiting for {desc}" + (f": {last}" if last else ""))


def receiver_deliveries(path_substr=None):
    d = http_json(RECEIVER + "/__state")["deliveries"]
    if path_substr is None:
        return d
    return [x for x in d if path_substr in x["path"]]


def parse_event(delivery):
    try:
        return json.loads(delivery["body"])
    except Exception:
        return {}


def receiver_wait_has(path, substr, timeout=30):
    def pred():
        for d in receiver_deliveries(path):
            if substr in d["body"]:
                return d
        return None
    return wait_until(f"receiver {path} containing {substr!r}", pred, timeout)


# ---------------------------------------------------------------------------
# Phase 0: start MCP wait probe (must be waiting before mutations occur)
# ---------------------------------------------------------------------------
mcp_proc = None
try:
    mcp_proc = subprocess.Popen([
        PROBE, "mcp-wait", "--url", "http://127.0.0.1:17720/", "--key", MCP_KEY,
        "--tables", "public.orders", "--timeout-ms", "25000",
    ], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    def mcp_waiting():
        if mcp_proc.poll() is not None:
            raise AssertionError("mcp-wait exited early: " + mcp_proc.stderr.read())
        _, text = http_req(ADMIN + "/admin/v1/metrics")
        return "mcp_wait_active 1" in text or "mcp_wait_active 1.0" in text
    wait_until("MCP wait_for_change active", mcp_waiting, 20)
except Exception as e:
    record("mcp wait_for_change waiter ready", False, str(e))

# ---------------------------------------------------------------------------
# Phase 1: mutations across Postgres (two DBs), Mongo (two DBs)
# ---------------------------------------------------------------------------
t_before = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
psql(APP_DSN, "INSERT INTO public.orders(id,status,total) VALUES (100,'new',100.00),(101,'new',101.00),(102,'new',102.00);")
time.sleep(0.8)
t_rewind_target = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
# Keep separate commits within the 2s window even when spawning psql is slow.
psql(APP_DSN,
     "UPDATE public.orders SET status='paid', total=112.00 WHERE id=102;",
     "SELECT pg_sleep(0.4);",
     "UPDATE public.orders SET status='new', total=112.00 WHERE id=102;",
     "SELECT pg_sleep(0.4);",
     "UPDATE public.orders SET status='paid', total=122.00 WHERE id=102;")
time.sleep(0.3)
psql(APP_DSN, "UPDATE public.orders SET total=123.00 WHERE id=102;")
time.sleep(0.3)
psql(APP_DSN, "DELETE FROM public.orders WHERE id=101;")
psql(APP_DSN, "INSERT INTO public.payments(id,order_id,amount) VALUES (200,100,10.00),(999,102,50.00);")
psql(BILLING_DSN, "INSERT INTO public.invoices(id,customer,amount) VALUES (300,'grace',300.00);")
subprocess.run([PROBE, "mongo-write"], capture_output=True, text=True, timeout=20)
print("[lab-test] mutations issued; waiting for pipelines/sinks...", flush=True)

# ---------------------------------------------------------------------------
# Phase 2: feature checks
# ---------------------------------------------------------------------------
def t_dashboard_shell():
    st, html = http_req(ADMIN + "/dashboard")
    assert st == 200 and 'id="page-events"' in html and 'id="loginForm"' in html
    for asset, marker in [("console.js", "/admin/v1/status"), ("console.css", "@font-face")]:
        assert f"/dashboard/{asset}" in html
        code, content = http_req(ADMIN + "/dashboard/" + asset)
        assert code == 200 and marker in content
    st2, html2 = http_req(ADMIN + "/admin/v1/status")
    assert st2 == 200 and json.loads(html2).get("ok") is True
    return "dashboard shell + admin status"
check("dashboard shell + admin API status", t_dashboard_shell)

def t_admin_metrics_health():
    st, m = http_req(ADMIN + "/admin/v1/metrics")
    assert st == 200 and "# HELP" in m
    st, h = http_req(ADMIN + "/admin/v1/health")
    assert st == 200
    return "metrics + health through admin"
check("admin metrics/health endpoints", t_admin_metrics_health)

def t_actions_endpoint():
    data = http_json(ADMIN + "/admin/v1/actions")
    names = [a["name"] for a in data.get("actions", [])]
    assert "paid-debounce" in names, f"actions={names}"
    a = [x for x in data["actions"] if x["name"] == "paid-debounce"][0]
    assert a.get("debounce") == "2s" and "status" in a.get("changed", [])
    return f"{len(names)} action(s), debounce metadata present"
check("admin actions endpoint (redacted rules)", t_actions_endpoint)

def t_doctor():
    res = http_json(ADMIN + "/admin/v1/doctor")
    assert res.get("ok") is True, f"doctor not ready: {[i for i in res.get('items',[]) if i.get('status')=='fail']}"
    return f"{len(res.get('items', []))} checks pass"
check("admin doctor readiness", t_doctor)

def t_tape():
    res = http_json(ADMIN + "/admin/v1/tape")
    tables = res.get("tables", {})
    assert res.get("events", 0) > 0 and "public.orders" in tables and "public.payments" in tables
    assert tables["public.orders"].get("snapshot_complete") is True
    assert res.get("hash_chain") is True
    return f"events={res['events']} tables={sorted(tables)}"
check("tape coverage + always-on hash chain", t_tape)

def t_verify():
    res = http_json(ADMIN + "/admin/v1/verify")
    assert res.get("ok") is True and res.get("hash_chain") is True
    assert res.get("chain", {}).get("checked", 0) > 0
    assert res.get("checkpoints_checked", 0) >= 1
    return f"checked={res['chain']['checked']} checkpoints={res['checkpoints_checked']}"
check("hash chain + signed checkpoint verification", t_verify)

def t_verify_cli():
    p = subprocess.run([KAPTANTO, "verify", "--url", ADMIN], capture_output=True, text=True, timeout=20)
    assert p.returncode == 0 and "OK" in p.stdout, p.stdout + p.stderr
    return "CLI verify exit 0"
check("CLI `kaptanto verify`", t_verify_cli)

def t_rewind_apply():
    body = {
        "table": "public.orders", "at": t_rewind_target, "key": '{"id":101}',
        "target_dsn": APP_DSN, "allow_partial": False,
    }
    res = http_json(ADMIN + "/admin/v1/rewind/apply", method="POST", body=body, timeout=25)
    assert res.get("ok") is True and res["summary"]["upserts"] >= 1, res
    rows = psql(APP_DSN, "SELECT status FROM public.orders WHERE id=101")
    assert rows == "new", f"restored row status={rows!r}"
    return f"restored deleted row id=101 ({res['summary']})"
check("rewind preview + server-side apply restores deleted row", t_rewind_apply)

def t_rewind_cli():
    p = subprocess.run([KAPTANTO, "rewind", "--url", ADMIN, "--table", "public.orders",
                        "--key", '{"id":101}', "--at", "now"], capture_output=True, text=True, timeout=20)
    assert p.returncode == 0 and '"exists":true' in p.stdout, p.stdout + p.stderr
    return "CLI rewind shows restored state"
check("CLI `kaptanto rewind`", t_rewind_cli)

def t_replay_dryrun():
    req = {"from": t_before, "to": "now", "tables": ["public.orders"], "dry_run": True}
    st = http_json(ADMIN + "/admin/v1/replay", method="POST", body=req)
    job_id = st["id"]
    def done():
        j = http_json(ADMIN + "/admin/v1/replays/" + job_id)
        return j if j["status"] in ("succeeded", "failed") else None
    j = wait_until("replay dry-run job", done, 20)
    assert j["status"] == "succeeded" and j["matched"] > 0 and j["delivered"] == 0, j
    return f"matched={j['matched']} dry_run"
check("replay job (dry-run) via admin API", t_replay_dryrun)

def t_dlq_replay():
    entries = wait_until("DLQ entry from failing action", lambda: (
        http_json(ACTIONS_ADMIN + "/admin/v1/dlq?limit=200").get("entries") or None), 25)
    matches = [x for x in entries if "999" in json.dumps(x)]
    assert matches, f"no DLQ entry for id=999 in {entries}"
    e = matches[0]
    before = len([d for d in receiver_deliveries("/hook/primary-actions") if '"999"' in d["body"] or '999' in d["body"]])
    res = http_json(ACTIONS_ADMIN + f"/admin/v1/dlq/{e['id']}/replay", method="POST", body={"target": "primary"}, timeout=20)
    assert res.get("replayed") == e["id"], res
    wait_until("DLQ empty after replay", lambda: len(http_json(ACTIONS_ADMIN + "/admin/v1/dlq").get("entries", [])) == 0, 10)
    wait_until("primary webhook got replayed DLQ event", lambda: len([d for d in receiver_deliveries("/hook/primary-actions") if "999" in d["body"]]) > before, 15)
    return f"entry {e['id'][:8]} replayed to primary and removed from DLQ"
check("DLQ capture + replay to primary sink", t_dlq_replay)

# ---- Each sink ----
def t_webhook_sink():
    d = receiver_wait_has("/hook/webhook", '"102"')
    sig = d.get("headers", {}).get("x-kaptanto-signature", "")
    assert sig.startswith("t=") and "v1=" in sig, f"signature header missing: {sig!r}"
    return "order event + HMAC signature header present"
check("webhook sink (HMAC signed)", t_webhook_sink)

def t_debounce_action():
    def pred():
        ds = [d for d in receiver_deliveries("/hook/action-paid") if "102" in d["body"]]
        return ds if len(ds) == 1 else None
    ds = wait_until("single debounced action-paid delivery for id=102", pred, 30)
    ev = parse_event(ds[0])
    after = ev.get("after", {})
    assert str(after.get("status")) == "paid" and str(after.get("total")) in ("122.00", "122"), f"after={after}"
    # Wait a little longer to ensure no second delivery arrives.
    time.sleep(2.5)
    ds2 = [d for d in receiver_deliveries("/hook/action-paid") if "102" in d["body"]]
    assert len(ds2) == 1, f"expected 1 coalesced delivery, got {len(ds2)}"
    return "exactly 1 delivery with latest matched event (debounce)"
check("stateful action rule (debounce + changed + where)", t_debounce_action)

def t_billing_db():
    receiver_wait_has("/hook/billing", '"300"')
    return "second Postgres database (billing.invoices) captured"
check("multi-database Postgres (billing DB)", t_billing_db)

def t_mongo_crm():
    assert http_req("http://127.0.0.1:17752/healthz")[0] == 200
    receiver_wait_has("/hook/mongo-crm", '"vip"')
    return "MongoDB crm.customers update captured"
check("MongoDB source A (crm.customers)", t_mongo_crm)

def t_mongo_analytics():
    assert http_req("http://127.0.0.1:17753/healthz")[0] == 200
    receiver_wait_has("/hook/mongo-analytics", '"purchase"')
    return "MongoDB analytics.events insert captured"
check("MongoDB source B (analytics.events)", t_mongo_analytics)

def t_stdout():
    def pred():
        f = RT / "out" / "stdout.ndjson"
        if not f.exists(): return None
        txt = f.read_text(errors="replace")
        return txt if '"102"' in txt and '"table":"orders"' in txt.replace(" ", "") else None
    wait_until("stdout NDJSON event id=102", pred, 30)
    return "stdout NDJSON stream contains live order event"
check("stdout sink (with --metrics-addr)", t_stdout)

def t_grpc_listen():
    receiver_wait_has("/hook/listen-grpc", '"102"')
    return "gRPC output consumed via `kaptanto listen --stream grpc`"
check("gRPC output + listen grpc adapter", t_grpc_listen)

def t_kafka_probe():
    p = subprocess.run([PROBE, "kafka-consume", "--brokers", KAFKA_BROKERS, "--topic", "cdc.public.orders",
                        "--match", '"102"', "--timeout", "25s"], capture_output=True, text=True, timeout=35)
    assert p.returncode == 0, p.stderr + p.stdout
    return p.stdout.strip().splitlines()[0][:80]
check("Kafka/Redpanda sink (probe consume)", t_kafka_probe)

def t_kafka_listen():
    receiver_wait_has("/hook/listen-kafka", '"102"')
    return "Kafka output consumed via `kaptanto listen --stream kafka`"
check("listen kafka adapter", t_kafka_listen)

def t_nats_probe():
    p = subprocess.run([PROBE, "nats-consume", "--url", NATS_URL, "--stream", "lab_cdc",
                        "--subject", "cdc.public.orders", "--match", '"102"', "--timeout", "25s"],
                       capture_output=True, text=True, timeout=35)
    assert p.returncode == 0, p.stderr + p.stdout
    return p.stdout.strip().splitlines()[0][:80]
check("NATS JetStream sink (probe consume)", t_nats_probe)

def t_nats_listen():
    receiver_wait_has("/hook/listen-nats", '"102"')
    return "NATS output consumed via `kaptanto listen --stream nats`"
check("listen nats adapter", t_nats_listen)

def t_rabbit_probe():
    p = subprocess.run([PROBE, "rabbit-consume", "--url", RABBIT_URL, "--queue", "lab_orders",
                        "--match", '"102"', "--timeout", "25s"], capture_output=True, text=True, timeout=35)
    assert p.returncode == 0, p.stderr + p.stdout
    return p.stdout.strip().splitlines()[0][:80]
check("RabbitMQ sink (probe consume)", t_rabbit_probe)

def t_rabbit_listen():
    receiver_wait_has("/hook/listen-rabbitmq", '"102"')
    return "RabbitMQ output consumed via `kaptanto listen --stream rabbitmq`"
check("listen rabbitmq adapter", t_rabbit_listen)

def t_sqs_fake():
    state = wait_until("fake SQS SendMessageBatch", lambda: (lambda s: s if s.get("sent", 0) > 0 else None)(http_json("http://127.0.0.1:19324/__state")), 25)
    return f"sent={state['sent']} deleted={state.get('deleted',0)}"
check("SQS FIFO sink (fake AWS JSON endpoint)", t_sqs_fake)

def t_sqs_listen():
    receiver_wait_has("/hook/listen-sqs", '"102"')
    return "SQS queue consumed via `kaptanto listen --stream sqs`"
check("listen sqs adapter", t_sqs_listen)

def t_pubsub_state():
    state = wait_until("pubsub emulator publish", lambda: (lambda s: s if any("102" in m.get("data", "") for m in s.get("messages", [])) else None)(http_json("http://127.0.0.1:18086/state")), 25)
    msgs = [m for m in state["messages"] if "102" in m.get("data", "")]
    assert msgs[0].get("ordering_key") not in (None, ""), f"missing ordering key: {msgs[0]}"
    return f"messages={len(state['messages'])} ordering_key present"
check("Google Pub/Sub sink (in-memory emulator)", t_pubsub_state)

def t_pubsub_listen():
    receiver_wait_has("/hook/listen-pubsub", '"102"')
    return "Pub/Sub subscription consumed via `kaptanto listen --stream pubsub`"
check("listen pubsub adapter", t_pubsub_listen)

def t_vector():
    def pred():
        s = http_json("http://127.0.0.1:19333/__state")
        if "lab_vectors" not in s.get("collections", []): return None
        pts = s.get("points", [])
        good = [p for p in pts if isinstance(p.get("vector"), list) and len(p["vector"]) == 8 and p.get("payload", {}).get("id")]
        return good if good else None
    pts = wait_until("Qdrant vector upsert", pred, 25)
    emb = http_json("http://127.0.0.1:19100/__state")
    assert emb.get("calls"), "embedder was not called"
    return f"points={len(pts)} dims=8 embedder_calls={len(emb['calls'])}"
check("vector sink (OpenAI embedder + Qdrant fake)", t_vector)

def t_tap_listen():
    receiver_wait_has("/hook/listen-tap", '"102"')
    return "universal admin tap → listen → webhook"
check("listen universal tap", t_tap_listen)

def t_sse_listen():
    receiver_wait_has("/hook/listen-sse", '"102"')
    return "direct SSE adapter"
check("listen sse adapter", t_sse_listen)

def t_stdin_listen():
    sample = {"id": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "idempotency_key": "stdin:probe:1",
              "timestamp": "2026-01-01T00:00:00Z", "source": "lab", "operation": "insert",
              "schema": "public", "table": "orders", "key": {"id": "stdin-probe"},
              "before": None, "after": {"id": "stdin-probe", "status": "new"}, "metadata": {}}
    p = subprocess.run([KAPTANTO, "listen", "--stream", "stdin", "--forward", RECEIVER + "/hook/listen-stdin",
                        "--db", str(RT / "listen" / "stdin.db"), "--no-tui"],
                       input=json.dumps(sample) + "\n", capture_output=True, text=True, timeout=20)
    assert p.returncode == 0, p.stderr + p.stdout
    receiver_wait_has("/hook/listen-stdin", "stdin-probe", 10)
    return "stdin adapter forwards piped NDJSON"
check("listen stdin adapter", t_stdin_listen)

def t_mcp():
    if mcp_proc is None:
        raise AssertionError("mcp probe not started")
    try:
        out, err = mcp_proc.communicate(timeout=25)
    except subprocess.TimeoutExpired:
        mcp_proc.kill()
        raise AssertionError("mcp-wait probe timed out")
    assert mcp_proc.returncode == 0, f"mcp probe failed: {err[-400:]} {out[-400:]}"
    assert "MCP_RESULT" in out and '"events":[' in out, out[-400:]
    return "wait_for_change received live CDC event"
check("MCP wait_for_change", t_mcp)

def t_cli_top():
    p = subprocess.run([KAPTANTO, "top", "--url", "http://127.0.0.1:17701", "--once"],
                       capture_output=True, text=True, timeout=20)
    assert p.returncode == 0 and "events delivered:" in p.stdout, p.stderr
    return "top --once — " + p.stdout.splitlines()[1].strip()
check("CLI `kaptanto top --once` on live metrics", t_cli_top)

def t_sse_direct_check():
    req = urllib.request.Request("http://127.0.0.1:17701/events?consumer=verify-sse&tables=public.orders")
    with urllib.request.urlopen(req, timeout=10) as r:
        assert r.status == 200
        start = time.time()
        while time.time() - start < 8:
            line = r.readline()
            if line.startswith(b"data:"):
                return "GET /events streams ChangeEvent frames"
        raise AssertionError("no SSE data received")
check("SSE output direct /events stream", t_sse_direct_check)

failed = [name for name, ok, _ in RESULTS if not ok]
print(f"\n[lab-test] {len(RESULTS) - len(failed)}/{len(RESULTS)} checks passed", flush=True)
if failed:
    print("[lab-test] failed: " + ", ".join(failed), flush=True)
sys.exit(1 if failed else 0)
