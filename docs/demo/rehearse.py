"""Record a claim handoff against a disposable Iris hub."""

import argparse
from contextlib import closing, contextmanager
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import time
from urllib.parse import urlencode


@contextmanager
def scratch_hub():
    with tempfile.TemporaryDirectory(prefix="iris-demo-") as directory:
        root = Path(directory)
        token = secrets.token_urlsafe(32)
        token_path = root / "hub.token"
        token_path.write_text(token + "\n", encoding="utf-8")
        token_path.chmod(0o600)
        log_path = root / "hub.log"
        env = {key: value for key, value in os.environ.items() if not key.startswith("IRIS_")}
        with log_path.open("wb") as log:
            hub = subprocess.Popen(
                ["iris", "serve", "--listen", "127.0.0.1:0", "--db", str(root / "hub.db"),
                 "--token-file", str(token_path)],
                cwd=root, env=env, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
            )
            try:
                deadline = time.monotonic() + 8
                while time.monotonic() < deadline and hub.poll() is None:
                    match = re.search(
                        r"^Iris listening on 127\.0\.0\.1:(\d+)$",
                        log_path.read_text(encoding="utf-8"), re.MULTILINE,
                    )
                    if match:
                        yield int(match.group(1)), token
                        break
                    time.sleep(0.05)
                else:
                    raise RuntimeError("The scratch Iris hub did not announce a loopback listener.")
            finally:
                if hub.poll() is None:
                    hub.terminate()
                    try:
                        hub.wait(timeout=6)
                    except subprocess.TimeoutExpired:
                        hub.kill()
                        hub.wait()


def call(port, token, endpoint, payload=None):
    headers = {"Authorization": f"Bearer {token}"}
    method, body = "GET", None
    if payload is not None:
        method, body = "POST", json.dumps(payload)
        headers["Content-Type"] = "application/json"
    with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=4)) as client:
        client.request(method, endpoint, body, headers)
        response = client.getresponse()
        data = json.load(response)
        if response.status != 200:
            raise RuntimeError(f"{endpoint} returned {response.status}.")
        return data


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def paint(color, value):
    return f"\033[{color}m{value}\033[0m"


def present(pauses):
    with scratch_hub() as (port, token):
        def api(endpoint, payload=None):
            return call(port, token, endpoint, payload)

        def register(client, host):
            return api("/v1/sessions", {
                "client": client, "session_id": f"iris-demo-{host}", "host": host,
                "cwd": "/demo/lantern", "worktree": "/demo/lantern",
                "remote_url": "https://example.invalid/demo/lantern",
                "root_commit": "a" * 40, "branch": "main", "source": "hook",
            })

        def actor(session):
            return {key: session[key] for key in ("execution_id", "generation")}

        def touch(session, call_id):
            return api("/v1/claims/touch", {
                **actor(session), "tool_call_id": call_id, "paths": [path],
            })

        def show(text="", wait=0):
            print(text, flush=True)
            if pauses and wait:
                time.sleep(wait)

        atlas = register("codex", "atlas")
        nova = register("claude", "nova")
        require(atlas["repository_id"] == nova["repository_id"], "The sessions did not share a repository.")
        path = "src/router.go"

        show()
        show(f"  {paint('1;95', 'IRIS')}  /  Live claim handoff", 0.6)
        show(f"  {paint('2', 'lantern · two agents · one repository · loopback')}", 1.1)
        show()
        first = touch(atlas, "atlas-edit")
        require(first["action"] == "allow" and first["granted"], "Atlas did not receive the claim.")
        show(f"  {paint('96', 'atlas')}  pre-edit  {path:<19} {paint('92', 'ALLOW')}", 1.6)
        conflict = touch(nova, "nova-first-edit")
        holders = [item["holder"] for item in conflict["conflicts"]]
        require(conflict["action"] == "deny" and atlas["agent"]["name"] in holders,
                "Nova did not receive the expected claim refusal.")
        show(f"  {paint('94', 'nova ')}  pre-edit  {path:<19} {paint('93', 'DENY · held by atlas')}", 2.1)

        show()
        handoff = "Router is ready for tests."
        api("/v1/messages", {
            **actor(atlas), "key": "router-ready", "to": [nova["agent"]["name"]],
            "subject": "Router handoff", "body": handoff,
        })
        inbox = api("/v1/inbox?" + urlencode({**actor(nova), "limit": 1}))["deliveries"]
        require(len(inbox) == 1 and inbox[0]["body"] == handoff and
                inbox[0]["sender"] == atlas["agent"]["name"], "Nova did not receive the handoff.")
        show(f"  {paint('96', 'atlas')}  →  {paint('94', 'nova')}    {inbox[0]['body']}", 1.5)
        delivery = inbox[0]
        api(f"/v1/deliveries/{delivery['id']}/ack", {**actor(nova), "attempt": delivery["attempt"]})
        show(f"  {paint('94', 'nova ')}  inbox     {paint('92', 'ACKNOWLEDGED')}", 1.0)

        show()
        api("/v1/claims/release", {**actor(atlas), "all": True})
        show(f"  {paint('96', 'atlas')}  release   {path}", 1.1)
        final = touch(nova, "nova-next-edit")
        require(final["action"] == "allow" and final["granted"], "Nova did not receive the released claim.")
        show(f"  {paint('94', 'nova ')}  pre-edit  {path:<19} {paint('92', 'ALLOW')}", 0.8)
        show()
        show(f"  {paint('1;92', 'HANDOFF COMPLETE')}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--no-pauses", action="store_true", help="Run the same exchange at full speed.")
    present(not parser.parse_args().no_pauses)
