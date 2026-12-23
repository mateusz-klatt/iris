# ADR 047: A clock for retry records that no wall-clock step can move

Status: Accepted and built (issue #677, migration 044). Amends decision 2 of
[ADR 006](006-retention-and-restore.md) and the retries of
[ADR 045](045-remote-mcp-connector.md#sending).

## Problem

The hub keeps a record of each keyed write, so that a client that lost the answer can repeat the
call without doing the work twice. Today the age of these records depends on the hub's wall clock,
and a wall clock can jump.

- **An assistant can send twice.** The store derives a connector's retry key and accepts it for ten
  minutes on the connector clock. That clock never goes back, but it follows a jump forward. Send,
  lose the answer, let the clock jump 11 minutes, repeat: the hub sends a second message.
- **A sweep can delete a record too early.** Records of agents (`Operation`) and of console accounts
  (`ConsoleOperation`) are deleted when the wall clock says that they are a day old, and a
  connector's records when the connector clock says so. After a jump of a day, a repeat can do the
  work again.
- **The connector's limit of 10 messages a minute** counts on the connector clock too, so a jump
  forward gives a grant a fresh minute.

An earlier attempt (commit 2b923cc, kept in the closed PR #785) stamped records with one clock and aged them with another. After
a corrected jump they took days to expire, and a restart while the clock was still ahead expired
them early. One clock has to do both.

## Decision

**Retry records are stamped and aged by a retry clock that counts only the time the hub has been
running.** After the migration has given it a first value, it never reads the wall clock.

```
at start:  resume from the later of the saved value and the newest record's retry time
running:   that value + monotonic time since the start
```

- **A record carries its own time in the same commit,** so after a crash the clock can't resume
  behind a record that was stored. An edit or a send therefore saves nothing extra.
- **The clock itself is saved** by each hourly sweep, in the transaction that deletes records, and
  at a clean shutdown. The same transaction saves the connector clock's floor. A saved value never
  goes down. The save at shutdown has its own short deadline, because the hub's context is already
  cancelled then. If it fails, the hub logs that and stops anyway, as after a crash.
- **Time that the hub can't measure counts as no time:** downtime, sleep on systems whose monotonic
  clock stops, time under an older hub and, after a crash, the running time since the last save or
  record, at most about an hour if the sweeps succeed.
- **So a record is never taken for older than it is.** It can be taken for younger, by the time that
  wasn't counted.

That is the safe direction. Too young means that a record lives longer than needed. Too old means
that the work is done twice.

### What uses it

| Use | Rule on the retry clock |
|---|---|
| Deleting records of agents, console accounts and connectors | older than 24 hours |
| Finding a connector's earlier identical send | at most 10 minutes old; of those the greatest `retry_ms`, then the greatest key |
| A connector grant's limit | 10 new messages in the last minute |

The lookup must not take the latest key first and then check its age. v0.14.0 could store a key
ahead of the clock it later resumed from, and such a key would hide a newer record.

Everything else keeps its clock. Connector tokens, codes and requests stay on the connector clock:
for a credential the safe direction is the opposite one, because it must not live too long. Leases,
claims, events and message times don't change.

### Storage

A migration adds:

- a nullable `retry_ms` without a default to `Operation` and `ConsoleOperation`, and an index on it
  in each;
- an index on `ConsoleOperation(account_id, retry_ms)`, limited to connector keys;
- a table `RetryClock` with one row, the saved value.

`created_ms`, the layout of a connector's key and the indexes of migrations 017 and 043 all stay.
Older hubs age records by them, and name the indexes of 043 in their queries: without these, their
connector sends and sweeps would fail after a rollback.

The first value of the clock is the later of the wall clock and the connector clock's floor. Any
number would do. This one keeps the values readable as times.

### Records without a retry time

They exist after the migration, and again when an older hub has run on the database. At every start
the hub stamps each of them with the current retry time, in the startup transaction, after it has
loaded the connector floor and before it serves.

They count as new, with no exception, so none expires early. Each upgrade, and each return after a
rollback, therefore has three effects:

- every record that the older hub still held lives up to a day longer;
- the same words sent on purpose through a connector within the first ten minutes count as a retry, and
  aren't sent again, if the older hub still held a record of them;
- each send that the older hub still held uses up one of the grant's ten in the first minute.

Records stamped at the same start have the same age, and the greatest key decides between them. A key
that v0.14.0 stored ahead of its clock can then win over a newer identical message. The repeat gets the
older message's ID, but nothing is sent twice.

An earlier draft avoided the second effect by judging old connector records by the connector clock.
That clock keeps a jump that was corrected before the start, so the hub could send twice.

## What changes for people and agents

- **A lost answer can be retried safely** whatever the hub's wall clock does in between, also across
  a restart and also while the clock is wrong.
- **An identical message through an assistant can count as a retry for longer than ten minutes,** by
  all the time that wasn't counted. This has no fixed limit: a hub that crashes again and again, before
  it has counted ten minutes, can hold the same words back for days. The assistant gets the first
  message's ID, so the answer looks like a success. Different words always send a new message.
- **The connector's limit** can hold a grant back longer for the same reason.
- **Records live longer on a hub that is often off.** A day of counted time still bounds them. Until
  then, an agent that uses an explicit key again gets the old result or `key_reused`, and retired
  agents and empty repositories wait longer for their removal, because it waits for these records.

## What this cannot do

- **A client's own clock.** For `send`, `iris mcp` derives a key from the call, the Execution, its
  generation and a ten-minute window on the client's wall clock. A repeat in a new session or across
  the window's edge, or a jump of that clock, makes a new key, and the hub sends again. An explicit key
  avoids the last two. The window is in the client, so it needs a change of its own.
- **Reading.** The record proves that the hub stored the message once, not that somebody read it once.
- **A restored backup.** The clock resumes from the backup's value, and records made after the backup
  are gone with the messages they describe.
- **A rollback.** An older hub ages records by the wall clock and the connector clock again.

## Other ways considered

- **The smaller of wall time and running time passed.** Across a restart it still has to believe the
  wall clock, which is the case that failed.
- **A system clock that counts sleep and restarts of the hub,** such as Linux's `CLOCK_BOOTTIME`. It
  would shorten the extra time after a hub restart, but it doesn't survive a reboot and isn't the
  same on every platform.
- **No table, only the newest record's time.** It is as safe, but a quiet hub would lose all running
  time since its last record at each restart.
- **Saving the clock with every record.** It adds a write to each edit and no safety, because the
  record already carries the time.
- **A retry key from the assistant.** Nothing says that a chat client repeats a call with the same
  key, and Iris can't check it.
- **Never deleting the records.** The database would grow with every edit and claim.

## Tests

Where a case applies, it runs for an agent, a console account and a connector. A connector needs a
fresh token after a jump longer than 15 minutes.

1. The wall clock jumps forward 11 minutes, then a day, between the send and its repeat: one message.
2. It jumps back a day, a sweep runs, it is corrected, a sweep runs: one message.
3. The hub restarts while the clock is ahead, and again after the correction: one message.
4. The hub is killed right after the commit: the clock doesn't resume behind the record.
5. A clean stop loses no running time. A crash loses at most the time since the last save or record.
6. A record expires after 24 hours of counted time, spread over several restarts, and not before.
7. An identical connector send after ten minutes of counted time is a new message, whatever the wall
   clock says.
8. A jump forward doesn't give a grant a fresh minute.
9. The clock jumps forward and is corrected before an upgrade: the repeat after it is one message.
10. A key from v0.14.0 that is ahead of the clock doesn't hide a record stored after the start.
11. Send, roll back, send the same words, return, repeat: the answer names the second message.
12. An older hub (`make compat`) sends and sweeps on the new schema.
13. A failed save of the clocks rolls the sweep back, and nothing is deleted. A failed save at shutdown
    doesn't keep the hub from stopping.
14. The agent that owns the newest record is forgotten, the hub is killed and starts again: no record
    left is older than before.

## Cost

An edit or claim gets one more index entry, on `Operation`, which has no time index today. A console
record also gets one, a connector record two. There is no new statement, lock or sync to disk on
that path. The implementation measures the edit path before and after, and checks the query plans.
The sweep's save and the stamping at start must not wake the event streams.
