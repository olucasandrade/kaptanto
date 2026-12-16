#!/usr/bin/env python3
"""Lightweight local fakes for the Kaptanto lab: webhook receiver, OpenAI-compatible
embedder, Qdrant HTTP API, and an SQS JSON-protocol endpoint. All state is exposed
over HTTP GET /__state and can be cleared with POST/GET /__reset."""
import argparse, json, hashlib, threading, time, urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LOCK = threading.Lock()
RECEIVER = []
EMBED_CALLS = []
QDRANT = {"collections": [], "points": []}
SQS = {"messages": [], "seq": 0, "sent": 0, "deleted": 0}
COND = threading.Condition(LOCK)


def send_json(handler, code, obj):
    data = json.dumps(obj).encode()
    handler.send_response(code)
    handler.send_header("Content-Type", "application/json")
    handler.send_header("Content-Length", str(len(data)))
    handler.end_headers()
    handler.wfile.write(data)


def read_body(handler):
    n = int(handler.headers.get("content-length", "0") or "0")
    return handler.rfile.read(n) if n > 0 else b""


class Handler(BaseHTTPRequestHandler):
    server_name = "fakes"
    def log_message(self, *args):
        pass

    def do_GET(self):
        path = urllib.parse.urlparse(self.path).path
        if path == "/__state": return self.state()
        if path == "/__reset": return self.reset()
        if path == "/healthz": return send_json(self, 200, {"ok": True})
        if path.startswith("/collections/"): return self.qdrant_get(path)
        send_json(self, 404, {"error": "not found"})

    def do_POST(self):
        path = urllib.parse.urlparse(self.path).path
        if path == "/__reset": return self.reset()
        if self.server.name == "receiver":
            return self.receiver_post(path)
        if self.server.name == "embedder":
            return self.embedder_post(path)
        if self.server.name == "qdrant":
            return self.qdrant_post(path)
        if self.server.name == "sqs":
            return self.sqs_post()

    def do_PUT(self):
        path = urllib.parse.urlparse(self.path).path
        if self.server.name == "qdrant":
            return self.qdrant_put(path)
        send_json(self, 404, {"error": "not found"})

    # -- state/reset helper shared by all four ports (server-specific state merged) --
    def state(self):
        if self.server.name == "receiver":
            with LOCK:
                return send_json(self, 200, {"deliveries": list(RECEIVER)})
        if self.server.name == "embedder":
            with LOCK:
                return send_json(self, 200, {"calls": list(EMBED_CALLS)})
        if self.server.name == "qdrant":
            with LOCK:
                return send_json(self, 200, json.loads(json.dumps(QDRANT)))
        if self.server.name == "sqs":
            with LOCK:
                return send_json(self, 200, json.loads(json.dumps(SQS)))

    def reset(self):
        with LOCK:
            if self.server.name == "receiver": RECEIVER.clear()
            elif self.server.name == "embedder": EMBED_CALLS.clear()
            elif self.server.name == "qdrant": QDRANT["collections"].clear(); QDRANT["points"].clear()
            elif self.server.name == "sqs": SQS["messages"].clear(); SQS["seq"] = 0; SQS["sent"] = 0; SQS["deleted"] = 0; COND.notify_all()
        return send_json(self, 200, {"ok": True})

    # ---- receiver ----
    def receiver_post(self, path):
        body = read_body(self).decode("utf-8", "replace")
        hdrs = {k.lower(): v for k, v in self.headers.items()
                if k.lower() in ("x-kaptanto-signature", "x-kaptanto-idempotency-key", "x-kaptanto-event-id", "content-type")}
        if "/bad" in path or path.endswith("/fail"):
            return send_json(self, 404, {"error": "intentional permanent failure"})
        with LOCK:
            RECEIVER.append({"path": path, "body": body, "headers": hdrs, "time": time.time()})
        send_json(self, 200, {"ok": True})

    # ---- embedder ----
    def embedder_post(self, path):
        if not path.endswith("/embeddings"):
            return send_json(self, 404, {"error": "not found"})
        try:
            req = json.loads(read_body(self) or b"{}")
        except Exception:
            req = {}
        inputs = req.get("input") or []
        if isinstance(inputs, str): inputs = [inputs]
        dims = req.get("dimensions") or 8
        data = []
        for i, text in enumerate(inputs):
            h = hashlib.sha256(str(text).encode()).digest()
            vec = [round((h[j % len(h)] / 255.0) - 0.5, 4) for j in range(dims)]
            data.append({"object": "embedding", "index": i, "embedding": vec})
        with LOCK:
            EMBED_CALLS.append({"model": req.get("model"), "count": len(inputs)})
        send_json(self, 200, {"object": "list", "data": data, "model": req.get("model", "fake"), "usage": {"prompt_tokens": len(inputs), "total_tokens": len(inputs)}})

    # ---- qdrant ----
    def qdrant_get(self, path):
        parts = [p for p in path.split("/") if p]
        with LOCK:
            if len(parts) == 2 and parts[0] == "collections":
                if parts[1] in QDRANT["collections"]:
                    return send_json(self, 200, {"result": {"name": parts[1], "status": "green"}, "status": "ok"})
                return send_json(self, 404, {"status": {"error": "collection not found"}})
        send_json(self, 404, {"error": "not found"})

    def qdrant_put(self, path):
        parts = [p for p in path.split("/") if p]
        try:
            req = json.loads(read_body(self) or b"{}")
        except Exception:
            req = {}
        with LOCK:
            if len(parts) == 2 and parts[0] == "collections":
                if parts[1] not in QDRANT["collections"]:
                    QDRANT["collections"].append(parts[1])
                return send_json(self, 200, {"result": True, "status": "ok"})
            if len(parts) == 3 and parts[0] == "collections" and parts[2] == "points":
                for p in req.get("points", []):
                    QDRANT["points"] = [x for x in QDRANT["points"] if x.get("id") != p.get("id")]
                    QDRANT["points"].append({"collection": parts[1], "id": p.get("id"), "vector": p.get("vector"), "payload": p.get("payload")})
                return send_json(self, 200, {"result": {"status": "completed"}, "status": "ok"})
        send_json(self, 404, {"error": "not found"})

    def qdrant_post(self, path):
        parts = [p for p in path.split("/") if p]
        try:
            req = json.loads(read_body(self) or b"{}")
        except Exception:
            req = {}
        with LOCK:
            if len(parts) == 4 and parts[0] == "collections" and parts[2] == "points" and parts[3] == "delete":
                ids = set(req.get("points", []))
                QDRANT["points"] = [x for x in QDRANT["points"] if x.get("id") not in ids]
                return send_json(self, 200, {"result": {"status": "completed"}, "status": "ok"})
        send_json(self, 404, {"error": "not found"})

    # ---- fake SQS (AWS JSON 1.0 protocol) ----
    def sqs_post(self):
        target = self.headers.get("x-amz-target", "")
        op = target.split(".")[-1]
        try:
            req = json.loads(read_body(self) or b"{}")
        except Exception:
            req = {}
        if op == "GetQueueAttributes":
            return send_json(self, 200, {"Attributes": {"FifoQueue": "true", "QueueArn": "arn:aws:sqs:us-east-1:123456789012:lab-orders.fifo", "ApproximateNumberOfMessages": str(len(SQS["messages"]))}})
        if op == "GetQueueUrl":
            return send_json(self, 200, {"QueueUrl": req.get("QueueUrl") or req.get("QueueName") or "http://127.0.0.1:19024/123456789012/lab-orders.fifo"})
        if op == "SendMessage":
            with LOCK:
                SQS["seq"] += 1; SQS["sent"] += 1
                mid = f"sqs-{SQS['seq']}"
                attrs = req.get("MessageAttributes") or {}
                SQS["messages"].append({"id": mid, "body": req.get("MessageBody", ""), "attributes": attrs, "group": req.get("MessageGroupId"), "dedup": req.get("MessageDeduplicationId"), "receipt": f"rh-{mid}"})
                COND.notify_all()
            body = req.get("MessageBody", "")
            return send_json(self, 200, {"MessageId": mid, "MD5OfMessageBody": hashlib.md5(body.encode()).hexdigest(), "SequenceNumber": str(SQS["seq"])})
        if op == "SendMessageBatch":
            entries = req.get("Entries") or []
            successful = []
            with LOCK:
                for e in entries:
                    SQS["seq"] += 1; SQS["sent"] += 1
                    mid = f"sqs-{SQS['seq']}"
                    body = e.get("MessageBody", "")
                    SQS["messages"].append({"id": mid, "body": body, "attributes": e.get("MessageAttributes") or {}, "group": e.get("MessageGroupId"), "dedup": e.get("MessageDeduplicationId"), "receipt": f"rh-{mid}"})
                    successful.append({"Id": e.get("Id", str(SQS["seq"])), "MessageId": mid, "MD5OfMessageBody": hashlib.md5(body.encode()).hexdigest()})
                COND.notify_all()
            return send_json(self, 200, {"Successful": successful, "Failed": []})
        if op == "ReceiveMessage":
            wait = min(float(req.get("WaitTimeSeconds", 0) or 0), 1.0)
            maxn = int(req.get("MaxNumberOfMessages", 1) or 1)
            deadline = time.time() + wait
            with COND:
                while not SQS["messages"] and time.time() < deadline:
                    COND.wait(timeout=max(0.05, deadline - time.time()))
                msgs = SQS["messages"][:maxn]
                out = []
                for m in msgs:
                    out.append({"MessageId": m["id"], "ReceiptHandle": m["receipt"], "MD5OfBody": hashlib.md5(m["body"].encode()).hexdigest(), "Body": m["body"], "Attributes": {"MessageGroupId": m.get("group") or "", "MessageDeduplicationId": m.get("dedup") or ""}})
            return send_json(self, 200, {"Messages": out})
        if op == "DeleteMessage":
            rh = req.get("ReceiptHandle")
            with LOCK:
                before = len(SQS["messages"])
                SQS["messages"] = [m for m in SQS["messages"] if m.get("receipt") != rh]
                SQS["deleted"] += before - len(SQS["messages"])
            return send_json(self, 200, {})
        if op == "PurgeQueue":
            with LOCK: SQS["messages"].clear()
            return send_json(self, 200, {})
        return send_json(self, 400, {"__type": "com.amazonaws.sqs#UnsupportedOperation", "message": f"unsupported op {op}"})


def serve(port, name):
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    srv.name = name
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    return srv


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--runtime", default="lab/.runtime")
    args = ap.parse_args()
    services = [
        ("receiver", 19090),
        ("embedder", 19100),
        ("sqs", 19324),
        ("qdrant", 19333),
    ]
    running = []
    for name, port in services:
        running.append(serve(port, name))
        print(f"fake {name} on 127.0.0.1:{port}", flush=True)
    try:
        while True:
            time.sleep(3600)
    except KeyboardInterrupt:
        pass
    finally:
        for s in running: s.shutdown()

if __name__ == "__main__":
    main()
