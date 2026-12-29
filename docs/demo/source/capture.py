#!/usr/bin/env python3
"""Capture a public Iris demo from a disposable loopback hub."""

import argparse
from contextlib import contextmanager, ExitStack
import json
import os
from pathlib import Path
from queue import Empty, Queue
import re
import shutil
import subprocess
from tempfile import TemporaryDirectory
from threading import Thread
import urllib.request


REPO = "sample-repo"
CLAIM = "internal/parser.go"
RESOURCE = "demo/build-runner"
ROLES = ("codex-a", "codex-b")
SUBJECT = "Parser tests"
BODY = "I'll cover the parser tests while you update the parser."
HERE = Path(__file__).resolve().parent
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


@contextmanager
def child(command, **kwargs):
    with subprocess.Popen(command, text=True, encoding="utf-8", **kwargs) as process:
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


class Lines:
    def __init__(self, stream):
        self.pending = Queue()

        def read():
            for value in stream:
                self.pending.put(value)
            self.pending.put(None)

        Thread(target=read, daemon=True).start()

    def next(self):
        try:
            value = self.pending.get(timeout=8)
        except Empty:
            raise RuntimeError("local Iris process did not respond") from None
        require(value is not None, "local Iris process ended unexpectedly")
        return value


def request(url, token, endpoint, body):
    payload = json.dumps(body).encode()
    req = urllib.request.Request(
        url + endpoint, data=payload,
        headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"},
    )
    with OPENER.open(req, timeout=5) as response:
        return json.load(response)


class MCP:
    def __init__(self, process):
        self.process = process
        self.output = Lines(process.stdout)
        self.sequence = 0
        self.call("initialize", {
            "protocolVersion": "2025-03-26",
            "capabilities": {},
            "clientInfo": {"name": "iris-vhs-demo", "version": "1"},
        })
        self.write({"method": "notifications/initialized"})

    def write(self, payload):
        self.process.stdin.write(json.dumps({"jsonrpc": "2.0", **payload}) + "\n")
        self.process.stdin.flush()

    def call(self, method, params):
        self.sequence += 1
        self.write({"id": self.sequence, "method": method, "params": params})
        for _ in range(10):
            response = json.loads(self.output.next())
            if response.get("id") == self.sequence:
                require("error" not in response, f"{method}: MCP protocol request failed")
                return response["result"]
        raise RuntimeError(f"{method}: no matching MCP response")

    def tool(self, name, *, error=None, **arguments):
        result = self.call("tools/call", {"name": name, "arguments": arguments})
        output = result["structuredContent"]
        failure = output.get("error", {}).get("code")
        if error is None:
            require(not result.get("isError"), f"{name}: expected success, received {failure}")
        else:
            require(result.get("isError") and failure == error,
                    f"{name}: expected {error}, received {failure}")
        return output


def environment(root):
    allowed = {"PATH", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "TMP", "TEMP"}
    env = {key: value for key, value in os.environ.items() if key.upper() in allowed}
    for key in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME"):
        env[key] = str(root)
    env.update(IRIS_STATE_DIR=str(root / "state"), GIT_CONFIG_GLOBAL=os.devnull,
               GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0")
    return env


def git(root, env, *arguments):
    return subprocess.check_output(["git", *arguments], cwd=root, env=env, text=True,
                                   encoding="utf-8", timeout=8, stderr=subprocess.PIPE).strip()


def repositories(root, env):
    seed = root / "seed"
    seed.mkdir()
    git(seed, env, "init", "-b", "main")
    git(seed, env, "-c", "user.name=Demo", "-c", "user.email=demo@example.invalid",
        "commit", "--allow-empty", "-m", "Demo root")
    remote = f"https://example.invalid/{REPO}.git"
    for name in ROLES:
        git(root, env, "clone", "--quiet", str(seed), name)
        git(root / name, env, "remote", "set-url", "origin", remote)
    return remote, git(seed, env, "rev-parse", "HEAD")


def capture(binary):
    with TemporaryDirectory(prefix="iris-demo-") as temp, ExitStack() as stack:
        root = Path(temp)
        env = environment(root)
        remote, root_commit = repositories(root, env)
        owner = root / "owner.token"
        hub = stack.enter_context(child(
            [binary, "serve", "--listen", "127.0.0.1:0", "--db", str(root / "hub.db"),
             "--token-file", str(owner)], cwd=root, env=env,
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
        ))
        lines = Lines(hub.stderr)
        for _ in range(15):
            match = re.fullmatch(r"Iris listening on (127\.0\.0\.1:[0-9]+)", lines.next().strip())
            if match:
                break
        require(match is not None, "Iris did not report a loopback listener")
        url = "http://" + match[1]
        owner_token = owner.read_text(encoding="utf-8").strip()

        def actor(role):
            worktree = root / role
            auth = worktree / "client.token"
            host = "demo-" + role
            token = request(url, owner_token, "/v1/tokens", {"host": host})["token"]
            auth.write_text(token + "\n", encoding="utf-8")
            (worktree / "client.json").write_text(json.dumps({"host_id": host}), encoding="utf-8")
            identity = request(url, token, "/v1/sessions", {
                "client": "codex", "session_id": "demo-" + role, "source": "hook",
                "host": host, "cwd": str(worktree), "worktree": str(worktree),
                "remote_url": remote, "root_commit": root_commit, "branch": "main",
            })
            process = stack.enter_context(child(
                [binary, "mcp", "--client", "codex", "--wake=false", "--hub-url", url,
                 "--token-file", str(auth)], cwd=worktree,
                env={**env, "IRIS_EXECUTION": identity["execution_id"]},
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            ))
            return MCP(process), identity["agent"]["name"]

        first, first_name = actor(ROLES[0])
        second, second_name = actor(ROLES[1])
        grant = first.tool("claim", kind="exact", path=CLAIM, ttl_s=120)
        refusal = second.tool("claim", kind="exact", path=CLAIM, ttl_s=120, error="conflict")
        claims = second.tool("claims")["claims"]
        require(len(claims) == 1 and claims[0]["holder"] == first_name and claims[0]["path"] == CLAIM,
                "the other session should see the original file claim")
        sent = second.tool("send", to=[first_name], subject=SUBJECT, body=BODY)
        deliveries = first.tool("inbox")["deliveries"]
        require(len(sent["deliveries"]) == len(deliveries) == 1, "expected one delivery")
        delivery = deliveries[0]
        message = delivery["untrusted_data"]
        require(delivery["sender"] == second_name and message == {"subject": SUBJECT, "body": BODY},
                "the demo message should reach the first session unchanged")
        first.tool("ack", delivery_id=delivery["id"], attempt=delivery["attempt"], handled=True)
        receipts = second.tool("receipts", message_id=sent["message_id"])["recipients"]
        require(len(receipts) == 1 and receipts[0]["state"] == "handled",
                "the sender should see one handled receipt")

        resource = first.tool("claim", resource=RESOURCE, new=True)
        require(resource["new"] is True and resource["resource"] == RESOURCE,
                "the first session should reserve the named runner")
        busy = second.tool("claim", resource=RESOURCE, error="conflict")
        details = busy["error"]["details"]["hub_details"]
        require(details["holder"] == first_name and details["resource"] == RESOURCE,
                "the other session should see who holds the runner")
        first.tool("release", fence=resource["fence"])
        handed_off = second.tool("claim", resource=RESOURCE)
        require(handed_off["resource"] == RESOURCE and handed_off["fence"] > resource["fence"],
                "the other session should acquire the runner after the release")
        second.tool("release", fence=handed_off["fence"])

        # Only allowlisted observations leave the disposable hub. Agent labels in the
        # replay are fixed display labels independent of generated identities on the wire.
        return {
            "repo": REPO,
            "file": {"path": claims[0]["path"], "fence": grant["fence"],
                     "refusal": refusal["error"]["code"], "holder": ROLES[0]},
            "mail": {"subject": message["subject"], "body": message["body"],
                     "deliveries": len(deliveries), "receipt": receipts[0]["state"]},
            "runner": {"name": handed_off["resource"], "refusal": busy["error"]["code"],
                       "fence_before": resource["fence"], "fence_after": handed_off["fence"]},
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--iris", default="iris", help="Iris executable to capture")
    args = parser.parse_args()
    binary = shutil.which(args.iris)
    require(binary, "put Iris and Git on PATH or pass --iris")
    evidence = capture(binary)
    (HERE / "capture.json").write_text(json.dumps(evidence, indent=2) + "\n",
                                      encoding="utf-8", newline="\n")
    print("Verified file conflict, mail receipt and runner handoff on the local Iris hub.")
