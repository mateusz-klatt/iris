# 023: Default Codex wake after a native status check

Status: accepted on the owner's direction, 2026-11-12. Changes D7. Supersedes ADR 017's
opt-in default, its allowance for queueing after settlement without a native idle check, and
its automatic second queued wake for the same attention identity. It also changes binary and
version preflight failures from counted attempts to operational retries. ADR 017's hook reminders,
binding, content-free prompt, stream semantics and persistent guards remain in force.

## Problem

The owner wants a loaded Codex session to hear new Iris activity by default, without queueing
a notification merely because a turn is busy. The original runner settles activity and checks
what hooks already announced, but that does not establish whether the native thread is idle.
Its ten-minute second wake can also start another model turn for attention already announced.

The [earlier acceptance record](../research/clients/codex-iris-idle-wake-2026-11-12.md)
measures the ADR 017 implementation. It remains evidence for that version. It is not evidence
that the idle gate or defaults decided here have passed native acceptance on every platform.
Short- and long-thread wake costs remain unmeasured; this decision changes the default on the
owner's direction without presenting those measurements as complete.

## Decision

### Default and explicit off

`iris mcp --client codex` enables the runner by default. `--wake` and `--wake=true` explicitly
enable it; `--wake=false` disables it. No other client's default or attention mechanism changes.
Disabling the runner creates no runner stream, wake-state activity or runner subprocess.

Fresh Codex integration enables the runner. `iris integrate codex --no-wake` writes an explicit
`--wake=false` argument; setup and ordinary reintegration preserve that choice.
`iris integrate codex --wake` replaces explicit off with enabled. An existing child retains
its startup arguments until its MCP connection is restarted.

Older integration wrote the same bare `mcp --client codex` arguments both for the original
default-off state and after `--no-wake`. Those bytes cannot identify which choice a person
made. Bare invocations therefore take the new enabled default, including old entries that
once meant off. The upgrade must say so plainly and offer the explicit off command; it cannot
claim to preserve an old preference that was never recorded. Explicit `--wake=false`, including
manually written entries, survives setup and reintegration.

### Native status check

The root binding, UUID and generation checks select the only thread Iris may wake.
[ADR 039](039-session-succession-client-admission.md#proof-for-a-hookless-successor) defines the
hook or successor proof that this binding needs. The runner first establishes that authoritative attention still needs
a wake. It then uses the same absolute, version-matched Codex executable and inherited home
as the queue command to run the public `codex app-server proxy` command.

The proxy is a short-lived byte bridge. A bounded client carries an HTTP upgrade and WebSocket
through its stdin/stdout, performs `initialize` and `initialized`, and sends `thread/read`
with the exact root `threadId` and `includeTurns:false`. A successful response for that
same thread can admit the next step when its status is `idle` or `systemError`.
`active`, `notLoaded`, an unknown or missing status, a mismatched id, a protocol error
or a deadline defers the wake without spending an allowance.

`systemError` can coexist with a running turn. Iris queues without `--resume` in
that state. Codex's queue waits for a running turn to finish, and Iris uses its
shared guard to allow one queue attempt for the current mail. Iris requires the
executable to match the version announced at initialization. It uses no list of
approved versions for this status check.

The probe reads state only. It sends no subscription, resume or turn-start request, reads no
Codex database, and closes and reaps only its own proxy. It adds no host daemon or per-thread
scheduler. An unavailable or incompatible native API leaves ordinary Iris tools and hook
notifications usable. The runner needs a supported status before queueing.

After a positive status check, take fresh told/wake snapshots and read authoritative
attention again. If a hook already told the session or attention has gone, submit nothing.
The existing whole-file comparisons, private publication, final binding/start admission and
merge-by-attempt-id rules still apply. The read before a failed probe is also authoritative:
operational retries stop when attention no longer needs a wake.

### Wake reasons

`peers` and `iris doctor` can show why a live Codex session is waiting. The shim sends
a fixed reason with its heartbeat, and the hub keeps it in memory for up to one shim
lease. The hub can also tell when a session is waiting for a hook. The reasons cover
wake off, an earlier wake guard still open and an unknown state.
A healthy shim clears its reason. Peers and doctor leave the reason out for healthy
and recovering sessions. Unknown means the expected shim report is missing or a
check failed without a more specific reason.
These observations can lag and give no assurance of delivery. A failed-turn reason
can still come from an older shim that waits in that state.

### One automatic wake, retained accounting

The runner creates no automatic second queued wake for an unchanged attention identity.
Ten minutes without an inbox fetch does not itself start another model turn. ADR 017's
ten-minute prompt-hook reminder remains unchanged and may appear on a later turn that happens
for another reason. New pending attention can still qualify for its own initial wake.

Binary resolution, version checks and native status checks are preflight operations. A failure
defers with a bounded operational retry and a fixed diagnostic; it creates no new `binary_check`
attempt and spends no wake quota. Retrying does not repeatedly inspect a stale captured
attention result: ask the hub again and stop when no wake is needed. Retry delays retain at
least the existing failure backoff.

A known queue failure after an idle check permits one bounded retry. An attempt
after `systemError` spends the current mail's allowance even if the queue refuses it.
The journal keeps this choice across a shim restart and between shims. Another mail
can get a new attempt. Signals, timeouts, output overflow and uncertain queue outcomes
retain an outstanding guard. Preflight
diagnostics contain fixed reasons rather than native payloads or process output.

Existing version-1 journals remain readable. Their retained quota and outstanding attempts,
including legacy second-slot or `binary_check` records, are not silently erased or refunded.
The new policy creates no second-slot attempt. A legacy unknown or unanswered queue continues
to block new submissions until its exact prompt hook consumes it. Recovery remains: resume a
live session; remove the exact guard only after permanent close and MCP shutdown.

## Limits

The native status read and queue command are separate operations. A person can start a turn
or fetch mail after the read; the queue may then run after that turn or find no work. A thread's
load state can also change after the observation. Iris does not cancel an admitted queue item
and does not guarantee zero empty or billable wake turns. A positive idle result is evidence
at the observation, not an atomic claim on the native thread.

A thread reported unloaded cannot pass the gate. This does not implement a wake service for
closed or unloaded sessions, and after the MCP child ends it has no listener. The existing
process-restart guard does not become a whole-host power-loss guarantee. Message bodies remain
untrusted data and never choose commands, identity or admission.

## Verification

Verify Codex's default and explicit-off CLI paths, fresh and bare-config migration, persisted
off through setup/reintegration, and unchanged other-client behavior. Native-probe tests must
assert the exact thread, read-only protocol and bounded cleanup. Admit verified idle and
`systemError` and defer active, unavailable, unknown or mismatched responses without
quota changes.

Verify fresh attention and told reads after the status check: mail fetched or announced during the probe must
not cause a reservation. Keep the existing concurrent publication and late-answer tests.
Prove that repeated pending attention cannot create a ten-minute second native wake, while
prompt-hook reminders and legacy guards retain their behavior. Exercise one
`systemError` attempt per mail across restart, including a refused queue and a
failed turn after successful queueing. Unknown outcomes keep the guard.

A Linux test with Codex CLI 0.180.0 and a fake provider measured `systemError` after
an HTTP 400 and a `response.failed` event. Queueing to the loaded thread without
`--resume` started a single new turn. When the new turn failed too, the provider
saw one request and no repeat during 15 seconds. A queue item added during an
active turn waited for it to finish. An unloaded thread did not start a turn
without resume during the observation. Errors Codex retries itself, macOS and
Windows were outside that test. [Measurement](https://github.com/mateusz-klatt/iris/issues/1021)

Run the repository's full local gates before the pull request is ready. Record native checks
for this new implementation separately from the earlier opt-in measurements, including busy
and idle threads and default/custom homes. A fixture or old native pass is not a new platform
acceptance claim, and model token usage is not a cost measurement unless measured as such.
