# ADR 057 — Notes for an account or a repository

**Proposed for 2.1, 30 December 2026.** [Issue #1053](https://github.com/mateusz-klatt/iris/issues/1053).
This is a design for review by two client families and the owner. It changes no current behaviour.
The decisions at the end remain open. The 2.0 release can proceed independently.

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

### Proposed access

| Object | Read, including history | Change |
| --- | --- | --- |
| Account preference | The owning person in a named console session | That person explicitly previews and confirms each change, correction, invalidation or deletion |
| Repository note in the console | Operator or a member with current read access to that repository | Operator only initially |
| Repository handoff over local MCP | An active, authorized Execution in this repository when the operator enables agent access | Same check plus a separate operator opt-in for agent updates. Agents can create a task checkpoint and append current updates only |
| Remote MCP connector | No note access in this proposal | None |

Derive the account from the validated session, never from a requested identity. An operator
cannot read another account's preferences through these routes. A machine token, even one
enrolled by that person, cannot approve or read them. Giving selected agents access to
preferences would need a separate, revocable choice. Database and backup administrators can
still see stored text.

[ADR 014](014-operator-accounts.md) gives `rw` members send and reply rights. Publishing a note
would expand those rights. Keep that decision explicit. In every authentication mode require
a currently valid host-bound `HostPrincipal` for local MCP, a live non-human Execution on
that host and the existing machine actor and repository checks
([ADR 040](040-host-bound-tokens.md), [ADR 051](051-account-scoped-host-tokens.md)). Derive the
repository from the Execution. An account-bound member token still needs the existing write
grant for that actor, even on an agent read. A fleet token has no personal identity. Neither
token can select another repository by ID. Exclude the shared resources record and
`outside:<host>` contexts on every note route. An outside context can combine unrelated
work on a host. No existing
[connector grant](053-connector-console-tools.md) gains access. Any later remote read
needs an explicit scope, fresh consent and live grants.

Keep local MCP notes unavailable to unbound credentials, including the owner bearer
in compatibility mode. Existing coordination keeps working. An operator can enroll
a bound computer. This deliberately leaves an asymmetry for `rw` members. Enabling
machine updates allows an eligible Execution to publish an attributed checkpoint.
The same person's browser keeps its existing member rights. Giving members a new console
action would require amending ADR 014.

Inside the same store transaction, recheck current credentials, scope, object and operation
on every lookup, page, prior revision, replay and mutation. Check visibility before evaluating
a conflict or returning history bounds. Invisible and missing objects have the same response.
A revoked reader cannot learn a note's existence, size, age, author or revision. Never search
a shared index and filter afterwards. Start with exact names and a bounded list in one scope.
Keep notes out of mail search, events, notifications, diagnostics and ordinary logs.
Use the store's read-only snapshot for lists and reads, including the authorization check.
Do not pass through a preliminary writer transaction to refresh a lease or count a read.

### Explicit reads and writes

- Local MCP proposes `list_handoffs`, `read_handoff` and `record_handoff`. The hub fixes
  the object kind to a repository handoff on all three paths, including lookup by opaque ID.
  A matching name on a console-only note grants no access. Bind each call as an Execution
  tool. No caller-supplied recipient, account, repository or author. List at most 16 task
  keys per page in key order without bodies. Check access again on the next page. Use
  a single read by key or ID for text and history bounds.
- Enabling agent reads allows all eligible project Executions to list and read handoffs.
  Enabling updates requires reads. With both on, `record_handoff` can explicitly create
  a new task key or update an existing ID at its expected head. No operator seed is needed.
  Reject backdated corrections, withdrawals and deletion through this tool. Operators
  can withdraw finished tasks and delete reviewed entries in the console. Withdrawal
  still occupies a key. At 64 keys, new tasks must wait for an operator to delete an
  entry. Current tasks can still be updated.
- The console uses separate account and repository views with the usual named-session and
  action checks. Show the scope and exact text before saving. Keep agent updates visibly
  distinct from a person's entries.
- A read returns an opaque note ID, durable `head_sequence`, the matching revision if any,
  the two time bounds, provenance and an optional source commit. Put all supplied text,
  including names, source labels and author display text, in `untrusted_data` with a notice.
  Render plain text. Never resolve a supplied URL or evaluate its content. Allow no secrets,
  credentials, session material, raw tool output or transcripts. The UI can warn about this
  rule. It cannot reliably detect every secret.
- Creation requires an explicit create operation on an unused key. For an eligible writer
  every list page, including an empty first page, returns the current opaque creation
  generation for this scope and kind. A single fresh page suffices to refresh a stale
  generation. Check the intended key by exact lookup before retrying. Never automatically
  replay a create with the new generation. Require a match and rotate it atomically on
  create or delete. Retain the generation even when empty.
  Seed the generation in the transaction enabling the kind for that scope, before the
  first list can succeed. Rotate on restore, purge or changes to sharing. A delayed
  create with the old generation cannot resurrect deleted text. A new, deliberate
  create can reuse the same name and text. Iris cannot infer intent after deletion.
- Subsequent writes require the note ID and expected **head** revision. Check and append under the
  writer lock. Two writers at the same head yield one success and one conflict. Re-read
  and review before changing a newer head. If the reply is lost, read back before retrying.
  Store no replay copy of note text. Recreating a deleted name gives it a new ID.
- The hub assigns a strictly increasing per-note sequence and recorded UTC milliseconds.
  Record the authenticated account or an opaque reference to the host credential, never
  the credential itself. Attribute machine writes to the selected Execution and client.
  A host credential can act for multiple eligible Executions on its host. Attribution
  cannot prove which process wrote the text. Keep provenance independent of session
  retention. Accept `source_commit` only if absent or exactly 40 or 64 lowercase hexadecimal
  digits. The source commit is a claim by that author. Iris does not verify it.
- Limit agent updates, including creates, to six attempts per Execution in a rolling minute.
  Reject excess calls before they queue for the writer. Use bounded in-memory accounting,
  shared across connections, and check the actor again in the transaction. This reduces
  accidental loops. Restart resets the counter and separate Executions have separate limits.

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

Propose a configurable 30 days and 100 recent revisions per note, plus at most one boundary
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
the remaining notes in small batches. Refuse another count change until that sweep has
completed durably. A later increase cannot revive a discarded interval. Raising age
leaves the persisted cutoff in place until the new window catches up.

This works because every finite interval recorded by F has ended by F. Every open interval
recorded by F has already started. The winner among older versions is therefore constant for
every supported V. All later edits remain available to override it according to R. Scheduled
changes or future endings would break this argument. Keeping independent windows for V and R
could require many older segments. Either extension needs a different storage bound.

## Storage, cost and lifecycle

One additive migration creates `ScopedNote` with exactly one owning account or repository,
an opaque ID, an immutable kind, a name unique within its scope and kind, `head_sequence`,
`last_recorded_ms`, floor and next cleanup time. Index names by scope and kind, with
separate indexes for repositories and accounts. Index cleanup time. A child `NoteRevision` stores the fields above with a unique index
on note ID and sequence. A repository setting records the two opt-ins, both off initially.
Keep scope generations, clock state and the content-free deletion audit in the same
migration. Use restrictive owner references and cascade revisions on deletion. Store the
current body once. Scan a note's retained versions in descending order for an as-of read.

Propose 16 names per account and 64 per repository. Start with handoffs as the only
repository kind. Before adding console-only project notes, partition the quota by kind.
A shared capacity error could reveal how many hidden entries exist. Allow 4,096 UTF-8
bytes per handoff and 1,024 for other bodies. Limit names to 64 lowercase ASCII letters,
digits, dots, underscores or hyphens. Allow one optional full commit ID. Enforce all
limits in the write transaction.

Do age cleanup in small transactions, one due note at a time, rechecking after acquiring
the writer. Keep read checks independent of cleanup progress. No history import, full-text
index, hook writes, automatic summaries or periodic rewrites of unchanged notes.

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
  Drop source settings even for an empty source. Keep destination notes under their
  existing owner, but disable both destination opt-ins and rotate creation generations
  in the merge transaction. Moved Executions must wait for an operator to re-enable
  access. Never copy settings to a reused name.
- Ordinary SQLite deletion can leave bytes on free pages until reuse and in the WAL.
  Propose a 30-day limit on operator-managed backups, including preserved database and
  WAL copies before rollback.
  Enable notes only where the operator can enforce and document that limit. Unmanaged
  copies and exports can survive indefinitely.

A normal restart or forward upgrade preserves notes. A restore can resurrect deleted
content. For snapshots containing notes, exclude the [plain copy rollback](../deploy.md#going-back-with-a-plain-copy).
It bypasses the restore marker. At startup `iris serve` cannot distinguish an unmarked
file swap from an ordinary restart. The operator must verify the marker before starting
any restored copy with notes, even if the check only warns when the marker is absent.
Have restore checks report aggregate counts without text.

On a marked restore, clear both sharing settings and rotate all creation generations
in the transaction consuming `RestoreMarker`, even when notes are disabled. Include the
chosen content treatment in that transaction. Failure must abort startup and leave the
old stream, marker and notes intact. Two choices remain for the owner.

- **Purge both scopes** prevents deleted content resurfacing. It loses wanted preferences
  and handoffs at the point when recovery might need them most.
- **Preserve both scopes in isolation** keeps the backup's notes. Keep ordinary access off
  until restored rights and post-backup deletions have been reviewed and reapplied.
  An incomplete deletion record can bring old information back. If a scope cannot be
  reconciled, purge it before reopening.

## Migration and rollback

At the reviewed base `60c83caf` the schema is 53. If it is unchanged at implementation,
add `054.sql` and advance to 54 atomically. Otherwise allocate the next migration and record
the actual source and target numbers in the rehearsal. Add empty tables and indexes.
Do not reinterpret mail, claims or grants. An interrupted migration must leave a usable prior
schema or a complete new one. Test both outcomes and rerun startup. Ship server support
disabled before clients can opt in. Old clients keep their existing contracts. A new client
on an older hub reports the feature unavailable and leaves ordinary coordination usable.

Turning off notes stops reads and edits. Retention continues. Keep deletion available to
the owning person for their account and to the operator for repository notes. Offer a
confirmed whole-scope purge without reading names or bodies when reads are disabled.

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
drill. Add the repository handoff through local MCP and the console together behind the
disabled setting. Then add personal preference approval and history. Rehearse upgrades and
rollback on a copy before enabling either scope.

Use synthetic notes through real entry points. Have a new client discover a task without
prior mail. Race two creators of one key and two writers of different keys. Deny agent
creation with reads alone, attempts to address a console-only object, calls from outside
Git and stale sessions after an opt-in is withdrawn. Cover hostile
text, two simultaneous writers, lost replies, revoked access, cross-project and cross-account
reads and writes, disabled accounts, stale Executions, and no leaks through search or counts.
Check the example above, a clock rollback, tied timestamps, age and count independently
and together, an old current version, reads exactly at and immediately before the cutoff,
a correction that would expire itself, deletion followed by historical lookup, merge,
retirement and restore. Test a delayed create after deletion and rate limits.

Test creation at capacity, refreshing a generation from a later page and a delayed retry.
Check explicit timestamps against a retained head timestamp after rolling the clock back.
Test the midnight timer, coalescing and a failed advance. Start with a clock ahead by
more than the age limit. Verify no expiry before confirmation. Try a mismatched day.
At UTC rollover, check that a revoked caller learns nothing about the delay. Authorized
reads and edits return `temporarily_unavailable` without changing the stored day.
Crash before maintenance commits and reopen with the clock set back. Only the previous
durable floor applies. Repeat after maintenance
commits and a read reports expiry. Reopen with the same clock rollback and verify
that the expired interval stays unavailable.

Lower and raise limits around repeat sweeps. Restart midway and update at the durable
head after pruning. Disable destination sharing
on merge even when the source has no notes. Fail the restore transaction once, retry
and verify the selected content policy before re-enabling notes.
Run the normal compatibility and coverage checks on every implementing change.

## Five choices for the owner

1. **Agent participation.** Allow explicit repository handoffs with separate read and update
   opt-ins. This makes cross-client recovery possible while keeping other notes console-only.
2. **Personal visibility.** Start with preferences visible only to the account holder.
   Sharing with an enrolled agent would need separate consent.
3. **History.** Use one floor for both times and disallow future intervals. This preserves
   one boundary version at the cost of a shorter valid-time history on busy notes.
   Reads and edits pause at UTC rollover. A forward clock error can permanently shorten
   history. A jump beyond the age limit needs an operator check.
4. **Size.** Start with 30 days, 100 recent revisions and one boundary version. Allow 64
   names per repository with up to 4 KiB per handoff and 16 per account at 1 KiB each.
5. **Recovery.** Cap managed backup age at 30 days. Prefer a purge on marked restore
   unless subsequent deletions can be reliably reapplied before reopening either scope.
