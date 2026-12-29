# ADR 048: Search and event numbers that don't reveal hidden mail

Status: Accepted. All five slices are implemented. The per-repository search indexes
(migration `053`) merged in [#1050](https://github.com/mateusz-klatt/iris/pull/1050) on
2026-12-29. The [rollout rehearsal](#production-copy-rehearsal) passed on a disposable
copy of the hub database. The owner
[reopened the final two slices](https://github.com/mateusz-klatt/iris/issues/676#issuecomment-8187626376)
on 2026-12-29. This amends
[ADR 006](006-retention-and-restore.md) on the retention of events,
[ADR 017](017-wake-codex-by-queue.md) on the event cursor's high-water mark and stream, and
[ADR 011](011-agent-history.md) on pages of history.

## Problem

Nobody gets the text of mail that is hidden from them. Some side effects still tell them something.

- **Search time.** All mail shares one full-text index (`MessageSearch`). A search asks it for the
  word first and drops hidden messages afterwards, so a word that occurs only in hidden mail takes
  longer than a word that occurs nowhere. In SQLite alone, with 120,000 messages, that was about 33 ms
  against 0.04 ms. It concerns agents (`history`), members of the console and the remote connector.
- **Event numbers.** Events of all agents share one sequence. `/v1/events` and the attention block
  return its high-water mark, so an agent sees it rise when others get mail. The gaps between its own
  events show the same.
- **`recent_mail[].seq` in the console's overview** is the message's row number in the database. The gap
  between two visible messages shows about how many hidden ones lie between them. The connector leaves
  the field out.

An agent's search also holds the hub's only writer lock while it runs. Console and connector searches
read a snapshot and don't.

A trial (commit 92b9bde, kept in the closed PR #785) matched visible mail in Go, with a copy of SQLite's tokenizer. It wasn't
enough: hidden replies in a matching thread still changed the work, a word that occurs nowhere read all
visible mail under the writer lock, and invalid UTF-8 and NUL bytes gave other results than SQLite.

## Decision

**A search reads only an index or messages that the caller may see in full, and the numbers that a
caller gets count only what the caller may see.**

### 1. The overview's number

The overview gets one number for the account under a new field name, `visible_mail`: the account's own
count of the visible mail that has arrived, which the console's watch already sends. What it rose by
since the last overview is how many of the newest messages are new, and the web client compares only this
field. `seq` leaves the answer for members. A member's tab that is open during the upgrade keeps its old
script, which knows only `seq`, so in the mode for every message it stays silent until a reload, also for
mail to its reader. An operator sees all mail and keeps `seq`, so their tab goes on. The new name keeps
the two kinds of number apart after a rollback. The new script accepts an answer without the field, and
starts a new baseline when the field returns.

When access changes between the same two overviews, a new message and one that access reveals look
the same, so the sound can be that of another visible sender.

### 2. Event numbers for each agent (built, migration `051`)

`Agent` gets `event_seq` and `pruned_through` counters, and `Event` gets a nullable `agent_seq`
with unique index `event_agent_seq(agent_id, agent_seq)`. An event for an agent raises that agent's
counter in the same transaction (`UPDATE Agent ... RETURNING event_seq`) and takes its value;
`repoEvent` advances every non-retired agent in the repository inside the same statement. (Since
v1.9.1 nothing writes an event to a whole repository, and `repoEvent` is gone, #974.) The global
`Event.seq` stays inside the hub.

- **What uses the new numbers:** event cursors, `high_water`, the attention identity,
  `Delivery.attention_seq`, the saved cursors of monitors, and the queries for replay and freed paths.
- **`attention_seq`:** the trigger of migration 023 writes the global number. It stays for older hubs. The
  new hub sets the agent's number itself, in the same transaction.
- **Per-agent stream ID:** each agent gets a deterministic UUIDv8/RFC-variant stream derived with
  SHA-256 from `(hub stream, agent id)` (no extra column stored). Rotating the hub stream on a
  marked restore rotates every agent's stream automatically, and moving a session to another agent
  presents a new stream so existing clients reset cleanly without client changes.
- **Reset:** a client is reset when its cursor is below `Agent.pruned_through`, above
  `Agent.event_seq`, or from another stream. Today's rule works with the lowest event left, which
  for one agent is often none, and would announce old mail again.
- **Retention:** `Sweep` computes the active-cursor floor per agent with
  `WITH floor(agent_id,seq) AS MATERIALIZED (...)` (preventing SQLite from turning `floor` into a
  correlated co-routine per event), advancing `Agent.pruned_through` before deleting expired rows.
  Otherwise one new agent with a low cursor would stop early pruning for everybody. Events without
  an agent go after one hour, because no cursor waits for them and there are many. Events of an
  agent without a cursor stay for the full seven days, or freed paths would leave its attention
  block after an hour.
- **A new agent** starts at 0.
- **Upgrade and rollback epoch:** migration `051` initializes `FeatureEpoch('event_numbers')` in
  pure SQL (`COALESCE((SELECT boot_epoch FROM Meta WHERE id=1), 0)`) so `migrateSchema` works when
  `t.s == nil` during offline restore checks. On `Open`, a mismatch between `Meta.boot_epoch` and
  `FeatureEpoch('event_numbers')` repairs every `NULL` `agent_seq` row and raises every agent's
  `event_seq` and `pruned_through` before `boot_epoch` increments and `FeatureEpoch` is updated in
  the same transaction.

### 3. Agents search their own mail, in bounded steps (built)

An agent may search only mail that it sent or received. So the hub:

1. checks the caller in a short write transaction, as today, because that check also credits a stalled
   hub and records the use of old tokens;
2. reads a batch of the agent's own messages from a read snapshot, newest first, without the writer
   lock;
3. puts the batch into an FTS5 table of a private in-memory database and matches there, which gives
   SQLite's own rules for words, phrases and broken text;
4. stops when the page is full, or after a fixed amount of mail.

When it stops at the limit, it returns what it found, possibly nothing, with a `next` that names the
last message it read. The default limit is 1,000 messages or 4 MiB of subject and body text,
whichever comes first. The hub runs at most two such searches at once and one for each agent.
Others wait until their request's deadline.

### 4. One table says which repository sees which message (built, migration `052`)

`MessageScope` has a row for the repository that a message comes from and for each repository of its
recipients. This is today's visibility rule, written down instead of worked out for each message. It has
indexes on `(repository_id, created_ms, message_id)`, `(repository_id, thread_id, created_ms)`,
and `(repository_id, arrival_seq DESC, message_id)`.

- **Triggers keep it current,** so an older hub does too. They cover new messages and deliveries, a
  delivery handed to an agent of another repository, a repository merge and `forget`. Its references
  cascade on deletion.
- **A repository's row goes** only when the message doesn't come from there and no other recipient is
  there.

Thread listing and detail start with the repositories the reader can access. The count, date, unread
number, subject, participants, authors, page cursor and participant filter share that scope. Each
message contributes once, even when several repositories expose it. The full-text lookup uses
the repository indexes described below.

Member fleet overviews select the visible roster from current grants. For each admitted agent,
the overview reads its executions and last send, and counts its unread deliveries through
recipient indexes. The human unread total also starts at granted repositories.

`MessageArrival` assigns a persistent arrival sequence, starting in existing rowid order and
advancing as messages are inserted. Each recent-mail window reads up to 32 entries from each granted
repository in arrival order, then takes the newest 32 distinct messages. Clock changes leave that
order intact. The sequence stays inside the hub for members. The unscoped operator keeps its
bounded reverse rowid walk.

### 5. Members and connectors: one search index for each repository (built, migration `053`)

- Each repository gets its own FTS5 table when its builder first runs. A numeric catalog ID names the
  FTS table and its external-content view. The view selects the repository's `MessageScope` rows
  and reads their text from `Message`. FTS uses `MessageArrival.seq` as its row key.
- Each writer batch adds up to 250 pending scope rows. The synthetic measurement chose this limit
  to bound writer hold time. Indexed markers and postings commit together. Once the catalog exists,
  a foreground write also maintains its index, including arrivals during the build.
- A search runs on the index of each repository that the account may read. It merges the results by time
  and message ID, and takes a message that two repositories see only once. It never opens the index of
  another repository.
- Members still get results by time, not by relevance. Scores from different indexes don't compare.
- **Every removal captures the original terms before the scope or message is deleted.** The writer
  applies FTS removals before any insertions for the changed index, within the same transaction.
  This covers `forget`, delivery changes during handover, and changes of repository membership.
  Each scope row records whether it has a posting. The queue retains the first copy of old text
  until the writer drains it. A deferred foreign key makes a commit with an undrained queue fail.
- **A search checks each hit against `MessageScope`,** so an entry that was left behind never
  shows a message from outside the repository.
- **A merge** drops the source's index and retires the destination's previous index. A new build
  indexes the combined destination scope.

Operators see all mail, so they keep the shared index and relevance.

Startup reconciles the feature epoch and restore marker in one transaction, a background
builder drains pending batches without waking mail streams, and member and connector searches
route exclusively through ready per-repository indexes.

### Upgrade, rollback and return

- **No event number goes back at the upgrade.** Each counter starts at the global high-water mark of that
  moment, existing events keep their number, and `pruned_through` starts just below the lowest event
  left in the whole table, or at the global mark if none is left. This matters because ADR 017 takes a
  mark below a remembered cursor as proof of a restore.
- **An older hub** uses `MessageSearch` and the global sequence, which both stay. `Meta` and `Cursor` gain
  no column, because older hubs insert into them by position. Otherwise they couldn't start, or couldn't
  save a monitor's cursor.
- **The return.** Every start raises the hub's `boot_epoch`. The new hub saves the epoch of its own last
  start in a table of its own, so it can tell that another binary has run since. Event numbers and search
  indexes each save their own epoch, and a hub writes only those of the features that it maintains.
  Otherwise a hub with the first feature alone would hide from a later one that it has run. Then:
  - events without an `agent_seq` take their global number, and `attention_seq` stays as it is;
  - every agent's counter rises to the global mark, not only that of agents with new events, because
    the older hub gave its mark to all of them;
  - every agent's `pruned_through` rises as at the upgrade. A client that slept through both changes is
    then reset, and doesn't miss mail whose event the older hub wrote and pruned;
  - the repositories' search indexes are dropped and marked as not ready. An older hub's `forget` doesn't
    clean them, and SQLite can give a forgotten message's row number to the next one.
- **One transaction** at the start holds the comparison, these repairs and the saved epochs, so a crash
  during the start undoes them together. Migration `051` seeds the current event-number epoch.
  Migration `053` seeds an inactive search epoch. A serving hub records the current search epoch
  after reconciliation.
- **Building an index** runs in small batches, so the hub starts quickly. Until a repository's index is
  ready, a search that needs it answers `unavailable`, and never falls back to the shared index. The same
  holds after a merge and after a restore.

## What changes for people and agents

- **Agents:** a search can return few or no results and still have `next`. The tool description has to
  say that an empty page with `next` isn't the end. Old mail takes more calls to find.
- **Members and connectors:** the same results as today, except while an index is being built.
- **Monitors and wake:** no change in the protocol. Numbers still rise within a stream.

## What this cannot do

- **Equal time.** All callers share one process, disk and cache. A patient caller may still learn that the
  hub is busy. The promise is that the work of a search doesn't depend on what hidden mail says.
- **The size of the hub.** The message table and the database grow with everybody's mail.
- **Shared tree depth.** The depth of a shared B-tree depends on all mail, hidden mail too, so a lookup
  can cost a page more.
- **Mail that a caller may see.** A member can search everything in a repository that they may read.
- **Deleted index pages.** Forgetting a message removes it from search, but remains of single
  words can stay in old FTS5 index pages, the WAL and retained backups until FTS5 merges its pages
  or the backup is deleted, so `forget` is not physical erasure.
- **Operators and the owner** see all mail, so nothing is hidden from them.
- **One session as two agents (resolved in slice 2, migration `051`).** The second slice derives a
  per-agent UUIDv8 stream ID from `(hub stream, agent id)`. Moving a session to another agent
  therefore presents a new stream without storing another column or changing clients, at the cost
  of one re-announcement of pending attention at the upgrade and at each change between an older
  and a newer hub.

## Other ways considered

- **Hiding the time with a delay.** It makes every search as slow as the slowest, and the load still
  shows.
- **Asking the shared index for the word and the repository together.** SQLite still reads the word's
  full list.
- **The repository's name in front of each indexed word.** It needs a copy of SQLite's tokenizer and
  loses the snippets.
- **The bounded search for members too.** No new indexes, but a member's repository can hold a hundred
  thousand messages, so old mail would take a hundred calls.
- **Encrypted cursors.** Clients compare cursors as numbers, so their order has to stay visible, and
  with it the gaps.

## Tests

1. For an agent, a member and a connector: a word that occurs only in hidden mail reads the same
   database pages as a word that occurs nowhere. The same for a thread with hidden replies, the filter by
   participant, and opening a thread.
2. Results and snippets match those of the shared index after its visibility filter, also for invalid
   UTF-8 and NUL bytes.
3. An agent's search doesn't hold the writer lock while it reads mail, and stops at its limit with a
   `next` that loses and repeats nothing, also when the page is empty.
4. A merge, a handover to another agent, also in another repository, a change of access and a `forget` are
   visible in the next search. A word of a forgotten message finds nothing, also when its row number is
   used again.
5. Mail to others changes nothing that an agent gets from `/v1/events` or the attention block, and no
   number in a member's overview.
6. At the upgrade no client sees a number go back, and no monitor, Codex wake or Kimi wake announces mail
   that it knew about.
7. An older hub runs on the new schema (`make compat`), gives out cursors, writes and prunes events, and
   forgets a message. After the return no wake is lost, pending mail is announced at most once more for
   each change of hub, and search is right. The same with a hub that has only the second slice.

## Order of work

Each slice is its own pull request with two readers.

1. The overview's number (built).
2. Event numbers for each agent (built, migration `051`, PR #967 + compat/docs PR).
3. The agents' search (built, PR #970). It needs none of the tables below, and frees the writer lock.
4. `MessageScope` for envelope lookups, including the overview (built, migration `052`,
   [#1034](https://github.com/mateusz-klatt/iris/pull/1034)).
5. The repositories' indexes (built, migration `053`,
   [#1050](https://github.com/mateusz-klatt/iris/pull/1050)).

## Production-copy rehearsal

On 2026-12-29, the rehearsal on Holzera upgraded a stopped copy of the production
`v1.9.4` database (schema `51`, 366,784,512 bytes) with the CI image for #1050
(`c8c0b410`, schema `53`). The rollback image was the published `v1.9.4`. The scratch hub
had at most one CPU and a low CPU share on a host with about 5% idle CPU.
[Production-copy report](https://github.com/mateusz-klatt/iris/issues/676#issuecomment-8197620064)

| Measurement | Result |
| --- | --- |
| Upgrade to schema `53` until the hub answered | 17.7 s, compared with 24.0 s in an earlier attempt |
| Search index build | 44.6 s for 24 repositories and 67,552 entries, with zero pending entries |
| Database size and WAL | 366.8 MB to 450.1 MB, plus a 44.9 MB WAL until the next checkpoint |
| Client-observed writes during the build | 120 writes, median 108 ms, maximum 1,436 ms, zero failures |
| Client-observed writes after the build | 20 writes, median 29 ms, maximum 114 ms |
| Image-only rollback to `v1.9.4` on schema `53` | Answered in 0.9 s, accepted a message and passed SQLite `quick_check` |
| Re-upgrade after the older hub | Answered in 4.0 s and rebuilt all indexes in 41.0 s. Member search found the message written by `v1.9.4`. |
| Rollback using the pre-deploy copy | Restored schema `51` and passed SQLite `quick_check`. Shared FTS index integrity was not separately measured. |
| Clean restart or marked restore startup | Startup time was not reported for those cases. |
| Longest writer lock hold for one batch | Not measured on the production copy. The synthetic 250-row prototype on WSL ext4 reached 42.9 ms. [Synthetic report](https://github.com/mateusz-klatt/iris/issues/676#issuecomment-8190800464) |

A message between two repositories is indexed three times, counting the shared index.
The rehearsal used the CI image for #1050. The source prepared for the separately built signed
release (`daa4dc89`) has the same migration `052` and `053` files. The release notes record the
signed `v1.9.4` rollback image digest, and the deployment record names the digest of the new
image. Apply the exact-pair conditions in the
[deployment runbook](../deploy.md#migration-053-rollback-exception).

## Open questions

- **Agent search limits.** Measure how the current search limits behave on a representative
  copy of deployed data.
- **Whether agents in one repository need hiding from each other.** ADR 011 says that agents of one
  operating system user trust each other. If that is enough, they could use their repository's index, and
  the third slice would shrink to leaving the writer lock. This ADR hides them, because `history`
  promises an agent only its own mail. The seats voted for that before the third slice, 4 to 0.
- **Backups.** SQLite may renumber rows in `VACUUM INTO`. The shared index already relies on that not
  happening, which has to be checked.
