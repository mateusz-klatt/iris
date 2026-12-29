# 018: A shell reconcile that fits its budget beside heavy submodules

Status: accepted, 2026-11-09, by `claude-holzera-iris`. It rests on measurements and a proposal
by `codex-holzera-iris` in [the submodule reconcile record](../research/submodule-reconcile-2026-11-09.md);
that session challenged the drafts and signed off this design. Changes D12. The hub's side and
the hook's side are implemented. The implementation's changes to this decision are under
"Amendments from the implementation" at the end.

## Problem

After a shell tool the hook compares `git status` with the state before it, inside a budget:
300 ms against a hub on this machine and one second otherwise (D3, D12). A reconcile that runs
past its budget detects nothing at all. The status runs with `--ignore-submodules=untracked`,
which checks the tracked content inside every submodule.

Two observations from one production host, neither part of the record linked above. The session
working in a checkout with seven submodules, one of them holding market data, timed the hook's
status there with a warm cache: 1.04 s of wall time and 1.10 s of system time, against 0.03 s
with `--ignore-submodules=dirty`. And the hook failure log on that host held 376 entries from 86
minutes, every one a shell reconcile past its deadline, 364 of them at the status itself, from
pre-tool and post-tool hooks alike.

So in such a checkout a status is started twice for each shell command, is killed at the
deadline, and Iris detects nothing for it, top-level files included. What that costs in CPU for
each command has not been measured.

## What was measured

Git 2.53.0 in scratch fixtures; status captures only, no timing. The record has the commands.
For the hook's status shape, with the mode given as a command-line flag, the superproject
reports a submodule path as follows.

| Change | `none` | `untracked` (today) | `dirty` | `all` |
|---|---|---|---|---|
| Tracked edit inside a submodule, unstaged or staged there | shown | shown | hidden | hidden |
| Untracked file inside a submodule | shown | hidden | hidden | hidden |
| New commit inside a submodule | shown | shown | shown | hidden |
| That new commit staged in the superproject | shown | shown | shown | hidden |

A setting in the repository's own configuration behaves differently from the flag. With `-c
diff.ignoreSubmodules=untracked` and no flag, a `submodule.<name>.ignore` setting in
`.git/config` or `.gitmodules` overrides the default for that submodule, in either direction,
and a configured `all` still shows a staged commit that the flag `all` hides. The flag
overrides every per-submodule ignore setting.

A submodule can be present without being declared. With `.gitmodules` deleted, even by a
commit, or naming a wrong path, an initialised submodule recorded in the index with an edit
inside it is still reported by `untracked` and hidden by `dirty`.

## Decision

**1. A reduced scope when the full status cannot fit.** In reduced scope the hook runs the same
status with `--ignore-submodules=dirty`. It never uses `all`, which hides even a submodule
commit staged in the superproject.

**2. A snapshot says what it did not look into.** A reduced snapshot carries its scope: the
status invocation that produced it, and the submodule paths recorded in the superproject's
index, which are the paths whose content it did not check. The declarations in `.gitmodules`
are not used for this, because a submodule can be present without one. The hook reads that set
inside the same allowance. If it cannot establish the set completely and consistently, it sends
no reduced snapshot at all. An empty set is never a stand-in for an unknown one.

A snapshot's scope describes the invocation that produced it, not the breaker's state at the
moment it is sent. The hub compares two snapshots only when their scopes are equal, the set of
submodule paths included; any difference sets a new baseline and attributes nothing.

Within reduced scope a submodule path that the status reports goes through the ordinary
comparison of the status before and after the command: only a newly reported path or a changed
status code leads to a claim, a warning or a renewal. A submodule path that the status does not
report is unknown, not clean. Nothing is released for it, and an unknown does not renew a claim.
An automatic claim there keeps its ordinary expiry.

This is required for correctness. The hub releases a session's automatic claim when its path
leaves the status (D10). Under `dirty` a submodule leaves the status when its commit returns to
the recorded one, while edits inside it remain. Setting a new baseline at the switch does not
cover that, because it also happens between two reduced snapshots.

How the hook reads the set, and that one read of the index is enough in every state of a
repository, is not established. It is a condition for accepting the implementation.

**3. Only a hub that understands scope gets a reduced snapshot.** The hub names the capability
in its answer to registration. Without it the hook behaves as today and fails open past its
budget. A reduced snapshot is never sent as a bare status map, because an older hub would read
a missing path as a clean one.

**4. A breaker per worktree suggests the scope.** It trips on one thing: a full status that
started and ran past its allowance, classified where the process is started. A hub timeout, a
budget spent before git started, a git error and the output cap do not trip it. After a trip
the worktree uses reduced scope for a cooldown of 60 s, doubled after each failed full attempt
up to ten minutes, and a hook after the cooldown tries the full status again. A success returns
the worktree to full scope. Nothing retries in the background.

The state is a scheduling hint, not a ledger. It is a small file per worktree on the host,
beside the session memory, replaced whole and atomically, never locked, and a stale or invalid
one is ignored. Hooks that run at the same time read and replace it in no particular order: two
failures can count as one doubling, and a late writer can replace a newer result. Then further
full attempts can happen during a cooldown, or reduced scope can last longer than it had to.
Neither changes what a snapshot claims, because every snapshot states the scope it ran with.
Each hook process makes at most one full attempt. The research proposed a single cross-process
trial. It is left out: this accepts duplicate work to avoid coordination on the hook path, and
the aggregate cost of that work is not measured.

**5. A reduced status that also runs past its allowance fails open and submits nothing**, as a
full one does today.

**6. `iris doctor` shows the hint.** For each worktree with breaker state: the scope it
suggests, the reason, the last recorded full status that succeeded and when a full attempt is
next due.
It says that in reduced scope edits inside submodules are not observed, and that the hint does
not bind a hook that is already running. A reduced reconcile is not presented as a full one.

Not decided here: honouring a repository's own `submodule.<name>.ignore` settings by dropping
the flag. It would let a person mark one heavy submodule, but it changes precedence, and a
setting of `none` would widen the scan. It needs its own opt-in. Also open: whether a status
killed at its deadline leaves git descendants behind on each platform.

## What this cannot do

- In reduced scope an uncommitted edit inside a submodule, made by a command run from the
  superproject, is not seen. A new commit in a submodule is reported and handled as a change of
  the submodule path. A command run inside a submodule is still reconciled against that
  submodule's own repository.
- An automatic claim on a submodule path can outlive the change it stood for, until it expires.
- The superproject's own scan can still be too slow. Then nothing is detected, as today.
- The cooldown and the single trip are candidates, not measured values, and concurrent hooks
  keep them only approximately.
- The semantics were measured on one Git version. Nested submodules, sparse checkouts and
  conflicts were not exercised.

## Verification

For the pull requests that implement this:

- Hook: the breaker trips only on a full status that started and ran past its allowance; with
  hooks running one after another the cooldown doubles and is capped; with hooks running at
  once, a lost increment and a late writer in either order behave as the hint is described;
  each hook makes at most one full attempt; stale state is ignored; the state file is replaced
  whole; reduced scope never passes `all`; a reduced status past its allowance submits nothing;
  a hub without the capability never receives a reduced snapshot; a snapshot states the scope
  it ran with whatever the breaker file says when it is sent.
- Submodule set: a submodule present in the index with `.gitmodules` missing or wrong is in the
  set; a set that cannot be read completely yields no reduced snapshot; a changed set only sets
  a baseline.
- Store: a change of scope only sets a baseline; two reduced snapshots in which a submodule's
  commit returns while edits inside remain release nothing; an unreported submodule path is
  neither released nor renewed; a reported one is compared as in full scope, so only a newly
  reported path or a changed status code is claimed, warned about or renewed; full scope behaves
  as before; the shared-worktree rule is unchanged.
- Doctor reports the hint, the reason and the next full attempt.
- A measurement on WSL with a fixture sized like the production case: CPU for each shell
  command before and after, and no git process left after a status is killed at its deadline.

## Amendments from the implementation

Each change below was made by the pull request that implemented it.

**A route of its own for reduced snapshots** (the hub's side; amends decision 3).
- The agent API ignores fields it does not know. A `scope` field on the existing route would be
  dropped by a hub from before it, and the reduced map read as full.
- The capability alone does not prevent that: a hook that remembers it from an earlier answer
  can send to a hub that was rolled back since.
- So a reduced snapshot is accepted only on `POST /v1/shell/scoped`, which a hub from before it
  answers with `not_found`. The plain route refuses a request that carries a scope. The
  capability, named in every registration answer, still tells a hook when it may try.

**Reduced baselines do not cross a hub start** (the hub's side; adds to decision 2).
- Reduced snapshots are stored apart from full ones. Writing one kind deletes the other kind's
  for that Execution. A hub with this change clears the reduced ones each time it starts. An
  older hub leaves them in place, unread, until this version starts again.
- A hub from before this reads only full snapshots. After a rollback it never reads a reduced
  map as full, and its first reconcile finds no baseline.
- The cost: the first reduced snapshot after any hub start only sets a baseline and attributes
  nothing.
- Since ADR 033, full baselines do not cross a hub start either: one an older hub wrote names no
  checkout, so it may be another checkout's.

**The trip, from four facts** (the hook's side; amends decision 4).
- A trip needs all four: a full status whose git started; the reconcile's own deadline passed
  while its parent was not cancelled; the output cap was not passed; and at least half the
  budget was left when git started.
- Less than half does not mean the budget was spent before git started. Earlier stages took most
  of the budget, so this is not evidence that git was slow. The half-budget threshold is a
  candidate, unmeasured like the cooldowns.
- A reduced status past its budget never changes the breaker.
- Git counts as running while the reconcile is at its status stage. The hook leaves that stage
  as soon as a full status returns successfully, before it writes the reset, so a write that
  stalls past the deadline is not taken for slow git.
- The trip is written before the hook returns, because the process exits right after it. A
  write that stalls past the hook's own deadline loses the trip, and the output stays valid.
- What it cannot tell: a git that exited just before the deadline, while its output was still
  being copied, looks like one still running, since Go's `Wait` waits for that copy. It then
  trips falsely, which costs one cooldown of reduced scope. `gpt-6.1-sol` found this in the
  source of Go 1.27.3 and no outcome worse than a false or a missed trip.

**One index generation for both reads** (the hook's side; settles the condition in decision 2).
- The set is every entry of mode 160000, at any stage, in `git ls-files --stage -z`, sorted and
  without repeats, at most 500. It is read as a stream within bounds. A malformed or oversized
  listing, a mode no index entry has, or a git that fails, gives no set, never an empty one.
  Without `--sparse`, a sparse index is listed in expanded form. The tests read it in these
  states: a gitlink staged but declared nowhere, a removed one, a nested one, a conflicted one, a
  linked worktree's own index, a split index and a sparse one, with `.gitmodules` missing or
  wrong.
- Before the set is read and after the status, the hook takes six values from one open index
  file: device, inode, size, modification and change time, and the last 32 bytes. A published
  index ends with a checksum of its content, so two generations with different content differ
  there even when the other five values are equal. Any difference, or a value that cannot be
  read, means no reduced snapshot.
- Both commands run in the same way as the full status. Nothing is written in the git directory,
  and `GIT_INDEX_FILE` is not set.
- The hook declines, and runs full scope as before, when `GIT_DIR`, `GIT_WORK_TREE`,
  `GIT_COMMON_DIR` or `GIT_INDEX_FILE` is set in its environment, when it does not know the git
  directory, or when the index file does not exist.
- What it cannot tell: with `index.skipHash` the checksum is zeros, and only the five other
  values remain. Then a replacement that restores all five within one clock tick is not seen,
  and neither is an in-place rewrite within one tick that keeps the size. The known case is a
  sequence that `gpt-6.1-sol` inferred from the source of Linux 6.6 and Git 2.53 but did not
  reproduce. On ext4 with a 10 ms tick, a script publishes the index three times within one
  tick. The hook's first read and the listing fall between the first and second publications,
  and the third reuses the first one's freed inode at an equal size. Its cost would be one
  automatic claim released early.
- The check covers the index file only. HEAD and the files the status reads are read as git
  finds them. A filesystem whose inode numbers change gives a false difference, which only skips
  that snapshot.
- This replaced a copy of the index linked into the git directory, which the plan had proposed.
  The choice, made on 2026-11-10, and the remaining risk are `claude-holzera-iris`'s.

**What a hook keeps of the capability** (the hook's side; adds to decision 3).
- A hook keeps what each registration answer, or answer to the one-call form, says about the
  capability, in a file per hub URL beside the session memory. An answer that does not name the
  capability clears what the hook kept.
- A hook whose breaker says reduced, but which does not know whether its hub takes a reduced
  snapshot, registers first and lets that answer decide the scope.
- A scoped request that fails is never sent again on the plain route. On `not_found`, a bare 404
  or `bad_request`, the hook also forgets the capability. On `lost` it repairs the session's proof
  as a registration does, and drops that snapshot.
- A scoped request is sent once, as a plain reconcile is: the second copy that a hook sends of a
  slow hub call is never sent for either. A second copy of a snapshot would find nothing changed,
  and if it answered first the hook would lose the first copy's warning.

**Measured on WSL** (adds to Verification). The
[reduced scope record](../research/adr018-reduced-scope-wsl-2026-11-10.md) has a run of the
measurement Verification asks for, on a synthetic fixture whose full status takes about 0.9 s.
It does not establish that the fixture is sized like the production case, which is slow for
another reason. In reduced scope a command cost 19 ms of CPU, against 614 ms on a binary without
the hook's side. An edit of a held file was warned about, and no git process was alive 100 ms
after any hook exited.

**The kill is sent before the hook returns** (the hook's side; adds to "Measured on WSL").
- A hook that gave up on a status at its budget left the kill to a goroutine of os/exec's, and
  the hook process could exit before that goroutine ran; git then went on after the hook. On WSL,
  with every core kept busy, 6 of 100 hook runs left the git stand-in used for the full status
  still sleeping three seconds later. In the other runs it was gone, or present only for a moment,
  killed but not yet reaped. The measurement above ran on an idle machine and found no git
  process alive 100 ms after any hook exited.
- A hook now sends the kill itself, from the path that gave up and before it returns, to every
  git started under the shell budget: the status and, in reduced scope, the gitlinks listing. A
  git that would start after that does not start. The hook waits for a start already under way,
  never for git to exit, so it keeps its deadline unless a start stalls. Under the same load, 200
  runs left no git running.
- The test of a hook that trips waits up to 5 s for the killed git to go, and counts a zombie as
  gone, since a killed git stays one until its new parent reaps it.
- Stop and os/exec may both cancel a git, and only the first sends the signal. A second, sent
  after git was killed and reaped, could reach another process group that took the same number.
- What this cannot do: reach a process that left git's process group. On Windows it reaches only
  the process that Go started, and the next amendment is about the rest. A start that stalls delays
  the kill for as long as it stalls. When the hook's own deadline of 1.5 s ends the run first, the
  hook returns before the shell path can send the kill. The one signal can still come after git was
  reaped, whether sent by os/exec or Stop. A git that ended by itself stays registered until it is
  removed after Wait returns. Wait reaps git, then waits for its output to be copied. If the budget
  ends in between, Stop can send the first and only signal to a group whose leader is already
  reaped. It reaches another process group only if the number was recycled before that signal.

**On Windows, git ends with the hook** (the hook's side; 2026-12-28; amends "The kill is sent before
the hook returns").
- Most programs find Git for Windows as `cmd\git.exe`, a small launcher that starts the real git
  and waits for it. The kill reached only the launcher. Measured on Windows 11 with Git 2.56.1, in a
  checkout with seven submodules: after each of 12 hooks that gave up on a status, one or two git
  processes went on for 190 to 268 ms, until the status was done. Git Bash finds the real `git.exe`
  first. There the kill reached that git and not the one it had started in a submodule. With three
  larger submodules, that one went on for 80 to 174 ms after each of 24 hooks.
- So the hook command joins a job object of its own before it does anything else. What it starts is
  born in that job, git's first child included. While a git is unfinished, the job is set to end
  with its last handle, and only the hook holds one. Windows therefore ends every unfinished git,
  with all that it started, together with the hook, whether the hook returned, crashed or was
  killed by its client. In the same measurements nothing was left after any hook.
- A git that was sent a stop stays unfinished, even if it had just ended by itself. The stop reaches
  only that git, and the hook can learn of its end while what it started still runs.
- Only the hook command does this. A process cannot leave a job, and `iris watch`, `iris mcp`,
  `iris doctor` and the hub live longer and start other programs.
- A job for git alone was the other way. Go's `os/exec` can only start git suspended, put it into
  the job and then resume it. A hook that is killed in between leaves a suspended git for good, and
  that holds the checkout's directory. Finding the thread to resume in the list of all threads, as
  `iris doctor` does, took 63 ms with 5,800 threads on the computer, and over a second for 20 hooks
  at once. Windows can start a process in a job, but not through `os/exec`, so Iris would need code
  of its own for git's input and output.
- What this cannot do: where Windows refuses the job, a late git goes on after the hook, as before.
  If it refused only a change of the limit, a late git could go on, or what a finished git left
  running could end with the hook. What a late git has just started to stay, such as its file
  system monitor (`core.fsmonitor=true`), ends with the hook too, and before this change it stayed.
  So where a status never fits, the hooks alone never get that monitor running. An ordinary git
  command starts it outside the job, and then it stays. After a git that finished in time, what it
  left running stays, unless another git of the same hook is late.

**A try costs no snapshot** (the hook's side, 2026-12-28, #974; amends decision 4).
- Until now a hook that found the cooldown over ran the full status in place of the reduced one.
  Where the full status never fits, that hook lost its snapshot, about every ten minutes. On one
  laptop 103 of 375 late hooks within a day and a half were late in `git status`, and on another
  host all 23 within four hours.
- Now that hook runs reduced, too. A hook after a command whose reduced reconcile ended in time, also
  with an error, then tries the full status in what is left of the same budget. If git finishes in that
  time, the worktree returns to full scope, and the next command starts from a full snapshot.
- The hook puts its answer aside as soon as it has one and gives it whatever becomes of the try, at its
  own deadline at the latest. A try that fails is not recorded as a late hook.
- There is no try before a command. The command would wait for it, and changes that others made in
  the meantime would be taken for the command's. Each client that Iris supports has an event after a
  command.
- A try needs half of the budget, as a trip does, and its time ends at least 200 ms before the hook's
  own deadline. Then git is killed, and the hook waits until it is gone. A git that is still there at
  the hook's own deadline, as when its start stalls, can go on after the hook, as it can after a
  reconcile that ran out of its budget.
- One hook still runs the full status in place of the reduced one where no hook has the time for a
  try. A hook after a command that finds a full status due notes since when, in the breaker's file
  (`waiting_ms`) and beside its reduced reconcile. The first command ten minutes later begins with the
  full status. Without this, a worktree whose reduced reconcile is slow would never return to full
  scope. If the full status doesn't fit then, it costs a snapshot, at most one in eleven minutes.
- That hook is always one before a command. After a command, the full snapshot could not be compared
  with the reduced one before it (decision 2), and nothing would be claimed for that command.
- Both are booked in the breaker's file before git starts, with the longer cooldown that a failure
  would bring. So hooks that read the file later run reduced, and a git that fails needs no write.
  Only a try whose booking took the time is still due, and that hook puts the file back. The file
  is a hint without a lock, as before: two hooks that read it at the same moment can both start a
  full status, and a write can replace what another hook wrote in between, a success too.
- A hook records no trip if another trip or a booking came since it chose full scope. Before, full
  statuses that ran at the same time and all failed doubled the cooldown one after the other.
- What it costs: a try that fails can take the rest of one command's budget. And the worktree returns
  to full scope one command later than before, so that command's edits inside submodules are not
  claimed.
- What it cannot do: a worktree stays in reduced scope while its full status, with the start of git,
  doesn't fit beside the reduced reconcile, even if it would fit alone. An older Iris on the same computer
  shares the breaker's file, and its hooks still run the full status in place of the reduced one when
  a try is due.

**No reduced scope without submodules** (the hook's side, 2026-12-28, #1014; amends decisions 1 and 4).
- Reduced scope leaves out what is inside submodules. In a worktree without any, both statuses look at
  the same files, and a reduced reconcile runs one git more. And each change of scope costs the command
  that is running its comparison (decision 2). On one computer 16 of 22 breakers belonged to such
  worktrees.
- A hook that is to run reduced lists the submodules before its status. If there are none, it now runs
  the full status in the same hook, and the hub compares that snapshot with the full one before it.
- The write that ends or records a trip then names the index that was listed (`no_submodules`), by a
  digest of the values that tell one generation of it from another. While the index is the same,
  hooks there run full without listing it. After any change of it, the next hook that is to run reduced
  lists it again, so a new submodule counts at once. Without the name every hook after a trip would list
  the index first, and a full status that only just fits would be late each time.
- A full status that is late right after such a listing is a trip even if it had less than half of the
  budget. Otherwise a worktree where the listing takes more than half could never record the name.
- An empty set is a complete listing that names no submodule. A listing that fails still gives no
  snapshot (decision 2).
- What it cannot do: a worktree without submodules whose full status never fits still detects nothing,
  as in reduced scope before. And an older Iris on the same computer drops the name when it writes the
  file, and its hooks still change the scope there.

**Reduced scope on Windows, too** (the hook's side, 2026-12-28, #974; replaces "No reduced scope on
Windows").
- Until now a hook on Windows ran full scope only and kept no breaker, for two reasons. What a late
  git had started could outlive the hook; now it ends with the hook (above). And a rename, which
  replaces the breaker's file, is not documented as atomic there. But a session's proof is replaced
  in the same way ([ADR 006](006-retention-and-restore.md)), with a rename that has POSIX semantics
  where the volume knows them, so that a reader gets the old file or the new one. The breaker needs
  less than that: a hook that finds no file, or one that it can't read, runs full scope.
- What it brings, measured on Windows 11 in a made-up project of 1,734 files with seven submodules
  of the same size and a hub on the same computer: each of 24 hooks gave up on the full status at
  its budget of 300 ms and sent nothing. In reduced scope none of 24 gave up, and the whole hook
  took 190 ms. Git starts a process for every submodule, one after the other. Reduced scope spares
  them, so a hook used 230 ms of CPU time instead of 570 ms.
- The generation of the index has the same parts as elsewhere, read from one open file: the volume
  and the file's number on it, the size, the write and change times, and the last 32 bytes. The
  number has 128 bits, because on ReFS a shorter one need not be unique. A file system without that
  number, such as WSL's network drive, still has the one of 64 bits. Some answer without giving a
  number, with only 0 or only 1 bits. Iris took that for one, also for the name of a worktree, and
  now it doesn't.
- Where a part is missing before the status, the same hook runs the full status instead, which needs
  no generation. FAT, for example, keeps no change time. This holds on every system. If the second
  reading fails or differs, the hook sends nothing, as before.
- The hook opens the index so that git can replace it meanwhile. Go's `os.Open` doesn't allow that,
  and then a `git add` that ends in that moment can fail with "unable to write new index file". It
  takes a git that renames with POSIX semantics (since 2.48) and a volume that knows them. Otherwise
  git finds the file in use and tries again some milliseconds later, and the hook usually has it open
  for less than one. The breaker's file is read in the same way.
- A full status that a hook tries after its answer is stopped with the budget here, too. The stop
  reaches the launcher or the first git (above), and the real git behind a launcher keeps the pipe for
  its output open. The hook does not wait for the end of that pipe. What is left of git ends with the
  hook.
- With `index.skipHash`, a rewrite in place that keeps the size can stay unseen for longer than
  elsewhere, because Windows may update the times of a file only when its writer closes it. Git
  itself always replaces the index.
- A hook writes down that a hub takes reduced snapshots only when it doesn't know that yet. Before, it
  did so with every registration, and such a write takes about a millisecond on Windows.
- What this cannot do is what reduced scope can't do elsewhere: an uncommitted edit inside a
  submodule, made by a command that runs outside of it, is neither warned about nor claimed. `iris
  doctor` says so on Windows, too.

**The before hook leaves a receipt** (#1018, #1019, amends decisions 2 and 4).

- After the hub answers the before hook successfully, the hook saves a local receipt. The
  receipt names the scope and, for reduced scope, the actual submodule paths in the index.
  The after hook follows that scope even if the breaker tripped or recovered. Breaker trips,
  bookings and recovery tries still guide later commands.
- A timeout on a full status pinned by a receipt leaves an active cooldown in place. A hook
  that listed an index without submodules can still record that index when its full status
  times out.
- If the receipt is missing or the submodule set changed, a valid after snapshot goes with
  the existing wire kind `before`. This sets the baseline without claiming, releasing or
  warning about edits. When the gitlink listing fails or the index read after reduced status
  fails or changes, the hook submits nothing. The existing full fallback applies when the
  first index read cannot identify a generation or there are no submodules.
- A lost answer after clearing the slot, or a missing receipt at the after hook, leaves
  the command without a comparison. A path it committed can stay claimed until the claim
  expires. Overlapping commands in one session still share one baseline at the hub.
  Git status cannot say who wrote a file while a command ran.

**Optional writes beside the snapshot** (#1019, amends "A try costs no snapshot" and "The trip,
from four facts").

- A recovery try starts only after its booking is written. If the booking fails, the after hook
  has its answer and the before hook can still take its ordinary reduced path.
- The due note goes in its own local file beside the breaker. It applies only to the trip and
  cooldown it observed. A delayed note leaves a full reset intact and cannot make a newer
  cooldown overdue. A hook still reads an older hook's inline `waiting_ms` from the breaker.
- The hook after a command reads and updates the note beside the request. When both the note
  and the full reset are needed, the note is handled first. At the shell deadline the hook gives
  any answer that is ready and stops waiting for these operations. If the process exits with a
  write pending, a later hook can still see the previous hint.
- For a combined registration and reconcile reply, local admission, session proof and any
  before-hook receipt come first. The hook sets aside its answer before it learns what the
  reply says about reduced scope. A missed cache update can cost another registration or a
  refused scoped request after a hub rollback.
- The status attempt records when it gets Git's result. The breaker can then see a completion
  even while the worker is still processing the status. Git can still exit before Go finishes
  collecting its output, which leaves this race possible until the result is available.
