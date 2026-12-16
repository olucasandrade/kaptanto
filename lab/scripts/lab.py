#!/usr/bin/env python3
"""Provision and operate the Kaptanto multi-database / multi-sink lab.

Subcommands:
  up       start databases/services, seed data, launch pipelines + listeners
  down     stop everything and remove lab containers/processes
  status   show running services and endpoints
  test     run lab/scripts/verify.py against the running lab
"""
import argparse, json, os, shutil, signal, socket, subprocess, sys, time, urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LAB = ROOT / "lab"
RT = LAB / ".runtime"
PIDS = RT / "pids.json"

PG_HOST = "127.0.0.1:15432"
PG_USER = "lab"
PG_PASS = "lab"
APP_DSN = f"postgres://{PG_USER}:{PG_PASS}@{PG_HOST}/appdb?sslmode=disable"
BILLING_DSN = f"postgres://{PG_USER}:{PG_PASS}@{PG_HOST}/billing?sslmode=disable"
POSTGRES_ADMIN_DSN = f"postgres://{PG_USER}:{PG_PASS}@{PG_HOST}/postgres?sslmode=disable"
MONGO_PORT = 27018
MONGO_ADMIN_URI = f"mongodb://127.0.0.1:{MONGO_PORT}/?directConnection=true"
RABBIT_PORT = 15673
RABBIT_NODE = "lab@localhost"
NATS_URL = "nats://127.0.0.1:14222"
KAFKA_BROKERS = "127.0.0.1:19092"
PUBSUB_HOST = "127.0.0.1:18085"
PUBSUB_HTTP = "http://127.0.0.1:18086"
RECEIVER = "http://127.0.0.1:19090"
MCP_PORT = 17720
MCP_KEY = "lab-mcp-secret"
WEBHOOK_SECRET = "lab-webhook-secret"
LAB_PATHS = {
    "kaptanto": RT / "kaptanto",
    "probe": RT / "probe",
}


def log(msg):
    print(f"[lab] {msg}", flush=True)


def run(cmd, cwd=None, env=None, check=True, capture=True, timeout=300, input_text=None):
    p = subprocess.run(cmd, cwd=cwd or ROOT, env=env, text=True,
                       input=input_text, capture_output=capture, timeout=timeout)
    if check and p.returncode != 0:
        err = (p.stderr or "") + (p.stdout or "")
        raise RuntimeError(f"command failed ({p.returncode}): {' '.join(map(str, cmd))}\n{err[-3000:]}")
    return p


def wait_tcp(host, port, timeout=60):
    end = time.time() + timeout
    while time.time() < end:
        try:
            with socket.create_connection((host, port), timeout=1):
                return True
        except OSError:
            time.sleep(0.3)
    raise RuntimeError(f"timeout waiting for tcp {host}:{port}")


def wait_http(url, timeout=60):
    end = time.time() + timeout
    last = None
    while time.time() < end:
        try:
            with urllib.request.urlopen(url, timeout=2) as r:
                if 200 <= r.status < 300:
                    return True
        except Exception as e:
            last = e
        time.sleep(0.3)
    raise RuntimeError(f"timeout waiting for {url}: {last}")


def load_pids():
    if PIDS.exists():
        try:
            return json.loads(PIDS.read_text())
        except Exception:
            return {}
    return {}


def save_pids(pids):
    PIDS.parent.mkdir(parents=True, exist_ok=True)
    PIDS.write_text(json.dumps(pids, indent=2, sort_keys=True))


def start_proc(pids, name, cmd, env=None, logfile=None, cwd=None):
    RT.joinpath("logs").mkdir(parents=True, exist_ok=True)
    logpath = RT / "logs" / (logfile or f"{name}.log")
    f = open(logpath, "a")
    e = os.environ.copy()
    e.pop("KAPTANTO_AUTH_TOKEN", None)
    if env:
        e.update(env)
    p = subprocess.Popen(cmd, cwd=cwd or ROOT, env=e, stdout=f, stderr=subprocess.STDOUT, start_new_session=True)
    pids[name] = p.pid
    save_pids(pids)
    return p


def stop_pid(pid, sig=signal.SIGTERM, wait=5):
    try:
        os.kill(pid, sig)
    except OSError:
        return
    end = time.time() + wait
    while time.time() < end:
        try:
            os.kill(pid, 0)
        except OSError:
            return
        time.sleep(0.1)
    try:
        os.kill(pid, signal.SIGKILL)
    except OSError:
        pass


def rabbit_env():
    e = os.environ.copy()
    e.pop("KAPTANTO_AUTH_TOKEN", None)
    e.update({
        "HOME": str(RT / "rabbit" / "home"),
        "RABBITMQ_NODENAME": RABBIT_NODE,
        "RABBITMQ_NODE_IP_ADDRESS": "127.0.0.1",
        "RABBITMQ_NODE_PORT": str(RABBIT_PORT),
        "RABBITMQ_DIST_PORT": "25673",
        "RABBITMQ_MNESIA_BASE": str(RT / "rabbit" / "mnesia"),
        "RABBITMQ_LOG_BASE": str(RT / "rabbit" / "log"),
        "RABBITMQ_PID_FILE": str(RT / "rabbit" / "rabbit.pid"),
        "RABBITMQ_ERLANG_COOKIE": "labcookie",
        "RABBITMQ_ENABLED_PLUGINS_FILE": str(RT / "rabbit" / "enabled_plugins"),
    })
    return e


def ensure_rabbit_config():
    rdir = RT / "rabbit"
    for d in ("home", "mnesia", "log"):
        (rdir / d).mkdir(parents=True, exist_ok=True)
    (rdir / "enabled_plugins").write_text("[].\n")


def require_bin(name, hint):
    path = shutil.which(name)
    if not path:
        raise RuntimeError(f"missing required host binary {name!r} ({hint})")
    return path


def build_binaries():
    log("building kaptanto + lab probe")
    run(["go", "build", "-o", str(LAB_PATHS["kaptanto"]), "./cmd/kaptanto"])
    run(["go", "build", "-o", str(LAB_PATHS["probe"]), "./lab/probe"])


def compose_up():
    log("starting docker services (postgres, nats, redpanda)")
    run(["docker", "compose", "-f", str(LAB / "docker-compose.yml"), "up", "-d"], timeout=180)
    wait_tcp("127.0.0.1", 15432, 60)
    wait_tcp("127.0.0.1", 14222, 60)
    wait_http("http://127.0.0.1:18222/healthz", 60)
    wait_tcp("127.0.0.1", 19092, 90)


def start_fakes(procs):
    log("starting fake receiver / embedder / sqs / qdrant")
    start_proc(procs, "fakes", [sys.executable, str(LAB / "scripts" / "fakes.py"), "--runtime", str(RT)])
    wait_http(RECEIVER + "/healthz", 15)
    wait_http("http://127.0.0.1:19100/healthz", 15)
    wait_http("http://127.0.0.1:19324/healthz", 15)
    wait_http("http://127.0.0.1:19333/healthz", 15)


def start_pubsub_emulator(procs):
    log("starting pubsub emulator")
    start_proc(procs, "pubsub-emulator", [str(LAB_PATHS["probe"]), "pubsub-emulator", "--grpc", PUBSUB_HOST, "--http", "127.0.0.1:18086"])
    wait_http(PUBSUB_HTTP + "/healthz", 15)


def start_mongo(procs):
    log("starting host MongoDB replica set on port %d" % MONGO_PORT)
    mdir = RT / "mongo"
    mdir.mkdir(parents=True, exist_ok=True)
    start_proc(procs, "mongod", [
        require_bin("mongod", "brew install mongodb-community"),
        "--replSet", "rs0", "--port", str(MONGO_PORT), "--bind_ip", "127.0.0.1",
        "--dbpath", str(mdir), "--logpath", str(RT / "logs" / "mongod-internal.log"), "--logappend",
    ])
    wait_tcp("127.0.0.1", MONGO_PORT, 30)
    probe = str(LAB_PATHS["probe"])
    run([probe, "mongo-init", "--uri", f"mongodb://127.0.0.1:{MONGO_PORT}/?directConnection=true", "--rs", "rs0"])
    time.sleep(2.5)
    seed_uri = f"mongodb://127.0.0.1:{MONGO_PORT}/?directConnection=true&replicaSet=rs0"
    run([probe, "mongo-seed", "--uri", seed_uri])


def start_rabbit(procs):
    log("starting host RabbitMQ node %s on port %d" % (RABBIT_NODE, RABBIT_PORT))
    ensure_rabbit_config()
    sbin = Path("/opt/homebrew/opt/rabbitmq/sbin/rabbitmq-server")
    if not sbin.exists():
        found = shutil.which("rabbitmq-server")
        if not found:
            raise RuntimeError("missing rabbitmq-server")
        sbin = Path(found)
    env = rabbit_env()
    logpath = RT / "logs" / "rabbitmq.log"
    f = open(logpath, "a")
    p = subprocess.Popen([str(sbin)], cwd=ROOT, env=env, stdout=f, stderr=subprocess.STDOUT, start_new_session=True)
    procs["rabbitmq"] = p.pid
    save_pids(procs)
    wait_tcp("127.0.0.1", RABBIT_PORT, 90)


def seed_postgres():
    log("seeding Postgres databases appdb + billing")
    psql = require_bin("psql", "install PostgreSQL client")
    probe = str(LAB_PATHS["probe"])
    run([probe, "nats-setup", "--url", NATS_URL, "--stream", "lab_cdc", "--subjects", "cdc.>"])
    run([probe, "kafka-setup", "--brokers", KAFKA_BROKERS, "--topic", "cdc.public.orders"])
    run([probe, "rabbit-setup", "--url", f"amqp://guest:guest@127.0.0.1:{RABBIT_PORT}/",
         "--exchange", "lab_exchange", "--queue", "lab_orders", "--key", "cdc.public.orders",
         "--listen-queue", "kaptanto-listen", "--listen-key", "cdc.#"])
    exists = run([psql, POSTGRES_ADMIN_DSN, "-tAc", "SELECT 1 FROM pg_database WHERE datname='billing'"]).stdout.strip()
    if exists != "1":
        run([psql, POSTGRES_ADMIN_DSN, "-c", "CREATE DATABASE billing"])
    app_sql = """
CREATE TABLE IF NOT EXISTS public.orders (
  id int PRIMARY KEY, status text NOT NULL, total numeric NOT NULL
);
CREATE TABLE IF NOT EXISTS public.payments (
  id int PRIMARY KEY, order_id int NOT NULL, amount numeric NOT NULL
);
ALTER TABLE public.orders REPLICA IDENTITY FULL;
ALTER TABLE public.payments REPLICA IDENTITY FULL;
TRUNCATE public.orders, public.payments;
INSERT INTO public.orders(id,status,total) VALUES (1,'new',10.00),(2,'new',20.00);
INSERT INTO public.payments(id,order_id,amount) VALUES (1,1,10.00);
"""
    billing_sql = """
CREATE TABLE IF NOT EXISTS public.invoices (
  id int PRIMARY KEY, customer text NOT NULL, amount numeric NOT NULL
);
ALTER TABLE public.invoices REPLICA IDENTITY FULL;
TRUNCATE public.invoices;
INSERT INTO public.invoices(id,customer,amount) VALUES (1,'ada',100.00);
"""
    run([psql, APP_DSN, "-v", "ON_ERROR_STOP=1", "-c", app_sql])
    run([psql, BILLING_DSN, "-v", "ON_ERROR_STOP=1", "-c", billing_sql])
    # reset replication artifacts from previous lab runs inside container
    run([psql, POSTGRES_ADMIN_DSN, "-c",
         "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name LIKE 'kaptanto_%';"], check=False)
    run([psql, APP_DSN, "-c", "DROP PUBLICATION IF EXISTS kaptanto_pub_lab_main;"], check=False)


def yaml_str(s):
    return json.dumps(s)


def write_configs():
    cfgdir = RT / "configs"
    cfgdir.mkdir(parents=True, exist_ok=True)

    def w(name, text):
        (cfgdir / name).write_text(text)

    def data_dir(name):
        return str(RT / "data" / name)

    w("main.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_main
data-dir: {yaml_str(data_dir('main'))}
tables:
  public.orders: {{}}
  public.payments: {{}}
output: sse
port: 17701
insecure: true
retention: 24h
admin:
  addr: 127.0.0.1:17710
mcp:
  enabled: true
  port: {MCP_PORT}
  api-keys:
    - name: lab
      key: "${{LAB_MCP_KEY}}"
      tables: ["*"]
actions:
  - name: paid-debounce
    type: custom
    match:
      tables: ["public.orders"]
      operations: ["update"]
      changed: ["status"]
      where: "status = 'paid'"
    debounce: 2s
    max-wait: 10s
    webhook:
      url: "http://127.0.0.1:19090/hook/action-paid"
      method: POST
""")
    w("actions.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_actions
data-dir: {yaml_str(data_dir('actions'))}
tables:
  public.payments: {{}}
output: webhook
port: 17731
insecure: true
retention: 1h
admin:
  addr: 127.0.0.1:17732
actions:
  - name: dead-letter
    type: custom
    match:
      tables: ["public.payments"]
      operations: ["insert"]
      where: "id = 999"
    webhook:
      url: "http://127.0.0.1:19090/bad"
      method: POST
sinks:
  webhook:
    url: "http://127.0.0.1:19090/hook/primary-actions"
    method: POST
""")
    w("stdout.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_stdout
data-dir: {yaml_str(data_dir('stdout'))}
tables:
  public.orders: {{}}
output: stdout
insecure: true
retention: 1h
metrics-addr: 127.0.0.1:17741
""")
    w("grpc.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_grpc
data-dir: {yaml_str(data_dir('grpc'))}
tables:
  public.orders: {{}}
output: grpc
port: 17702
insecure: true
retention: 1h
""")
    w("webhook.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_webhook
data-dir: {yaml_str(data_dir('webhook'))}
tables:
  public.orders: {{}}
output: webhook
port: 17743
insecure: true
retention: 1h
sinks:
  webhook:
    url: "http://127.0.0.1:19090/hook/webhook"
    method: POST
    signing:
      secret: "${{LAB_WEBHOOK_SECRET}}"
""")
    w("billing.yaml", f"""source: {yaml_str(BILLING_DSN)}
source-id: lab_billing
data-dir: {yaml_str(data_dir('billing'))}
tables:
  public.invoices: {{}}
output: webhook
port: 17744
insecure: true
retention: 1h
sinks:
  webhook:
    url: "http://127.0.0.1:19090/hook/billing"
    method: POST
""")
    w("kafka.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_kafka
data-dir: {yaml_str(data_dir('kafka'))}
tables:
  public.orders: {{}}
output: kafka
port: 17745
insecure: true
retention: 1h
sinks:
  kafka:
    bootstrap-servers: ["{KAFKA_BROKERS}"]
    topic-template: "cdc.{{{{.Schema}}}}.{{{{.Table}}}}"
""")
    w("nats.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_nats
data-dir: {yaml_str(data_dir('nats'))}
tables:
  public.orders: {{}}
output: nats
port: 17746
insecure: true
retention: 1h
sinks:
  nats:
    url: {NATS_URL}
    subject-template: "cdc.{{{{.Schema}}}}.{{{{.Table}}}}"
    stream-name: lab_cdc
""")
    w("rabbitmq.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_rabbit
data-dir: {yaml_str(data_dir('rabbitmq'))}
tables:
  public.orders: {{}}
output: rabbitmq
port: 17747
insecure: true
retention: 1h
sinks:
  rabbitmq:
    url: "amqp://guest:guest@127.0.0.1:{RABBIT_PORT}/"
    exchange: lab_exchange
    routing-key-template: "cdc.{{{{.Schema}}}}.{{{{.Table}}}}"
""")
    w("sqs.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_sqs
data-dir: {yaml_str(data_dir('sqs'))}
tables:
  public.orders: {{}}
output: sqs
port: 17748
insecure: true
retention: 1h
sinks:
  sqs:
    queue-url: "http://127.0.0.1:19324/123456789012/lab-orders.fifo"
    region: us-east-1
    access-key-id: test
    secret-access-key: test
""")
    w("pubsub.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_pubsub
data-dir: {yaml_str(data_dir('pubsub'))}
tables:
  public.orders: {{}}
output: pubsub
port: 17749
insecure: true
retention: 1h
sinks:
  pubsub:
    project-id: lab-project
    topic-id: lab-orders
""")
    w("vector.yaml", f"""source: {yaml_str(APP_DSN)}
source-id: lab_vector
data-dir: {yaml_str(data_dir('vector'))}
tables:
  public.orders: {{}}
output: vector
port: 17750
insecure: true
retention: 1h
sinks:
  vector:
    source:
      columns: [status, total]
    embedder:
      provider: openai
      base-url: "http://127.0.0.1:19100/v1"
      model: fake-embed
      dimensions: 8
    store:
      provider: qdrant
      url: "http://127.0.0.1:19333"
      collection: lab_vectors
""")
    w("mongo_crm.yaml", f"""source: "mongodb://127.0.0.1:{MONGO_PORT}/crm?replicaSet=rs0"
source-id: lab_mongo_crm
data-dir: {yaml_str(data_dir('mongo_crm'))}
tables:
  customers: {{}}
output: webhook
port: 17752
insecure: true
retention: 1h
sinks:
  webhook:
    url: "http://127.0.0.1:19090/hook/mongo-crm"
    method: POST
""")
    w("mongo_analytics.yaml", f"""source: "mongodb://127.0.0.1:{MONGO_PORT}/analytics?replicaSet=rs0"
source-id: lab_mongo_analytics
data-dir: {yaml_str(data_dir('mongo_analytics'))}
tables:
  events: {{}}
output: webhook
port: 17753
insecure: true
retention: 1h
sinks:
  webhook:
    url: "http://127.0.0.1:19090/hook/mongo-analytics"
    method: POST
""")


def start_pipelines(procs):
    log("starting Kaptanto pipelines")
    k = str(LAB_PATHS["kaptanto"])
    cfg = RT / "configs"
    envs = {
        "main": {"LAB_MCP_KEY": MCP_KEY},
        "webhook": {"LAB_WEBHOOK_SECRET": WEBHOOK_SECRET},
        "sqs": {"AWS_ENDPOINT_URL": "http://127.0.0.1:19324", "AWS_EC2_METADATA_DISABLED": "true"},
        "pubsub": {"PUBSUB_EMULATOR_HOST": PUBSUB_HOST},
    }
    order = ["main", "actions", "stdout", "grpc", "webhook", "billing", "kafka", "nats", "rabbitmq", "sqs", "pubsub", "vector", "mongo_crm", "mongo_analytics"]
    outdir = RT / "out"
    outdir.mkdir(parents=True, exist_ok=True)
    for name in order:
        # wipe data dir for a clean run
        dd = RT / "data" / name
        if dd.exists():
            shutil.rmtree(dd)
        args = [k, "--config", str(cfg / f"{name}.yaml")]
        if name == "stdout":
            # Keep NDJSON stdout clean from slog stderr logs.
            e = os.environ.copy()
            e.pop("KAPTANTO_AUTH_TOKEN", None)
            out_f = open(outdir / "stdout.ndjson", "a")
            err_f = open(RT / "logs" / "kaptanto-stdout.log", "a")
            p = subprocess.Popen(args, cwd=ROOT, env=e, stdout=out_f, stderr=err_f, start_new_session=True)
            procs["kaptanto-stdout"] = p.pid
            save_pids(procs)
            continue
        start_proc(procs, f"kaptanto-{name}", args, env=envs.get(name))
    # Wait for readiness endpoints.
    checks = {
        "main": "http://127.0.0.1:17710/admin/v1/status",
        "actions": "http://127.0.0.1:17732/admin/v1/status",
        "grpc": "http://127.0.0.1:17703/healthz",
        "webhook": "http://127.0.0.1:17743/healthz",
        "billing": "http://127.0.0.1:17744/healthz",
        "kafka": "http://127.0.0.1:17745/healthz",
        "nats": "http://127.0.0.1:17746/healthz",
        "rabbitmq": "http://127.0.0.1:17747/healthz",
        "sqs": "http://127.0.0.1:17748/healthz",
        "pubsub": "http://127.0.0.1:17749/healthz",
        "vector": "http://127.0.0.1:17750/healthz",
        "mongo_crm": "http://127.0.0.1:17752/healthz",
        "mongo_analytics": "http://127.0.0.1:17753/healthz",
    }
    for name, url in checks.items():
        try:
            wait_http(url, 30)
        except Exception as e:
            log(f"WARNING pipeline {name} not ready at {url}: {e}")
    time.sleep(2)


def start_listeners(procs):
    log("starting `kaptanto listen` adapters")
    k = str(LAB_PATHS["kaptanto"])
    cfg = RT / "configs"
    ldir = RT / "listen"
    ldir.mkdir(parents=True, exist_ok=True)
    specs = [
        ("tap", ["--tap", "http://127.0.0.1:17710", "--consumer", "lab-tap"], {}),
        ("sse", ["--stream", "sse", "--url", "http://127.0.0.1:17701/events", "--consumer", "lab-sse"], {}),
        ("grpc", ["--stream", "grpc", "--url", "http://127.0.0.1:17702", "--consumer", "lab-grpc"], {}),
        ("kafka", ["--stream", "kafka", "--config", str(cfg / "kafka.yaml"), "--topic", "cdc.public.orders"], {}),
        ("nats", ["--stream", "nats", "--config", str(cfg / "nats.yaml"), "--topic", "cdc.public.orders"], {}),
        ("rabbitmq", ["--stream", "rabbitmq", "--config", str(cfg / "rabbitmq.yaml"), "--queue", "kaptanto-listen"], {}),
        ("sqs", ["--stream", "sqs", "--config", str(cfg / "sqs.yaml")], {"AWS_ENDPOINT_URL": "http://127.0.0.1:19324", "AWS_EC2_METADATA_DISABLED": "true"}),
        ("pubsub", ["--stream", "pubsub", "--config", str(cfg / "pubsub.yaml"), "--subscription", "lab-sub"], {"PUBSUB_EMULATOR_HOST": PUBSUB_HOST}),
    ]
    for name, extra, env in specs:
        args = [k, "listen", "--forward", f"http://127.0.0.1:19090/hook/listen-{name}", "--db", str(ldir / f"{name}.db"), "--no-tui"] + extra
        start_proc(procs, f"listen-{name}", args, env=env)
    time.sleep(1)


def cmd_up(args):
    if PIDS.exists():
        log("existing lab state found; stopping it first")
        cmd_down(args)
    if RT.exists():
        # preserve binaries is optional; clean everything for deterministic seed
        shutil.rmtree(RT, ignore_errors=True)
    RT.mkdir(parents=True, exist_ok=True)
    procs = {}
    build_binaries()
    compose_up()
    start_fakes(procs)
    start_pubsub_emulator(procs)
    start_mongo(procs)
    start_rabbit(procs)
    seed_postgres()
    write_configs()
    start_pipelines(procs)
    start_listeners(procs)
    log("lab is up. Dashboard: http://127.0.0.1:17710/dashboard")
    log("run: python3 lab/scripts/lab.py test")


def cmd_down(args=None):
    procs = load_pids()
    log("stopping lab processes")
    for name, pid in sorted(procs.items()):
        if isinstance(pid, int):
            stop_pid(pid)
    # Stop rabbit node cleanly if still around
    try:
        env = rabbit_env()
        subprocess.run(["/opt/homebrew/opt/rabbitmq/sbin/rabbitmqctl", "stop"], env=env,
                       capture_output=True, timeout=15)
    except Exception:
        pass
    try:
        run(["docker", "compose", "-f", str(LAB / "docker-compose.yml"), "down", "-v", "--remove-orphans"], check=False, timeout=120)
    except Exception:
        pass
    if PIDS.exists():
        PIDS.unlink()
    log("lab stopped")


def cmd_status(args):
    procs = load_pids()
    if not procs:
        print("lab is not running")
        return
    for name, pid in sorted(procs.items()):
        try:
            os.kill(pid, 0)
            state = "up"
        except OSError:
            state = "dead"
        print(f"{name:24s} pid={pid:<8} {state}")
    print("\nEndpoints:")
    print("  admin/dashboard : http://127.0.0.1:17710/dashboard")
    print("  actions admin   : http://127.0.0.1:17732/dashboard")
    print("  mcp             : http://127.0.0.1:17720/")
    print("  fake receiver   : http://127.0.0.1:19090/__state")
    print("  fake qdrant     : http://127.0.0.1:19333/__state")
    print("  fake sqs        : http://127.0.0.1:19324/__state")
    print("  pubsub emulator : http://127.0.0.1:18086/state")


def cmd_test(args):
    cmd = [sys.executable, str(LAB / "scripts" / "verify.py")] + args.extra
    p = subprocess.run(cmd, cwd=ROOT)
    sys.exit(p.returncode)


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("up")
    sub.add_parser("down")
    sub.add_parser("status")
    t = sub.add_parser("test")
    t.add_argument("extra", nargs=argparse.REMAINDER)
    args = ap.parse_args()
    if args.cmd == "up": cmd_up(args)
    elif args.cmd == "down": cmd_down(args)
    elif args.cmd == "status": cmd_status(args)
    elif args.cmd == "test": cmd_test(args)

if __name__ == "__main__":
    main()
