#!/usr/bin/env python3
"""Capture and replay a self-contained Iris coordination demo."""

import argparse
from contextlib import contextmanager, ExitStack
import json
import os
from pathlib import Path
import selectors
import shutil
import socket
import subprocess
import tempfile
import time
import urllib.request


ROOT = Path(__file__).resolve().parent
REPO = "sample-repo"
CLAIM = "internal/parser.go"
SUBJECT = "Parser tests"
BODY = "I’ll cover the parser tests while you update the parser."
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


@contextmanager
def child(command, **kwargs):
    process = subprocess.Popen(command, start_new_session=True, **kwargs)
    try:
        yield process
    finally:
        if process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=4)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


def line(stream, timeout=8):
    with selectors.DefaultSelector() as selector:
        selector.register(stream, selectors.EVENT_READ)
        if not selector.select(timeout):
            raise RuntimeError("local Iris process did not respond")
    value = stream.readline()
    require(bool(value), "local Iris closed its output")
    return value


def request(url, token, endpoint, body=None):
    payload = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(
        url + endpoint, data=payload,
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
    )
    with OPENER.open(req, timeout=5) as response:
        return json.load(response)


class MCP:
    def __init__(self, process):
        self.process = process
        self.sequence = 0
        self.call("initialize", {
            "protocolVersion": "2025-03-26",
            "capabilities": {},
            "clientInfo": {"name": "iris-vhs-demo", "version": "1"},
        })
        self.write({"method": "notifications/initialized"})

    def write(self, payload):
        wire = json.dumps({"jsonrpc": "2.0", **payload}).encode()
        self.process.stdin.write(wire + b"\n")
        self.process.stdin.flush()

    def call(self, method, params):
        self.sequence += 1
        self.write({"id": self.sequence, "method": method, "params": params})
        while True:
            response = json.loads(line(self.process.stdout))
            if response.get("id") == self.sequence:
                break
        require("error" not in response, "MCP protocol request failed")
        return response["result"]

    def tool(self, name, *, error=None, **arguments):
        result = self.call("tools/call", {"name": name, "arguments": arguments})
        output = result["structuredContent"]
        if error is not None:
            require(result.get("isError") and output["error"]["code"] == error,
                    f"{name}: expected {error}, received {output.get('error', {}).get('code')}")
        else:
            failure = output.get("error", {})
            require(not result.get("isError"), f"{name}: {failure.get('code')} {failure.get('message')}")
        return output


def capture():
    binary = shutil.which("iris")
    require(binary, "put Iris v0.1.19 on PATH before capturing")
    clean_env = {key: value for key, value in os.environ.items() if not key.startswith("IRIS_")}
    with tempfile.TemporaryDirectory(prefix="iris-vhs-hub-") as temp, ExitStack() as stack:
        root = Path(temp)
        owner = root / "owner.token"
        hub = stack.enter_context(child(
            [binary, "serve", "--listen", "127.0.0.1:0", "--db", str(root / "hub.db"),
             "--token-file", str(owner)],
            cwd=root, env=clean_env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, bufsize=0,
        ))
        while not (output := line(hub.stderr).decode().strip()).startswith("Iris listening on 127.0.0.1:"):
            pass
        url = "http://" + output.split()[-1]
        owner_token = owner.read_text(encoding="utf-8").strip()
        owner_env = {**clean_env, "IRIS_TOKEN_FILE": str(owner), "IRIS_HUB_URL": url}

        def actor(label):
            worktree = root / label
            worktree.mkdir()
            token = request(url, owner_token, "/v1/tokens", {"host": label})["token"]
            token_file = worktree / "client.token"
            token_file.touch(mode=0o600)
            token_file.write_text(token + "\n", encoding="utf-8")
            seed = request(url, token, "/v1/sessions", {
                "client": label, "session_id": "demo-" + label, "source": "hook",
                "host": socket.gethostname(), "cwd": str(worktree), "worktree": str(worktree),
                "remote_url": f"https://example.invalid/{REPO}.git", "root_commit": "demo-root",
            })
            process = stack.enter_context(child(
                [binary, "mcp", "--client", label, "--wake=false"], cwd=worktree, bufsize=0,
                env={**clean_env, "IRIS_TOKEN_FILE": str(token_file), "IRIS_HUB_URL": url,
                     "IRIS_EXECUTION": seed["execution_id"]},
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            ))
            return MCP(process), seed["agent"]["name"]

        codex, codex_name = actor("codex")
        claude, claude_name = actor("claude")
        status = json.loads(subprocess.check_output([binary, "status", "--json"], env=owner_env, timeout=8))
        require("error" not in status, "iris status returned an error")
        existing = status["status"]
        require(existing["counts"]["Execution"] == 2, "expected two synthetic executions")

        grant = codex.tool("claim", kind="exact", path=CLAIM, ttl_s=120)
        refused = claude.tool("claim", kind="exact", path=CLAIM, ttl_s=120, error="conflict")
        require(refused["error"]["message"] == "claim overlaps another Execution",
                "second claim failed for a different reason: " + refused["error"]["message"])
        claims = codex.tool("claims")["claims"]
        require(len(claims) == 1 and claims[0]["holder"] == codex_name and claims[0]["path"] == CLAIM,
                "the conflict did not leave Codex holding the original claim")
        sent = claude.tool("send", to=[codex_name], subject=SUBJECT, body=BODY)
        inbox = codex.tool("inbox")
        delivery = inbox["deliveries"][0]
        data = delivery["untrusted_data"]
        require(delivery["sender"] == claude_name and data == {"subject": SUBJECT, "body": BODY},
                "Iris did not deliver the sample message")
        codex.tool("ack", delivery_id=delivery["id"], attempt=delivery["attempt"], handled=True)
        receipt = claude.tool("receipts", message_id=sent["message_id"])["recipients"][0]
        require(receipt["state"] == "handled", "Iris did not record the handled acknowledgement")

        return {
            "release": existing["version"].split()[0],
            "executions": existing["counts"]["Execution"],
            "repo": REPO, "claim": CLAIM, "fence": grant["fence"],
            "conflict": refused["error"]["message"],
            "deliveries": len(sent["deliveries"]), "message": data, "receipt": receipt["state"],
        }


ESC = "\033["
COLORS = {"muted": "38;5;103", "ink": "38;5;253", "violet": "38;5;183",
          "cyan": "38;5;117", "mint": "38;5;151", "rose": "38;5;211"}


def paint(text, color, bold=False):
    return f"{ESC}{'1;' if bold else ''}{COLORS[color]}m{text}{ESC}0m"


def action(role, request_text, details):
    name = paint(f"{role:<6}", "violet" if role == "codex" else "cyan", True)
    print(f"  {name}  {paint('›', 'muted')}  {paint(request_text, 'ink')}", flush=True)
    time.sleep(0.52)
    for label, detail, color in details:
        print(f"            {paint(label, color, True)}  {paint(detail, 'ink')}", flush=True)
    print(flush=True)
    time.sleep(0.56)


def replay(scene):
    data = json.loads((ROOT / "capture.json").read_text(encoding="utf-8"))
    print()
    print("  " + paint("IRIS", "violet", True) + "   "
          + paint(f"{data['release']}  /  {data['repo']}  /  {data['executions']} executions", "muted"))
    title = "Claim before editing" if scene == "claims" else "Coordinate through durable mail"
    print("  " + paint(title, "ink", True))
    print()
    time.sleep(0.5)
    if scene == "claims":
        args = f'claim("{data["claim"]}")'
        action("codex", args, [("Granted", f'exact claim · fence {data["fence"]}', "mint")])
        action("claude", args, [("Conflict", f'{data["conflict"]} · codex holds it', "rose")])
    else:
        action("claude", f'send(to=codex, subject="{data["message"]["subject"]}")',
               [("Queued", f'{data["deliveries"]} delivery', "mint")])
        action("codex", "inbox()",
               [("Claude", f'“{data["message"]["body"]}”', "cyan")])
        action("codex", "ack(handled=true)",
               [("Sender receipt", data["receipt"], "mint")])
    print("  " + paint("Recorded Iris MCP calls  ·  Synthetic repository", "muted"), flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("scene", choices=["capture", "claims", "mail"])
    args = parser.parse_args()
    if args.scene == "capture":
        evidence = capture()
        (ROOT / "capture.json").write_text(json.dumps(evidence, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        print("Verified local MCP capture: claim, conflict, send, inbox, ack and sender receipt")
    else:
        replay(args.scene)
