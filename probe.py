"""Talks to a scratch hub from inside its own network. rehearse.py runs it; it isn't meant to run alone.

It reads one JSON object from standard input and prints one. It prints codes, counts, streams and digests only,
never mail, names or texts from the copy.
"""
import hashlib
import http.cookiejar
import json
import socket
import sys
import time
import urllib.error
import urllib.request

p = json.load(sys.stdin)
HOST, PORT = "127.0.0.1", 17878
BASE = f"http://{HOST}:{PORT}"
TEXT = "Rehearsal. Nothing here is real."
jar = http.cookiejar.CookieJar()
browser = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPCookieProcessor(jar))
machine = urllib.request.build_opener(urllib.request.ProxyHandler({}))  # The hub refuses a bearer that comes with the cookie of the console.
csrf = None


def call(path, data=None, bearer=None, headers=None, method=None, timeout=30):
    """Returns (status, answer, headers). A refusal is an answer too."""
    sent = dict(headers or {})
    if bearer:
        sent["Authorization"] = "Bearer " + bearer
    if data is not None:
        sent["Content-Type"] = "application/json"
        sent["Origin"] = BASE
        data = json.dumps(data).encode()
    request = urllib.request.Request(BASE + path, data, sent, method=method)
    try:
        with (machine if bearer else browser).open(request, timeout=timeout) as answer:
            return answer.status, json.load(answer), answer.headers
    except urllib.error.HTTPError as refusal:
        raw = refusal.read()
        try:
            return refusal.code, json.loads(raw), refusal.headers
        except ValueError:
            return refusal.code, {}, refusal.headers


def good(path, data=None, **how):
    status, answer, _ = call(path, data, **how)
    assert status == 200, f"{path}: {status} {code(answer)}"
    return answer


def code(answer):
    error = answer.get("error") if isinstance(answer, dict) else None
    return error.get("code") if isinstance(error, dict) else None


def refused(path, data, status, want, details=None, **how):
    got, answer, headers = call(path, data, **how)
    assert (got, code(answer)) == (status, want), f"{path}: {got} {code(answer)}, want {status} {want}"
    for key, value in (details or {}).items():
        assert answer["error"].get("details", {}).get(key) == value, f"{path}: {want} without the right {key}"
    return answer["error"], headers


# The console.

def sign_in(username=None, password=None, role="operator"):
    global csrf
    jar.clear()
    challenge = good("/v1/ui/login")["csrf"]
    good("/v1/ui/login", {"username": username or p["username"], "password": password or p["password"]}, headers={"X-Iris-CSRF": challenge})
    session = good("/v1/ui/session")
    assert session["account"]["role"] == role
    csrf = session["csrf"]
    return session


def sign_in_member():
    return sign_in(p["member"], p["member_password"], "member")


def ui(path, data, patient=False):
    """A note route of the console. A patient call waits until the notes follow a new limit or a new day."""
    begin = time.monotonic()
    while True:
        status, answer, _ = call("/v1/ui/" + path, data, headers={"X-Iris-CSRF": csrf})
        if status != 503 or not patient or time.monotonic() - begin > 100:
            assert status == 200, f"{path}: {status} {code(answer)}"
            return answer
        time.sleep(1)


def ui_refused(path, data, status, want, details=None):
    return refused("/v1/ui/" + path, data, status, want, details, headers={"X-Iris-CSRF": csrf})


def ui_unanswered(path, data, done):
    """Sends a change, and closes the connection without reading the answer once done() is true."""
    body = json.dumps(data).encode()
    cookies = "; ".join(f"{c.name}={c.value}" for c in jar)
    head = [f"POST /v1/ui/{path} HTTP/1.1", f"Host: {HOST}:{PORT}", f"Origin: {BASE}", f"X-Iris-CSRF: {csrf}", f"Cookie: {cookies}",
            "Content-Type: application/json", f"Content-Length: {len(body)}", "", ""]
    with socket.create_connection((HOST, PORT), timeout=30) as line:
        line.sendall("\r\n".join(head).encode() + body)
        begin = time.monotonic()
        while not done():
            assert time.monotonic() - begin < 30, f"{path}: nothing happened"
            time.sleep(0.05)


def accounts():
    rows = [(a["id"], a["role"], a["disabled"], a.get("grants", [])) for a in good("/v1/ui/accounts")["accounts"]]
    return {"accounts": len(rows), "access": hashlib.sha256(json.dumps(rows, sort_keys=True).encode()).hexdigest()}


# Sessions of agents.

def register(suffix, project="iris-rehearsal"):
    answer = good("/v1/sessions", {
        "client": "codex", "session_id": p["username"] + "-" + suffix, "host": p["host"], "source": "hook",
        "cwd": "/private/" + project, "worktree": "/private/" + project, "branch": "main",
        "remote_url": f"https://example.invalid/{project}.git", "root_commit": project}, bearer=p["token"])
    return {"execution_id": answer["execution_id"], "generation": answer["generation"]}, answer


def repository_of(registered):
    return registered["repository_id"] if "repository_id" in registered else registered["agent"]["repository_id"]


def local(operation, who, **fields):
    return good("/v1/handoffs/" + operation, {**who, **fields}, bearer=p["token"])


def local_refused(operation, who, status, want, details=None, **fields):
    return refused("/v1/handoffs/" + operation, {**who, **fields}, status, want, details, bearer=p["token"])


# Operations.

def ready():
    begin = time.monotonic()
    while True:
        try:
            assert good("/v1/status")["status"] == "ok"
            return good("/v1/status", bearer=p["owner"])
        except (OSError, ValueError, AssertionError):
            if time.monotonic() - begin > 175:
                raise
            time.sleep(0.15)


def create_member():
    """A second person, who never records a preference. Its empty scope has to survive a recovery too."""
    good("/v1/admin/console/accounts", {"username": p["member"], "password": p["member_password"]}, bearer=p["owner"])
    sign_in()
    row = next(a for a in good("/v1/ui/accounts")["accounts"] if a["username"] == p["member"])
    status, answer, _ = call(f"/v1/ui/accounts/{row['id']}/access", {"edit_revision": row["edit_revision"], "role": "member", "disabled": False, "grants": []},
                             method="PUT", headers={"X-Iris-CSRF": csrf})
    assert status == 200, f"access of the member: {status} {code(answer)}"
    return {"member": True}


def coordination(suffix):
    """Mail and claims between two sessions, which must work with and without notes."""
    a, _ = register(suffix + "-a")
    b, registered = register(suffix + "-b")
    name = registered["agent"]["name"]
    sent = good("/v1/messages", {**a, "key": suffix, "to": [name], "subject": "rehearsal", "body": "one"}, bearer=p["token"])
    page = good(f"/v1/inbox?execution_id={b['execution_id']}&limit=20", bearer=p["token"])
    mine = [d for d in page["deliveries"] if d["id"] == sent["deliveries"][0]["id"]]
    assert len(mine) == 1
    good(f"/v1/deliveries/{mine[0]['id']}/ack", {**b, "attempt": mine[0]["attempt"], "handled": True}, bearer=p["token"])
    claim = good("/v1/claims", {**a, "key": suffix + "-claim", "kind": "exact", "path": "rehearsal.txt"}, bearer=p["token"])
    refused("/v1/claims", {**b, "key": suffix + "-other-claim", "kind": "exact", "path": "rehearsal.txt"}, 409, "conflict", bearer=p["token"])
    good("/v1/claims/release", {**a, "fence": claim["fence"]}, bearer=p["token"])
    return True


def smoke():
    session = sign_in()
    return {**accounts(), "notes": session.get("notes"), "coordination": coordination(p["suffix"]),
            "cookie": "; ".join(f"{c.name}={c.value}" for c in jar)}


def notes_off():
    """A hub without --notes: every route of notes says so, and nothing else changes."""
    who, registered = register(p["suffix"])
    local_refused("list", who, 403, "notes_off")
    local_refused("read", who, 403, "notes_off", task="issue-1")
    session = sign_in()
    assert session["notes"] is False
    repository = repository_of(registered)
    ui_refused("handoffs/list", {"repository_id": repository}, 403, "notes_off")
    ui_refused("preferences/list", {}, 403, "notes_off")
    out = {"notes_off": True}
    if p.get("note_id"):
        preview = ui("handoffs/delete/preview", {"repository_id": repository, "note_id": p["note_id"]})
        assert preview["head_sequence"] >= 1 and "untrusted_data" not in preview
        ui("handoffs/delete", {"repository_id": repository, "stream": preview["stream"], "note_id": p["note_id"], "expected_head": preview["head_sequence"]})
        ui_refused("handoffs/delete/preview", {"repository_id": repository, "note_id": p["note_id"]}, 404, "not_found")
        out["deleted_while_off"] = True
    return out


def notes():
    """One handoff from its first version to its withdrawal, by agents and by the operator, one preference, and the scopes for the recovery."""
    a, registered = register(p["suffix"] + "-a")
    b, _ = register(p["suffix"] + "-b")
    c, _ = register(p["suffix"] + "-c")
    empty = local("list", a)
    assert empty["handoffs"] == [] and empty["can_record"] is True
    stream, first = empty["stream"], empty["creation_generation"]
    made = local("record", a, stream=stream, task="issue-1", creation_generation=first, text=TEXT, source_commit="0" * 40)
    assert made["head_sequence"] == 1 and made["creation_generation"] != first
    note = made["note_id"]
    local_refused("record", b, 409, "conflict", {"note_id": note, "head_sequence": 1},
                  stream=stream, task="issue-1", creation_generation=made["creation_generation"], text=TEXT)
    local_refused("record", b, 409, "stale_generation", stream=stream, task="issue-2", creation_generation=first, text=TEXT)
    time.sleep(0.02)
    update = local("record", b, stream=stream, note_id=note, expected_head=1, text=TEXT + " Second.")
    assert update["head_sequence"] == 2
    local_refused("record", b, 409, "conflict", {"note_id": note, "head_sequence": 2}, stream=stream, note_id=note, expected_head=1, text=TEXT)
    local_refused("record", c, 409, "stale_stream", stream="another", note_id=note, expected_head=2, text=TEXT)
    local_refused("record", c, 413, "too_large", {"limit": "note_text_limit", "max": 4096}, stream=stream, note_id=note, expected_head=2, text="x" * 4097)
    refused("/v1/handoffs/list", {**c, "surprise": 1}, 400, "bad_request", bearer=p["token"])
    now = local("read", c, task="issue-1")
    assert now["state"] == "fact" and now["version"]["sequence"] == 2 and now["untrusted_data"]["text"] == TEXT + " Second."
    then = local("read", c, note_id=note, recorded_at=made["recorded_at"])
    assert then["version"]["sequence"] == 1 and then["untrusted_data"]["text"] == TEXT
    local_refused("read", c, 400, "bad_request", note_id=note, valid_at="2099-01-01T00:00:00.000Z")
    error, _ = local_refused("read", c, 410, "history_expired", note_id=note, valid_at="2026-01-01T00:00:00.000Z")
    assert error["details"]["earliest"]
    session = sign_in()
    assert session["notes"] is True
    repository = repository_of(registered)
    where = {"repository_id": repository}
    shown = ui("handoffs/list", where)
    assert shown["can_manage"] is True and shown["sharing"] == "update" and len(shown["handoffs"]) == 1
    assert len(ui("handoffs/history", {**where, "note_id": note})["versions"]) == 2
    corrected = ui("handoffs/correct", {**where, "stream": stream, "note_id": note, "expected_head": 2, "valid_from": made["recorded_at"], "text": TEXT + " Corrected."})
    assert corrected["head_sequence"] == 3
    withdrawn = ui("handoffs/withdraw", {**where, "stream": stream, "note_id": note, "expected_head": 3})
    assert withdrawn["head_sequence"] == 4 and local("read", c, note_id=note)["state"] == "withdrawn"
    ui("handoffs/sharing", {**where, "stream": stream, "sharing": "read"})
    assert local("read", c, note_id=note)["can_record"] is False
    local_refused("record", c, 403, "forbidden", stream=stream, note_id=note, expected_head=4, text=TEXT)
    ui("handoffs/sharing", {**where, "stream": stream, "sharing": "update"})
    mine = ui("preferences/list", {})
    ui("preferences/record", {"stream": stream, "creation_generation": mine["creation_generation"], "name": "language", "text": "rehearsal"})
    assert ui("preferences/read", {"name": "language"})["state"] == "fact"
    # For the recovery: one that changes, one that is withdrawn and one that is deleted after the backup.
    for task in ("kept", "withdrawn-later", "removed-later"):
        generation = ui("handoffs/list", where)["creation_generation"]
        ui("handoffs/record", {**where, "stream": stream, "task": task, "creation_generation": generation, "text": "rehearsal " + task})
    out = {"repository_id": repository}
    # Three more projects: one whose handoffs are purged after the backup, one that ends after it, and one without any.
    for name, tasks in (("purged", 2), ("ended", 1), ("empty", 0)):
        who, registered = register(p["suffix"] + "-" + name, "iris-rehearsal-" + name)
        out[name] = repository_of(registered)
        for n in range(tasks):
            local("record", who, stream=stream, task=f"task-{n}", creation_generation=local("list", who)["creation_generation"], text=TEXT)
        good(f"/v1/executions/{who['execution_id']}/end", who, bearer=p["token"])
    return out


def state():
    """What the operator sees in the project of the rehearsal, as a digest that two starts can compare."""
    sign_in()
    where = {"repository_id": p["repository_id"]}
    shown = ui("handoffs/list", where, patient=True)
    rows = []
    for item in shown["handoffs"]:
        read = ui("handoffs/read", {**where, "note_id": item["note_id"]})
        rows.append([item["note_id"], item["head_sequence"], item["state"], read.get("untrusted_data", {}).get("text")])
    return {"stream": shown["stream"], "sharing": shown["sharing"], "sharing_review": shown.get("sharing_review", False), "handoffs": len(rows),
            "preferences": len(ui("preferences/list", {})["preferences"]), "digest": hashlib.sha256(json.dumps(sorted(rows)).encode()).hexdigest()}


def after_backup():
    """Changes that the backup doesn't know: updates, a withdrawal, a deletion without an answer and a new handoff."""
    sign_in()
    where = {"repository_id": p["repository_id"]}
    shown = ui("handoffs/list", where, patient=True)
    stream, by_task = shown["stream"], {h["untrusted_data"]["task"]: h for h in shown["handoffs"]}
    kept, withdrawn, gone = by_task["kept"], by_task["withdrawn-later"], by_task["removed-later"]
    for n in range(3):
        ui("handoffs/record", {**where, "stream": stream, "note_id": kept["note_id"], "expected_head": kept["head_sequence"] + n, "text": f"rehearsal after the backup {n}"}, patient=True)
    ui("handoffs/withdraw", {**where, "stream": stream, "note_id": withdrawn["note_id"], "expected_head": withdrawn["head_sequence"]}, patient=True)
    asked = {**where, "note_id": gone["note_id"]}
    preview = ui("handoffs/delete/preview", asked)
    change = {**asked, "stream": preview["stream"], "expected_head": preview["head_sequence"]}
    ui_unanswered("handoffs/delete", change, lambda: call("/v1/ui/handoffs/delete/preview", asked, headers={"X-Iris-CSRF": csrf})[0] == 404)
    ui_refused("handoffs/delete", change, 404, "not_found")
    generation = ui("handoffs/list", where)["creation_generation"]
    ui("handoffs/record", {**where, "stream": stream, "task": "after-backup", "creation_generation": generation, "text": "rehearsal"}, patient=True)
    # With two recent versions and one below them, the first version is out of reach now.
    first = kept["version"]["recorded_at"]
    error, _ = ui_refused("handoffs/read", {**where, "note_id": kept["note_id"], "recorded_at": first}, 410, "history_expired")
    assert error["details"]["earliest"] > first
    return {"deleted": gone["note_id"], "kept": kept["note_id"], "withdrawn": withdrawn["note_id"], "first_recorded": first}


def end_scopes():
    """A purge, and the end of a project. The hub cleans up when it starts and then once a minute, counted from its start.
    So this waits until such a round has just passed, and the hub has to stop before the next one."""
    sign_in()
    while not 5 <= (time.time() - p["ready_at"]) % 60 <= 25:
        time.sleep(0.5)
    where = {"repository_id": p["purged"]}
    preview = ui("handoffs/purge/preview", where)
    assert preview["count"] == 2
    change = {**where, "stream": preview["stream"], "creation_generation": preview["creation_generation"]}
    ui("handoffs/purge", change)
    for path, data in (("handoffs/list", where), ("handoffs/purge/preview", where), ("handoffs/purge", change)):
        ui_refused(path, data, 409, "scope_closed", {"reason": "purge"})
    counts = good("/v1/admin/forget", {"repository_id": p["ended"]}, bearer=p["owner"])["counts"]
    assert counts["ScopedNote"] == 1
    ui_refused("handoffs/list", {"repository_id": p["ended"]}, 404, "not_found")
    return {"pending": 2}


def drained():
    """After a restart, also with notes off, the hub finishes the purge and the end of the project."""
    sign_in()
    begin, status = time.monotonic(), 0
    while status != 200:
        assert time.monotonic() - begin < 150, "the purge doesn't end"
        status, preview, _ = call("/v1/ui/handoffs/purge/preview", {"repository_id": p["purged"]}, headers={"X-Iris-CSRF": csrf})
        time.sleep(0.5)
    assert preview["count"] == 0
    time.sleep(3)  # The end of the other project comes in the same batch.
    return {"drained_s": round(time.monotonic() - begin, 1)}


def closed(path, data):
    ui_refused(path, data, 409, "scope_closed", {"reason": "isolated"})


def isolated():
    """After a restore no note can be read before an operator has opened its scope, also no empty one."""
    who, _ = register(p["suffix"])
    local_refused("list", who, 409, "scope_closed", {"reason": "isolated"})
    session = sign_in()
    assert session["notes"] is True
    for repository, count in ((p["repository_id"], 4), (p["purged"], 2), (p["ended"], 1), (p["empty"], 0)):
        where = {"repository_id": repository}
        closed("handoffs/list", where)
        assert ui("handoffs/purge/preview", where)["count"] == count
    where = {"repository_id": p["repository_id"], "note_id": p["note_id"]}
    closed("handoffs/read", where)
    closed("handoffs/delete/preview", where)
    closed("preferences/list", {})
    assert ui("preferences/purge/preview", {})["count"] == 1
    sign_in_member()
    closed("preferences/list", {})
    return {"isolated": True}


def share(shown):
    """Sharing is off after a recovery, until the operator turns it on."""
    assert (shown["sharing"], shown["sharing_review"]) == ("off", True)
    ui("handoffs/sharing", {"repository_id": p["repository_id"], "stream": shown["stream"], "sharing": "update"})


def open_and_empty():
    """The project without handoffs and the person without preferences work again."""
    shown = ui("handoffs/list", {"repository_id": p["empty"]})
    assert shown["handoffs"] == [] and (shown["sharing"], shown["sharing_review"]) == ("off", True)
    sign_in_member()
    mine = ui("preferences/list", {})
    assert mine["preferences"] == []
    ui("preferences/record", {"stream": mine["stream"], "creation_generation": mine["creation_generation"], "name": "first", "text": "rehearsal"})


def discarded():
    """A project whose notes were given up is empty and works again. The others stay closed."""
    who, _ = register(p["suffix"])
    sign_in()
    shown = ui("handoffs/list", {"repository_id": p["repository_id"]})
    assert shown["handoffs"] == []
    local_refused("list", who, 403, "forbidden")
    share(shown)
    seen = local("list", who)
    assert seen["can_record"] is True
    made = local("record", who, stream=seen["stream"], task="issue-1", creation_generation=seen["creation_generation"], text=TEXT)
    assert made["head_sequence"] == 1
    local_refused("record", who, 409, "stale_stream", stream=p["old_stream"], note_id=made["note_id"], expected_head=1, text=TEXT)
    for repository in (p["purged"], p["ended"]):
        closed("handoffs/list", {"repository_id": repository})
    closed("preferences/list", {})
    open_and_empty()
    return {"empty_and_open": True}


def closed_again():
    """After a second restore every project and person with notes is closed again, also what was open before it."""
    sign_in()
    for repository in (p["repository_id"], p["purged"], p["ended"]):
        closed("handoffs/list", {"repository_id": repository})
    closed("preferences/list", {})
    shown = ui("handoffs/list", {"repository_id": p["empty"]})
    assert shown["handoffs"] == [] and (shown["sharing"], shown["sharing_review"]) == ("off", True)
    sign_in_member()
    closed("preferences/list", {})
    return {"closed_again": True}


def purge_closed():
    """A purge in the console empties a project that a restore has closed. It works again, and the others stay closed."""
    sign_in()
    where = {"repository_id": p["purged"]}
    closed("handoffs/list", where)
    preview = ui("handoffs/purge/preview", where)
    assert preview["count"] == 2
    ui_refused("handoffs/purge", {**where, "stream": p["old_stream"], "creation_generation": preview["creation_generation"]}, 409, "stale_stream")
    ui("handoffs/purge", {**where, "stream": preview["stream"], "creation_generation": preview["creation_generation"]})
    begin, status = time.monotonic(), 0
    while status != 200:
        assert time.monotonic() - begin < 150, "the purge doesn't end"
        status, shown, _ = call("/v1/ui/handoffs/list", where, headers={"X-Iris-CSRF": csrf})
        time.sleep(0.5)
    took = round(time.monotonic() - begin, 1)
    assert shown["handoffs"] == [] and (shown["sharing"], shown["sharing_review"]) == ("off", True)
    ui("handoffs/sharing", {**where, "stream": shown["stream"], "sharing": "update"})
    who, _ = register(p["suffix"], "iris-rehearsal-purged")
    seen = local("list", who)
    assert seen["handoffs"] == [] and seen["can_record"] is True
    assert local("record", who, stream=seen["stream"], task="task-0", creation_generation=seen["creation_generation"], text=TEXT)["head_sequence"] == 1
    for repository in (p["repository_id"], p["ended"]):
        closed("handoffs/list", {"repository_id": repository})
    closed("preferences/list", {})
    return {"emptied_in_s": took}


def paused():
    """After a jump of the clock that is longer than the history, notes wait for the operator. Mail and claims don't."""
    who, _ = register(p["suffix"])
    local_refused("list", who, 503, "temporarily_unavailable")
    sign_in()
    ui_refused("handoffs/list", {"repository_id": p["repository_id"]}, 503, "temporarily_unavailable")
    return {"paused": True, "coordination": coordination(p["suffix"])}


def old_credentials_refused():
    for path, how in (("/v1/token-scope?host=" + p["host"], {"bearer": p["token"]}), ("/v1/ui/session", {"headers": {"Cookie": p["cookie"]}})):
        status, _, _ = call(path, **how)
        assert status in (401, 403), f"{path}: an old credential still works"
    return {"old_credentials_refused": True}


def no_notes_route():
    """A hub from before the notes: the routes don't exist, and the rest works."""
    who, _ = register(p["suffix"])
    status, _, _ = call("/v1/handoffs/list", {**who}, bearer=p["token"])
    assert status == 404, status
    return {"no_notes_route": True}


owner = {
    "create-operator": lambda: good("/v1/admin/console/accounts", {"username": p["username"], "password": p["password"]}, bearer=p["owner"]),
    "activate": lambda: good("/v1/admin/console/activate", {"username": p["username"], "password": p["password"]}, bearer=p["owner"]),
    "enroll": lambda: good("/v1/tokens/host", {"name": p["host"], "host_id": p["host"]}, bearer=p["owner"]),
}
operations = {"ready": ready, "create-member": create_member, "smoke": smoke, "notes-off": notes_off, "notes": notes, "state": state, "after-backup": after_backup,
              "end-scopes": end_scopes, "drained": drained, "isolated": isolated, "discarded": discarded, "closed-again": closed_again, "purge-closed": purge_closed, "paused": paused,
              "old-credentials-refused": old_credentials_refused, "no-notes-route": no_notes_route, **owner}
print(json.dumps(operations[p["op"]]()))
