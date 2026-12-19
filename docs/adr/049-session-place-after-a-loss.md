# ADR 049: A session keeps its place when its registration is lost

Status: implemented (2026-12-19, issue #783); accepted on 2026-12-18 by the coordinator
(holzera). Extends [ADR 032](032-repository-identity-learning-and-isolation.md) to the moment after
a loss. Amends D6 and D11 in the architecture and decision 2 of
[ADR 034](034-sessions-outside-git.md): a registration on the outside route can then create an
Execution in a repository.

## Problem

A hook reports the checkout of the event it saw. While the session's Execution is active, that
changes nothing: the Execution keeps its repository, worktree and mailbox, wherever the shell
stands (ADR 032).

Once the Execution is lost, the next hook creates a new one, and the hub places it by that hook's
checkout alone. It reads the previous Execution only for the generation number and provenance. If
the shell stands in a submodule, in another project or outside git at that moment:

- the session gets another repository and another mailbox;
- mail to its old name waits where the session can't read it;
- other agents see one name disappear and another appear;
- going back doesn't help, because the new Execution is now the active one.

This was reported on 2026-12-18 by a session on a computer that had run out of memory. It has not
been reproduced; the cause comes from reading `register` in `internal/store/sessions.go`.

Claims are not part of the problem. The hub ends every claim of a lost Execution, wherever the
session goes next.

## Decision

**A loss alone doesn't move a session out of its repository. If the same client process registers the
same session again, the new Execution gets the place of the lost one.** The points below say exactly
when.

1. **When it applies.** A hook registers a session that has no active Execution, its newest
   Execution is `lost` (not `ended`, including an ended hookless succession child), and all of this
   holds for the newest Execution of that host, client and session id that a hook has seen:
   - it is `lost`, not `ended`;
   - it belongs to a repository, not to its host's context outside git (ADR 034);
   - it names the same client process: the same process id, and start times at most two seconds
     apart, all of them known. On Linux the start time is computed from the boot time in whole
     seconds, which can move with the wall clock. A process id used again within two seconds is not
     a practical risk;
   - it has no parent, and its process runs one top-level session: the Execution is marked
     single-session, or it is Claude Code's. Cursor is left out, because its hooks set that mark
     for the IDE too, which can hold several chats.
2. **Another checkout: the session returns.** The request's checkout counts as the same one when
   its worktree key is the lost Execution's, or when its worktree path is, compared as
   `sameWorktree` does. The path counts even if the keys differ: a checkout that was deleted and
   cloned again at the same path has a new key, and the session has to get that one. Otherwise the
   new Execution takes the repository, the worktree and its key, and the
   recorded branch from the lost one. The hub learns no alias from the request, as ADR 032 says for
   an active Execution. The mailbox is the session's own there. If it was retired, or another active
   Execution holds it, the session gets another one in the same place, as today.
3. **The same checkout: nothing changes.** Registration runs as today, learning included. If the
   repository's root or aliases have changed, today's resolution decides.
4. **An event from outside git** also returns the session to its repository, and never counts as the
   same checkout, even in the old worktree's folder. A session that began
   outside git still joins the checkout it has entered once its Execution is replaced, as today;
   otherwise its edits would stay without claims.
5. **In every other case** the request's checkout decides, as today.

The hub already stores and receives everything the rule needs. There is no migration and no new
request field, and it works with clients that are already installed.

Hookless succession (`succeed`, ADR 035) already copies the repository, worktree, branch and mailbox
of the lost Execution, but not the worktree key. That stays so: the next event from the session's
own checkout fills in the current key. If such an Execution is lost while its key is still empty,
the rule takes the key from the session's newest earlier Execution in the same repository that has
one and whose worktree is the same, compared as in point 2. If there is none, the key stays empty. Without a key, claims
that take their place from the Execution count for the whole repository (ADR 037). With current
clients, claims on edited files carry the key of their own checkout.

## Why the process, and not the session start

The first idea was to return to the old place unless the event is a session start. The process
answers the real question better: did somebody start the client again?

| Case | Except on a session start | Same process |
|---|---|---|
| `cd` into a submodule, then a loss | stays | stays |
| Resumed on purpose from another project's folder | moves | moves, unless the old lease still ran (see Limits) |
| Compaction while the shell stands in a submodule, if the client reports it as a session start | moves, which is wrong | stays |
| A client without a session start hook | a resume elsewhere doesn't move | a resume elsewhere moves |
| What the hub needs | a new request field, so updated clients | nothing new |

## Cases that try to break it

- **The worktree was removed while the session ran.** The session returns to a place that no longer
  exists on disk. An active Execution does the same today. Edits are claimed in the checkout of
  the edited file (ADR 033), so they are not affected.
- **The repository was merged into another.** The merge moves Executions and mailboxes along, so the
  lost Execution already names the merged repository.
- **An Execution that the MCP process registered itself.** It may stand in another folder. The rule
  looks only at Executions that a hook has seen. If a hook later attaches to such an Execution, it
  counts as seen and keeps its place, as it does while it is active.
- **A sub-agent in a worktree of its own.** Claude Code's sub-agents are their root session to Iris,
  so today a sub-agent's hook after a loss can move the root session into that worktree. The rule
  prevents this.
- **The computer restarted, or the client crashed.** The process is another one, so the folder in
  which the client is started again decides.
- **Retention deleted the lost Execution.** Nothing is left to return to, so the request decides.

## Limits

- **A resume elsewhere before the loss.** A client exits without ending its session, and the person
  resumes the session from another folder while the old lease still runs. The active Execution stays
  in the old place but now names the new process. Today the next loss moves the session to the new
  folder; under this rule it returns to the old one for as long as that process lives. Ending the
  session and resuming it, or starting the client again after the lease has run out, repairs it.
  Closing this gap needs a stored record of the process that chose the place, so a migration.
- **A clock step of more than two seconds on Linux.** The start time is computed from the kernel's
  boot time, which follows the wall clock. After such a step the same process looks like another one,
  and the session is placed as today. The start in ticks since boot together with the boot id would
  not have this fault, but needs a new request field and a migration.
- **A checkout cloned again while the shell stands elsewhere.** After a loss the session gets the old
  worktree key back, and later events from the new clone don't replace it. Shell changes there can
  stay without claims, under worktree scope only, until an event from that checkout replaces the
  Execution. An active Execution has this fault today.
- **Codex** runs many sessions in one app-server, and only `codex exec` on Linux is recognized as
  single-session. All other Codex sessions, Cursor's, and any other session without the mark behave
  as today. The start hook's `source` field could help there, but the hook doesn't read it now.
- **A session resumed inside the running client**, without a new process, returns to its old place
  if its last Execution ran in that same process, even if the person has changed folder since.
- **A sub-agent with a session of its own** is placed as today. The hub refuses it when its parent
  is active in another repository. That happens today whenever the parent's shell has moved, and
  the rule makes it possible after a loss too.
- **A client process that the hook can't identify** gets no protection.
- **A session that has already moved** stays where it is, and a later loss keeps it there. Starting
  the client again in the right folder, after its lease has run out, repairs it.
- The rule doesn't prevent the loss. Why the registration was lost on 2026-12-18 is not known.

## Alternatives

- **Always return to the previous place.** A person who resumes a session in another project would
  stay in the old one.
- **Let the mail follow the session to the new place.** The session would still change its name and
  repository, and others would still write to the old name.
- **Ask the hook whether the old checkout still exists.** The hub can't look at the disk, so this
  needs a second request within the hook's deadline, for a case that does little harm.

## Tests it needs

Each starts with a session in checkout A whose lease has expired, except where it says otherwise.

1. The next hook comes from a submodule, from an unrelated repository, from another worktree of the
   same repository and from outside git. Each time the session keeps its repository, worktree, key
   and mailbox, reads the mail that waited there, and A's repository learns no alias.
2. The same for a loss when the recovery window after a hub restart runs out.
3. Another process id, or the same id with a start time more than two seconds away, registers from
   B: the session moves to B. At two seconds, earlier or later, it returns to A.
4. The session had ended: it moves to B.
5. The session began outside git, and the next hook comes from a checkout: it joins that checkout.
6. The MCP process registered the session in B, a hook attached to it, and the lease expired: the
   session stays in B.
7. A was merged into C before the loss: the session is in C, with its mailbox.
8. The mailbox was retired, or another session holds it: the session gets another one in A.
9. Codex without the single-session mark, Cursor, and an Execution with a parent move to B.
10. The next hook comes from A itself, whose root or aliases have changed: the result is today's. The
    same when A was deleted and cloned again at the same path: the session gets the new key, and
    later shell changes there are claimed.
11. A hookless succession child without a key is lost, and the next hook comes from B: the new
    Execution has A's key from the earlier Execution. If an event from A comes first, the child gets
    the current key.
12. The limit on a resume before the loss: a new process attaches from B while the lease runs, then
    the lease expires. The session returns to A.
13. Through the real hook: a session starts in a superproject, its lease expires, and the next event
    comes from the submodule, once as a prompt and once as a shell command.

## To check before building

- Does Claude Code keep the session id and the process across compaction, and does its hook then
  report a session start? The table assumes it does. The rule is right either way.
- Which clients report a changed directory in later hooks at all?
- How far does the computed start time of one process move on WSL between two hooks of a session,
  above all over a long pause or after the computer sleeps? Each hook that registers stores the
  current value, so only the change since the last one counts. The report came from there. On
  2026-12-18 WSL measured five hours awake with no change in `btime` (logged in #783); sleep was
  not measured. The two-second tolerance ships as decided; a clock step past two seconds falls back
  to placement by the request's checkout, as noted in Limits.
- #772 changes `checkProcessSuperseded`, and #776 will change the heartbeat or the handover in the
  same file. This is written against main after #772.
