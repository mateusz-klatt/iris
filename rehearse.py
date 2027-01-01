#!/usr/bin/env python3
"""Rehearse an upgrade that brings the notes, the way back, and a restore, on a private copy of a hub's database.

Nothing here touches the running hub. Every scratch hub runs in a container without a network, on a copy below
--out, with keys made for the rehearsal. The output has counts, times, codes, streams and digests only.

Usage:
  rehearse.py --old HUB --new HUB --source DB|new --out NEW_DIR [--window HH:MM-HH:MM] [--start-load 8] [--stop-load 10]

HUB is an image (name@sha256:...) or the path of a Linux binary. `--source new` starts with an empty database, for
a run without production data. Another source has to be one whole file, such as `iris admin backup` makes. Each stage
prints one line, and result.json has all of them. custody.jsonl has the digest and the stream of each file that a
recovery rests on, written when the file is made.

What this doesn't rehearse: opening a restored project that holds notes. That needs the last state of the replaced
database, captured by the step that replaces it, and no command does that yet. Here such a project stays closed.
"""
import argparse
import hashlib
import json
import os
import re
import secrets
import shutil
import signal
import sqlite3
import subprocess
import sys
import threading
import time
from contextlib import contextmanager
from pathlib import Path

LABEL = "iris.rehearsal"
PROBE = (Path(__file__).resolve().parent / "probe.py").read_text()

# What the program calls each fact, in lines of the form `name: value`. The first run shows which names to adapt here.
# Never drop a fact because its name is missing.
STATUS = {"stream": "stream", "day": "recorded day", "today": "clock day", "observed": "observed day", "enabled": "notes enabled", "days": "days", "versions_kept": "versions", "recovery_pending": "recovery pending", "sweep_pending": "count pending",
          "empty_repositories": "isolated empty repositories", "noted_repositories": "isolated repositories with notes",
          "empty_accounts": "isolated empty accounts", "noted_accounts": "isolated accounts with notes", "purges": "pending purges", "retirements": "pending retirements"}
CARRIES = r"the backup carries (\d+) scoped note record\(s\), (\d+) repository note scope\(s\), and (\d+) account note scope\(s\)"
ISOLATES = "ok   the restored copy preserves the note records and isolates their scopes"
# A word that has to be in the one line of a refusal. A wrong call has no reason of its own: the program answers it
# with its usage text. That text names every command and flag, so it must never pass as one of the other reasons.
WRONG_CALL = "usage: iris admin"
WHY = {"marker": r"start|marker", "running": r"open|running|in use", "stream": r"stream", "day": r"day", "no value": None, "other value": r"reviewed|preview|changed",
       "not reconciled": r"reconcile|recovery", "no recovery": r"recovery", "holds notes": r"notes|handoffs|proven", "bulk": None}

NOTE_TABLES = ("NotePolicy", "NoteCountLimit", "NoteStream", "RepositoryNoteScope", "AccountNoteScope", "ScopedNote", "NoteRevision", "NoteDeletion")
ACCESS_TABLES = ("ConsoleAccount", "ConsoleRepositoryAccess", "HostToken", "ConnectorClient", "ConnectorGrant")

options = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
options.add_argument("--old", required=True)
options.add_argument("--new", required=True)
options.add_argument("--source", required=True)
options.add_argument("--out", required=True, type=Path)
options.add_argument("--old-schema", type=int, default=54)
options.add_argument("--new-schema", type=int, default=55)
options.add_argument("--python-image", default="python:3.14-slim")
options.add_argument("--base-image", default="alpine:latest", help="runs a HUB that is a binary")
options.add_argument("--cpus", default=".25")
options.add_argument("--memory", default="768m")
options.add_argument("--window", help="only between these local times")
options.add_argument("--start-load", type=float, default=8)
options.add_argument("--stop-load", type=float, default=10)
args = options.parse_args()

os.umask(0o077)
out = args.out.resolve()
out.mkdir(mode=0o700)
run_id = secrets.token_hex(4)
container = "iris-rehearsal-" + run_id
user = f"{os.getuid()}:{os.getgid()}"
person = {"username": "rehearsal-" + run_id, "password": secrets.token_urlsafe(34), "host": "rehearsal-" + run_id,
          "member": "member-" + run_id, "member_password": secrets.token_urlsafe(34)}
stages, kept_files, began = [], {}, time.monotonic()


class Stop(Exception):
    pass


def report(stage, **facts):
    line = {"stage": stage, "at_s": round(time.monotonic() - began, 1), **facts}
    stages.append(line)
    print(json.dumps(line), flush=True)


def run(command, *, stdin=None, timeout=420):
    done = subprocess.run(command, input=stdin, text=True, capture_output=True, timeout=timeout)
    if done.returncode:
        with (out / "error.log").open("a") as log:
            log.write(" ".join(command[:4]) + "\n" + done.stdout + done.stderr + "\n")
        raise Stop(f"{command[0]} {command[1]} ended with {done.returncode}, see the private error.log")
    return done.stdout.strip()


# Files. Each database here is one whole file whenever something copies or hashes it.

@contextmanager
def database(path, mode="ro"):
    db = sqlite3.connect(f"{path.as_uri()}?mode={mode}", uri=True, timeout=30)
    try:
        with db:
            yield db
    finally:
        db.close()


def sha256(path):
    for beside in ("-wal", "-journal"):
        part = path.with_name(path.name + beside)
        if part.exists() and part.stat().st_size:
            raise Stop(f"{path.name} isn't one whole file, {part.name} has data beside it")
    with open(path, "rb") as file:
        return hashlib.file_digest(file, "sha256").hexdigest()


def copy(source, target):
    before = sha256(source)
    shutil.copyfile(source, target)
    if sha256(target) != before or sha256(source) != before:
        raise Stop(f"{source.name} changed while it was copied")
    return before


def stream_of(path):
    with database(path) as db:
        return db.execute("SELECT stream_id FROM Meta WHERE id=1").fetchone()[0]


def custody(what, path):
    """Writes down a file when it is made, as the operator does outside the hub. It must not change any more."""
    kept_files[path] = sha256(path)
    with (out / "custody.jsonl").open("a") as record:
        record.write(json.dumps({"what": what, "file": path.name, "sha256": kept_files[path], "stream": stream_of(path), "at": time.strftime("%FT%TZ", time.gmtime())}) + "\n")


def moved(what, old, new):
    """Writes down the stream that a restored database got with its first start."""
    if old == new:
        raise Stop(f"{what}: the restore kept the stream")
    with (out / "custody.jsonl").open("a") as record:
        record.write(json.dumps({"what": what, "from_stream": old, "stream": new, "at": time.strftime("%FT%TZ", time.gmtime())}) + "\n")


def unchanged_files():
    for path, digest in kept_files.items():
        if sha256(path) != digest:
            raise Stop(f"{path.name} changed")


def contents(made, tables=NOTE_TABLES + ACCESS_TABLES):
    """A digest of everything about notes and access in a stopped database."""
    found = hashlib.sha256()
    with database(made / "iris.db") as db:
        for table in tables:
            for row in sorted(map(repr, db.execute("SELECT * FROM " + table))):
                found.update((table + row).encode())
    return found.hexdigest()


def generations(made):
    with database(made / "iris.db") as db:
        return dict(db.execute("SELECT repository_id,generation FROM RepositoryNoteScope UNION ALL SELECT account_id,generation FROM AccountNoteScope"))


def all_new(what, before, after):
    """Every scope that was there before has another creation generation, so no client can create on what it saw."""
    same_ones = [scope for scope in before if after.get(scope) == before[scope]]
    if not before or same_ones:
        raise Stop(f"{what}: {len(same_ones)} of {len(before)} scopes kept their generation")
    return len(before)


def edit(made, query, *values):
    """Changes a stopped scratch copy directly."""
    with database(made / "iris.db", "rw") as db:
        db.execute(query, values)


def folder(name, source=None, keys=None):
    made = out / name
    made.mkdir(mode=0o700)
    if source:
        copy(source, made / "iris.db")
    if keys:
        for path in keys.iterdir():
            if path.is_file() and ".db" not in path.name:
                shutil.copyfile(path, made / path.name)
    else:
        (made / "owner.token").write_text(secrets.token_hex(32) + "\n")
    return made


# Programs.

def limits(made):
    return ["--label", f"{LABEL}={run_id}", "--network", "none", "--cpus", args.cpus, "--cpu-shares", "2", "--memory", args.memory,
            "--pids-limit", "96", "--user", user, "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--env", "GOMAXPROCS=2",
            "--mount", f"type=bind,source={made},destination=/scratch"]


def program(hub):
    """The end of a docker command that runs the hub's program."""
    if "@sha256:" in hub:
        return [hub]
    return ["--mount", f"type=bind,source={Path(hub).resolve(strict=True)},destination=/iris,readonly", "--entrypoint", "/iris", args.base_image]


def admin(hub, made, *command):
    """An offline command on a copy. Returns what it prints, and stops on a fail line."""
    text = run(["docker", "run", "--rm", *limits(made), *program(hub), "admin", *command])
    with (out / f"{made.name}-{command[0]}.log").open("a") as log:
        log.write(text + "\n")
    if re.search(r"^fail\b", text, re.I | re.M):
        raise Stop(f"{command[0]} found a fault, see {made.name}-{command[0]}.log")
    return text


def expect_refusal(why, command, done, log):
    """Every refusal ends with 1 and says why in one line, except that a wrong call gets the usage text."""
    wrong_call = WRONG_CALL in done.stderr
    told = wrong_call if WHY[why] is None else not wrong_call and re.search(WHY[why], done.stderr, re.I)
    if done.returncode != 1 or not told:
        raise Stop(f"{command[0]}, {why}: exit {done.returncode}, or the refusal gives another reason, see {log}")


def refused(why, made, *command, running=False):
    """A notes command that has to refuse for the right reason, and to leave notes, access and files as they are."""
    before = None if running else contents(made)
    done = subprocess.run(["docker", "run", "--rm", *limits(made), *program(args.new), "admin", "notes", *command], text=True, capture_output=True, timeout=420)
    with (out / f"{made.name}-refused.log").open("a") as log:
        log.write(f"== {why}: {' '.join(command)}\nexit {done.returncode}\n{done.stdout}{done.stderr}\n")
    expect_refusal(why, command, done, made.name + "-refused.log")
    if before and contents(made) != before:
        raise Stop(f"{command[0]}, {why}: it refused and changed the copy")
    unchanged_files()


def agrees(what, text, names, facts):
    """Compares `name: value` lines with what the database says."""
    shown = {name.strip().lower(): value.strip() for name, _, value in (line.partition(":") for line in text.splitlines()) if value.strip()}
    missing = [names[fact] for fact in facts if names[fact] not in shown]
    if missing:
        raise Stop(f"{what}: no line for {missing}. The output has {sorted(shown)}")
    wrong = {names[fact]: (shown[names[fact]], value) for fact, value in facts.items() if shown[names[fact]] != str(value)}
    if wrong:
        raise Stop(f"{what}: (shown, wanted) {wrong}")


def restore_check(hub, made, name, *flags):
    scratch = "check-" + Path(name).stem
    (made / scratch).mkdir()
    text = admin(hub, made, "restore-check", *flags, "/scratch/" + name, "/scratch/" + scratch)
    shutil.rmtree(made / scratch)
    return text


def check_file(made, name):
    """restore-check has to count the notes and scopes of the backup and to find them isolated after the start of its copy."""
    with database(made / name) as db:
        facts = db.execute("SELECT (SELECT count(*) FROM ScopedNote),(SELECT count(*) FROM RepositoryNoteScope),(SELECT count(*) FROM AccountNoteScope)").fetchone()
    shown = restore_check(args.new, made, name)
    carries = re.search(CARRIES, shown)
    if not carries or tuple(map(int, carries.groups())) != tuple(facts) or ISOLATES not in shown:
        raise Stop(f"restore-check of {name}: it shows {carries and carries.groups()}, the database has {tuple(facts)}, or the copy wasn't isolated")
    report("restore check of " + name, notes=facts[0], repository_scopes=facts[1], account_scopes=facts[2])


def probe(made, operation, **more):
    body = {"op": operation, "owner": (made / "owner.token").read_text().strip(), **person, **more}
    return json.loads(run(["docker", "run", "--rm", "-i", "--label", f"{LABEL}={run_id}", "--network", f"container:{container}", "--user", user,
                           "--cpus", ".10", "--cpu-shares", "2", "--memory", "128m", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
                           args.python_image, "python", "-I", "-c", PROBE], stdin=json.dumps(body), timeout=240))


def start(hub, made, stage, *flags):
    check_time()
    check_load(args.start_load)
    begin = time.monotonic()
    run(["docker", "run", "-d", "--name", container, "--no-healthcheck", *limits(made), *program(hub), "serve", "--listen", "127.0.0.1:17878",
         "--db", "/scratch/iris.db", "--token-file", "/scratch/owner.token", "--console-key-file", "/scratch/console.key", "--require-host-tokens", *flags], timeout=60)
    status = probe(made, "ready")
    global ready_at
    ready_at = time.time()
    report(stage, ready_s=round(time.monotonic() - begin, 1), version=status["version"].split(" ")[0], flags=list(flags))
    return status["stream"]


def stop(stage, made):
    run(["docker", "stop", "-t", "90", container], timeout=110)
    ended = run(["docker", "inspect", "--format", "{{.State.ExitCode}}", container])
    logs = subprocess.run(["docker", "logs", container], capture_output=True, timeout=60)
    (out / f"{len(stages):02d}-{stage}.log").write_bytes(logs.stdout + logs.stderr)
    # The image declares a volume for /data. The hubs here use another folder, so it is empty, and -v takes it away too.
    run(["docker", "rm", "-v", container])
    if ended != "0":
        raise Stop(f"{stage}: the hub ended with {ended}")
    # Put the log back into the database, so that it is one whole file.
    with database(made / "iris.db", "rw") as db:
        if db.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()[0] != 0:
            raise Stop(f"{stage}: the write-ahead log stays")


def backup(target):
    """A backup of the running scratch hub, as the operator makes it."""
    run(["docker", "exec", container, "/iris", "admin", "backup", "/scratch/iris.db", "/scratch/" + target])


def operator(*command, why=None):
    """A notes command of the operator on the running scratch hub. Given why, it has to refuse for that reason."""
    done = subprocess.run(["docker", "exec", "--env", "IRIS_HUB_URL=http://127.0.0.1:17878", container, "/iris", "admin",
                           "--owner-token-file", "/scratch/owner.token", "notes", *command], text=True, capture_output=True, timeout=60)
    with (out / "operator.log").open("a") as log:
        log.write(f"== {len(stages)} {' '.join(command)}\nexit {done.returncode}\n{done.stdout}{done.stderr}\n")
    if why:
        expect_refusal(why, command, done, "operator.log")
    elif done.returncode:
        raise Stop(f"notes {command[0]} ended with {done.returncode}, see operator.log")
    return done.stdout


def evidence(stage, made, schema):
    """Counts of the stopped database. Names and texts stay in it."""
    with database(made / "iris.db") as db:
        one = lambda query: db.execute(query).fetchone()[0]
        got = one("PRAGMA user_version")
        if got != schema or one("PRAGMA quick_check") != "ok" or db.execute("PRAGMA foreign_key_check").fetchone():
            raise Stop(f"{stage}: schema {got}, want {schema}, or the database is damaged")
        facts = {"schema": got, "bytes": (made / "iris.db").stat().st_size, "events": one("SELECT count(*) FROM Event"),
                 "repositories": one("SELECT count(*) FROM Repository"), "deliveries": one("SELECT count(*) FROM Delivery")}
        if schema >= 55:
            closed = "SELECT count(*) FROM {0}NoteScope s WHERE isolated=1 AND {2} EXISTS(SELECT 1 FROM ScopedNote WHERE {1}_id=s.{1}_id)"
            pending = "SELECT (SELECT count(*) FROM RepositoryNoteScope WHERE pending='{0}')+(SELECT count(*) FROM AccountNoteScope WHERE pending='{0}')"
            facts |= {"notes": one("SELECT count(*) FROM ScopedNote"), "versions": one("SELECT count(*) FROM NoteRevision"), "deletions": one("SELECT count(*) FROM NoteDeletion"),
                      "day": one("SELECT strftime('%Y-%m-%d',committed_day_ms/1000,'unixepoch') FROM NotePolicy"), "days": one("SELECT age_days FROM NotePolicy"),
                      "versions_kept": one("SELECT recent_limit FROM NotePolicy"), "recovery_pending": one("SELECT recovery_pending FROM NotePolicy"),
                      "sweep_pending": one("SELECT count_pending FROM NotePolicy"), "lower_limits": one("SELECT count(*) FROM NoteCountLimit"),
                      "empty_repositories": one(closed.format("Repository", "repository", "NOT")), "noted_repositories": one(closed.format("Repository", "repository", "")),
                      "empty_accounts": one(closed.format("Account", "account", "NOT")), "noted_accounts": one(closed.format("Account", "account", "")),
                      "purges": one(pending.format("purge")), "retirements": one(pending.format("retire"))}
    report(stage, **facts)
    return facts


def check_status(what, text, stream, facts):
    """Compares what `notes status` printed on the running hub with the database after its stop."""
    today = time.strftime("%Y-%m-%d", time.gmtime())
    agrees(what, text, STATUS, {"stream": stream, "today": today, "observed": today, **{fact: facts[fact] for fact in STATUS if fact in facts}})


def wants(what, facts, **wanted):
    wrong = {key: (facts[key], value) for key, value in wanted.items() if facts[key] != value}
    if wrong:
        raise Stop(f"{what}: (found, wanted) {wrong}")


def same(what, before, after, *keys):
    wants(what, after, **{key: before[key] for key in keys})


# The computer that serves people comes first.

def check_time():
    if args.window:
        now, (first, last) = time.strftime("%H:%M"), args.window.split("-")
        if not (first <= now < last if first < last else now >= first or now < last):
            raise Stop(f"{now} is outside {args.window}")


def check_load(limit):
    if os.getloadavg()[0] >= limit:
        raise Stop(f"the load is {os.getloadavg()[0]}, the limit {limit}")


def guard(ended):
    """Ends the rehearsal when the computer gets busy or the agreed time is over."""
    while not ended.wait(2):
        try:
            check_time()
            check_load(args.stop_load)
        except Stop as reason:
            print(json.dumps({"stage": "stopped", "reason": str(reason)}), flush=True)
            os.kill(os.getpid(), signal.SIGTERM)
            return


# The recovery.

def preview(made, command):
    """Runs a recovery command that changes nothing. Returns the value that the change has to name, and the output."""
    before = contents(made)
    text = admin(args.new, made, "notes", *command)
    values = set(re.findall(r"reviewed\b[^0-9a-f\n]*([0-9a-f]{64})\b", text, re.I))
    if contents(made) != before:
        raise Stop(f"the preview of {command[0]} changed the copy")
    if len(values) != 1:
        raise Stop(f"the preview of {command[0]} shows {len(values)} values to repeat")
    return values.pop(), text


def change(made, flag, command, value):
    """Makes the change that a preview showed, after trying it without the value and with another one."""
    refused("no value", made, *command, flag)
    refused("other value", made, *command, flag, "--reviewed", "0" * 64)
    admin(args.new, made, "notes", *command, flag, "--reviewed", value)
    unchanged_files()


def restore(name, source):
    """A copy restored from source, marked as an operator does it."""
    made = folder(name, source)
    admin(args.new, made, "mark-restored", "--require-host-tokens", "/scratch/iris.db")
    return made


def review(made, days, versions, closed, stale=()):
    """Installs reviewed limits without a last state and opens what is empty, on the stopped database.

    closed has the counts of what must stay closed. stale has (command, flag, value) of an earlier restore.
    Returns its own, for the next restore.
    """
    limits_, opening = ["reconcile", "/scratch/iris.db", "--no-final", "--days", str(days), "--versions", str(versions)], ["reopen", "/scratch/iris.db", "--all"]
    for command, flag, value in stale:
        refused("not reconciled" if command[0] == "reopen" else "other value", made, *command, flag, "--reviewed", value)
    refused("not reconciled", made, *opening, "--access-reviewed", "--reviewed", "0" * 64)
    with database(made / "iris.db") as db:
        held = dict(db.execute("SELECT repository_id,generation FROM RepositoryNoteScope s WHERE EXISTS(SELECT 1 FROM ScopedNote WHERE repository_id=s.repository_id)"))
        notes = db.execute("SELECT count(*) FROM ScopedNote").fetchone()[0]
    first = preview(made, limits_)[0]
    change(made, "--apply", limits_, first)
    facts = evidence("reviewed limits, " + made.name, made, args.new_schema)
    wants("after the reviewed limits", facts, recovery_pending=0, days=days, versions_kept=versions, notes=notes, **closed)
    if facts["empty_repositories"] == 0:
        raise Stop("the reviewed limits opened a scope")
    for command, flag, value in stale:
        refused("no recovery" if command[0] == "reconcile" else "other value", made, *command, flag, "--reviewed", value)
    # The review without a last state ends a recovery once. It can't replace the policy of a hub that works.
    refused("no recovery", made, "reconcile", "/scratch/iris.db", "--no-final", "--days", "30", "--versions", "100", "--apply", "--reviewed", first)
    refused("bulk", made, *opening, "--discard", "--access-reviewed", "--reviewed", "0" * 64)
    # A right that changes after the preview makes its value useless, until the right is as before.
    second, _ = preview(made, opening)
    edit(made, "UPDATE ConsoleAccount SET role='member' WHERE username=?", person["username"])
    refused("other value", made, *opening, "--access-reviewed", "--reviewed", second)
    edit(made, "UPDATE ConsoleAccount SET role='operator' WHERE username=?", person["username"])
    if preview(made, opening)[0] != second:
        raise Stop("the same state has another value")
    before = generations(made)
    change(made, "--access-reviewed", opening, second)
    wants("after the empty scopes opened", evidence("empty scopes open, " + made.name, made, args.new_schema), notes=notes, empty_repositories=0, empty_accounts=0, **closed)
    after = generations(made)
    if any(after[scope] != generation for scope, generation in held.items()) or all(after[scope] == before[scope] for scope in before):
        raise Stop("opening the empty scopes touched one with notes, or renewed no generation")
    return [(limits_, "--apply", first), (opening, "--access-reviewed", second)]


def rehearse():
    left = 86400 - time.time() % 86400
    if left < 3600:
        raise Stop(f"midnight UTC is {left / 60:.0f} minutes away, and the days that are compared here would change")
    versions = {hub: run(["docker", "run", "--rm", "--network", "none", *program(hub), "version"], timeout=60) for hub in (args.old, args.new)}
    report("programs", old=versions[args.old], new=versions[args.new])

    # The copy with the old hub. Marking it first means that no credential of the real hub works here.
    if args.source == "new":
        active = folder("active")
    else:
        report("source", sha256=sha256(Path(args.source).resolve(strict=True)))
        active = folder("active", Path(args.source).resolve(strict=True))
        admin(args.old, active, "mark-restored", "--require-host-tokens", "/scratch/iris.db")
    start(args.old, active, "old, first start")
    probe(active, "create-operator")
    probe(active, "activate")
    stop("old-first-start", active)
    stream = start(args.old, active, "old, signed in")
    token = probe(active, "enroll")["token"]
    probe(active, "create-member")
    before = probe(active, "smoke", token=token, suffix="before")
    backup("marked-old.db")
    stop("old-signed-in", active)
    evidence("old schema", active, args.old_schema)
    custody("marked backup before the upgrade", active / "marked-old.db")
    plain = folder("way-back", active / "iris.db", active)
    custody("plain copy before the upgrade", active / "iris.db")
    del kept_files[active / "iris.db"]  # The upgrade goes on in this file. The copy is in way-back.

    # The upgrade, without and with notes.
    if start(args.new, active, "new, notes off") != stream:
        raise Stop("the upgrade changed the stream")
    upgraded = probe(active, "smoke", token=token, suffix="upgraded")
    same("after the upgrade", before, upgraded, "accounts", "access")
    probe(active, "notes-off", token=token, suffix="off")
    shown = operator("status")
    stop("new-notes-off", active)
    check_status("new, notes off", shown, stream, evidence("new schema", active, args.new_schema))
    start(args.new, active, "new, notes on", "--notes")
    written = probe(active, "notes", token=token, suffix="notes")
    scopes = {key: written[key] for key in ("repository_id", "purged", "ended", "empty")}
    first = probe(active, "state", token=token, **scopes)
    backup("marked-new.db")
    stop("new-notes-on", active)
    marked_new = active / "marked-new.db"
    custody("the backup that is restored", marked_new)
    base = evidence("with notes", active, args.new_schema)

    # What the backup doesn't know: a lower limit, changes, a deletion without an answer, a purge and the end of a project.
    start(args.new, active, "new, lower limit", "--notes", "--notes-versions", "2")
    again = probe(active, "state", token=token, **scopes)
    same("after a restart", first, again, "stream", "digest", "handoffs", "preferences", "sharing")
    later = probe(active, "after-backup", token=token, **scopes)
    latest = probe(active, "state", token=token, **scopes)
    probe(active, "end-scopes", token=token, ready_at=ready_at, **scopes)
    stop("new-lower-limit", active)
    wants("the last state", evidence("last state", active, args.new_schema), versions_kept=2, lower_limits=1, purges=1, retirements=1, notes=base["notes"], deletions=4)
    copy(active / "iris.db", out / "last-state.db")

    # The hub goes on with the two drains after a restart, also with notes off.
    start(args.new, active, "new, notes off again")
    probe(active, "drained", token=token, **scopes)
    probe(active, "notes-off", token=token, suffix="off-again", note_id=later["kept"])
    stop("new-notes-off-again", active)
    wants("after the drains", evidence("drained", active, args.new_schema), purges=0, retirements=0, sweep_pending=0, notes=4, deletions=5)

    # The restore. Old credentials are refused, and no note can be read.
    restored = restore("restored", marked_new)
    report("restore check", ok=len(re.findall(r"^ok\b", restore_check(args.new, restored, "iris.db", "--require-host-tokens"), re.M)))
    check_file(restored, "iris.db")
    limits_ = ["reconcile", "/scratch/iris.db", "--no-final", "--days", "20", "--versions", "50"]
    refused("marker", restored, *limits_)
    old_generations = generations(restored)
    candidate = start(args.new, restored, "restored, first start", "--notes")
    moved("the private candidate after its first start", stream, candidate)
    probe(restored, "old-credentials-refused", token=token, cookie=before["cookie"])
    probe(restored, "activate")
    stop("restored-first-start", restored)
    report("generations, first start", renewed=all_new("the first start on a restored copy", old_generations, generations(restored)))
    start(args.new, restored, "restored, signed in", "--notes")
    probe(restored, "old-credentials-refused", token=token, cookie=before["cookie"])
    fresh = probe(restored, "enroll")["token"]
    probe(restored, "isolated", token=fresh, suffix="restored", note_id=later["kept"], **scopes)
    refused("running", restored, *limits_, running=True)
    shown = operator("status")
    stop("restored-signed-in", restored)
    facts = evidence("restored", restored, args.new_schema)
    check_status("isolated", shown, candidate, facts)
    closed = {"noted_repositories": 3, "noted_accounts": 1}
    wants("everything is closed", facts, recovery_pending=1, notes=base["notes"], deletions=0, **closed)
    if facts["empty_repositories"] == 0 or facts["empty_accounts"] == 0:
        raise Stop("an empty scope is open after the restore")

    # An old hub starts on a marked copy before the new one does. It uses up the marker, so the notes must still close.
    between = folder("old-hub-between", marked_new)
    admin(args.old, between, "mark-restored", "--require-host-tokens", "/scratch/iris.db")
    start(args.old, between, "old hub on a marked copy")
    stop("old-hub-between", between)
    start(args.new, between, "new hub after it", "--notes")
    probe(between, "activate")
    stop("new-after-old", between)
    wants("after an old hub used the marker", evidence("after an old hub", between, args.new_schema), recovery_pending=1, notes=base["notes"], **closed)

    # Reviewed limits open what is empty. A project that holds notes stays closed, until the operator gives up its notes.
    values = review(restored, 20, 50, closed)
    command = ["reopen", "/scratch/iris.db", "--repository", written["repository_id"]]
    refused("holds notes", restored, *command, "--access-reviewed", "--reviewed", "0" * 64)
    command.append("--discard")
    change(restored, "--access-reviewed", command, preview(restored, command)[0])
    wants("one project given up", evidence("one project given up", restored, args.new_schema), noted_repositories=2, noted_accounts=1, notes=base["notes"] - 4, deletions=4)
    start(args.new, restored, "after the review", "--notes")
    report("after the review", **probe(restored, "discarded", token=fresh, suffix="reviewed", old_stream=stream, **scopes))
    shown = operator("status")
    backup("second.db")
    stop("after-the-review", restored)
    facts = evidence("after the review", restored, args.new_schema)
    check_status("after the review", shown, candidate, facts)
    wants("the work after the review", facts, sweep_pending=0, lower_limits=1, notes=base["notes"] - 2)
    second = restored / "second.db"
    custody("the second marked backup, of the reviewed candidate", second)

    # The second restore, from the private candidate to the target. It closes everything again, also what was open in the
    # candidate, and the values of the first review mean nothing any more.
    target = restore("target", second)
    old_generations = generations(target)
    moved("the target after its first start", candidate, start(args.new, target, "target, first start", "--notes"))
    probe(target, "activate")
    stop("target-first-start", target)
    all_new("the second restore", old_generations, generations(target))
    closed = {"noted_repositories": 3, "noted_accounts": 2}
    wants("the second restore", evidence("target", target, args.new_schema), recovery_pending=1, notes=base["notes"] - 2, **closed)
    review(target, 30, 100, closed, values)
    start(args.new, target, "target, after the review", "--notes")
    fresh = probe(target, "enroll")["token"]
    report("target, after the review", **probe(target, "closed-again", token=fresh, suffix="target", **scopes))
    stop("target-after-the-review", target)
    facts = evidence("target, after the review", target, args.new_schema)
    wants("the lower limit of the candidate", facts, lower_limits=1, versions_kept=100, notes=base["notes"] - 2, **closed)

    # The other way to empty a closed project is a purge in the console while the hub runs. It opens that project only.
    start(args.new, target, "target, purge of a closed project", "--notes")
    report("purge of a closed project", **probe(target, "purge-closed", token=fresh, suffix="emptied", old_stream=stream, **scopes))
    stop("target-purge", target)
    wants("after the purge of a closed project", evidence("after the purge of a closed project", target, args.new_schema), purges=0, recovery_pending=0,
          notes=base["notes"] - 3, deletions=facts["deletions"] + 2, **{**closed, "noted_repositories": 2})

    # An old hub for an hour on the same database: nothing is closed, and sharing waits for the operator.
    hour = folder("old-hub-for-an-hour", out / "last-state.db", active)
    start(args.old, hour, "old hub on the same database")
    stop("old-hub-for-an-hour", hour)
    start(args.new, hour, "new hub again", "--notes")
    returned = probe(hour, "state", token=token, **scopes)
    same("after an hour with the old hub", latest, returned, "stream", "digest", "handoffs", "preferences")
    wants("sharing after an old hub", returned, sharing="off", sharing_review=True)
    stop("new-hub-again", hour)
    wants("after an hour with the old hub", evidence("after an hour with the old hub", hour, args.new_schema), empty_repositories=0, noted_repositories=0, empty_accounts=0, noted_accounts=0)

    # The clock is right again after forty wrong days, or the hub was off for so long. Cleaning waits for the operator.
    jump = folder("clock-jump", out / "last-state.db", active)
    edit(jump, "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-40*86400000,age_cutoff_ms=age_cutoff_ms-40*86400000")
    start(args.new, jump, "after a clock jump", "--notes", "--notes-versions", "2")
    probe(jump, "paused", token=token, suffix="paused", **scopes)
    shown = operator("status")
    with database(jump / "iris.db") as db:
        recorded = db.execute("SELECT strftime('%Y-%m-%d',committed_day_ms/1000,'unixepoch') FROM NotePolicy").fetchone()[0]
    days = {"recorded": recorded, "today": time.strftime("%Y-%m-%d", time.gmtime())}
    agrees("status after a clock jump", shown, STATUS, {"stream": stream, "day": days["recorded"], "today": days["today"], "observed": days["today"], "enabled": 1})
    operator("confirm-day", "--stream", "another", "--previous-day", days["recorded"], "--day", days["today"], why="stream")
    operator("confirm-day", "--stream", stream, "--previous-day", days["today"], "--day", days["today"], why="day")
    probe(jump, "paused", token=token, suffix="still-paused", **scopes)
    operator("confirm-day", "--stream", stream, "--previous-day", days["recorded"], "--day", days["today"])
    same("after the day was confirmed", latest, probe(jump, "state", token=token, **scopes), "stream", "digest", "handoffs", "preferences", "sharing")
    operator("confirm-day", "--stream", stream, "--previous-day", days["recorded"], "--day", days["today"], why="day")
    stop("after-a-clock-jump", jump)
    wants("after the day was confirmed", evidence("after a clock jump", jump, args.new_schema), day=days["today"], versions_kept=2)

    # The quick way back: the plain copy from before the upgrade, with every credential still valid.
    if start(args.old, plain, "way back, plain copy") != stream:
        raise Stop("the way back changed the stream")
    returned = probe(plain, "smoke", token=token, suffix="back")
    same("after the way back", before, returned, "accounts", "access")
    probe(plain, "no-notes-route", token=token, suffix="no-route")
    stop("way-back", plain)
    evidence("way back", plain, args.old_schema)

    # The supported way back: the marked backup, checked and restored with the old program. New credentials, new stream.
    supported = folder("way-back-marked", active / "marked-old.db")
    admin(args.old, supported, "mark-restored", "--require-host-tokens", "/scratch/iris.db")
    for hub, name in ((args.old, "old"), (args.new, "new")):
        report(f"restore check of the old backup with the {name} program", ok=len(re.findall(r"^ok\b", restore_check(hub, supported, "iris.db", "--require-host-tokens"), re.M)))
    moved("the way back after its first start", stream, start(args.old, supported, "way back, marked backup"))
    probe(supported, "old-credentials-refused", token=token, cookie=before["cookie"])
    probe(supported, "activate")
    stop("way-back-marked-first-start", supported)
    start(args.old, supported, "way back, signed in")
    fresh = probe(supported, "enroll")["token"]
    returned = probe(supported, "smoke", token=fresh, suffix="supported")
    same("after the supported way back", before, returned, "accounts", "access")
    stop("way-back-marked", supported)
    evidence("way back, marked backup", supported, args.old_schema)
    unchanged_files()


ended = threading.Event()
signal.signal(signal.SIGTERM, lambda *_: (_ for _ in ()).throw(Stop("stopped from outside")))
threading.Thread(target=guard, args=(ended,), daemon=True).start()
result = "FAILED"
try:
    rehearse()
    result = "PASSED"
except (Stop, AssertionError, subprocess.TimeoutExpired, sqlite3.Error, OSError, ValueError, KeyError) as problem:
    report("problem", kind=type(problem).__name__, text=str(problem)[:600])
finally:
    ended.set()
    left = subprocess.run(["docker", "ps", "-aq", "--filter", f"label={LABEL}={run_id}"], capture_output=True, text=True, timeout=30).stdout.split()
    if left:
        logs = subprocess.run(["docker", "logs", container], capture_output=True, timeout=60)
        (out / "interrupted.log").write_bytes(logs.stdout + logs.stderr)
        subprocess.run(["docker", "rm", "-f", "-v", *left], capture_output=True, timeout=60)
    (out / "result.json").write_text(json.dumps({"result": result, "old": args.old, "new": args.new, "stages": stages,
                                                 "at": time.strftime("%FT%TZ", time.gmtime())}, indent=1) + "\n")
    print(json.dumps({"result": result, "receipt": str(out / "result.json")}), flush=True)
sys.exit(result != "PASSED")
