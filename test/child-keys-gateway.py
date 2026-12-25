#!/usr/bin/env python3
"""Starts a gateway from this tree on a local port, to build a child-key client against.

  test/child-keys-gateway.py                        builds the gateway with Go, then starts it
  test/child-keys-gateway.py --gateway <binary>     starts one that is built already

Every login is made up and the provider is a fake in this script, which answers each call with
"hello". It needs no real key and no network, and what it stored is gone when it stops (Ctrl-C).

  client-agent      may have children: PUT /v1/budgets/keys/<id>, GET /v1/budgets/keys
  client-product    may not
  client-manager    a control key: GET /v1/budgets shows every key

A call costs --cost dollars, whatever is in it. To change that for the calls that follow:

  curl -X PUT -d 0.25 http://127.0.0.1:23818/cost
"""

import argparse
import hashlib
import http.server
import json
import math
import os
import pathlib
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

TREE = pathlib.Path(__file__).resolve().parent.parent
MODELS = TREE / "internal/registry/models/models.json"
USD_PER_MILLION_INPUT_TOKENS = 10
NAMES = {"client-agent": "agent", "client-product": "product", "client-manager": "manager"}
NOWHERE = "http://127.0.0.1:1"


def tokens_worth(usd):
    if not math.isfinite(usd) or usd < 0:
        raise ValueError(usd)
    return round(usd * 1_000_000 / USD_PER_MILLION_INPUT_TOKENS)


def dollars(text):
    tokens_worth(float(text))
    return float(text)


def claude_answer(model, tokens):
    return {
        "id": "msg_1", "type": "message", "role": "assistant", "model": model,
        "content": [{"type": "text", "text": "hello"}], "stop_reason": "end_turn",
        "usage": {"input_tokens": tokens, "output_tokens": 1},
    }


def claude_events(model, tokens):
    opening = claude_answer(model, tokens) | {"content": [], "stop_reason": None}
    return [
        {"type": "message_start", "message": opening},
        {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
        {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "hello"}},
        {"type": "content_block_stop", "index": 0},
        {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 1}},
        {"type": "message_stop"},
    ]


def codex_events(model, tokens):
    message = {
        "id": "msg_1", "type": "message", "role": "assistant", "status": "completed",
        "content": [{"type": "output_text", "text": "hello", "annotations": []}],
    }
    response = {"id": "resp_1", "object": "response", "model": model, "output": []}
    usage = {"input_tokens": tokens, "output_tokens": 1, "total_tokens": tokens + 1}
    return [
        {"type": "response.created", "response": response | {"status": "in_progress"}},
        {"type": "response.output_item.done", "output_index": 0, "item": message},
        {"type": "response.completed", "response": response | {"status": "completed", "output": [message], "usage": usage}},
    ]


class Provider(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        call = json.loads(self.body() or "{}")
        model, tokens = call.get("model", ""), tokens_worth(self.server.usd_per_call)
        if self.path.split("?")[0].endswith("/messages"):
            if call.get("stream"):
                return self.stream(claude_events(model, tokens))
            return self.answer(200, claude_answer(model, tokens))
        if self.path.endswith("/responses"):
            return self.stream(codex_events(model, tokens))
        self.answer(404, {"error": {"message": "the fake provider has no " + self.path}})

    def do_GET(self):
        if self.path == "/cost":
            return self.answer(200, {"usd_per_call": self.server.usd_per_call})
        self.answer(404, {"error": {"message": "the fake provider has no " + self.path}})

    def do_PUT(self):
        sent = self.body()
        if self.path != "/cost":
            return self.answer(404, {"error": {"message": "only /cost can be set"}})
        try:
            self.server.usd_per_call = dollars(sent)
        except ValueError:
            return self.answer(400, {"error": {"message": "send dollars, such as 0.25"}})
        self.do_GET()

    def body(self):
        return self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()

    def answer(self, status, content):
        self.send("application/json", json.dumps(content), status)

    def stream(self, events):
        self.send("text/event-stream", "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events))

    def send(self, content_type, text, status=200):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(text.encode())))
        self.end_headers()
        self.wfile.write(text.encode())

    def log_message(self, *_):
        pass


def models_served():
    listed = json.loads(MODELS.read_text())
    return sorted({model["id"] for plan in ("claude", "codex-pro") for model in listed[plan]})


def write_config(folder, port, provider):
    names = {hashlib.sha256(key.encode()).hexdigest(): name for key, name in NAMES.items()}
    (folder / "key-names.json").write_text(json.dumps({"version": 1, "names": names}))
    price = {"input": USD_PER_MILLION_INPUT_TOKENS, "output": 0, "cache-read": 0, "cache-write-5m": 0, "cache-write-1h": 0}
    config = {
        "config-version": 8,
        "server": {"host": "127.0.0.1", "port": port, "kv-store": {"path": str(folder / "kv.db")}},
        "access": {"api-keys": list(NAMES)},
        "oauth": {"auth-dir": str(folder / "auths")},
        "api-keys": {
            "claude": [{"name": "claude-made-up", "base-url": provider, "keys": [{"api-key": "provider-claude"}]}],
            "codex": [{"name": "codex-made-up", "base-url": provider, "keys": [{"api-key": "provider-codex"}]}],
        },
        "key-budgets": {
            "enforce": "off",
            "names-file": str(folder / "key-names.json"),
            "prices": {model: price for model in models_served()},
            "keys": [
                {"name": "product", "mode": "free"},
                {"name": "agent", "mode": "free", "may-have-children": True},
                {"name": "manager", "mode": "control"},
            ],
        },
    }
    path = folder / "config.yaml"
    path.write_text(json.dumps(config, indent=2))
    return path


def build(folder):
    if not shutil.which("go"):
        sys.exit("Go is not installed here: pass --gateway <binary>, built with `go build ./cmd/server`")
    binary = folder / "gateway"
    subprocess.run(["go", "build", "-o", binary, "./cmd/server"], cwd=TREE, check=True)
    return binary


def refuse_a_taken_port(option, port):
    with socket.socket() as probe:
        probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            probe.bind(("127.0.0.1", port))
        except OSError:
            sys.exit(f"port {port} is taken: pass {option} <another>")


def serves(address):
    request = urllib.request.Request(address + "/v1/models", headers={"Authorization": "Bearer client-product"})
    try:
        with urllib.request.build_opener(urllib.request.ProxyHandler({})).open(request, timeout=2) as response:
            listed = response.read().decode()
            return "claude-" in listed and "gpt-" in listed
    except (urllib.error.URLError, OSError):
        return False


def wait_until_it_serves(gateway, address, log):
    for _ in range(300):
        if gateway.poll() is not None:
            break
        if serves(address):
            return
        time.sleep(0.1)
    sys.exit("the gateway did not start:\n" + log.read_text())


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--gateway", type=pathlib.Path, help="a gateway binary, instead of building one")
    parser.add_argument("--port", type=int, default=23817, help="the gateway's port (23817)")
    parser.add_argument("--provider-port", type=int, default=23818, help="the fake provider's port (23818)")
    parser.add_argument("--cost", type=dollars, default=0.05, help="dollars a call costs (0.05)")
    chosen = parser.parse_args()
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))

    refuse_a_taken_port("--port", chosen.port)
    refuse_a_taken_port("--provider-port", chosen.provider_port)

    with tempfile.TemporaryDirectory(prefix="child-keys-gateway-") as temporary:
        folder = pathlib.Path(temporary)
        binary = chosen.gateway.resolve() if chosen.gateway else build(folder)
        provider = http.server.ThreadingHTTPServer(("127.0.0.1", chosen.provider_port), Provider)
        provider.daemon_threads = True
        provider.usd_per_call = chosen.cost
        threading.Thread(target=provider.serve_forever, daemon=True).start()
        provider_address = f"http://127.0.0.1:{chosen.provider_port}"
        config, log = write_config(folder, chosen.port, provider_address), folder / "gateway.log"
        only_local = {"HOME": temporary, "PATH": os.environ["PATH"], "HTTP_PROXY": NOWHERE, "HTTPS_PROXY": NOWHERE, "NO_PROXY": "127.0.0.1"}
        with log.open("w") as out:
            gateway = subprocess.Popen([binary, "-config", config], cwd=folder, env=only_local, stdout=out, stderr=out)
        try:
            address = f"http://127.0.0.1:{chosen.port}"
            wait_until_it_serves(gateway, address, log)
            print(f"gateway   {address}", f"cost      {provider_address}/cost, now {chosen.cost} dollars a call", f"log       {log}", "ready", sep="\n", flush=True)
            gateway.wait()
            sys.exit("the gateway stopped:\n" + log.read_text())
        except KeyboardInterrupt:
            pass
        finally:
            gateway.terminate()
            gateway.wait()


if __name__ == "__main__":
    main()
