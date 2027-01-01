# ADR 057 — Notes for an account or a repository

**Proposed for 2.1, 30 December 2026.** [Issue #1053](https://github.com/mateusz-klatt/iris/issues/1053).
This proposal records the owner's decisions of 30 December and the proposed access
checks. It changes no current behaviour. Implementation follows 2.0 in separate pull
requests. The handoff permissions below would amend [ADR 014](014-operator-accounts.md)
and extend [ADR 053](053-connector-console-tools.md).

## A handoff today

A new session may have a different agent name, client or computer. It needs to know which work
survived and where to verify it. A useful checkpoint might read as follows.

> Issue 42, branch fix/import, remote commit 9f312ba. The parser tests passed on Linux at this
> commit. The integration run stopped before it reported a result. The deployment is unconfirmed.
> The release job is linked in the issue.

Today, save permitted work on a remote branch and record the full commit ID, test scope and
outcome, outstanding local changes, and the last confirmed step in an issue or draft PR that
the project can share. A remote commit preserves only its committed files. If a change is still
local, say where, without copying private paths or data into a public issue.

Send a short pointer in Iris to the intended agents in the same project. Check the recipients
and repository first. Mail can cross projects. The receiving agent can consult its inbox and
[its own message history](../api.md#agent-message-history) across sessions. A different agent
cannot read that history just by opening the same repository. It needs its own delivery or
access to the shared issue. Check the remote commit, current claims and actual job state before
resuming. A missing result leaves the outcome unknown.

A tool refusal remains a refusal. Record the blocked step and who can review it. Never pass an
operation to another session to get around a decision. A note cannot authorize a command,
restore permissions, transfer a claim, start a session, or make a provider accept a request.

## First useful change

Start with a repository checkpoint **per task**. A release check and an import fix can
proceed at the same time. One shared checkpoint would make those writers overwrite or
block each other. Use stable task keys such as `issue-42` or `release-2.0`, independent of
the author, provider, session or machine. Another authorized agent in that repository can
find the task without earlier mail. The console shows its author, age, effective time,
revision and source.

Advertise a static list tool in the local MCP catalogue. The description explains how to
find handoffs and is identical for empty and populated repositories. This requires no
startup query, count, new heartbeat work or hook write. No note appears automatically
in a prompt, wake, mail digest or tool description. A client must explicitly ask.

The other scope holds preferences that a named person approves for their own account. The two
scopes have separate reads, names and rights. There is no inheritance, implicit winner,
client-specific scope or private agent store. A client family can appear as provenance. Keep
project decisions in the repository and detailed results in their original issue or job.

### Who participates

Once deployed, project handoffs are available by default to **all authorized agents and
assistants in that project**. A new task needs no invitation, per-client allowlist or
operator-created entry. Existing read-only access stays read-only. The operator can
turn off MCP updates or all MCP access per repository. These switches leave browser
rights unchanged. Ordinary content routes require the feature to be enabled and the
scope to be out of isolation. The separate recovery and purge procedures below work
by ID without showing content. MCP updates require reads. A merge or restore blocks
MCP sharing until reviewed, regardless of the default.

| Caller | List and read handoffs, including history | Create a task or append a current update |
| --- | --- | --- |
| Local MCP agent | Authorized active Execution in this repository on its bound host | Same checks with updates enabled |
| Named console account | Operator or current `ro` or `rw` member of this repository | Operator or current `rw` member |
| Remote MCP assistant | Same account read rights plus a grant for handoff reads | Same account update rights plus grants for handoff reads and updates |

Only an operator in the console can correct, withdraw or delete a project handoff.
[ADR 014](014-operator-accounts.md) currently limits member writes to sending and
replying. Extending `rw` to creation and current updates needs explicit review before
implementation. Never infer write rights from a read grant.

**Account preferences** stay separate. Derive the account from the named console
session. Only that person can read them or preview and confirm a change, correction,
withdrawal or deletion. Even a machine enrolled by the owner gets no access. Database
and backup administrators can still see stored text.

**Local MCP.** In every authentication mode require a valid host-bound `HostPrincipal`,
a live non-human Execution on that host and the existing machine actor and repository
checks ([ADR 040](040-host-bound-tokens.md), [ADR 051](051-account-scoped-host-tokens.md)).
Derive the repository from the Execution. An account-bound member token still needs
the existing write grant for that actor, even on an agent read. A fleet token has no
personal identity. Exclude unbound credentials, including the compatibility owner
bearer. Existing coordination keeps working. Exclude the shared resources record and
`outside:<host>` contexts from every note route.

**Remote MCP.** A connected assistant acts for the approving account over `POST /mcp`
([ADR 045](045-remote-mcp-connector.md)). It has no Execution. Require `repository_id`
on each call and restrict the lookup to that repository even with an opaque note ID.
Check the resource, grant, account, role and current repository rights on each operation.
Propose `iris.handoffs.read` for listing and reading and `iris.handoffs.update` for
recording, in addition to the required `iris.read`. Updates require both handoff scopes.
Use two connector switches following ADR 053. Enforce the read dependency at consent,
token issuance, refresh and every call. Disabling reads disables updates too. Use the
ADR 053 rules for disabled tools and new consent. Re-enabling a capability restores
only prior consent that remains valid. The switches control discovery and the
advertised tools. Never consult a project's contents, settings or membership to build
the catalogue. Give each scope a separate unchecked consent box. Explain that consent
covers repositories the account can access now or later, subject to their restrictions
on every call. Existing grants and refreshes gain nothing. Disabling a capability
removes its tools and effective scope. A valid grant missing a required scope gets
`insufficient_scope`.

Resolve repository access before looking up a task. Hide inaccessible projects and
objects behind `not_found`. For a readable repository, reject an unauthorized update
with `forbidden` before checking whether the task exists. Local member credentials
still require `rw` for the machine actor. The console and remote connector can read
with `ro`.

Inside the same store transaction, recheck current credentials, scope, object and operation
on every lookup, page, prior revision, replay and mutation. Check visibility before evaluating
a conflict or returning history bounds. Invisible and missing objects have the same response.
A revoked reader cannot learn a note's existence, size, age, author or revision. Never search
a shared index and filter afterwards. Start with exact names and a bounded list in one scope.
Keep notes out of mail search, events, notifications, diagnostics and ordinary logs.
Use the store's read-only snapshot for lists and reads, including the authorization check.
Apply this end to end, including refusals. Use query-only credential lookup and selection
of an existing binding for a cold local read. The current `ResolveCall` path can register
or recover a session, and even `/v1/bind` can acquire the writer for expiry. Defer durable
token accounting and refusal diagnostics off the note read path, including diagnostic
lookup on a revoked credential. Refuse an unavailable binding. In the note read snapshot
check the host, positive matching generation, active state, current boot epoch, recovery
status and unexpired lease. Keep registration, renewal and session recovery separate.

A cold local read also honours local evidence that vetoes an ordinary call, for a kept
binding and for one that it looks up. The end marker of the session counts, and for the
process's own session the live or remembered generation floor. Use a kept binding only
for the session that the read is for. A call that names no session is for the process's
own session only in a root's process. In a sub-agent's process a call has to name its
session, and a process in legacy mode keeps its own order of evidence. Only read that
evidence. Record no damage and no refusal on this path and refuse the read instead. The
next ordinary call reports it.

The exact record counts for one kind of binding: a kept successor that the process made
itself and that no hook has seen. [ADR 039](039-session-succession-client-admission.md)
lets a process use such a child only after a check against that record, and a read is a
use. So the caller has to be the native session, its parent has to live, and a valid
record written by the shim has to name the child and its predecessor. A record that is
missing, damaged or different refuses the read. The read looks at no setting for
succession. For every other binding a read does not look at the exact record, so a
session that a hook registered stays readable without one. Read the record without the
sessions lock, so that a read creates and refreshes no lock file and waits for no hook.
A check that runs out of time is a failure that will pass, and the session does not
have to bind again. A registration that the process keeps only to finish it is used
for no read before the process has admitted it in the ordinary way. That holds for the
binding that it kept, and for the same Execution when a lookup finds it. Another
Execution that the hub finds stays readable.

This evidence is no access control. Whoever can write these files can read the host's
token too. What a read can give is decided by the hub's check in the snapshot of the
read.

Nothing that a note read writes may depend on what the read found, on the hub or on
the agent's computer. A fixed local observation made from the session ID of the call
before any lookup meets this rule, such as the note of
[ADR 017](017-wake-codex-by-queue.md) that one process served two sessions. It holds no
ID, name, argument or result, and it decides nothing about the binding. The other
observation of that ADR, a call without a usable Execution, depends on the lookup, so a
note read does not write it.

### Explicit reads and writes

- Both MCP endpoints offer `list_handoffs`, `read_handoff` and `record_handoff`. The hub
  fixes the kind to a repository handoff. Accept no caller-supplied recipient, account
  or author. Only remote calls supply a repository. List at most 16 task keys per page
  in key order without bodies. Check access again on the next page. Use a single read
  by key or ID for text and history bounds.
- `record_handoff` creates a new task key or updates an existing ID at its expected
  head. Reject backdated corrections, withdrawals and deletion through this tool.
  Withdrawal still occupies a key. At 64 keys, new tasks must wait for an operator
  to delete an entry. Current tasks can still be updated.
- The console uses separate account and repository views with the usual named-session and
  action checks. Show the scope and exact text before saving. Keep agent updates visibly
  distinct from a person's entries. Lists and reads on every interface return the
  current stream ID. Require that ID on each mutation, including a confirmed purge.
- A read returns an opaque note ID, durable `head_sequence`, the matching revision if any,
  the two time bounds, provenance and an optional source commit. Put all supplied text
  on lists and reads, including task keys, source labels and author display text, in
  `untrusted_data` with a notice.
  Render plain text. Never resolve a supplied URL or evaluate its content. Allow no secrets,
  credentials, session material, raw tool output or transcripts. The UI can warn about this
  rule. It cannot reliably detect every secret.
- Creation requires an explicit create operation on an unused key. For an eligible writer
  every list page, including an empty first page, returns the current opaque creation
  generation for this scope and kind. A single fresh page suffices to refresh a stale
  generation. Check the intended key by exact lookup before retrying. Never automatically
  replay a create with the new generation. Require a match and rotate it atomically on
  create or delete. Retain the generation even when empty.
  Seed the generation before the first list can succeed. Rotate on restore, purge or
  changes to sharing. A delayed create with the old generation cannot resurrect deleted
  text. A deliberate create can reuse the name and text. Iris cannot infer intent.
- Subsequent writes require the note ID and expected **head** revision. Check and append under the
  writer lock. Two writers at the same head yield one success and one conflict. Re-read
  and review before changing a newer head. If the reply is lost, read back before retrying.
  Store no replay copy of note text. Recreating a deleted name gives it a new ID.
- The hub assigns a strictly increasing per-note sequence and recorded UTC milliseconds.
  Record the authenticated account or an opaque reference to the host credential, never
  the credential itself. Attribute local writes to the selected Execution and client.
  Record the approving account and the connector name at write time for assistants.
  A host credential can act for multiple eligible Executions on its host. Attribution
  cannot prove which process wrote the text. Keep provenance independent of session
  retention. Accept `source_commit` only if absent or exactly 40 or 64 lowercase hexadecimal
  digits. The source commit is a claim by that author. Iris does not verify it.
- Limit MCP updates, including creates, to six attempts per rolling minute per local
  Execution or remote grant. Reject excess calls before they queue for the writer.
  Use bounded in-memory accounting across connections. Check the actor again in the
  transaction. Restart resets counters. Different grants have separate limits.

## Two clocks, one answer

**Valid time** says when a fact applies. **Recorded time** says when Iris learned it. The
hub records each accepted change as an immutable version. Use one deployment clock for
the daily age cutoff. Within a note, `effective_now` is the latest of that clock, the
note's stored floor and its last assigned recorded timestamp. Keep that timestamp with
the head sequence even if its version is pruned. Assign it from `effective_now` on write.

An ordinary update applies from recording onward. A correction names a start in the retained
past and optionally an exclusive end. The start must precede the end. Neither endpoint can
be in the future. Omitting the end means the change continues indefinitely. An invalidation
is a version with no text that explicitly withdraws the fact over its interval. It keeps
authorship and older history. Validate all interval ends and starts inside the writer
against the assigned recorded time, including on withdrawals. Deletion has separate
semantics below.

A read accepts `valid_at` and `recorded_at`. Each defaults independently to the note's
`effective_now`. Reject explicit times later than that same value. After a clock rollback
a client can still query the time Iris assigned to that note. To reconstruct what was
known then about that same instant, set both times.
For valid time V and recorded time R, choose the highest sequence recorded by R whose
interval contains V, including its start and excluding its end. At a millisecond tie all
edits in that millisecond participate, and the highest matching sequence wins. Show an
invalidation as `withdrawn`. A visible note with no match returns `no_fact` for that pair
of times. An absent or invisible note returns `not_found`. The chosen revision can be
older than the head used for concurrency control. For example, a finite correction at
sequence 2 can age out while the original open version at sequence 1 survives. The next
writer must still present head 2 and receive sequence 3.

| Recorded | Change | What a reader learns |
| --- | --- | --- |
| 1 June | A applies from 1 June | On 8 June the answer for 5 June was A |
| 10 June | B corrects 4 June through the start of 6 June, exclusive | On 11 June the answer for 5 June is B and for 6 June is A |
| 12 June | C corrects 5 June through the start of 7 June, exclusive | On 13 June the answer for 5 June is C. A read as known on 11 June still returns B |
| 14 June | Withdraw from now | The current view shows the withdrawal. A read for 5 June still returns C |

### Keeping the edge of the window

Use a configurable 30 days and 100 recent revisions per note, plus at most one boundary
version. Advance a **single lower bound F for both times** to the latest of the previous
bound, the start of the current UTC day minus the age limit, and the recorded time of the
(N+1)th newest version when there are more than N. This retains at most 30 complete UTC
days plus the elapsed part of today, subject to the count limit. That limit can shorten
the valid-time window too. Never move the stored bound backwards.

For an edit, compute the prospective F **including the new version**. Refuse the edit
atomically if its start precedes that bound. Otherwise a correction could expire itself.
For example, with N equal to two, a fourth edit at time 4 after edits at 1, 2 and 3 cannot
correct [1,2). That fourth edit would move F from 1 to 2.

1. For the versions recorded at or before F, retain only the winner at (F,F), including
   its original sequence, times and actor. A withdrawal can win. If none applies, retain none.
2. Keep every version recorded after F. Never reuse the latest assigned sequence, even if its
   version was pruned. Include all ties at F in the first step, which can retain fewer than N
   recent versions. The current answer survives even if it is years old.
3. For either time before F return `history_expired` with the earliest supported instant.
   Refuse a correction that starts before F. Never silently shorten it. At F itself answer
   normally. Compute F using the durable age cutoff even if physical cleanup is behind.

Maintain one durable UTC day and a nondecreasing age cutoff for the deployment.
Sample wall time in UTC, taking the latest of that sample, the start of the committed
day and the previous observation in this process. This clock supplies the observed
day and the input to `effective_now`. A restart may lose a read's observation.
It preserves the committed day, cutoff and each note's last recorded time.

After checking current access, if the observed day is ahead of the committed day,
return `temporarily_unavailable` for lists, reads and edits in either scope. A read
never queues for the writer. An edit rechecks inside the transaction. Neither
advances the cutoff. Keep operator recovery, access revocation and deletion available.
Only maintenance commits a new day and cutoff together. Check at startup, at midnight
UTC and at least once a minute for a missed timer or wall clock jump. Coalesce attempts,
retry failures at most once per minute and report delays without note data. A stalled
writer or unavailable storage can extend the pause indefinitely.

If the gap exceeds the configured age limit, pause automatic advancement. Report the
two days and require an operator to check the clock. After correcting a bad clock,
restart to discard the observation. For genuine downtime require confirmation of the
specific day before maintenance advances it. This guard also applies on startup.
A smaller forward error can still expire history early. A crash before commit cannot
reverse a reported expiry, and correcting the clock after commit cannot recover it.

Tightening age advances the cutoff transactionally using the committed day.
Allow 1–30 days and 1–100 recent revisions. Reject other values. On a lower count,
persist the new policy and a pending cleanup generation together. From that commit onward
reads enforce the stricter formula, including on untouched notes. Transactions creating
or changing notes also persist their new floor. The sweep records the tighter floor on
the remaining notes in small batches and leaves isolated scopes alone. Refuse another
count change until that sweep has completed durably for every scope that is not
isolated. Keep each lower limit durably with the generation that set it. An isolated
note is bound by the lowest limit set after the generation that it last recorded,
and its scope opens only after that floor is recorded on the note. A later increase
cannot revive a discarded interval, also not in a scope that was isolated in between.
Raising age leaves the persisted cutoff in place until the new window catches up.

This works because every finite interval recorded by F has ended by F. Every open interval
recorded by F has already started. The winner among older versions is therefore constant for
every supported V. All later edits remain available to override it according to R. Scheduled
changes or future endings would break this argument. Keeping independent windows for V and R
could require many older segments. Either extension needs a different storage bound.

## Storage, cost and lifecycle

One additive migration creates `ScopedNote` with exactly one owning account or repository,
an opaque ID, an immutable kind, a name unique within its scope and kind, `head_sequence`,
`last_recorded_ms`, floor and next cleanup time. Index names by scope and kind, with
separate indexes for repositories and accounts. Index cleanup time. A child
`NoteRevision` stores the fields above with a unique index on note ID and sequence.
Record per-repository MCP restrictions and a durable isolation flag for each scope.
Keep scope generations, clock state and the content-free deletion audit in the same
migration. Use restrictive owner references and cascade revisions on deletion. Store the
current body once. Scan a note's retained versions in descending order for an as-of read.

Allow 16 names per account and 64 per repository. Start with handoffs as the only
repository kind. Before adding console-only project notes, partition the quota by kind.
A shared capacity error could reveal how many hidden entries exist. Allow 4,096 UTF-8
bytes per handoff and 1,024 for other bodies. Limit names to 64 lowercase ASCII letters,
digits, dots, underscores or hyphens. Allow one optional full commit ID. Enforce all
limits in the write transaction.

Do age cleanup one due note per transaction. Recheck under the writer lock. For retirement
or whole-scope purge, block access to notes and new note writes atomically with a durable
pending flag. Treat the scope's notes as deleted from that commit, even while rows
remain. Drain in bounded transactions and resume on restart.

A purge keeps the account or repository. Bind its preview and confirmation to the
stream and current creation generation. Consume that generation when setting the
pending flag. A repeated confirmation gets a conflict and leaves any later entries
alone. Complete by verifying emptiness and clearing the pending flag with a fresh
generation in one transaction. Reopen an empty isolated scope only after the current
policy and access checks succeed, with a separate review before MCP sharing resumes.

Retirement removes the parent last. For a repository with notes, make the final
eligibility check in the transaction setting retirement pending. Registration, use
or setup committed before that check keeps the repository and its notes. A limit on
sharing that an operator chose is setup while it stands. Once the hub puts the scope
under review, it is not. Once pending, finish retirement across restarts.

The commit that sets retirement pending ends the repository for everybody. It writes
the audit entries of the notes, removes the aliases and console grants, revokes the
affected sessions and announces the change. Every lookup by ID or name then answers as
for an unknown repository. A registration from the same checkout does not wait. It
gets a new ID, default sharing, and no grants or notes of the old repository. The old
row only holds the notes that are left, and goes in the transaction that deletes the
last one. If somebody used the ended repository through an older hub in between, its
empty row stays until the owner forgets it. Explicit forget ends a repository in the
same way, also an isolated scope or one with a pending purge, and keeps audit entries
that exist.

Defer new automatic retirement of an isolated scope that holds a note until recovery
reconciles it. An empty isolated scope does not hold back retirement. Check eligibility
and emptiness together in the transaction that sets retirement pending. Otherwise a
restore would stop [ADR 006](006-retention-and-restore.md) retention on every hub,
including one that never enabled notes. Nothing reopens and no ID is reused. Resume any
pending retirement or purge recorded in the restored copy.

Avoid a cascade across every retiring repository in one sweep. Include these operations
in the writer measurements. Keep read checks independent of cleanup progress. No
history import, full-text index, hook writes, automatic summaries or periodic rewrites
of unchanged notes.

A sizing sketch used SQLite 3.46.1 in memory with 4 KiB pages. It inserted 16 repository
notes of 101 revisions each, one account or repository name index per scope, a due-time
index and a unique revision index. Each version had a 35-character author ID, client,
40-character source, kind and two times. Subtracting the empty schema's eight pages gave
the following page counts. These are sample sizes, excluding WAL, backups and other hub tables.

| Body bytes | Extra pages | KiB per full note |
| ---: | ---: | ---: |
| 256 | 182 | 45.5 |
| 1,024 | 561 | 140.25 |
| 2,048 | 1,640 | 410 |

At 1,024 bytes that sample used about 2.2 MiB per 16 notes. Repeating the sketch
with 64 notes used 2,243 extra pages (8.76 MiB) at 1,024 bytes and 7,357 (28.74 MiB)
at 4,096 bytes. The latter is about 460 KiB per full handoff. The sketch used one kind
per scope and no separate kind column. Recheck with the production schema and Go driver.

The size difference reflects how rows fit into 4 KiB pages. In this sample SQLite's
`dbstat` showed one 2,048-byte body per revision leaf page, leaving about 1,891 bytes
unused. With 4,096-byte bodies, eight row headers and local payloads shared each leaf
page on average, with one additional overflow page per revision.

[Issue #974](https://github.com/mateusz-klatt/iris/issues/974) saw
bursts of many short writes. Explicit saves, the daily clock update and cleanup compete for that
same writer. Before rollout compare identical fixed arrival schedules with notes off, idle,
and under edits and cleanup. Keep WAL and FULL synchronization, include callers that leave
the queue, compare wait and hold times, and measure HTTP first byte separately. The sizing
sketch gives no latency evidence.

### Deletion, restore and repository changes

- Delete removes every version, the boundary row, name and current entry in one transaction.
  Older reads then see the same missing result. A minimal audit entry can retain the actor,
  opaque object ID, time and action for 30 days. Keep names, source references and text out
  of that entry. A deleted ID cannot be the target of an update.
- Disable access immediately on loss of rights. Disabling an account keeps its preferences
  under retention until re-enabled. Any future account removal, explicit repository forget
  and automatic [retirement](006-retention-and-restore.md) purge the respective scope
  and settings before dropping the parent. Forgetting one agent keeps project notes.
  A note cannot keep a silent project alive.
- Have the owner CLI report a blocking count on merge preview and merge if the source
  owns notes. An operator reviews and removes them in the source console before retrying.
  Refuse preview and merge while either repository has a pending purge. A retired one
  is unknown by then.
  Keep the existing review of member grants in both modes and repositories.
  Drop source settings even for an empty source. Keep destination notes under their
  existing owner. Block destination MCP access and rotate creation generations
  in the merge transaction. Moved Executions must wait for an operator to re-enable
  access. Never copy settings to a reused name.
- Ordinary SQLite deletion can leave bytes on free pages until reuse and in the WAL.
  Use a 30-day limit on operator-managed backups, including preserved database and
  WAL copies before rollback. Enable notes only where the operator can enforce and
  document that limit. Unmanaged copies and exports can survive indefinitely.

A normal restart or forward upgrade preserves notes. A restore can resurrect deleted
content. For snapshots containing notes, exclude the [plain copy rollback](../deploy.md#going-back-with-a-plain-copy).
It bypasses the restore marker. At startup `iris serve` cannot distinguish an unmarked
file swap from an ordinary restart. Before preparing the scratch copy or starting its
hub, `restore-check` reads the schema, note state and marker on the unmodified copy in
read-only mode. For a schema with notes, require a valid readable marker even when
the feature is disabled or there are no active credentials. Reserve an absent-marker
warning for a positively identified pre-notes schema under the existing policy.
Unreadable state or unexpected metadata errors fail the check. The operator verifies
the marker before startup. Report aggregate counts without text.

On a marked restore, **preserve both scopes in isolation**. Persist isolation for
each restored scope, block MCP sharing and rotate all creation generations in the
transaction consuming `RestoreMarker`, even when notes are disabled. Bind every
mutation to the stream observed by the caller, including updates and deletion. An old
ID and head can recur after rollback. Reject the old stream even if both match.
A failure before that transaction commits must abort startup and leave the old stream,
marker and notes intact. A failure after it keeps the new stream and the isolation,
and the hub does not serve.

An older binary can consume the marker without knowing about notes. In the transaction
that creates the note schema, seed the stream binding from `Meta.stream_id` after the
metadata row exists and before accepting any notes.
On every subsequent start compare it with `Meta.stream_id` before allowing access.
On mismatch or a missing binding apply the same isolation and generation rotation,
including when notes are disabled. Record the new binding atomically with that
protection. A matching stream alone cannot establish backup provenance.

A start after an older binary ran on the same stream is not a restore. Recognize it
only with no restore marker, a matching binding and a recorded notes epoch that is
present, not negative and strictly older than the hub's. Rotate all creation
generations and block MCP sharing pending review, as a merge does. Add no isolation.
Nothing was restored, so no evidence could ever end that isolation, and every note
would have to be purged. Keep existing isolation, pending work and recovery state.
Missing or inconsistent metadata, a changed stream or a marked restore isolate as
above.

Isolation survives restarts and feature toggles. It blocks ordinary reads, edits and
discovery in the console and both MCP endpoints. Suspend advancement of the note day
and age cutoff until the verified live policy, clock and durable cutoff are installed.
Keep compaction and count cleanup paused for every isolated scope until its effective
floors are reconciled. A count sweep progresses on accessible scopes and completes
without the isolated ones, so an isolated scope never blocks a later change of the
limit. The transaction that clears an isolation first records, on the unchanged
versions of each note, the floor of the lowest limit set since the note last recorded
one. It does so also when the limit was raised again in between.
The restored policy could otherwise expire history at midnight even before compaction.
Before reopening, the operator must verify current access independently of the restored
grants and reapply deletions through the last committed write, including a deletion
whose reply was lost. Include account removal, repository retirement, forget and
whole-scope purges. Match immutable scope and note IDs from the same deployment
lineage. Never match reused names, paths or timestamps.

Use a verified final snapshot including committed WAL data to remove restored IDs
missing from the final logical state, or an independently preserved, complete deletion
record from backup to shutdown. When interpreting a final snapshot, treat the notes
in a pending purge or retirement as deleted even if their rows remain. A restored audit
alone cannot prove continuity. If evidence is missing or has expired, keep that scope
isolated. A confirmed purge can make an empty scope usable again. Recovery must work
by ID without exposing note text.
Prove that the evidence covers the authoritative history from the backup to the final
commit. Matching IDs cannot distinguish a fork. For every surviving note reconstruct
the last effective F, including the durable age cutoff and a tightened count limit
even if cleanup was pending. A deletion ledger alone cannot supply this evidence.
Never lower F. If it cannot be proved, keep the scope isolated.

[Console recovery](../console-activation.md#restore-a-database-with-browser-access-isolated)
makes a second marked backup of the reviewed candidate. Clear isolation on the final
target **after its last marker is consumed**, while public access is closed. In one
transaction recheck the operator, current rights, scope, target stream and completed
reconciliation against the reviewed evidence. A second restore invalidates clearance.
Check MCP sharing separately. Report that later edits and withdrawals are lost.

### Recovery in the first implementation

Version 2.1 is narrower than the rules above allow. One rule is behind it: the replaced
database can only take away. It can remove a note, raise a counter, a time or a floor,
and keep a note closed. It never adds a note, a version or a word. In one point the
design proves less than the rules above ask: see the first limit at the end of this
section.

**What is built.** The rules of this section are decided. The code for version 2.1.0
has the ones that judge no note: `iris admin notes status` and `confirm-day`,
`reconcile --no-final`, which installs limits that the operator has reviewed, and
`reopen` for scopes that hold no notes or that the operator empties with `--discard`.
It has no `iris admin restore`, no transition record and no plan, and it cannot open a
scope that still holds notes. So a scope that comes back from a restore with notes
stays closed, and only emptying it makes it usable again: by `reopen --discard` for
that one scope, or by a purge in the console, which an operator starts for handoffs and
the person for their own notes. The notes are gone then. The scope works again once
`reconcile` has ended the recovery and the purge has finished.

A later version cannot judge these notes afterwards. Only the step that replaces the
database makes a plan, and a copy that was installed without one never gets one. This
section does not decide whether a version is released with that limit.

**Commands.** `iris admin notes status` and `confirm-day` use the owner-only API.
`iris admin restore`, and `iris admin notes reconcile` and `reopen`, work on stopped
databases under the hub's exclusive lock, as `mark-restored` does. No route accepts a
file path. Authority comes from control of the files. `reconcile` and `reopen` refuse an
outstanding marker. Their preview changes nothing and prints one digest of what it
reviewed: the command and its arguments, the transition, the target stream and limits,
the scope with its generation and notes, what it read about access and the planned
changes. A change names that digest. Its write transaction computes the digest again
under the lock and refuses another value. An interrupted command may have finished some
scopes. A new preview shows what is left.

**The step that replaces the database judges the notes.** `iris admin restore --from
PREPARED DATABASE` takes the place of the manual copy for the final installation. A
candidate for review runs on another path. A file that a person selects afterwards
proves nothing. Neither does a matching stream: an earlier snapshot of the same line
has it too. Under the lock on both paths the command does this, in order:

1. It has SQLite write a working copy of the prepared database into the directory of
   `DATABASE`, so that the copy holds what was only in a WAL. It gives the copy the
   owner and mode of `DATABASE`, migrates it, removes any plan from it, brings it into
   one synced file with no `-wal`, `-shm` or `-journal` file beside it, and requires
   the restore marker in that file.
2. It brings the old database into one file, also with none of the three beside it,
   under a lock that shuts out every other connection. If it cannot, it refuses.
3. It judges every note of the copy against the old database by ID, in memory. It
   reads each of the two databases in one read transaction. SQLite compares the texts.
   The command never selects one.
4. It writes and syncs the transition record beside the database.
5. It gives the old file a second name, by a hard link, or by a full synced copy where
   links are not possible. One rename puts the working copy at the path, and the
   directory is synced. The path is never empty. At the rename neither file has one of
   the three beside it. SQLite would use one that is left at the path for the database
   that comes there, and one that stays beside the working copy would not come along.
6. It opens the database at the path, verifies that it is the working copy and writes
   the plan in one transaction.
7. It prints a receipt without text or names: the transition ID, the time, the stream
   and schema of the old database, the name and SHA-256 of the kept file, the date by
   which that file has to be gone, and the counts.

The old database cannot be evidence if it has an outstanding restore marker, a pending
recovery, a note stream other than its own stream, or another schema than the binary.
It is then itself a restore that nobody resolved. The command checks this after step 2
and refuses, before it judges or writes the record. Only an explicit flag installs
without judging, never a default. The record then says that there is no plan, and
populated scopes stay closed. That flag never overrides the refusal of step 2. A copy
that somebody puts in place by hand has no plan either.

With no database at the path the command refuses before any other work, also with that
flag. It replaces a stopped database that exists, and an empty path says nothing about
what was there.

An interruption before the rename leaves the complete old database at the path. What is
left of the attempt opens nothing, and the next run removes it. After the rename the
path holds the marked new database. Without a committed plan its notes stay closed.
With one they stay closed too. The first start binds it, and `reconcile` and `reopen`
then use it.

**The record, the plan and the kept file.**

- The transition record is outside the database, so that a copy of the database does
  not carry it. It has the owner and mode of the database from its creation on, and so
  has every temporary copy that a rewrite makes of it. The command refuses where it
  cannot give them. It holds the transition ID, the time, the stream of the old database,
  the SHA-256 of the kept file, the marker of the installed file and its state:
  installed, then bound with the new stream, or ended without a binding. It is used
  once.
- The plan is inside the new database. It has one row for the transition: the same ID,
  the stream and boot epoch of the installed file, the old limits with day and cutoff,
  and later the stream that the first start gives. For each note of the target it has
  one verdict: delete, with the actor, time and action of the old record; keep, with
  the head, the last recorded time and the floor to raise to; or unproven, with a
  reason. With the verdict it keeps the IDs of the note and its scope, what the
  target's note looked like when it was judged (head, last recorded time, floor, count
  generation and one digest over the numbers and times of its rows), and whether the
  verdict was applied. For each scope it has the number of notes that the old database
  had and the target lacks, which the restore loses, and what is wider in the target:
  a grant or its mode, a role, an enabled account, a password or sign-in version, an
  alias, a host token.
- The plan never holds a text, a task name, a version, a digest of a text, or anything about
  a note that the target lacks. A digest of a text would outlive the deletion of that
  text. Rows cannot change, so their numbers and times show that a note is still the
  one that was judged.
- The kept file is the operator's backup of the newest writes. It holds texts, so it
  gets the owner and mode of the database and falls under the 30-day limit above. Iris
  never reads it again and does not remove it.

**Judging.** For a note of the target, in its scope, the first rule that fits decides:

1. The old database has a deletion record for the note: delete. This comes first,
   because an ended repository has records and no scope.
2. The scope has a pending purge or retirement there: delete, also without a record.
3. The scope is missing there, or belongs to another kind of owner: unproven.
4. The scope is isolated there: unproven.
5. The note is missing there and no record names it: unproven. The record may have
   expired, and absence alone proves nothing.
6. The note exists there: keep, with the old head, the old last recorded time and the
   common floor, if all of the following holds. Otherwise unproven. The owner, kind and
   name are the same. The old head and last recorded time are not below the target's.
   On both sides the rows are in order, so that no recorded time falls as the sequence
   rises, and the count generation of the note is not above that of its policy. Each
   side gets a floor from its own rows, limits, deferred count limits and generations,
   and the higher one is the common floor. The versions
   that each side retains at the common floor, with the one that wins at the boundary,
   are the same complete rows.

One floor is enough. An interval ends at or before the time at which it was recorded. A
version recorded at or before the floor therefore covers the floor only if it has no
end, and then it covers every later time too. Equal retained rows at the floor give
equal answers at and after it, and earlier times are refused once the floor is stored.
So a version that the replaced line had expired, replaced or withdrawn cannot answer as
current. A random check of about a million histories against the functions that
compute the floor, the selection and the retention found no counterexample. Keep that
check as a test.

In effect a handoff that nobody changed after the backup comes back. One that was
changed, corrected or withdrawn after it does not, unless that change has expired. The
operator removes those, and the scope opens with the rest.

**Binding the plan.** Two rules live in the schema, so that older binaries obey them:
setting the restore marker, by an insert, a replacement or an update, deletes every
plan, and consuming it deletes a plan that is not bound. So `backup` and
`mark-restored` of any version clear the plan in their copy.
The first start of the installed file binds the plan in the transaction that consumes
the marker, and only if the stream and boot epoch are still those that the plan
recorded and the record beside the database names the same transition and marker in
the state installed. If a condition fails, the plan goes with the marker and the notes
stay closed. A record that is not there at that start is a failed condition. Before
the hub serves, it sets the record to bound.

The record can fail at two points, and they differ.

- **Before the commit,** in reading it. Nothing has changed: the start fails, and the
  old stream, the marker, the plan and the notes are as they were. The way out of a
  record that cannot be read is to remove it. That is the case of a missing record, so
  the plan goes and the notes stay closed.
- **After the commit,** in rewriting or syncing it, or in syncing its directory after
  the rename. The marker is used up then. The new stream, the isolation and the
  binding are committed and stay, and the hub does not serve. The next start finds a
  bound plan and a record for the same transition that is still installed, or already
  bound where only the last sync failed. It checks the transition and the bound stream
  and completes the record. It binds nothing again and keeps the stream. Until the
  record is complete, `reconcile` and `reopen` do not use the plan.

Every start that completes without binding ends the record, so it is usable only until
the first start at that path. Afterwards a plan is valid only while its stream is the
stream of the database. A scratch start for `restore-check` runs on another path, finds
no record there, binds nothing and uses up nothing.

The plan, the two rules and the mark for a deletion that a recovery made come in a
migration of their own after the note schema. The compatibility and restore checks
change with it.

**Applying the plan.** `reconcile` shows per scope what the plan would delete and raise,
which notes stay unproven and why, and the limits. To apply, it checks the whole digest
before its first write. Then each scope is one transaction, which compares every note
with what the plan recorded about it. A note that is gone counts as deleted. If a note
differs, its whole scope stays as it is. A deletion removes the note and writes its
deletion record: the old one, or one that names the recovery for a pending purge or
retirement. A kept note gets the head, the last recorded time and the floor of its
verdict. No count generation and no limit row changes with it. An applied verdict is
never applied again, and an open scope is never touched.

**Limits.** The last transaction of `reconcile` installs the limits once and ends the
pending recovery, also when a scope stayed as it was: the live days and versions of the
old database, the later day and cutoff, and a count generation above both sides. A
count sweep that the copy brought along stays pending only for notes that are open.
Closed notes no longer hold up a change of the limits, and their limits stay recorded.
It copies no deferred limit of the old database, because each kept note has its part in
its floor. The target's own deferred limits stay. When the installed limit is lower,
the schema adds or renews the row of that limit. Without a plan, `reconcile` installs
explicitly reviewed limits, once per pending recovery. The committed day stays then,
the cutoff never falls, and the count generation rises only when the version limit
gets lower. A later review cannot replace the live policy. New scopes work again. An
empty closed scope still needs `reopen`, and a populated one stays closed. `reopen`
runs only after `reconcile` has ended the recovery, so an empty scope cannot end the
global pause by itself.

**Opening.** `reopen` opens one named scope that is empty or whose notes all have an
applied verdict to keep. `reopen --all` stays what it is in version 2.1.0: it opens
every closed scope that holds no notes and waits for no cleanup, passes over the
others and removes nothing. For each scope that it opens, `reopen` reads who can reach
it from the database, at the preview and again in its transaction. For handoffs that
is every operator and everybody with a grant, each with role, state and sign-in
version, the grants with their modes, the aliases, the host tokens and the consents of
assistants. For a person's own notes it is that account alone. The preview names an
alias by a stable reference and says whose it is, and never prints a raw path. The
plan only adds marks for what was narrower before. A flag acknowledges the access
review and cannot prove it. In the transaction that clears the isolation it first
records on each note the floor of the age cutoff and of the lowest count limit set
since the note last recorded one, and the count generation up to which that is done. A
limit that was applied once then cannot apply again to later versions. Sharing stays
off and has its own review.

Before this step, a note never answers from another stream than the one that an open
page of the console read it from: its scope is closed, or the note is gone. From this
step on it can. The console then takes away the note and an open form as soon as an
answer names another stream, before it reads again, and nothing from before may come
back when that read fails or an earlier request answers late. Where only the retained
time starts later on the same stream, the draft stays.

**Emptying.** Removing notes to open a scope is an explicit choice of the operator for
one named scope after a preview, never a default and never for all scopes at once.
With an applied plan, `reopen` can first remove the notes that the plan left unproven.
The preview shows their number, IDs and reasons. Each removal gets a deletion record
that names the recovery and its actor, which is the owner for a command on the files.
Every remaining note must then have an applied verdict to keep, or nothing changes.

`--discard` removes every note of the scope, as it does in version 2.1.0. Beside a
plan it stays a choice of its own, for one named closed scope, after `reconcile` and
with no cleanup pending. It has its own preview, which binds the action, the notes as
they are and what was read about access. A note that differs from the plan never
brings it about. It goes neither with `--all` nor with the removal of unproven notes.
Its transaction writes the deletion records and ends the verdicts of that scope.
Opening without it still needs an applied verdict to keep for every note that is left.

**What it cannot do.**

- Know what the hub last used. It trusts that the file at the hub's path is that
  database. This also holds for a copy of the target that somebody puts back by hand
  after its plan was bound.
- End the record for an older binary, which does not know it. If an older binary
  starts the installed file and somebody then puts back a raw copy of that file from
  before its first start, the plan of that copy binds. Restoring a prepared copy is
  safe there, because marking the copy deletes its plan.
- Stop whoever can write the files from changing the database, the record or the plan.
- Use a damaged old database. The command refuses what it cannot bring into one file.
- Judge after the wrong backup. The database that a second run would replace is then a
  restore that nobody resolved, so the command refuses. Installed without judging, the
  right backup keeps its notes closed.
- Judge across a change of version. The old database must have the schema of the
  binary.
- Judge on a computer without the old database. With no database at the path the
  command refuses. To move a hub, move its stopped database file.
- Judge a restore afterwards. A copy that was installed without a plan never gets one,
  also not from a later version. Its notes can only be removed.
- Prove a deletion that is older than its record. After 30 days the record is gone. A
  backup from before the deletion then holds a note that stays unproven.
- See a hub that opened the target through a hard link or another mount. The hub's lock
  goes by path. On Windows the old file has to be closed before the rename, so only
  that lock holds there.
- Open notes after an interruption between the replacement and the plan.

## Migration and rollback

The reviewed `main` at `0c94d0cc` uses schema 54. Allocate the next migration at
implementation and record the actual source and target numbers in the rehearsal. Add
tables and indexes and initialize the stream binding atomically.
Do not reinterpret mail, claims or grants. An interrupted migration must leave a usable prior
schema or a complete new one. Test both outcomes and rerun startup. Ship behind a
deployment switch for rehearsal. Initialize creation generations for existing scopes
before activation and for new scopes at creation. Repositories inherit the participation
default on rollout. Old clients keep their existing contracts. A new client
on an older hub reports the feature unavailable and leaves ordinary coordination usable.

Turning off notes stops reads and edits. Retention continues outside isolation. Keep
deletion available to the account holder for preferences and to the operator for
repository notes. Offer a confirmed whole-scope purge without reading names or bodies.
Return the current stream ID and creation generation in the authorized purge preview.

For a binary rollback across this migration, follow the
[compatibility procedure](../compatibility.md) and [restore runbook](../deploy.md#retention-and-restore-adr-006).
Record both image digests, migration files and schema versions. Rehearse the whole procedure
with the target binary on an isolated copy before rollout. For rollback, stop the hub,
preserve the current database separately and prepare a copy of the pre-upgrade backup.
Keep host-token enforcement and its deployment marker. On the enforced deployment use
the rollback binary's `iris admin mark-restored --require-host-tokens <database>` on
that stopped copy before running the restore check. Verify the marker. Complete
[named-console recovery](../console-activation.md#restore-a-database-with-browser-access-isolated)
and verify the new stream, grants, clients and health before reopening. This loses **all**
post-backup writes, including mail. Never put the old image on the migrated database.

## Delivery and evidence

After review, use small pull requests. Start with the store contract, migration and restore
drill. Add handoffs in the console and local MCP, then the remote tools, consent and
account preferences. Keep deployment disabled until the access matrix, upgrade and
rollback have been tested on an isolated copy.

Use synthetic notes through real entry points. Have a new client discover a task without
prior mail. Race two creators of one key and two writers of different keys. Deny a
write with read rights alone. Exercise remote access with old grants, refresh, scope
removal, role downgrade and a disabled server switch. Try an ID from another readable
project. Block MCP in one project and keep it available in another without changing
catalogue discovery. Compare local and remote member reads with `ro`. Hold the writer
and try cold local reads with valid, stale and revoked credentials and token usage due.
Verify that each outcome completes through the query-only path and leaves the binding
and durable token diagnostics unchanged. Repeat through each interface with a valid
session. Read through a kept binding and through one that the hub finds, at and below
the session's end marker and below the live generation. Read through a kept successor
that no hook has seen, with a valid, a changed and a missing exact record, with a dead
parent and with a check that runs out of time. Read without naming a session in a
root's process, in a sub-agent's and in one in legacy mode. Read while a registration
waits to be finished, through the binding that the process kept and after a lookup
that finds the same Execution. Verify that a refusal reaches no note route and changes
no file of the session and no log. Check that an eligible local agent
and connected assistant can exchange a new task without an operator creating it. Deny
attempts to address a console-only object, calls outside Git and stale sessions after
access is withdrawn. Cover hostile
text, two simultaneous writers, lost replies, revoked access, cross-project and cross-account
reads and writes, disabled accounts, stale Executions, and no leaks through search or counts.
Check the example above, a clock rollback, tied timestamps, age and count independently
and together, an old current version, reads exactly at and immediately before the cutoff,
a correction that would expire itself, deletion followed by historical lookup, merge,
retirement and restore. Test a delayed create after deletion and rate limits.

With a count limit of two, record open A at `t1`, then open B and a withdrawal at
`t2`, then open C at `t3`. Expect floor `t2` and the withdrawal as the boundary.
Queries for `(valid_at, recorded_at)` at `(t3,t2)` and `(t2,t3)` return withdrawn,
and `(t3,t3)` returns C. Either argument before `t2` returns `history_expired`.

Test both scope quotas and exact UTF-8 byte limits. Verify that a withdrawal retains
its slot, existing entries remain writable and deletion frees a slot for a new key.
Refresh a creation generation from a later page and check a delayed retry.
Check explicit timestamps against a retained head timestamp after rolling the clock back.
Test the midnight timer, coalescing and a failed advance. Start with a clock ahead by
more than the age limit. Verify no expiry before confirmation. Try a mismatched day.
At UTC rollover, check that a revoked caller learns nothing about the delay. Authorized
reads and edits return `temporarily_unavailable` without changing the stored day.
Crash before maintenance commits and reopen with the clock set back. Only the previous
durable floor applies. Repeat after maintenance commits and a read reports expiry.
Reopen with the same clock rollback and verify that the expired interval stays unavailable.

Lower and raise limits around repeat sweeps. Restart midway and update at the durable
head after pruning. Lower the limit and raise it again while a scope is isolated,
restart during the sweep, and open the scope. Verify that the sweep completed without
it and that no version is readable that the lowest limit had cut off.
Disable destination sharing on merge even when the source has
no notes. Fail the restore transaction once and retry. Restart and toggle the feature
while isolated. Test missing evidence, recreated names, changes in access, a pre-restore
update with the same head and a purged scope. Verify text remains hidden until clearance
and a later deletion still applies to every historical read. Cross midnight on a
restored copy with a stricter backup policy and pending count cleanup. Verify that only
the recovered live policy and effective floors can advance retention.

Exercise a lost deletion reply and a final snapshot between purge or retirement
batches. Restart during the drain and verify that the pending scope stays inaccessible
and its notes stay logically deleted. Race registration and setup against the start
of retirement. Register from the same checkout during the drain. Verify the new ID and
its defaults, that no lookup finds the old one, and that the last step of the drain
changes nothing of the new one. Restore with an eligible isolated scope and a separate
pending drain.
Verify that the drain resumes and automatic retirement of the other scope waits.
Lose a purge reply, repopulate the scope and retry the original
confirmation. Verify that the new entries survive.

Check a marked note backup and copies with missing or unreadable markers, with notes
disabled. Check that an invalid note backup fails before preparation or startup.
Verify that only an identified pre-notes backup can take the existing warning path.
Start an older binary on a marked note copy and verify it consumes the marker. Then
start the note-aware binary and check isolation. Rehearse a reviewed candidate
followed by another backup and a second marker on the target. Reject clearance for
the previous stream.

The restore check has to pass the rehearsals of this paragraph and the next three.
Rehearse the step that replaces the database with an error and a stop after the
second name, after the rename, after the directory sync and before the plan commits.
Each time the path holds the complete old database or the marked new one, with its
notes closed. Use committed data that is only in a WAL, and a rollback journal that a
broken-off write left, for the prepared copy and for the old database. The command
brings them in or refuses, and neither file has a `-wal`, `-shm` or `-journal` file
beside it at the rename. Block the old database with a reader and expect a refusal,
also without judging. Run the command with no database at the path and expect a
refusal before any other work, also without judging. Verify that the record and every
temporary copy of it have the owner and mode of the database. Replay a candidate on
another path, a replacement, a second replacement, the same backup twice and a second
run before the first start. After a first start by this binary, put back a raw copy of
the installed file from before that start and verify that nothing binds. Run `backup`
and `mark-restored` of a release from before the plan on a file that has one, and let
such a binary consume the marker. The plan is gone each time. After a start of that
binary, restore a prepared copy of a file from before that start and verify that no
plan binds.

Fail the record at both points. Make it unreadable, and verify that the start fails
and leaves the old stream, the marker and the plan. Remove it then, and verify that
the hub starts, the plan is gone and the notes stay closed. Make the rewrite of the
record fail after the commit, and then only the last sync of its directory. Verify
that the hub does not serve, that the marker is used up, that `reconcile` and `reopen`
do not use the plan, and that the next start completes the record without binding
again or changing the stream.

Apply a count limit before later versions are written and verify that it is not
applied again. Open a note that missed a limit and verify that it gets its floor first.
Tighten the limit between `reconcile` and `reopen`. Apply, reopen and edit, then
preview and apply again, and verify that the open scope is unchanged. Change one note
and verify that only its scope fails. Run a drain after the first start. Stop between
two scopes of an apply, before the limits are installed. The new preview shows what is
done and what is left, and nothing is applied twice. Remove the unproven notes of one
scope and verify that every remaining note has an applied verdict to keep. Empty a
scope in which a note differs from the plan with `--discard`, and open it. Verify that
this needs a preview of its own, that it goes with neither `--all` nor the removal of
unproven notes, and that the verdicts of the scope end with it. Change a
grant, a mode, an alias, a host token and a password after the comparison and verify
that the preview shows each change. Change each after the preview and verify that
`reopen` changes nothing until a new preview. A stale digest changes nothing either.

Open a note and a form in the console, restore, apply the plan and reopen the scope.
Ask for an older page of the history, and refresh. Verify that the text and the form
from before the restore go at once, and stay away when the new read fails or a
request from before answers late.

Run the normal compatibility and coverage checks on every implementing change.

## Owner decisions and proposed details

The owner answered three design questions in the WSL session on 30 December 2026.

1. **Participation.** All agents and assistants in a project participate by default.
   The access matrix above proposes how to apply this within current project rights.
   In particular the new `rw` action, OAuth scopes and deployment switches need review.
   Personal preferences were outside this question. The proposal keeps them visible
   only to the account holder.
2. **History and limits.** Use one floor for both times, no future intervals, 30 days,
   100 recent revisions and up to one boundary version. Allow 64 tasks per repository
   at up to 4 KiB each and 16 preferences per account at 1 KiB each. A busy note can
   have shorter valid-time history. At the boundary, millisecond ties collapse to a
   single winner. The proposed rollover pauses reads and edits.
   Clock errors can permanently shorten history even with the large-jump guard.
3. **Recovery.** Limit managed backups to 30 days. Keep restored notes isolated,
   verify access and reapply deletions before making them available again.
