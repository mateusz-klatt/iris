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
or setup committed before that check keeps the repository and its notes. Once pending,
finish retirement across restarts.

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
Failure must abort startup and leave the old stream, marker and notes intact.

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

Version 2.1 is narrower than the rules above allow.

- **Commands.** `iris admin notes status` and `confirm-day` use the owner-only API.
  `reconcile` and `reopen` work on the stopped target under the exclusive lock of
  `mark-restored`. They refuse an outstanding marker. No route accepts a file path.
  Authority comes from control of the target file. A preview changes nothing and
  prints one digest of what it reviewed: the command and its arguments, the evidence,
  the target stream and policy, the scopes with their generations, flags and notes,
  the planned changes and, for an opening, the access rows of the scope. A change
  names that digest. Its write transaction on the target computes the digest again
  under the lock and refuses another value.
- **Evidence.** A populated scope opens only on the final state of the replaced
  database, bound to the restored copy by the step that replaces the stopped
  database. A file that a person selects afterwards proves nothing. Neither does a
  matching stream: an earlier snapshot of the same line has it too. The surviving
  history must be proved as well. A version that the replaced line had expired,
  replaced or withdrawn must not answer as current. Raising a floor does not
  achieve that, because a read returns the newest version at or below its time.
  Absence alone proves nothing. Notes in a pending purge or retirement count as
  deleted. Until all of this holds, the scope stays isolated with its rows.
- **Without evidence,** install explicitly reviewed limits. This ends a pending
  recovery once, including a count sweep that the copy brought along. A later review
  cannot replace the live policy. New and empty scopes work again. A populated scope
  stays isolated. Emptying it is an explicit choice of the operator for one named
  scope, never a default and never for all scopes at once. An empty scope cannot end
  the global pause by itself.
- **Opening.** `reopen` requires an empty scope, or a proven one with nothing left to
  remove or raise. A flag acknowledges the access review and cannot prove it. Sharing
  stays off.
- **What it cannot do.** A deletion whose record has expired cannot be proved. The
  lock cannot see a hub that opened the target through a hard link or another mount.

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
session. Check that an eligible local agent and connected assistant can exchange a
new task without an operator creating it. Deny attempts to address a console-only
object, calls outside Git and stale sessions after access is withdrawn. Cover hostile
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
