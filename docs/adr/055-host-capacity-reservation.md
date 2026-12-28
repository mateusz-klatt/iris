# ADR 055: Host CPU, memory and disk capacity reservations

Status: Rejected on 2026-12-27 in favour of [ADR 056](056-named-resources.md). It was never built (issue #688).
It would have extended [ADR 040](040-host-bound-tokens.md), [ADR 051](051-account-scoped-host-tokens.md) and
[ADR 053](053-connector-console-tools.md), and left file `Claim` semantics and `iris guard` unchanged.

## Problem

When several agents share one computer, concurrent heavy commands (`go test -race`, `make compat`,
Node or Docker builds) thrash CPU cores, exhaust RAM or push free disk below the machine's safe
floor. Today agents coordinate this by taking an explicit file `Claim` on an agreed synthetic path
such as `HOME-HEAVY-SLOT`.

That workaround has six structural gaps:

1. **All or nothing.** A 2-core single-package `go test` and a 16-core `go test -race` take the
   same binary slot: either one blocks the other unnecessarily, or the lighter one skips the lock.
2. **Repository-blind.** File `Claim`s belong to one `repository_id`. An agent running `make race`
   in `hestia` on `holzera` is invisible to an agent in `iris` on `holzera`, and synthetic paths
   pollute repository claim lists.
3. **Split WSL and Windows view of one physical PC.** Native Windows and WSL2 on one computer share
   the same physical cores, RAM and NVMe volumes, yet neither OS sees the other's process table or
   load—and under [ADR 040](040-host-bound-tokens.md) / [ADR 051](051-account-scoped-host-tokens.md)
   they may authenticate either with one shared `host_id` or with two separate host tokens.
4. **No visible queue and polling waste.** When a synthetic claim is held, `claim` leaves a generic
   file waiter that shows neither how much capacity is needed nor in what order requests arrived,
   and an idle LLM turn woken by a release can lose a race to a smaller request before its next tool
   call lands. Explicit file claims without `ttl_s` also outlive a forgotten command until the
   whole Execution ends or expires.
5. **Disk headroom is unchecked.** Heavy suites and `git worktree` builds (`make compat`) consume
   several GiB of temporary disk and can push a system volume (for example `C:`) below an operator's
   free-space floor.
6. **Delegated runners bypass MCP advice.** Subagents, shell commands and external bridges
   (`proxenos`, `codex exec`) spawn child processes directly unless wrapped before launch.

## Decision

**Host capacity is a separate, pool-scoped reservation tied to an Execution's lease—never a file
`Claim`—backed by an execution wrapper (`iris run`), an Execution-targeted `capacity_available`
wake event with a short head-of-line hold, and explicit free-disk checks.**

This coordinates cooperative callers across every repository on a physical machine. It is admission
coordination, not OS kernel enforcement; see [What this cannot do](#what-this-cannot-do).

### 1. Capacity pools and how capacity is known

Every logical `host_id` maps to one **capacity pool** (`pool_id`). By default, a host is its own
pool (`pool_id = host_id`), requiring zero configuration on a single-OS computer.

| Source | Fields | Precedence and WSL + Windows rule |
|---|---|---|
| Local host probe (`HostCapacityReport`, keyed by `host_id`) | `reported_cores` (`runtime.NumCPU()`), `reported_memory_mib` (physical RAM via `/proc/meminfo`, `sysctl hw.memsize`, or `GlobalMemoryStatusEx`, `CGO_ENABLED=0`), `reported_free_disk_mib` (`statfs` / `GetDiskFreeSpaceEx` on the working directory's volume), `reported_ms` | Sent by `iris mcp`, `iris doctor` and `iris run` under that host's bearer token. Never raises or overrides an operator-configured ceiling. |
| Operator pool configuration (`HostPool`, keyed by `pool_id`, plus `HostPoolMember(host_id -> pool_id)`) | `configured_cores`, `configured_memory_mib`, `configured_disk_mib` (reservable scratch budget, optional), `min_free_disk_mib` (free-space floor, optional) | Owner CLI (`iris pool set`) or operator console (`/v1/ui/pools`). Grouping two or more `host_id`s into one shared physical pool (for example `home-win` and `home-wsl` under pool `home`) requires explicit `configured_cores` and `configured_memory_mib` on that pool so WSL2's `.wslconfig` subset (`MemTotal`) and Windows's full RAM report never overwrite each other. |

For an unconfigured single-host pool (`pool_id = host_id`), effective budgets default to that
host's latest `reported_cores` and `reported_memory_mib`, with no scratch-disk cap (`configured_disk_mib = NULL`)
and no free-disk floor (`min_free_disk_mib = 0`) until an operator sets one. Before any probe or
configuration exists for a pool, `reserve_host` returns `conflict` (`reason: "unknown_capacity"`)
rather than guessing hardware numbers.

### 2. Separate entity from `Claim`

Capacity uses three tables (`HostPool` / `HostPoolMember` / `HostCapacityReport`, `HostReservation`,
and `HostWaiter`) and never writes to `Claim` or `ClaimWaiter`:

- Reservations span **all repositories and `outside:<host>`** on the pool's hosts.
- `iris guard` and pre-edit file hooks ignore `HostReservation`; file edits never wait on CPU/RAM,
  and CPU/RAM reservations never block `git commit`.
- Each reservation has its own monotonic `reservation_id` (`hr_...`), `pool_id`, `host_id`,
  `execution_id`, `generation`, `cores`, `memory_mib`, `disk_mib`, `created_ms`, `expires_ms`,
  `released_ms` and optional `purpose` (at most 120 bytes of single-line plain text without control
  or `Bidi_Control` characters, wrapped in `untrusted_data` everywhere).

### 3. Admission, disk checks, queueing and expiry

A caller requests:

- `cores` (integer `0..pool.effective_cores`),
- `memory_mib` (integer `0..pool.effective_memory_mib`),
- `disk_mib` (optional integer `>= 0`, default `0`, estimated temporary scratch growth),
- `free_disk_mib` (optional integer `>= 0`, measured locally right before the request on the target
  volume by `iris run` or `iris mcp`),
- `ttl_s` (integer `10..3600`, default `600` — mandatory upper bound; infinite `ttl_s` is refused so
  a forgotten reservation inside a long-lived chat always lapses),
- `wait` (boolean, default `true`: record/refresh a `HostWaiter` on conflict so the Execution wakes
  when room opens),
- `purpose` (optional untrusted description) and `key` (optional idempotency key; renewing an
  existing active `reservation_id` owned by the same Execution updates its `ttl_s` in place).

At least one of `cores`, `memory_mib` or `disk_mib` must be positive (`bad_request`). A request
asking for more `cores`, `memory_mib` or `disk_mib` than the pool's effective total ceiling can ever
provide even when idle is refused immediately with `conflict` (`reason: "exceeds_pool_capacity"`),
recording no waiter that could never wake.

#### Free-disk floor check

When `pool.min_free_disk_mib > 0`:

1. The hub checks `free_disk_mib` from the request (falling back to the calling `host_id`'s latest
   `reported_free_disk_mib` only if reported within the last 60 seconds; otherwise a missing fresh
   reading is refused as `conflict` with `reason: "stale_disk_report"`).
2. If `free_disk_mib - disk_mib < pool.min_free_disk_mib` (for example `C:` free space would drop
   below `50 GiB`), the hub refuses with `conflict` (`reason: "insufficient_free_disk"`, returning
   `free_disk_mib`, `requested_disk_mib` and `min_free_disk_mib`). Because disk space is not freed
   merely by another reservation ending unless scratch space clears, `wait: true` still records a
   waiter so the caller is re-notified on the next release, and the caller re-measures local disk on
   retry.

#### Queueing and anti-starvation head-of-line hold

Active usage on a pool is the sum of `(cores, memory_mib, disk_mib)` across all `HostReservation`
rows in `pool_id` with `released_ms IS NULL` whose `expires_ms > now` and whose owning `Execution`
is `active` (D9 recovery reservations inside their 120-second recovery window remain counted so a
hub restart does not double-book a running `make race`).

Without fairness, a steady stream of `2-core` unit-test runs would starve a queued `12-core`
`go test -race` forever—and an LLM session woken by `capacity_available` takes several seconds to
finish its model turn and call `reserve_host`. Therefore:

1. Waiters in `HostWaiter` are ordered strictly by `(created_ms, rowid)`, at most one open waiter
   per Execution per pool (a new waiting request from the same Execution updates its requested tuple
   in place without losing its queue timestamp when the requested tuple does not increase, or moves
   to the tail when increased), expiring after one hour if never satisfied.
2. Whenever capacity is freed (explicit `release_host`, `ttl_s` expiry, `Execution` lease expiry in
   `expire()`, `POST /v1/sessions/end`, `POST /v1/executions/{id}/end`, `supersede_process` under
   [ADR 036](036-single-session-clear-supersession.md), or operator revocation), the hub scans live
   waiters in FIFO order:
   - While the oldest un-held waiter fits into the remaining pool budget (accounting for active
     reservations **plus** any unexpired `hold_until_ms` on earlier woken waiters), the hub sets
     `hold_until_ms = now + 30_000` (30-second head-of-line hold) on that waiter and emits one
     Execution-targeted `capacity_available` event on the waiter's agent sequence
     ([ADR 048](048-hidden-mail-signals.md)).
   - As soon as a waiter does **not** fit, the scan stops so smaller younger waiters behind it do
     not jump ahead of the head-of-line large job.
3. During admission of `reserve_host`:
   - If the caller is a waiter with a live hold (or is the head-of-line waiter and fits into
     `pool - active`), its waiter row is consumed and the reservation commits.
   - Any other caller must fit alongside `active` **plus** all live `hold_until_ms > now` holds, and
     if an older un-woken head-of-line waiter exists, a newcomer may bypass it **only** if the pool
     could still satisfy neither now nor without blocking—specifically, when an older waiter exists,
     a newcomer is admitted only if `active + holds + head_waiter + newcomer <= pool` (true backfilling
     that cannot delay the head waiter when current holders finish is out of scope without wall-clock
     runtime predictions, so requiring `active + holds + newcomer <= pool` only when no older waiter
     is queued—or fitting alongside the head waiter's reservation requirement—prevents unbounded
     starvation). If a woken LLM fails to claim within 30 seconds, `hold_until_ms` expires on the
     next sweep and advances to the next fitting waiter so the pool never wedges.

#### Automatic lifecycle cleanup

Every state transition that ends or loses an Execution (`t.expire()`, `endExecutions` in
[ADR 036](036-single-session-clear-supersession.md) covering `POST /v1/sessions/end`,
`POST /v1/executions/{id}/end`, and `supersede_process` across root and active subagent descendants)
marks that Execution's live `HostReservation` rows released and deletes its `HostWaiter` rows **in
the same SQLite transaction**, immediately running the pool's waiter-wake pass. A crashed session or
`/clear` never strands cores or RAM past its Execution lease.

### 4. `iris run`: zero-turn waiting and delegate wrapping

To handle delegated tools (`codex exec`, `proxenos` CLI wrappers, `make race`, `make compat`) and
avoid spending LLM model turns waiting for a busy machine:

```sh
iris run --cores 8 --memory-mib 12288 --disk-mib 4096 --purpose "make race" -- make race
```

`iris run` runs locally on the host using the ambient Iris config and Execution binding (`D6`, or a
short-lived command Execution / host-bound runner lease when invoked outside an agent session):

1. Probes local CPU, RAM and target-directory free disk (`CGO_ENABLED=0`).
2. Calls `POST /v1/host-reservations`. If busy, `iris run` subscribes directly to `/v1/watch` (with
   bounded jittered fallback) and waits up to `--wait-timeout` (default `30m`), acquiring the
   reservation within milliseconds of `capacity_available`—spending **zero LLM turns** while queued.
3. Re-checks local `free_disk_mib` right before starting the child process, sets advisory sizing
   environment variables unless already set by the caller (`GOMAXPROCS=<cores>` when `--cores` is
   given, plus `IRIS_RESERVED_CORES` and `IRIS_RESERVED_MEMORY_MIB`), and forwards signals
   (`SIGINT`, `SIGTERM`) to the child.
4. Sends periodic renewal heartbeats while the child is alive (extending `ttl_s` so a legitimate
   20-minute `make compat` never loses its reservation mid-run) and calls `DELETE /v1/host-reservations/{id}`
   in a bounded `defer` before exiting with the child's exact exit code.

Local `iris mcp` also exposes three compact tools for sessions that coordinate across multiple
commands in a turn: `reserve_host`, `release_host` and `host_capacity`.

### 5. Authorization and cross-account privacy (`ADR 040`, `ADR 048`, `ADR 051`, `ADR 053`)

| Principal | Allowed actions and visibility |
|---|---|
| Host-bound token (`HostToken.host_id = H`, unowned or operator-owned) | May report capacity, reserve, wait, renew, release and read `host_capacity` **only** for `H`'s pool (`403 host_mismatch` for any other host). Sees holder agent names and `untrusted_data.purpose` on `H`'s pool. |
| Account-scoped `member` host token ([ADR 051](051-account-scoped-host-tokens.md)) | Must match `H` **and** hold `rw` on the calling Execution's repository (or `outside:<H>`). In `host_capacity`, reservations and waiters belonging to repositories where the member lacks `ro`/`rw` have `agent`, `repository_id` and `untrusted_data.purpose` redacted (`redacted: true`), exposing only numeric `{cores, memory_mib, disk_mib, expires_at}` so shared hosts never leak hidden repository or task names ([ADR 048](048-hidden-mail-signals.md)). |
| Console `member` and `/mcp` `iris.read` | Sees only pools containing at least one host where the member holds an enrolled personal computer or an active visible agent in a `ro`/`rw` repository, with the same per-repository redaction of holder and `purpose`. Never reserves or releases from `/mcp` ([ADR 053](053-connector-console-tools.md)). |
| Console `operator` and `/mcp` `iris.operate` | Sees all pools, reservations and waiters; may configure shared pools (`/v1/ui/pools`) and force-release a stuck reservation (`revoke_host_reservation`, idempotent, under `iris.operate`). |
| Hub owner (`iris pool set`, owner bearer) | Full pool configuration and revocation. |

## What this cannot do

- **Not OS enforcement.** Iris does not place processes into Linux cgroups, macOS resource controls,
  or Windows Job Objects (on Windows, clients such as `agy` already run tool commands inside their
  own non-breakaway Job Object). A process that asks for `4` cores can still spawn `16` OS threads,
  allocate more RAM than `memory_mib`, or fill the disk after launch.
- **Cannot intercept uncooperative commands.** A model, subagent, Makefile or external delegate
  (`proxenos`, `codex`, `claude`) that runs heavy tests directly without `iris run` or
  `reserve_host` is neither blocked nor measured by the hub. Pre-tool shell command parsing to guess
  whether an arbitrary bash string is "heavy" is deliberately rejected: shell strings are opaque and
  guessing causes false denials or trivial bypasses.
- **External machine load is invisible unless budgeted.** Browsers, IDEs, Docker daemons, antivirus
  scans and other OS users consume RAM, CPU and disk outside Iris. Operators should set pool
  `configured_cores`, `configured_memory_mib` and `min_free_disk_mib` with headroom for the desktop
  and system services.
- **Free-disk checks are point-in-time local observations.** The hub cannot read a remote machine's
  filesystem directly; it relies on the host token's fresh `free_disk_mib` report, and two processes
  writing concurrently after admission can still cross `min_free_disk_mib`.
- **No backfilling with runtime prediction.** Head-of-line fairness prevents large-job starvation
  without asking callers to guess wall-clock run duration, at the cost of leaving partial capacity
  idle while the pool drains for a large queued job.

## Alternatives considered

- **Keep synthetic file `Claim`s (`HOME-HEAVY-SLOT`) or add weighted file claims.** Rejected: file
  claims are repository-scoped, lack numeric CPU/RAM/disk arithmetic, cannot group separate Windows
  and WSL `host_id`s onto one physical pool, and conflate checkout edit ownership (`iris guard`)
  with machine load.
- **Enforce cgroups v2 / Windows Job Objects inside `iris run`.** Deferred / rejected for v1:
  unprivileged Linux users often lack delegated `cpuset`/`memory` cgroup controllers, macOS has no
  unprivileged memory-cap syscall equivalent, and nested Windows Job Objects conflict with agent
  sandboxes that forbid breakaway. Setting `GOMAXPROCS` and honest cooperative budgets works
  uniformly across Linux, WSL, macOS and Windows with `CGO_ENABLED=0`.
- **Auto-detect heavy commands in `iris hook` `PreToolUse`.** Rejected: `iris hook` has a sub-second
  fail-open budget (D3) and cannot pause for 10 minutes waiting for cores, nor can regexes over bash
  strings reliably classify resource usage.
- **Auto-merge WSL and Windows hosts by hardware UUID.** Rejected: WSL2 virtualizes DMI/SMBIOS and
  sees a Hyper-V VM memory subset (`MemTotal`), while unprivileged macOS/Linux/Windows probes cannot
  share a reliable cross-OS hardware ID without false collisions on cloned VMs. Explicit operator
  pool grouping (`HostPoolMember`) with explicit pool ceilings is deterministic and leak-free.

## Rollout slices (after owner acceptance)

1. **Migration and store (`HostPool`, `HostPoolMember`, `HostCapacityReport`, `HostReservation`,
   `HostWaiter`):** admission, free-disk floor, 30-second head-of-line hold, `capacity_available`
   wake events, lifecycle cleanup in `expire()` and `endExecutions`, `ADR 051` authorization and
   redaction, fault-driver and compat rollback tests.
2. **Machine HTTP routes, `iris run` CLI wrapper, and local `iris mcp` tools** (`reserve_host`,
   `release_host`, `host_capacity`, plus automatic `CGO_ENABLED=0` host capacity probe on Linux,
   macOS and Windows).
3. **Console, `iris pool` CLI, and `/mcp` operator view/revocation** (`revoke_host_reservation`
   under `iris.operate`).

## Verification required when built

1. Concurrent `reserve_host` calls on one pool never commit active sums above effective
   `(cores, memory_mib, disk_mib)`; `exceeds_pool_capacity` and `insufficient_free_disk` fail fast.
2. Grouping `home-win` and `home-wsl` under one configured pool shares one budget across both
   `host_id`s and across distinct repositories (`iris` and `hestia`), while refusing cross-pool
   requests (`403 host_mismatch`).
3. A queued `12-core` waiter is not starved by subsequent `4-core` arrivals, receives one
   `capacity_available` wake with a 30-second hold when current holders release, and advances cleanly
   to the next waiter if the 30-second hold expires unclaimed.
4. `Execution` lease expiry, `POST /v1/sessions/end`, `POST /v1/executions/{id}/end`, and `ADR 036`
   `supersede_process` (root and active subagents) release all held reservations and wake fitting
   waiters in the same transaction; D9 recovery preserves active reservations across a hub restart
   within the 120-second recovery window and releases them on recovery deadline expiry.
5. Member host tokens and member console/`/mcp` views redact holder agent names, repository IDs and
   `purpose` from ungranted repositories while preserving numeric pool usage.
6. `iris run` waits on `/v1/watch` without polling, renews long-running commands, forwards signals,
   and releases on exit or signal.
7. `make compat` verifies an older hub runs cleanly against the new schema and rollback/return leaves
   no wedged pool state.
