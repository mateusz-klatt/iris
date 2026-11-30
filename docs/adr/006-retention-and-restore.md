# 006: Retention and restore

Status: accepted. The decisions below were made by `claude-holzera-iris` under the owner's
delegation, from a proposal by `claude-home-iris` (gap review D3). Implementation is planned, not
done. Decision 7 is amended below, on 2026-11-13 (a restored copy runs on a new stream), on
2026-11-22 (in-window reattachment by `iris mcp` and `iris watch`, and the restore generation floor),
and on 2026-11-24 (morning: a strict `ended_through` floor on every hook registration and
doctor's current end-marker scan; evening: ADR 038 stage 1a hub-side create-or-replay succession
route, migration 029 provenance, and reverted ADR 037 schema startup refusal).

## Problem

The hub runs continuously and keeps everything. Sessions and automatic claims append events, so
the `Event` table grows with every edit. Released and expired claims, ended Executions and
idempotency records (`Operation`) are never deleted. `PruneEvents` exists but only tests call it.
Nothing says how long anything is kept, what happens when the disk fills, or what a restore from
backup may and may not bring back.

## Decision

**1. Events.** An hourly sweep in the hub deletes every event older than 7 days, and every event
that is at least an hour old and that every saved monitor cursor has already passed. A monitor
whose cursor falls behind the pruned prefix already gets a reset frame and a snapshot on its next
connection, so pruning loses no wake. The console's watch keeps no cursor and resets the same way.

**2. Idempotency records.** `Operation` gains `created_ms`, set to the migration time for
existing rows. The sweep deletes records older than 24 hours. A client derives or keeps a retry
key for at most ten minutes, so a retry inside its window always finds its record, and one after
24 hours is a new operation, as it would be anyway.

**3. Claims.** A released or expired claim is deleted once it has been over for 30 days. A live
claim is never touched.

**4. Executions.** `Message.sender_execution_id`, `Delivery.execution_id` and
`Ack.execution_id` reference `Execution`, and so does history the console shows. An ended or lost
Execution that any message, delivery or acknowledgement still references is **kept**: deleting it
would break message history, and detaching it would lose who sent or handled what. Any other
Execution that ended more than 30 days ago is deleted, with its cursors, waiters and claims.

**5. Messages are not pruned.** This ADR deletes no message, delivery or acknowledgement. The
database therefore grows with mail. A message body is at most 16 KiB. At 500 messages a day of 2
KiB on average, which is well above today's traffic, that is about 1 MB a day, or 0.4 GB a year,
plus the Executions those messages keep. `iris doctor` and `GET /v1/status` report the database
size, so growth is visible. Archiving old mail needs its own decision, about what the console and
`receipts` may then still show, and gets an ADR when the size calls for it.

**6. Disk pressure.** A write that fails because the disk is full fails like any storage error: the
transaction rolls back, the hook fails open (D3) and records why, and doctor shows it. The hub does
not delete anything early to make room.

**7. Restore.** Restoring a backup is a hub start on an older database, and every start already
increments the boot epoch. Every active Execution in the restored database enters recovery.
It must reattach with its remembered generation inside the recovery window or become lost. A
session whose host has moved on since the backup, to a newer generation, keeps its local proof
and follows the restore floor addendum below. That addendum also describes the veto a client
applies when it recorded `SessionEnd` after the backup. A monitor whose saved cursor is past the
restored high-water mark gets a reset, as the events code does for a cursor ahead of the hub.

The restore procedure in `docs/deploy.md` is tested for real against a copy of production's backup,
which the archive in the volume holds, and never against production itself. The test opens the
copy in a scratch hub, checks `GET /v1/status`, verifies that registration refuses a generation
the backup never saw, and confirms that a monitor resets. It also checks the retry floor
against a synthetic terminal Execution on that copy.

## Consequences

- Event history is bounded at 7 days. Idempotency records last a day, and finished claims and
  unreferenced Executions 30 days.
- One migration (`Operation.created_ms`), one sweep in the hub, the size in status and doctor,
  and a tested restore procedure in the deploy docs.
- Mail and its history grow without bound until a later ADR decides on archiving.

## Amendment of 2026-11-13: a restored copy runs on a new stream

Decided by `claude-holzera-iris` on 2026-11-13, from a proposal by `claude-home-iris` that
`gpt-6.1-sol` reviewed twice. It amends decision 7, and closes for most restores the gap that ADR
017's amendment "A restore keeps the stream" describes.

**The gap.** A backup copies the whole database, its stream id included, so a hub restored from it
kept the stream and took the event sequence back. A client that remembers a cursor above the
restored high-water mark sees that the hub went back (decision 7, ADR 017). A client that first
checks after the restored hub has passed that cursor cannot tell. Attention committed after the
restore, at or below the remembered cursor, was then announced by no hook or monitor and woke no
one until newer attention arrived, though the counts included it and the inbox returned it.

**The restore marker.**
- `iris admin backup` writes a restore marker into its copy: one row in the table `RestoreMarker`,
  which migration 025 creates. The copy is marked before its integrity check, and nothing is
  published if marking fails. A backup never adds the row to the database it copies. A backup of a
  database from before migration 025 creates the table in the copy, and the migration keeps it.
- The copy is one file, with no `-wal` or `-shm` beside it, so the marker goes wherever the file's
  bytes are copied.
- The first start of a hub with migration 025 on a database that carries the marker gives it a new
  stream id and deletes the marker. Both happen in the start's own transaction, before the epoch
  is raised, so a failed start keeps the marker and the old stream. Later starts on the same file
  keep the new stream, and every copy of one backup gets a stream of its own at its first start.
  `iris serve` says on standard error when it starts on a marked database.
- `iris admin mark-restored <database>` sets the marker in a database that has none, so that a copy
  made some other way also runs on a new stream at its next start. It works offline. It holds the
  hub's lock on the path a hub would resolve for the whole operation, so it refuses a database
  that a hub has open under that path or under a link to it. A hard link or another mount of the
  file is a path of its own, which the lock does not see. It starts nothing, so no epoch,
  recovery, expiry or migration runs. It refuses a file that is not a hub database, and marking
  again leaves one row. Before it reports success, it checkpoints the marker into the database
  file itself, so a copy of that file alone carries it. Another process holding a read on the
  file can stop the checkpoint; it then fails and says so.

**What clients do.** A new stream is new attention to every client (ADR 017, decision 4), so what
is pending is said once more.
- The hooks tell pending mail and freed paths, with their counts.
- The wake runner treats the new stream's identity as new, with its own allowance: one wake, and one
  retry after a known failure (ADR 023). A wake queued before the restore and not yet consumed still
  blocks until its own prompt consumes it, because that prompt may still run.
- A monitor that names the old stream gets a reset, reads the snapshot and announces the pending
  mail.

Sessions, fences and recovery follow decision 7 and the restart rules, unchanged. An Execution that
was active at backup time is recovering, not live, until it reattaches with its generation or its
recovery ends; ended and lost Executions stay as they were. A fence or claim token from before the
restore is refused, as after any restart, and a session that reattaches gets fresh fences.

**What this cannot do.**
- A database without the marker keeps its stream, and the gap, unless `iris admin mark-restored`
  marks it before its first start. Only `iris admin backup` from migration 025 on writes the marker
  by itself. A copy of the live file, a volume or host snapshot, `sqlite3 .backup` and a backup by
  a binary from before migration 025 carry one only if their source did, so they are normally
  unmarked. That includes the backup taken before deploying the first release with migration 025,
  because the running binary makes it. `iris admin restore-check` warns about an unmarked backup,
  and names `iris admin mark-restored`, instead of checking for a new stream.
- A binary from before migration 025 ignores the table. A marked copy that such a binary starts
  first keeps its stream and its marker, and so does every backup or copy made of it meanwhile. The
  first later start by a binary with the migration rotates the stream then.
- After a reset a monitor announces only mail. A path freed before the monitor reconnected is not
  announced, after this reset as after any other. The hooks still tell it on the session's next
  turn.
- The hub replays a touch answer it cached for a retried tool call, attention included, for up to a
  day (decision 2). A replayed answer from before the restore names the old stream, which a hook
  counts as new, and the next fresh answer names the new stream, which it counts as new again. So a
  replay can cause up to two extra announcements of attention already told. Nothing is lost.
- The first start by a binary with migration 025 consumes a marked file's marker. Moving the backup
  file into place consumes the only marked copy, so copy it instead and keep the original.

## Amendment of 2026-11-22: in-window reattachment by `iris mcp` and `iris watch`

Decided by `claude-holzera-iris` on 2026-11-22 (with `gpt-6.1-sol` advisory review), from a
proposal by `antigravity-home-iris`. It refines how long-lived clients present their remembered
generation during decision 7's 120 s recovery window without changing the hub's deadline,
generation or restore checks.

**What changes.**
- **Bound `iris mcp` reattaches on a tool call.** When refreshing a cached binding gets `lost`
  from `POST /v1/bind`, the shim checks the local `.ended` veto before sending
  `POST /v1/executions/{id}/heartbeat` with its exact remembered generation. It retries
  `/v1/bind` once the heartbeat reattaches the Execution.
- **Unbound `iris mcp` reads hook generation memory.** For a positively identified,
  hook-registered session (a Codex id-mode root, a client session environment variable, or a
  retained hook-registered session id after a prior loss; never a live `IRIS_EXECUTION` override,
  an explicit non-gone handle, or a Codex id-mode sub-agent), an unbound shim reads the hook's
  live generation file beside the token and sends a reattach-only registration (`source: "shim"`,
  `generation > 0`) only with proof above any local `.ended` generation. A failed reattachment
  never falls back to a `generation = 0` registration, and the hub enforces `hook_seen_ms > 0`
  for `source: "shim"` registrations carrying a non-zero generation.
- **`iris watch` heartbeats immediately on reconnect and `reset`.** On reconnect after a drop and
  before fetching a `reset` snapshot, `iris watch` sends `POST /v1/executions/{id}/heartbeat` with
  `source: "watch"` immediately while keeping its periodic 20 s heartbeat and reconnect backoff.
- **No permanent client-side latch on `lost`.** A heartbeat `lost` answer drops the dead Execution
  and records it in `gone` so that stale Execution is never bound again, while retaining the last
  positive session identity and `hook_seen` evidence so later permitted rebind or `generation > 0`
  reattach attempts (for example after a hook registers a newer generation and a subsequent restart
  leaves it recovering) can succeed. `ended` Executions stay terminal and are never revived.

**What stays unchanged (restore safety).**
- Every active Execution at hub start or restore still enters recovery with a persisted 120 s
  `recovery_deadline`; repeated restarts never extend it, and expired or ended generations cannot
  be revived.
- On a restored backup whose generation is older than the host's local generation memory,
  presenting the newer remembered generation is still refused with `lost` and never downgraded or
  retried with `generation = 0`, so restored authority is never granted.
- Automatic post-120 s succession without a registering hook is outside this amendment's scope.
  [ADR 038](038-process-activation-and-exact-proof-succession.md) stage 1a later adds the hub-side
  `POST /v1/sessions/succeed` route and migration 029 provenance schema, unused by clients until
  stage 1b (when client succession and Choice A ship), without changing these in-window rules.

## Addendum of 2026-11-22: the restore generation floor

A hook that remembers generation G keeps that proof after a registration conflict. Every
generation-related registration `409 lost` includes an integer `error.details.highest_generation`.
It is the maximum across all retained Execution states for the same host, client and native
session ID, or zero if no history remains. A hook retries once within its existing deadline only
when the field is valid and at least G. The retry sends `generation:0` with `retry_generation:G`.
In the registration transaction, the hub refuses if either the retained history or the resulting
binding is below G. Outside-git and combined shell registration use the same floor. A recovering
Execution still accepts only exact-generation proof.

A refused retry leaves the session unregistered by that hook. The hook records
`restore_floor_refused` for `iris doctor` and returns the client's normal allow without claiming
or reconciling the edit. A proofless edit against a recovering Execution is still deliberately
denied under D9. Concurrent hooks keep the highest generation in the session file. A successful
SessionEnd records the ended generation in a marker under the same lock and clears proof at
or below the generation it ended. Under that lock, the hook refuses to use live proof or write
a delayed registration reply at or below a readable marker. A refusal can restore a missing
file only above the ended generation. Idle pruning removes the marker after 30 days. After a
successful registration, the hook can discard vetoed proof and remove the session's expired
marker before publishing replacement proof. All three steps use the same lock and are
independent of the sweep limit. Registration reads still-usable live proof before pruning,
including proof that has been idle for more than 30 days.

A SessionStart whose live proof the marker vetoes registers with `generation:0`; an ordinary hook
with vetoed proof instead refuses locally. Any hook with absent proof also registers with
`generation:0`. Registration reads the marker before refreshing live proof under the bounded
session lock. With no live proof it takes no lock, so unrelated attention or cleanup work cannot
suppress a fresh SessionStart. These reads are not atomic, and the lock is released before dispatch:
a concurrent SessionEnd can leave a request with an older floor, which is a known B1-min limit.
Every ordinary, outside-git, combined shell and SessionStart registration that is sent
carries an unexpired marker as `ended_through`, including when usable live proof is above it. A
generation-zero request also carries the marker as `retry_generation`, preserving #417's
safeguard on an older hub that ignores the new field. A retry raises both fields to the newest
observed marker. `retry_generation` retains its inclusive semantics so it can attach to an equal
active Execution, while a local SessionEnd makes an equal generation unusable. For
`ended_through:G`, the hub requires retained history of at least G and a resulting binding
strictly above G. It refuses an active Execution at or below G before renewing it, and refuses
restored lower history or a candidate at or below G before inserting it. That refusal includes
`error.details.reason:"ended_through"`. Without that reason, an older hub's refusal is treated as
the end-floor case only when a valid `highest_generation` is strictly below the sent marker. Equal
or higher retained generations keep ordinary D9 recovery handling. Retained terminal history at G
lets a normal SessionStart allocate
G+1. The hook accepts only a reply strictly above the marker and rechecks the marker after every
registration response.

Other hooks that try to register with stale live proof refuse locally and report the marker
path as an observation. This includes prompt, edit, reconcile and SessionEnd. If the hub retains
the recorded end, starting or resuming the session through a fresh SessionStart can register a
new generation. If that still fails, use `iris doctor` to locate the marker and verify the
intended hub and the session's generation history. Stop the hook, shim and watch before
archiving any local file. Starting a new native session uses a different session ID and avoids
that marker.

With only an unexpired `.ended` marker, other hooks also register with `generation:0` and carry
both floors. After restoring terminal G1 with a local marker at G2, a proofless prompt, edit or
combined shell hook gets `409 lost` and creates or renews nothing on an upgraded hub. An
already-active G2 is refused before renewal as well. With retained terminal G2, a fresh hook can
register G3 and publish proof that MCP and watch can bind. A recovering Execution still refuses a
generation-zero request. An older hub can ignore `ended_through` and answer at or below the marker;
the inclusive `retry_generation` still blocks the restored-history case. The client discards a
vetoed answer without publishing its proof, but that cannot undo the hub's commit. An older hub can
already have created or renewed the Execution and committed a combined shell reconcile before its
reply.

B1-min leaves later client races open. An ordinary grouped edit discovers checkouts after
registration and can send `TouchFiles` for an ended generation if SessionEnd publishes its marker
meanwhile. Proof publication is best-effort: its marker read errors are discarded, so that failure
itself adds no doctor observation. Split shell paths make a lock-free marker check before their
separate reconcile, but SessionEnd can advance the marker after that check and before the hub commits.
None of these local checks is atomic with hub dispatch.

An unreadable or malformed generation file stops registration and binding. An unreadable or
malformed `.ended` marker stops `Forget`, proof restoration, and every ordinary, combined shell or
SessionStart registration or retry, even when retained live proof was readable. The refusal records
a local doctor observation and returns the client's allow output, including for pre-tool hooks;
a confirmed ended generation keeps its existing pre-tool refusal. A dangling symlink is unreadable, not absent: only
a path that is not there at all, link and all, allows a hook to start registration without proof
or allows `Forget` to record an end. Local `iris doctor` output reports
`damaged generation proof at <path>` and re-reads every `.ended` marker named by an observation from
the last 24 hours. Independently of observation age and the bounded log, doctor also scans the
sessions directories beside the resolved
and fallback token paths. Cleaned absolute paths and `os.SameFile` on directory Stat results deduplicate
lexical, symlink and case aliases. One read-only worker performs all directory and observation-marker
I/O and publishes progressive snapshots under a mutex. Non-recursive reads across both directories
share a 4096-entry cap. The caller waits at most one second or the earlier parent deadline and renders
the latest snapshot; per-read deadlines are removed. A process-wide single-flight guard makes a
concurrent call return incomplete immediately with "previous end-marker scan still running", so
abandoned workers and descriptors cannot accumulate.

Suffix matching is case-insensitive. A mixed-case candidate is graded at its lowercase canonical
hook path only when Stat and `os.SameFile` prove that both paths resolve to the same file; a case
variant of another file is ignored. Before opening an examined entry, the worker requires a regular
file or a symlink to a regular target. Hooks only ever write regular files, so a directory, FIFO,
socket, device or other non-regular entry is never valid and is damaged without being opened.
Dangling links and links to non-regular targets are damaged too. An entry or link that disappears
between enumeration and metadata collection is absent, matching the hook, rather than damaged.
Hook and doctor use one bounded generation-file reader for live proof and end markers. It opens
with FILE_SHARE_READ, FILE_SHARE_WRITE and FILE_SHARE_DELETE on Windows and portable `os.Open`
elsewhere, reads at most 64 bytes, and closes the handle before parsing. A read that fills the
bound is damaged. Otherwise regular files use the hook's rule. A
marker still damaged is current and makes doctor exit 1
even when its observation is old or evicted; one repaired with a positive generation or archived
since an observation remains history and does not fail doctor. Exhausting the cap, the outer
deadline, cancellation, or a directory open or iteration error other than ENOENT makes the scan
incomplete and doctor exit 1 even without a finding. A directory failure does not stop the other
directory's scan. A local-only note gives the reason and the number found so far as a lower bound,
and says plainly that more may be damaged. An observation not yet re-checked is unknown, not
repaired. Current damage uses the client from a matching retained observation, or a clearly
labelled local-only line without a client when no observation remains. A healthy or missing
directory adds nothing. The local detail explains that current damage prevents registration,
binding, mail delivery and claims while hooks still allow work. Stop that session's client, hooks,
MCP shim and watch, verify the configured hub and that session's history, then repair the marker
with the verified ended generation as a single decimal or archive it before restarting the client.
Paths and the incomplete reason stay only in the local report; uploads and bundles carry the
aggregate current-damage lower bound and an `end_marker_scan_incomplete` boolean alone.

Only `iris doctor` (plain, `--bundle`, and the offline phase of `--live`) and `iris setup` call
`doctor.Run` and reach the scan. Bundle formatting is afterwards, and uploads carry only the
redacted result. No MCP tool runs doctor, `iris watch` only recommends it, and hub doctor routes
store or retrieve reports without a host scan. An abandoned worker mutates no caller result, hub
state or session files, and its late completion cannot change the returned report.
The same observation names the `.ended` path when `Forget` cannot write that marker or cannot take
the sessions lock, and the proof stays.

The MCP shim, plain watch and Antigravity wake helper use retained process proof and live
hook-file proof to reject a lower generation for the same session. They read the `.ended`
marker independently of that proof. A marker recording G vetoes binding and heartbeat for G
and earlier generations, including cached bindings at G. The Kimi one-shot watcher checks
those local files before accepting its combined process and session binding and before and
after a heartbeat. If it cannot read either file before a heartbeat, it skips that renewal.
An MCP `whoami` renewal of the shim's own binding uses the resolver's generation check before
and after the heartbeat.
A shim without a binding needs live hook-file proof above G to reattach. Eligible
exact-generation heartbeats and shim reattachment still work during the 120 s recovery
window. A backup that predates `SessionEnd` can still show G in recovery. Its claims remain
recovery reservations until the deadline if no eligible client reattaches. The veto depends on
the marker kept on the client host and cannot undo a heartbeat already sent.

Either file blocks the first-bind generation-zero fallback, including a readable `.ended`
marker on its own. The client refuses binding on an unreadable or malformed file and records
the path for `iris doctor`. A generation veto based on either file also names the path as
`ended generation refused` or `binding generation proof refused`. The path stays in the local
report. A Codex id-mode lookup checks the named session's end marker and applies the live-proof
floor to its native session.

On registration, `source` must be exactly `hook`, `mcp`, `shim` or `watch`. An empty or omitted
source remains valid as a legacy non-hook source. Other values and negative `retry_generation` or
`ended_through` get `bad_request`. A generation-zero registration whose newest Execution is `ended` and whose
source is anything other than `hook`, empty included, gets `409 lost` with `highest_generation`,
regardless of `retry_generation`. A registering hook still gets G+1 after SessionEnd. After
`lost`, proofless non-hook registration still gets G+1. ADR 035 covers post-window succession.

The hub trusts the host-token holder for that host's sessions, and `source` is self-declared. This
guard closes the fallback path of unmodified Iris clients and old or foreign clients using non-hook
sources; it is not an authentication boundary against a malicious host-token holder, who can claim
`hook` and already register sessions. If the 30-day retention sweep removes the newest ended row,
the guard has no ended state left to check.

The maximum describes the rows SQLite still holds. Retention can lower it between the original
conflict and a retry. An equal generation carries no restore provenance, so proof based on
the counter alone cannot distinguish equal generations from different histories. Local proof
that has been unused for 30 days can still be pruned.

For an empty replacement hub, the owner verifies the hub is empty and starts a new native
session. If the same native session ID is essential, stop its hook, shim and watch before
archiving its local generation file, then relaunch the session. Archive only the file
`<token-dir>/sessions/<hex of the first 16 SHA-256 bytes of client + NUL + session_id>`
([path calculation](../../internal/hook/memory.go#L42)). Keep other session files and the
token in place. `iris admin forget` deletes hub records and mail and is unsuitable for this
local recovery.

On Windows, the shared session-file replacement used by Antigravity state and session memory calls
FileRenameInfoEx with REPLACE_IF_EXISTS and POSIX_SEMANTICS. An Iris reader holding the old file
open keeps its contents while later opens see the replacement. Readers outside Iris, including
antivirus, indexers and editors, need not grant FILE_SHARE_DELETE and can still make that
replacement fail. Windows versions and volumes without POSIX rename use MoveFileEx instead, where
any held handle can block replacement. Access-denied and sharing-violation retries stay within the
existing 50 ms session-lock budget and attempt cap, with the deadline checked before every attempt,
the MoveFileEx fallback included. On SessionEnd's marker-write path, failure after these retries
records the existing damaged-marker observation and hook output remains valid. Ordinary proof
publication still discards write errors and adds no observation. Other systems keep `os.Rename`.

When `Forget` cannot record its `.ended` marker on `SessionEnd` (the marker is damaged, the write
fails, or the sessions lock is missed), it keeps the local generation proof rather than deleting
it without a record, and local `iris doctor` output names that `.ended` path. While that kept
proof `G` remains on disk, an unbound `iris mcp` answers `lost` until a hook registers `G+1`.
Against an older hub, an empty replacement hub, or after retention has swept the ended row, the
kept proof yields `restore_floor_refused`. When the `.ended` marker contributed its generation to
the decision to keep or restore proof, or the marker is damaged, that refusal names the `.ended`
path as well, including on a later refusal that finds the proof file already present. The path
stays in the local doctor report; the report stored on the hub keeps the observation kind and
count. The recovery is the same as for damaged proof: verify the hub and check the session's
generation history there, stop its hook, shim and watch, then archive that file (the kept proof
file, or the `.ended` marker named by `iris doctor`).

Upgrade the hub first and then the clients in the same release. An upgraded hook against
an older hub treats a missing `highest_generation` as a refusal to retry, keeps its proof and
fails open for the edit. Doctor reports “hub predates restore floor” from that observation.
An old hook that reports no `ended_through` floor cannot be protected server-side: the hub cannot
infer that client's local marker. The full protection requires both the hub and clients to be upgraded.

## Amendment of 2026-11-24: ADR 038 stage 1a hub succession route, migration 029, and reverted ADR 037 refusal

[ADR 038](038-process-activation-and-exact-proof-succession.md) stage 1a deploys only the hub and
schema side of exact-proof post-window succession. It is inert for v0.1.15 clients:

- **Stage 1a scope (unused by clients; Choice A deferred to stage 1b):** No Iris client calls
  `POST /v1/sessions/succeed` in stage 1a, and Choice A (`refuseProoflessRegistration`, which closes
  proofless generation-zero non-hook registration over retained hook history) is explicitly deferred
  to stage 1b so v0.1.15 shims and watches retain their existing behavior while the hub upgrades
  first. Only the existing `ended`-session guard (`previous.State == "ended" && r.Source != "hook"`)
  remains active on `POST /v1/sessions`.
- **Hub create-or-replay route:** `POST /v1/sessions/succeed` validates bearer authentication,
  `source == "shim"`, positive `prior_generation`, non-empty `prior_execution_id`, non-negative
  `ended_through`, process identity (when supplied or required by `single_session`), `#417`
  `/clear` supersession, and mailbox availability in one writer transaction:
  - **Create `G+1`:** from the newest exact `lost` hook-registered Execution (`hook_seen_ms > 0`)
    strictly above `ended_through`, inserts `G+1` with `prior_execution_id = ex_G`,
    `creation_source = "shim"`, `creation_proof = "shim_succession"`, preserved mailbox and
    repository context, zero claims, `hook_seen_ms = 0`, `heartbeat_mode = 1`, `lease_ms = 60000`,
    one `changed` event, and a `GenerationChange` diagnostic.
  - **Replay `G+1`:** arbitrates before running `expire()` and skips both expiry sweeps and stall
    credit; if `G+1` exists with `prior_execution_id = ex_G`, `G` is `lost` and hook-registered,
    both pass process and supersession checks, `ended_through < G`, and `G+1` is `active` in the
    current boot epoch with `recovery_deadline IS NULL` and strictly positive remaining lease
    (`lease_ms > 0`), returns `G+1` without renewing leases, updating `last_seen_ms` or
    `hook_seen_ms`, granting claims, emitting `GenerationChange`, or emitting events. Recovering,
    ended, expired, superseded, or diverged children are refused.
- **Migration 029 and rollback requirement:** Migration `029` adds nullable columns
  `prior_execution_id`, `creation_source`, and `creation_proof` plus partial index
  `execution_prior` on `Execution`, recorded across both `sessions` and `succeed`. Genuine
  databases at `user_version <= 28` upgrade cleanly to `29`. **Rolling back to a pre-029 hub
  binary requires restoring the pre-deploy database backup** (taken before upgrading to migration
  `029`, using `iris admin backup` / restore-marker procedure in Decision 7): an older binary from
  schema `28` cannot safely operate on or revert a migrated `user_version = 29` database.
- **Reverted ADR 037 schema refusal and recovery steps:** Before switching journal mode
  (`PRAGMA journal_mode=WAL`) or performing any startup writes, `Store.Open` detects databases from
  the reverted ADR 037 branch (`WorktreeIdentity` table, `Repository.auto_claim_scope` column, or
  `user_version` `29`/`30` without `Execution.prior_execution_id`) and refuses to open with
  `cannot open database with reverted ADR 037 schema (user_version=...); restore the pre-ADR-037 backup`,
  leaving the database file and `-wal`/`-shm` sidecars untouched.
  **Recovery steps:**
  1. Keep `iris serve` stopped and verify the database path. Do not run manual `ALTER TABLE` or
     `PRAGMA user_version` edits against the refused database.
  2. Restore the pre-ADR-037 backup taken before that deployment (retaining its restore marker if
     restoring an `iris admin backup` snapshot so `stream_id` rotates on startup).
  3. Start `iris serve` and verify `/v1/status` and `iris doctor`.
- **Trust boundary:** As under D13, predecessor proof fields are self-declared within the host-token
  boundary and prevent accidental races rather than authenticating an adversarial host-token holder.

## Amendment of 2026-11-30: Agent and empty-repository retention

Status: proposed — awaiting owner approval

### Problem

The Fleet report counted about 1,270 Agents, 24 of them active, and listed repositories created
by temporary checkouts and probes. Fleet filtering changes the view. Mailboxes, repository
identities and aliases still accumulate. This proposal covers item 4 for implementation after
v0.1.18, subject to approval. [#465](https://github.com/mateusz-klatt/iris/issues/465),
[#481 item 4](https://github.com/mateusz-klatt/iris/issues/481#issuecomment-7281078272).

An Agent is a durable mailbox (D9). Its displayed state comes from its newest retained Execution,
or is `offline` when none remains. The current sweep ages terminal Executions by `last_seen_ms`.
It keeps any that retained messages, deliveries, acknowledgements, claims or child Executions
reference. It has no rule for Agents or repositories. `iris admin forget --agent` deletes one
Agent at a time (D17). It refuses while any Execution of that Agent is active or recovering or
any of its claims is unrevoked, so a lost-only Agent can qualify. It deletes the Agent's sent
messages and the deliveries it received, with the associated receipts. Automatic retention must
preserve mail under decision 5 and R4.

### Options

| Option | Defaults | Trade-off |
| --- | --- | --- |
| A. Manual removal | Agent and repository sweeps off | Keeps every mailbox and repository until the owner acts. Fleet filtering can reduce clutter. Bulk cleanup stays manual, and `forget` can remove mail. |
| B. Ended Agents and empty repositories | Ended Agents after 30 days of inactivity. Eligible repositories after 30 days empty. | Removes known-ended mailboxes and abandoned empty records. Lost and unclassified legacy mailboxes can still accumulate. |
| C. Include lost Agents | Ended Agents after 30 days, lost Agents after 90 days, and eligible repositories after 30 days empty. | Reaches more mailboxes left by probes and abandoned sessions. A lease loss can also be a sleeping or disconnected client. Even at 90 days, a returning client can lose its mailbox if it has no outstanding delivery or retained succession dependency. |

**Recommend B.** An explicit end gives the hub stronger evidence than a lease loss (D8). The
owner can adopt the Agent rule with repository deletion off to keep ids and aliases for dormant
checkouts. Review the draft across agent families and record the owner's explicit approval before
merging an implementation.

### Proposed decision

**8. Agent eligibility.** In the startup and hourly sweep, retire a non-human Agent whose
latest Execution ended and that has had no active or new Execution for more than 30 days since
that end. An active Execution, including one in recovery, always blocks retirement. Pending
and inflight deliveries addressed to the Agent, live claims held by any of its Executions
(including recovery reservations), and a configured repository contact also block it. Outgoing
mail remains available to its recipients, including deliveries still pending. Keep an Agent
while any retained session can still use it as the mailbox of an exact lost-session successor
under ADR 038 and ADR 039, even if a newer, different session on that Agent ended. Option C
would use the same checks with a 90-day clock when the latest Execution became `lost`.

Record the terminal state and when the hub observed the end or loss, using the hub's wall clock.
Persist this evidence with the state change, reset it on new use, and keep it after decision 4
prunes the Execution. `last_seen_ms` measures activity and cannot date a terminal transition.
The newest surviving Execution may also predate a newer, already-pruned one. On a legacy
database, keep unknown Agents outside automatic retirement until a subsequent lifecycle
establishes the evidence. A missing Execution or an `offline` display never starts the clock.

**9. Retired mailboxes.** Remove an eligible Agent from Fleet, peers and new recipient and contact
resolution. Where retained history still names it, keep a tombstone with the original Agent id,
name and repository. `Execution.agent_id` supplies sender attribution through
`Message.sender_execution_id`. `Delivery.recipient_agent_id` supplies the recipient and its
repository, and `Delivery.execution_id` and `Ack.execution_id` identify fetch and acknowledgement
history. Keep those links, the message, thread and delivery ids, attempts, search results,
receipt states and times, and cross-repository visibility (ADR 004, 005 and 011). Preserve
human mailboxes and immutable console authorship. `ConsoleAction` is account-scoped audit history
and stays intact.
`Event.agent_id` and `Operation.principal_agent_id` reference the Agent directly. Events and
idempotency records keep their horizons in decisions 1 and 2. Defer physical deletion while a
reference survives or deletion would invalidate a retained `ConsoleOperation` retry. An Agent
with no surviving dependencies can be deleted outright.

Reserve a tombstone's name for history and free its mailbox slot for registration. A permitted
return to a retired mailbox uses a fresh Agent id. The new Agent receives no historical mailbox
access or authority from the old name, slot or Execution handle. Retained Executions still count
toward generation, end-floor and succession checks. Preserve existing Execution pruning and
parent links. Other participants and authorized console readers keep their existing views. An
`acked` receipt remains accepted. With no live Execution of the old mailbox, no later Agent can
mark that receipt `handled`. `iris admin forget --agent` remains an owner action with its existing
mail-deleting semantics.

**10. Empty repositories.** Remove a repository after it has had no Agents and no messages for
more than 30 continuous days. Count historical Agent tombstones and both sent and received mail,
including cross-repository deliveries. Persist the start of emptiness and reset it when a mailbox
or mail returns. Start the clock for an already empty legacy repository when emptiness is first
recorded. Recheck at deletion that no Execution, claim, waiter or outstanding idempotency record
still depends on the repository. Claims and waiters can name a repository from an Execution in
another one (ADR 033). Keep a repository with a console grant, a contact, a non-default case or
conflict policy, or an owner-maintained identity mapping. Keep outside-git host contexts under
ADR 034. Leave uncertain owner-managed mappings for review. Delete a qualifying repository's
learned aliases with the repository. A later checkout can acquire a new id through ordinary
discovery, and old id-based addresses can fail.

Apply the eligibility checks, retirement, deletion and console change notification in one writer
transaction (D9 and §5). A registration or incoming delivery that commits first can block
retirement. A send to a mailbox retired first gets the usual unknown-recipient response. Report
Agent retirements and repository removals in the sweep log. A failing transaction publishes
neither a partial cleanup nor a change notification. The sweep cannot tell a probe from a real
checkout or establish that a client process has exited. It cannot bound mail storage or erase
copies in backups. It changes hub records and leaves client processes and checkout files alone.
Claims follow the same expiry and enforcement boundaries in D8, D10 and D12.

### Restore and acceptance

Today `iris admin restore-check` copies the backup into scratch and reads its active sessions and
restore marker before opening the copy in a loopback hub. It checks recovery, status and startup
stream rotation on marked copies, and warns on unmarked copies. It checks watch reset and typed
`409 lost` refusals with `highest_generation` for a newer generation when the backup held an
active session, and for a synthetic terminal retry. It then runs `Store.Sweep` once on the copy
and reports counts. Keep those checks. A valid backup taken before a sweep, including one
from before the retention migration, must pass. Use the same sweep on the scratch copy and report
Agent retirements and repository removals even when zero. An eligible record present in an older
snapshot may reappear on restore and age out again when the restored evidence permits. A restore
cannot replay later deletions or recover writes made after the snapshot.

When accepted and shipped, update `docs/deploy.md` to describe the defaults and exclusions, the
new counts in `iris serve` and `iris admin restore-check`, and the pre-sweep backup behavior. The
check changes only scratch. Rehearse on a copy of the pre-deploy backup before the first rollout
and retain the original. If rolling back across the migration, restore the compatible pre-deploy
backup using decision 7. Reverting the binary cannot undo a committed sweep.

Verify the boundary and the migration with real store transactions. Race the sweep against a
new registration and new mail, and retain active and recovering sessions, unread deliveries,
live claims and relevant succession history. Rehearse a pre-sweep backup with eligible and
protected records. Compare mail, history and sender names, receipts, grants and audit before and
after, check referential integrity and the original backup bytes, and run the sweep again to
verify it does no further Agent or repository cleanup without newly eligible records.
