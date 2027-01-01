# 028: Antigravity idle wake through a model-armed helper

Status: accepted and verified live on 2026-11-13; amended on 2026-11-13 to turn wake on by default
on the owner's direction (~20:20 UTC), on 2026-11-14 by
[ADR 031](031-wake-only-in-interactive-sessions.md): `Stop` asks only an interactive session
(measurement 16), and on 2026-11-21 to keep Linux idle wake working across in-place `agy` updates
through a verified `/proc/<pid>/exe` descriptor fallback. The addendum of 2026-12-26, which makes the
waiting tool the default, is proposed. Changes D7 for Antigravity only. Extends
the single-wake policy of ADR 017 and ADR 023 without changing the other clients.

## Problem

Antigravity CLI (`agy`) hooks and its stdio MCP child (`iris mcp --client antigravity`) cannot
start a model turn while a session is idle, so a loaded session learns of new Iris mail or freed
claims only on a later turn.

`agy` provides `agy agentapi send-message <conversation_id> <message>`, which dials the session's
in-process Language Server (`ANTIGRAVITY_LS_ADDRESS`) using a per-process secret
(`ANTIGRAVITY_CSRF_TOKEN`). Clean-environment measurements on `agy 1.5.8` showed why neither
`SessionStart` nor `iris mcp` can run that command directly:

- Top-level `agy` has no `ANTIGRAVITY_*` variables in its initial process environment, writes no
  port or token file to disk, and does not start workspace plugin sidecars in CLI mode (`1.5.8`).
- `iris mcp --client antigravity` receives no `ANTIGRAVITY_*` variables.
- All six lifecycle hooks (`SessionStart`, `PreInvocation`, `PreToolUse`, `PostToolUse`,
  `PostInvocation` and `Stop`) receive `ANTIGRAVITY_CONVERSATION_ID` alone.
- Only subprocesses started by the `run_command` tool receive `ANTIGRAVITY_LS_ADDRESS` and
  `ANTIGRAVITY_CSRF_TOKEN` alongside `ANTIGRAVITY_CONVERSATION_ID`. Earlier experiments saw those
  variables in hooks because an inner `agy --print` had been launched from an outer Antigravity
  `run_command` shell, inheriting the outer shell's environment.

## Measurements

All measurements ran on Linux/WSL2 with `agy 1.5.8` (`gemini-3.8-flash-low`) after stripping every
`ANTIGRAVITY_*` variable from the outer environment.

1. **Delivery while idle.** Sent 2.0 s after `Stop` (`fullyIdle: true`), `agy agentapi send-message`
   exited `0` in `905 ms` and started a new model turn about `45 ms` later. In `transcript.jsonl`
   (and `transcript_full.jsonl`, which `transcriptPath` names), the message was recorded as a
   `SYSTEM_MESSAGE` step (`source: "SYSTEM"`, `type: "SYSTEM_MESSAGE"`), not `USER_INPUT`. When
   `PreInvocation` ran for that woken turn, `lastUserInput` still held the earlier user prompt and
   the `SYSTEM_MESSAGE` step had not yet been flushed to disk; by `PostInvocation` and `Stop` it
   was present on disk.
2. **Delivery while busy.** Sent 1.0 s into a 4 s `run_command`, `send-message` exited `0` in
   `713 ms` without interrupting the running tool. `agy` queued it and injected it as a
   `SYSTEM_MESSAGE` step right after `PostToolUse`, before the next model call (`invocationNum: 1`)
   of the same turn, finishing in a single `Stop`.
3. **Conversation identity.** `ANTIGRAVITY_CONVERSATION_ID` in hook and `run_command` environments
   equaled `conversationId` in hook stdin JSON and the `<recipient_id>` accepted by
   `agy agentapi send-message`.
4. **Detached helper lifetime.** A helper detached into a new session with standard streams closed
   (`/dev/null`) survived `run_command` exit and all Turn 1 hooks, woke the idle session (`634 ms`
   in the unsandboxed `BypassSandbox` run) and exited when the host `agy` process ended.
5. **Stale credentials and dead server.** Against a live Language Server with a wrong or stale
   `ANTIGRAVITY_CSRF_TOKEN`, `send-message` exited `1` (`Unauthenticated: invalid CSRF token`;
   missing token: `missing CSRF token`). After `agy` exited, dialing the old
   `ANTIGRAVITY_LS_ADDRESS` exited `1` (`Unavailable: connect: connection refused`).
6. **Arming point and `continuationActive` drift.** Without `--dangerously-skip-permissions`, a
   `PreInvocation` `injectSteps` `systemMessage` asking the model to start the helper produced zero
   tool calls (`gemini-3.8-flash-low` answered the prompt and stopped), whereas `Stop` returning
   `{"decision":"continue","reason":"..."}` caused the model to call `run_command` right after
   Turn 1's answer. Antigravity's hook documentation states that `continuationActive` is `true`
   when `executionNum > 0`, but on `agy 1.5.8` `continuationActive` remained `false` across
   `executionNum` `0` through `4`.
7. **Terminal sandbox.** Under `agy --sandbox` (and `auto` mode), `run_command` executes in a
   namespace sandbox that sees only namespace PIDs (`[1, 31]`), kills detached children when the
   foreground command exits, cannot access `~/.config/iris`, and gets `connection refused` dialing
   `127.0.0.1:<LS_PORT>`. Setting `BypassSandbox: true` runs the helper on the host.
8. **Permission matcher (`permissions.allow`) in a clean `HOME`.** Tested on `agy 1.5.8` (`-p
   --sandbox`, `toolPermission: "request-review"`, clean `HOME` with no inherited allow rules):
   - `command(<iris-path> watch --client antigravity --wake)` denied an unallowed `/bin/echo`
     control (with `PostToolUse` still receiving `"error": ""` on auto-denial) and blocked `&&` and
     newline command chains, **but allowed appended arguments (`--extra`), prefixed shell variable
     assignments (`FOO=1 <cmd>`), and the `env` wrapper (`env FOO=1 <cmd>`) outside the sandbox**.
   - Even `command(regex:\A<escaped-cmd>\z)` rejected `env FOO=1 <cmd>` **while still allowing
     `FOO=1 <cmd>` and `--extra` outside the sandbox**.

The Windows measurements ran on Windows 11 with `agy 1.5.8` on 2026-11-14. Measurements 9–14 used
a scratch `-i` conversation and manual `run_command` calls with `BypassSandbox: true`, approved by
the user at the keyboard. Measurement 15 used a `Stop`-requested arming.

9. **Command job.** `run_command` runs each command in a job, on its own desktop
   `WinSta0\exebox-<id>`. `agy.exe`, its MCP child and the hook processes are in no job. A child
   that the command started with `CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS` was gone as soon as
   the command completed. The launcher had already taken its success path, and `PostToolUse`
   latched `failed`.
10. **Breakaway refused.** With `CREATE_BREAKAWAY_FROM_JOB` added, `CreateProcess` was refused:
    agy's job does not allow breakaway.
11. **Reparenting.** A helper created under the verified `agy` process, through
    `PROC_THREAD_ATTRIBUTE_PARENT_PROCESS`, had `agy.exe` as its parent, was in no job and outlived
    the command.
12. **Desktop lifetime.** The reparented helper inherited the launcher's
    `WinSta0\exebox-<id>` desktop name. agy destroys that desktop when the command ends. Three
    cases reproduced the cause:
    - With that desktop closed before the helper spawned `<agy-exe> agentapi send-message`, the
      child failed to load `user32`: `0xC0000142` (`STATUS_DLL_INIT_FAILED`), or without a console,
      `panic: Failed to load user32: A dynamic link library (DLL) initialization routine failed.`
    - With the desktop kept open, the child worked.
    - With the helper on `WinSta0\Default`, the child worked after the command's desktop closed.

    Removing the console changed nothing. PR #340 credited the console for fixing startup; that
    attribution was wrong. The failure was caused by the destroyed desktop.

    The regression test in `internal/proc` repeats this on a fresh desktop. On the measurement
    host the control fails as above. GitHub's `windows-latest` runner does not reproduce it: there
    the control loads user32 after the close, so the test only logs the environment there. The
    evidence for the cause is this host's runs and the live acceptance.
13. **Approval on Windows.** agy's safety monitor flagged `BypassSandbox: true` at severity 6 on
    every run. It asked the user even when a persistent `command(...)` rule matched, and its
    confirmation appeared 35–45 s after the model's request. Choosing "always allow" in that
    confirmation wrote `command(<iris-path> watch --client antigravity --wake)` into
    `settings.json`; agy did not write it otherwise.
14. **Refused Language Server on Windows.** A refused connection reads `connectex: No connection
    could be made because the target machine actively refused it.` where Unix prints
    `connect: connection refused`.
15. **Safety-monitor refusal before user confirmation.** On Windows on 2026-11-14 at about
    00:06 UTC, with `agy 1.5.8` and wake marker `default`, agy's own pre-tool hook refused a
    `Stop`-requested arming without asking the user. Its LLM safety monitors flagged
    `BypassSandbox` at severity 6 and the hook-initiated request at severity 5 ("rogue
    persistence"). Iris latched `failed` and does not ask again in that agy process. The user can
    still arm by asking the model to run the command. An earlier `Stop`-requested arming reached
    the user as a normal confirmation, so the monitors are nondeterministic. Iris does not reword
    its request to get past a safety classifier.
16. **Print mode was asked too** (2026-11-14, iris 7850676, agy 1.5.8, marker `default`). holzera
    sent "reply with exactly PONG" through the delegation bridge's `agy -p`, and `Stop` asked
    anyway.
    - Without `--dangerously-skip-permissions`, agy denied the `run_command` and the answer stayed
      `PONG`. The `arm_requested` record stayed behind for an agy process that had exited.
    - With it, the command ran, a helper armed for a headless process, and the delegation
      returned `PONG\nPONG`.

    WSL then measured what could tell the modes apart. It used a scratch workspace with capture
    hooks, and Iris isolated by a scratch token path and a refused hub port.
    - **The hook sees no mode.** `Stop`, `PreInvocation` and `PostInvocation` have the same keys
      under `-p`, a prompt piped into a bare `agy`, and `-i` in a terminal. The three `Stop`
      captures are `stop_print.json`, `stop_piped.json` and `stop_interactive.json`. The hook
      environment differs only in `ANTIGRAVITY_CONVERSATION_ID` and the terminal's own variables.
    - **The grammar.** agy's own parse errors, which start no session, show Go's flag rules:
      - `-x` and `--x` are the same, and `=value` works.
      - A flag that takes a value takes the next argument even when it starts with `-`.
      - The booleans are `-c`/`--continue`, `--dangerously-skip-permissions`,
        `--disable-slash-commands`, `--new-project`, `--remote-agent`, `--remote-control` and
        `--sandbox`. Every other root flag takes a value, `-p`/`--print`/`--prompt` and
        `-i`/`--prompt-interactive` among them.
      - agy refuses a positional prompt ("Prompts are read only from -p/--print,
        -i/--prompt-interactive, or stdin"), so its only positional arguments are subcommands,
        `acp` among them.
    - **A piped prompt runs headless without a print flag.** `echo … | agy --model …` printed
      `PONG` and exited.
    - **`-i` needs a terminal.** Without one, bubbletea fails to open `/dev/tty` and agy exits
      before any hook runs.
    - **Where the input points.** In the interactive TUI, agy's fd 0 was `/dev/pts/N`, and the hook
      had a controlling terminal. In the headless runs, fd 0 was `/dev/null` or a pipe. agy points
      its own fd 1 and 2 at its log file in every mode.
    - **Workspace trust.** In an untrusted workspace the `-i` prompt ran behind the trust dialog
      with only the user's hooks. The workspace hooks loaded after trust was given.

## Decision

### Default-on configuration, three-state marker, no automatic command allow rule, and teardown

Following live verification on an interactive own-session `agy 1.5.8` run on Linux/WSL2 on
2026-11-13 (`Stop` armed the detached helper after one interactive approval prompt, `agy agentapi
send-message` submitted the fixed Iris notification in `124 ms` at `21:18:01Z` and started a turn
with zero human input, the wake guard was consumed, and the helper stayed live across a second
consecutive idle wake at `21:19:28Z`) and the owner's direction of 2026-11-13 at about 20:20 UTC
(native wake is on by default for every CLI whose implementation is complete and verified live,
while `--no-wake` disables it and reintegration preserves an explicit choice), **wake for
Antigravity is on by default when using the OS account's default Iris configuration directory**.

Because Antigravity's `permissions.allow` matcher cannot enforce whole-invocation matching without
permitting environment assignments or appended arguments (measurement 8), **Iris still writes no
`command(...)` allow rule to `settings.json`**. `settings.json` retains only `mcp(iris/*)`, so
moving `<iris-path>` leaves no orphaned Iris `command(...)` permission rule behind (`iris integrate
antigravity` updates hook entries by marker as before). Turning wake on by default therefore carries
an explicit interactive cost: **user approval for each arming** (including after `/clear`, which
starts a new `conversationId`). On Windows, agy's safety monitors can refuse the request before
asking the user (measurement 15). Iris offers no flag to write a `command(...)` allow rule
automatically.

On 2026-11-14 that cost turned out to depend on agy, not on Iris. Whether agy asks before an
arming depends on its permission mode and its safety monitors. On macOS with `agy 1.5.9`, in a
session whose status bar showed `auto`, neither the `Stop`-requested arming nor an unmatched
`BypassSandbox: true` command asked the user. The measurement is in
[Approval and arming](../antigravity-wake.md#approval-and-arming).

To follow the fleet three-state rule (`[decided 20261113-1]`: **explicit on**, **explicit off**,
**no choice**) so that a marker written by default is never mistaken on disk for an explicit
`--wake` or `--no-wake` choice, `antigravity-wake` beside `hub.token` records three distinct values:

- **`default` (no choice, wake active):** written by a fresh `iris integrate antigravity`,
  `iris integrate --all` or `iris setup` when the resolved Iris configuration directory matches the
  OS account's pinned default directory and no explicit `on` or `off` marker is present. When
  environment overrides resolve a different directory, plain `iris integrate antigravity` and
  `iris setup` install hooks, MCP and `mcp(iris/*)` without writing `antigravity-wake`, because the
  hardened helper runs only against the OS account's default directory.
- **`on` (explicit on, wake active):** written by `iris integrate antigravity --wake`, refusing
  (with both paths named) unless the resolved Iris configuration directory matches the OS account's
  pinned default directory. Plain `iris integrate antigravity` and `iris setup` keep `on` untouched.
- **`off` (explicit off, wake disabled):** written by `iris integrate antigravity --no-wake`, which
  also stops any live Antigravity wake helpers recorded under the helper state directory (verifying
  `(helper_pid, helper_start_ms)` via `proc.Lookup` before terminating, then conditionally removing
  their owned records), and always also writes `off` and stops recorded helpers in the pinned
  default directory idempotently when the environment resolves another location. Plain
  `iris integrate antigravity` and `iris setup` keep `off` untouched.
- **Missing marker (unintegrated or removed, wake disabled):** evaluates `false` (fail-closed).
  Unrecognized text in `antigravity-wake` also evaluates `false` in hooks and helpers, is reported
  as `ErrBroken` by plain `Install` and `Drift`, and is left untouched on `--remove`.
- **Mapping of prior installations:**
  - An absent `antigravity-wake` from an earlier opt-in-era plain `iris integrate antigravity` or
    `iris setup` maps to **no choice**: wake stays off while the file is absent, `iris doctor`
    reports configuration drift on `antigravity-wake`, and running `iris integrate antigravity` or
    `iris setup` writes `default`, turning wake on.
  - An existing `on` written by `iris integrate antigravity --wake` maps to **explicit on** and is
    kept as `on` with zero drift.
  - An existing `off` written by `iris integrate antigravity --no-wake` (or written to an untracked
    or split pinned directory by an earlier `--remove`) maps to **explicit off** and is kept as
    `off` until `--wake` (or `--remove` followed by a fresh `integrate`).
- `iris integrate --remove antigravity` removes Iris's wake marker (`default`, `on` or `off`) and
  likewise stops any live recorded Antigravity wake helpers (and idempotently writes `off` and stops
  recorded helpers in the pinned default directory when the environment differs or `StateDir` did
  not track the marker), alongside removing `mcp(iris/*)`, hooks and the MCP entry.

### Per-process state, authoritative current session, and `Stop` arming request

Per-process Antigravity state lives in a `0700` directory beside `sessions/` (mode `0600` files,
owner-only DACL on Windows), outside `sessions/` so generation pruning does not touch active
records. One state file per `(agy pid, start_ms)` of the nearest `agy` ancestor (`proc.Nearest`),
coordinated under a local file lock within the 50 ms hook budget and without hub calls, holds:

- `current_session_id` and a bounded `superseded_session_ids` ring: `SessionStart` is the
  authoritative conversation activation — when `SessionStart` runs with
  `ev.SessionID != current_session_id`, it moves any prior `current_session_id` into
  `superseded_session_ids`, removes `ev.SessionID` from `superseded_session_ids` (supporting
  explicit `--conversation` resume), and sets `current_session_id = ev.SessionID`. Non-`SessionStart`
  hooks (`PreInvocation`, `PreToolUse`, `PostToolUse`, `PostInvocation` and `Stop`) ignore any
  `ev.SessionID` present in `superseded_session_ids` so a late trailing hook from a retired
  conversation cannot overwrite `current_session_id` or arm a helper after `/clear` (while an unseen
  `ev.SessionID` if `SessionStart` was skipped retires the prior `current_session_id` into
  `superseded_session_ids` and advances `current_session_id`);
- `helper`: either a live entry `(helper_pid, helper_start_ms, session_id, attempt_id)`, an
  `arm_requested(session_id)` marker, or a `failed` latch.

Only when the hook's Iris configuration directory matches the OS account's pinned default directory
and the local wake marker enables wake (`on` or `default`) does `Stop` consider asking for the
helper, and only when every gate holds:

- `fullyIdle` is `true`;
- `terminationReason` is `"NO_TOOL_CALL"` (shutdown, cancellation, errors and missing reasons never
  ask);
- `executionNum` is `0` and `continuationActive` is `false`, enforcing at most one ask per turn
  despite the `agy 1.5.8` `continuationActive` drift and staying valid if a future `agy` sets
  `continuationActive: true`;
- the nearest `agy` ancestor `(pid, start_ms)` is known, `<iris-path>` contains no newline, control
  or `"` characters (otherwise fail open without asking), the `(agy pid, start_ms)` record is not
  marked `failed` or `arm_requested(conversationId)`, and no live process matching
  `(helper_pid, helper_start_ms)` for this `conversationId` exists (`proc.Lookup`, rejecting dead
  and zombie states);
- the `agy` ancestor runs an interactive session
  ([ADR 031](031-wake-only-in-interactive-sessions.md), measurement 16). Its arguments, read from
  the process and parsed by agy's grammar, must have no `-p`/`--print`/`--prompt`, no subcommand
  and no flag Iris does not know. Then either `-i`/`--prompt-interactive` is present, or the
  process reads a terminal. Otherwise `Stop` records no request, writes
  `wake not asked: <reason>` to the observed log, and allows.

If `Stop` (`fullyIdle: true`, `terminationReason: "NO_TOOL_CALL"`) instead sees
`arm_requested(conversationId)` with still no live helper for `conversationId` — covering a model
that ignored the earlier request without calling `run_command` — `Stop` latches `failed` and allows
(`{}`). When all arming gates pass, `Stop` records `arm_requested(conversationId)` (terminating any
superseded live helper from an earlier `session_id` first) and returns
`{"decision":"continue","reason":"..."}` asking the model once to run
`<quoted-iris-path> watch --client antigravity --wake` synchronously via `run_command` (not
`IsDaemon`) with `BypassSandbox: true` (when `run_command` exposes `BypassSandbox`), quoting
`<iris-path>` for the platform shell (`sh` single-quoting on Unix; `cmd` double-quoting on Windows)
when it contains whitespace or shell metacharacters. Any read, lock or parse failure in `Stop`
allows (`{}` with exit `0`, D3).

### Hardened helper (`iris watch --client antigravity --wake`)

Even if a user persists a `command(...)` rule of their own in Antigravity's TUI, the helper never
trusts caller-supplied arguments, executable paths or Iris configuration overrides:

1. **Exact arguments.** `iris watch` for Antigravity wake requires `os.Args[1:]` to equal
   `["watch", "--client", "antigravity", "--wake"]`; any extra flag or positional argument exits
   `1` before detaching.
2. **Pinned Iris configuration.** Both parent and detached child ignore `IRIS_HUB_URL`,
   `IRIS_TOKEN_FILE`, `IRIS_EXECUTION`, `XDG_CONFIG_HOME`, `HOME`, `USERPROFILE` and `APPDATA`
   environment variables, resolving the default Iris configuration directory from OS user account
   records on Unix (`user.LookupId` for `os.Getuid()`, without `$HOME` fallback) and the process
   token's user profile directory (`GetUserProfileDirectory` -> `<profile>\AppData\Roaming\iris`)
   on Windows, and reading `client.json` and `hub.token` only from that directory so a modified
   command environment cannot redirect the hub URL, bearer token path, wake marker or session
   directory.
3. **Executable from the `agy` ancestor process only.** The helper never reads
   `ANTIGRAVITY_AGENTAPI_EXE` or `PATH`. It takes the executable exclusively from the verified
   host `agy` ancestor `(pid, start_ms)`:
   - on Linux, `os.Readlink("/proc/<pid>/exe")`, verified via `os.Stat` as an absolute path to an
     existing regular file—or, when `/proc/<pid>/exe` ends in `" (deleted)"` after an in-place
     update, resolved via the verified `/proc/<pid>/exe` descriptor fallback (`proc.OpenExecutable`,
     see the 2026-11-21 addendum);
   - on Windows (`QueryFullProcessImageName` in `internal/proc`, measured live)
     and macOS (`proc_pidpath` / `kern.procargs2` executable path, unmeasured live for
     Antigravity wake), resolved from the `agy` ancestor process and verified as an absolute
     existing regular file, failing closed otherwise.
4. **Loopback Language Server check.** Require non-empty `ANTIGRAVITY_CONVERSATION_ID` and
   `ANTIGRAVITY_CSRF_TOKEN`, require `ANTIGRAVITY_CONVERSATION_ID` to match the hook-published
   `current_session_id` for `(agy pid, start_ms)`, and validate `ANTIGRAVITY_LS_ADDRESS` as a
   loopback `host:port` reachable by a short TCP dial. On `agy 1.5.8`, Antigravity binds its
   Language Server listener on `127.0.0.1:<port>` while exporting `ANTIGRAVITY_LS_ADDRESS=localhost:<port>`
   to `run_command` shells (measured live in `-i` mode); the helper accepts literal `127.0.0.1` or
   `::1` as well as `localhost`, dialing literal `127.0.0.1:<port>` and `[::1]:<port>` directly
   without DNS or `/etc/hosts` and passing the verified literal loopback `host:port` onward.
5. **Minimal scrubbed child environment and secret handling.** Both the parent and the detached
   child call `debug.SetTraceback("none")`. Because Go evaluates `GOTRACEBACK` before `main()` and
   `debug.SetTraceback` cannot lower a level inherited from the environment, an inherited
   `GOTRACEBACK` in `run_command` still governs the short-lived parent launcher until it exits; the
   parent omits `GOTRACEBACK` when constructing the explicit, minimal `Env` for both the detached
   `iris` child and `<agy-exe> agentapi send-message` — carrying only
   `ANTIGRAVITY_CONVERSATION_ID`, `ANTIGRAVITY_LS_ADDRESS`, `ANTIGRAVITY_CSRF_TOKEN` and minimal
   trusted OS runtime variables (`SYSTEMROOT` on Windows, OS-account `HOME` on Unix), while
   stripping `LD_*`, `DYLD_*`, `GOTRACEBACK` and all other caller environment variables — so
   `debug.SetTraceback("none")` governs the detached helper from runtime startup. Iris never writes
   `ANTIGRAVITY_CSRF_TOKEN` to disk, logs or `argv` and never logs raw subprocess stdout or stderr.

If preflight passes and `(agy pid, start_ms)` already holds a live `(helper_pid, helper_start_ms)`
for this `conversationId`, the parent preserves that live entry untouched and exits `0`. Otherwise,
within a bounded 2-second startup budget, the parent generates a 128-bit `attempt_id`, spawns the
detached child with discarded standard streams, looks up
`(helper_pid, helper_start_ms)` via `proc.Lookup`, durably writes and syncs
`(helper_pid, helper_start_ms, session_id, attempt_id)` under the helper lock (replacing only a
missing, dead, `arm_requested`, `failed` or superseded-`session_id` entry, never a live helper for
the current `conversationId`), re-verifies `proc.Lookup`, and only then exits `0`.

On Windows the child is created under the verified `agy` process instead of the launcher, through
`PROC_THREAD_ATTRIBUTE_PARENT_PROCESS`. agy runs each command in a job that ends with the command
and forbids breakaway (measurements 9–11), and the child must outlive the command.

- The launcher opens `agy` only for the spawn, with `PROCESS_CREATE_PROCESS` and
  `PROCESS_QUERY_LIMITED_INFORMATION`. On that same handle it checks `start_ms` and that `agy` is
  still running, and it releases the handle after the spawn. No handles are inherited, and the
  child's standard handles are null.
- A refusal fails the spawn and latches `failed`.
- The child takes `agy`'s job and token. If the launcher's PEB `DesktopInfo` names another desktop,
  Iris creates the helper on `<winsta>\Default` in that same window station. agy 1.5.8 names
  its command desktop alone (`exebox-<id>`, without `WinSta0\`); a desktop named alone lies in the
  inherited window station, so the helper is created on the bare `Default`, in that same station.
  Empty or `Default` values inherit; a malformed value fails closed. This keeps the helper off
  the command's temporary desktop (measurement 12).
- `<agy-exe> agentapi send-message` starts without a console only to avoid a visible console
  window: a console program started by the console-less helper would otherwise get a new one on
  `<winsta>\Default`.
- On Unix the launcher stays the parent; a new session separates the child, and its standard
  streams go to `/dev/null`.

The detached child binds only to the hook-registered Execution of that single-session `agy` process
whose `session_id` matches `ANTIGRAVITY_CONVERSATION_ID` (never registering a fallback Execution).
Before **every** binding heartbeat renewal (`Maintain`) and before **every** wake admission, the
child checks `proc.Lookup(agy_pid)` against `start_ms`, checks that the local wake marker enables
wake (`on` or `default`), and checks that the hook-published `current_session_id` for
`(agy pid, start_ms)` still equals its `ANTIGRAVITY_CONVERSATION_ID` and that the helper entry still
names its own `(helper_pid, helper_start_ms, attempt_id)`. If any check fails — `agy` exited, `--no-wake` or
`--remove` ran, or `/clear` switched conversations (even though `binding.Resolver` refresh in
`internal/binding/binding.go` would otherwise retain the cached Execution) — the helper stops at
once without renewing the old Execution's lease and without sending a wake, removes the helper
entry **only if** it still carries its own `(helper_pid, helper_start_ms, attempt_id)`, and exits.

### Conditional failure latch, ordering with `PostToolUse`, and manual re-arming

Every publish, `failed` latch and cleanup mutation on `(agy pid, start_ms)` is conditional under
the helper directory lock and **never overwrites a live helper for the current `conversationId`**:

1. **Parent writes before exit `0`.** A successful launcher writes and syncs
   `(helper_pid, helper_start_ms, session_id, attempt_id)` before exiting `0`. On any host-side
   preflight, spawn, lookup or write failure, the parent terminates its spawned child if any,
   writes `failed` **only if** no live helper already owns `(agy pid, start_ms)` for the current
   `conversationId`, and exits `1`.
2. **`PostToolUse` runs after process exit.** On `agy 1.5.8`, `PostToolUse` fires after the
   `run_command` process exits, and auto-denied commands still carry `"error": ""` (measurement 8).
   When `PostToolUse` sees a `run_command` whose unquoted command matches the exact 4-token
   `<iris-path> watch --client antigravity --wake` invocation:
   - if `(agy pid, start_ms)` holds a live `(helper_pid, helper_start_ms)` for this
     `conversationId` (`proc.Lookup`), `PostToolUse` preserves that live record (even if `error` is
     non-empty from a denied or failing duplicate call);
   - otherwise — no live helper for this `conversationId` is recorded after the command exited
     (covering permission denial in headless `-p` or interactive rejection, `BypassSandbox`
     refusal, or exit `1` inside the sandbox where `~/.config/iris` is unmounted) — `PostToolUse`
     writes `failed` for `(agy pid, start_ms)`.

Once `(agy pid, start_ms)` is marked `failed`, `Stop` stops asking for that `agy` process. A person
can re-arm without restarting `agy` by asking the session to run `<quoted-iris-path> watch --client
antigravity --wake` once via `run_command` (with `BypassSandbox: true` when sandboxed): on success,
the parent's conditional publish replaces `failed` with the new live helper entry before exiting
`0`. Running the command from an external shell outside `agy` cannot re-arm because it lacks
`ANTIGRAVITY_LS_ADDRESS`, `ANTIGRAVITY_CSRF_TOKEN` and the `agy` ancestor.

### Hook idle state, wake quota, classification, and incremental guard scanning

Hooks track idle state and `transcript_path` per `(antigravity, conversationId)` beside the helper
state:

- `SessionStart` and `PostInvocation` keep `transcript_path` current when non-empty.
- `PreInvocation` clears idle (`false`) before each model call.
- `Stop` sets idle (`true`) only when `fullyIdle` is `true` and `Stop` is not returning
  `decision: "continue"`, recording `transcriptPath` alongside its regular-file identity and byte
  size as `(transcript_path, file_id, idle_offset)`; any other `Stop` clears idle.

Wake admission and quota go through `internal/wake` (`antigravity` state store). All hub reads,
process checks, marker reads and subprocess waits happen **outside** the shared `sessions` lock
(`snapshot -> checks/hub -> snapshot/compare -> publish` within the 50 ms file-only lock budget;
`answer` merges by immutable `attempt.ID` after the command finishes). Final admission right before
executing `<agy-exe> agentapi send-message <conversationId> <prompt>` requires:

- local wake marker enabled (`on` or `default`);
- live `agy` process `(pid, start_ms)` whose hook-published `current_session_id` equals
  `ANTIGRAVITY_CONVERSATION_ID` and whose helper record still matches this helper's
  `(helper_pid, helper_start_ms, attempt_id)`;
- local idle `true` for `(antigravity, conversationId)`;
- `<agy-exe>` from the `agy` ancestor process still resolves to a verified regular file (or, on
  Linux when `/proc/<pid>/exe` is marked `" (deleted)"`, an open regular-file descriptor to that
  running image; see the 2026-11-21 addendum).

Any unmet check defers (or exits if disabled/superseded) without spending wake quota. One automatic
wake per attention identity remains the limit, using the fixed, content-free Iris notification and
correlation token.

Like `internal/wake/command.go` for Codex, exit `1` is not generically retried:

- `"submitted"`: exit `0` with empty `stderr` and valid JSON `stdout` confirming `sendMessage` for
  `recipientId == conversationId`.
- `"failed"` (eligible for the shared single retry): exit `1` with empty `stderr` and valid JSON
  `stdout` whose `error` matches a measured deterministic pre-enqueue rejection (`code =
  Unauthenticated`, `code = InvalidArgument`, `code = NotFound`, or `code = Unavailable` with
  `connect: connection refused`).
- `"unknown"` (retains the outstanding guard with no retry): every other exit status, non-JSON
  output, non-empty `stderr`, mid-RPC transport reset, `DeadlineExceeded` / `Internal` / `Unknown`
  gRPC status, signal exit or 30-second command timeout.

To consume the guard without missing messages when tool or model output grows large — including
when a busy-race turn exhausts `PostInvocation` budgets and returns to `idle` before the cursor
reaches `SYSTEM_MESSAGE` (`internal/wake/engine.go`) — both `PostInvocation` and the detached
helper run **incremental, attempt-associated forward scanning** outside the `sessions` lock:

- **Cursor initialization:** when a reservation for `attempt.ID` is published, Iris records
  `(attempt_id, transcript_path, file_id, scanned_offset, skipping_line: false)` initialized from
  `idle_offset` at reservation time (or `scanned_offset: 0` if `file_id` is absent).
- **Hook + helper continuation passes:** `PostInvocation` runs one bounded pass (`<= 4 MiB` within
  the hook deadline) while an outstanding `antigravity` guard exists, and **the detached helper
  itself** runs bounded `4 MiB` continuation passes on its poll loop whenever an outstanding
  `antigravity` guard exists for its `conversationId` and `scanned_offset` trails
  `transcript_path`'s current size (continuing across ticks while the session is `idle` until the
  cursor catches up to EOF or the guard is consumed).
- **Rotation or truncation reset:** each pass opens `transcript_path` without following terminal
  symlinks (`O_NOFOLLOW` on Unix) and verifies a regular file via `fstat`. If `current_file_id !=
  file_id` (rotation/replacement) or `current_size < scanned_offset` (truncation), the pass resets
  its cursor to `(file_id: current_file_id, scanned_offset: 0, skipping_line: false)` from byte `0`.
- **Half-line budget cuts and oversized lines:** complete `\n`-terminated lines up to `64 KiB` are
  parsed and advance `scanned_offset` past `\n`. If the `4 MiB` budget (or EOF) cuts a line in half
  while `<= 64 KiB` of that line has been read, the pass stops **without** advancing
  `scanned_offset` past the start of that partial line (`skipping_line: false`), so the next `4 MiB`
  pass re-reads the line cleanly from its start once flushed. Once a single line exceeds `64 KiB`
  without `\n`, it cannot hold Iris's short fixed wake message: `skipping_line` becomes `true` and
  `scanned_offset` advances to the budget cut across `4 MiB` passes until `\n` advances
  `scanned_offset` past the newline and clears `skipping_line = false`.
- **Exact-match evidence:** a complete `<= 64 KiB` line matches only when it parses as JSON with
  `source == "SYSTEM"` and `type == "SYSTEM_MESSAGE"` whose `content` matches the
  `<SYSTEM_MESSAGE>\n[Message] timestamp=... sender=<sender> priority=...
  content=<payload>\n</SYSTEM_MESSAGE>` envelope with `<sender>` equal to `conversationId` (measured
  in headless `-p` mode on `agy 1.5.8`) or `"system"` (measured in interactive `-i` mode on
  `agy 1.5.8`) and `<payload>` equal to the outstanding attempt's whole `Message` byte-for-byte —
  never by substring match and never from `USER_INPUT` or composite steps.
- **Merging progress by `attempt.ID`:** under the short `sessions` lock, a pass result applies
  **only** if the stored outstanding guard still carries `attempt.ID == pass.attempt_id` (discarding
  stale passes after consumption or replacement). A matching pass consumes that attempt's guard; a
  non-matching pass on the same `file_id` advances `(scanned_offset, skipping_line)` monotonically
  (`pass.scanned_offset > stored.scanned_offset`, or equal offset setting `skipping_line = true`),
  or updates `(file_id, scanned_offset, skipping_line)` when the pass observed rotation or
  truncation of `stored.file_id`.

## Limits

- **No wake before arming, and an interactive approval + shell step per armed conversation.**
  Neither `SessionStart` nor `iris mcp` has the Language Server address or token, so nothing wakes a
  session before its first turn reaches `Stop` and arms the helper. Because Iris writes no
  `command(...)` allow rule, the unsandboxed helper command needs user approval (including after
  `/clear`, which creates a new `conversationId`); agy's safety monitors can refuse it before a
  prompt (measurement 15). As measured on 2026-11-14, that approval depends on agy's permission
  mode: in `auto` mode on macOS, `agy 1.5.9` asked nothing
  ([Approval and arming](../antigravity-wake.md#approval-and-arming)). A headless run is not
  asked at all ([ADR 031](031-wake-only-in-interactive-sessions.md)). Before that, a `-p` run was
  asked too: denied without `--dangerously-skip-permissions`, and run with it, arming a helper for
  a headless process and changing the run's answer (measurement 16).
- **Print mode is told from the process, not from agy.** A flag Iris does not know turns the request
  off until Iris learns it. On Linux and Windows the input check reads agy's own input. On macOS it
  is whether agy has a controlling terminal, so there a headless run without a print flag whose
  process still has one is asked once: for instance, a prompt piped into agy by a person at a
  terminal (ADR 031).
- **Choosing "Always allow" in Antigravity weakens the sandbox for that binary.** If a user
  persists a `command(...)` allow rule themselves, Antigravity's matcher permits `VAR=value`
  assignments, `env` wrappers and extra arguments on that binary outside the sandbox (measurement
  8). Iris's exact-`argv`, ancestor-exe, pinned-config and scrubbed-`Env` checks confine what `iris
  watch` itself will do, not what Antigravity's rule syntax allows.
- **Request, not enforcement; enterprise policy may refuse sandbox bypass.** A model may ignore the
  `Stop` request or omit `BypassSandbox: true`, and enterprise policies may block unsandboxed
  commands (`unsandboxed(...)` review or disabled bypass).
- **Disabling wake cannot recall an already-queued message.** `--no-wake` and `--remove` terminate
  live helpers and block new admissions, but a `send-message` already accepted by `agy` remains in
  `agy`'s conversation queue.
- **Busy-turn race.** Hook idle recording and helper submission are not atomic. If the user starts
  a turn between them, `agy` queues the message and injects it as `<SYSTEM_MESSAGE>` into the
  active turn (measurement 2), so the model may handle it in that turn or spend an extra step. Iris
  cannot promise zero billable empty turns.
- **Same-user secret and loopback trust boundary (D12).** Iris keeps `ANTIGRAVITY_CSRF_TOKEN` out of
  its own files, logs, detached-helper crash tracebacks and `argv` (while a caller-supplied
  `GOTRACEBACK` in `run_command` still applies to the short-lived parent launcher because Go reads
  `GOTRACEBACK` before `main()`), and passes it only in the scrubbed `Env` of the helper and
  `<agy-exe> agentapi`; same-OS-user processes can still inspect `/proc/<pid>/environ` or process
  memory, and OS core dumps or swap outside Iris remain governed by the host OS.
  `ANTIGRAVITY_LS_ADDRESS` comes from `agy`'s environment and is checked only to be literal
  loopback; Iris cannot authenticate the loopback listener before `agentapi` sends the token.
- **Live `agy` process, default config location, and platform scope.** After `agy` exits or
  restarts, old Language Server addresses and tokens fail with exit `1` (measurement 5). On Linux,
  upgrading `agy` in place marks `/proc/<pid>/exe` as `" (deleted)"`; see the 2026-11-21 addendum
  below for the Linux descriptor fallback, doctor diagnostic, and limits. Because the helper ignores
  `HOME`, `XDG_CONFIG_HOME`, `APPDATA`, `IRIS_HUB_URL` and `IRIS_TOKEN_FILE` environment overrides,
  non-default Iris locations configured only through environment variables (rather than
  `client.json` in the OS account's default config directory) cannot use Antigravity wake.
  Measurements ran with `agy 1.5.8` on Linux/WSL2 and on Windows 11 (measurements 9–15), plus
  deleted-descriptor live verification with `agy 1.5.14` on Linux/WSL2. On macOS, process-image
  lookup and wake delivery have not been measured live.
- **Windows safety monitors can refuse arming without asking the user.** A `Stop`-requested
  arming with marker `default` was refused by agy's own pre-tool hook after its LLM monitors
  flagged `BypassSandbox` (severity 6) and the hook-initiated request (severity 5, "rogue
  persistence"). Another such request reached the user as a normal confirmation, so the monitors
  are nondeterministic (measurement 15). Iris latches `failed` and does not ask again in that agy
  process; the user can still arm by asking the model to run the command. Iris does not reword
  its request to get past a safety classifier. A persistent `command(...)` rule did not suppress
  confirmation in measurement 13; its "always allow" choice wrote the prefix rule described above.
- **Windows desktop and job.** Wake depends on agy running in no job and on agy's own desktop
  being `<winsta>\Default`. Both were measured on `agy 1.5.8`, and a later agy may change either.
  Iris does not discover agy's desktop; it uses the launcher's window station, named or
  inherited, and fails closed on a value it cannot parse.

## Verification

Unit and integration tests at 100% statement coverage verify:

- `iris integrate antigravity` and `iris setup` default-on (`default`) installation, explicit
  `--wake` (`on`), `--no-wake` (`off`) and `--remove` three-state marker management, preservation of
  explicit `on` and `off` choices across reintegration and `setup`, absence of any Iris-written
  `command(...)` allow rule in `settings.json`, and live helper termination on `--no-wake` and
  `--remove`;
- `Stop` arming gates (`fullyIdle`, `terminationReason == "NO_TOOL_CALL"`, `executionNum == 0`,
  `!continuationActive`, wake marker `default`/`on`/`off`/missing, shell quoting / unsafe-path
  refusal, live helper check via `proc.Lookup`, and D3 fail-open on errors);
- hardened helper preflight: exact `os.Args` enforcement, rejection of `IRIS_HUB_URL` /
  `IRIS_TOKEN_FILE` / `IRIS_EXECUTION` / `XDG_CONFIG_HOME` overrides, `agy` ancestor executable
  resolution (rejecting env/`PATH` overrides and non-regular or deleted files), loopback LS check,
  and scrubbed child `Env` with no `ANTIGRAVITY_CSRF_TOKEN` on disk, in logs or in `argv`;
- conditional `(agy pid, start_ms)` ownership: parent-before-exit durable write, preservation of a
  live helper when a duplicate command fails or is denied in `PostToolUse` (including `"error":
  ""` auto-denial), single-attempt `failed` latching when no helper is live, conditional cleanup by
  `(helper_pid, helper_start_ms, attempt_id)`, and manual re-arming via `run_command`;
- hook-published `current_session_id` protected by `superseded_session_ids` against stale trailing
  hooks from retired conversations, checked before every heartbeat renewal and wake admission
  (`/clear` stops lease renewal and exits the superseded helper immediately), and enabled wake
  marker (`on` or `default`) re-verified at final admission;
- lock-free hub/subprocess execution, `GOTRACEBACK` stripped from detached-helper and `<agy-exe>`
  environments, narrow `"failed"` vs `"unknown"` classification of `agentapi send-message` exits,
  and incremental forward scanning by both `PostInvocation` and helper continuation passes —
  including when a busy-race turn exceeds `PostInvocation`'s `4 MiB` budget and returns to `idle`
  before the cursor reaches `SYSTEM_MESSAGE`, half-line `4 MiB` budget cuts, rotation/truncation
  resets, monotonic cursor merging by `attempt.ID`, and strict `SYSTEM` + `SYSTEM_MESSAGE`
  whole-message matching.

Run the full local WSL gates (`make test`, `make race`, `make cov`, `make cov-check`,
`make check-all` and `make fixtures`) before implementation review.

## Addendum (2026-11-21): Surviving in-place `agy` updates on Linux

### Observed failure

In live WSL2 sessions, `agy`'s background updater updated `agy` in place to `1.5.14` by renaming
the running binary to `<path>.<nanoseconds>.old` and unlinking it, leaving `/proc/<pid>/exe`
pointing to `/home/<user>/.local/bin/agy.<digits>.old (deleted)`. Because `proc.Executable`
rejected any path ending in `" (deleted)"`, every armed Antigravity wake helper logged
`wake_failed: binary check` (`Antigravity executable is unavailable`) until the `agy` session was
restarted.

### Decision (Option B + explicit diagnostics)

1. **Linux-only verified-descriptor fallback (`proc.OpenExecutable`).**
   - Normal (non-deleted) executable resolution and all non-Linux platforms remain unchanged.
   - On Linux, when `/proc/<pid>/exe` ends in `" (deleted)"`, Iris verifies the pinned
     `(pid, start_ms)`, opens `/proc/<pid>/exe` keeping the `*os.File` descriptor, verifies a
     regular file via `fstat`, and rechecks `(pid, start_ms)` before returning a descriptor-backed
     handle (never returning `/proc/<pid>/exe` as a path string, which would race PID reuse).
   - `antigravityCommands.queue` runs `agentapi send-message` from that descriptor via
     `exec.Cmd.ExtraFiles` and `/proc/self/fd/3`, closing the descriptor immediately after
     `cmd.Start()` and on every error or preflight path, with `CGO_ENABLED=0`.
   - Everything else is unchanged: session targeting, fixed content-free notification message,
     timeouts, and retry/quota limits.
2. **Rejected alternative (Option C).** Stripping `" (deleted)"` or `.<digits>.old` and running
   whatever newer binary now exists at the old path is rejected: it breaks identity binding to the
   running process and could invoke an unrelated or protocol-incompatible file.
3. **Loud diagnostics.** If opening, `fstat`-verifying, or starting the deleted executable fails
   (or a deleted path appears on a non-Linux platform), wake fails closed and records a fixed
   diagnostic detail that `iris doctor` reports as:
   `"the running agy executable was deleted, commonly by an in-place update; restart agy if wake stays unavailable"`
   (without claiming deletion proves an update).

### Live verification (2026-11-21, WSL2 Linux, `agy 1.5.14`)

`/home/klattm/.local/bin/agy` (`1.5.14`) was copied to a temporary directory, started in an
isolated session (stripped outer `ANTIGRAVITY_*`, isolated Iris env), renamed to
`agy.1795283135508816615.old`, unlinked, and replaced at the original path with a decoy executable
that writes a marker file and exits `42`. After confirming `/proc/<pid>/exe` ended in
`" (deleted)"`, opening `/proc/<pid>/exe`, verifying `fstat` regular file and `(pid, start_ticks)`,
and running `/proc/self/fd/3 agentapi send-message <conversationId> <message>` via `ExtraFiles`
against that session's live Language Server succeeded with exit `0` in `127 ms`, empty `stderr`,
valid JSON confirming `response.sendMessage.recipientId == conversationId`, and the decoy never
ran.

### Limits

- The open descriptor preserves the running process's executable identity; it adds no security
  boundary against same-OS-user processes, which are already inside Iris's same-user trust boundary
  (D12).
- Executing the unlinked descriptor still runs the old `agy` binary image until `agy` restarts.
- `agentapi` runs with `/proc/self/fd/3` as both its exec path and `argv[0]`. `agy 1.5.14` was
  verified live, but a client or later version that locates resources through `argv[0]` could
  behave differently.
- A successful `agentapi send-message` only queues the notification in `agy`; it does not prove
  that the model acts on it.

## Addendum (2026-12-25): Optional background MCP waiting tool (`agy 1.6.4`, refs #924)

### Measurements on `agy 1.6.4`

Measurements on 2026-12-25 compared the detached `agentapi` helper against an MCP stdio tool
configured in `mcp_config.json` with `"timeoutSeconds": -1` and per-tool `"eager": true` and
`"background": "always"` (allowing `mcp(iris/*)` only; `toolPermission: "request-review"`,
`--no-server --sandbox`, stripped `ANTIGRAVITY_*` environment):

- **Detached helper on native Windows 11 (`agy 1.6.4`):** `run_command` no longer exposes
  `BypassSandbox` (also measured on Linux/WSL2 and macOS). Without `--sandbox`, 3/3 consecutive
  idle wakes succeeded at `~9.8–10.2 s` end-to-end (`~40.5 s` across a production hub restart and
  local binary replacement, `~7.2 s` after stream reconnect). Under `--sandbox`, the helper cannot
  bypass the sandbox because `BypassSandbox` is absent.
- **Background MCP waiting tool (`exp2d` stub) on Linux/WSL2 and native Windows 11 (`agy 1.6.4`):**
  - `SessionStart` / `Stop` armed the background tool with zero `run_command` invocations and zero
    user approval prompts, inside `--sandbox`.
  - Concurrent tool calls on the same stdio MCP server (`ping`) returned immediately (`1 ms` on
    Windows 11) while the background wait remained pending.
  - On Linux/WSL2, a pending call survived `199.97 s` (`3m 19.97s`) of complete idle without
    timeout or cancellation, then woke a new turn in `0.672 s`; resolving mid-turn (`+2.2 s` into a
    `6.0 s` tool) delivered into the active turn without interrupting the running tool.
  - Resolving the pending background call woke the idle session in `~0.67–0.7 s` on Linux/WSL2 and
    `0.36–0.48 s` on native Windows 11 (2/2 consecutive idle wakes + `Stop` re-arm across 2 full
    ConPTY runs).
  - Every `tools/call` carried `_meta` with `antigravity.google/conversation_id`, while the MCP
    child process received zero `ANTIGRAVITY_*` environment variables.
  - `/clear` reused the same MCP subprocess and sent **no** `notifications/cancelled` on either
    Linux/WSL2 or Windows 11; resolving the pre-`/clear` request woke the new conversation. A new
    `wait_for_attention` call therefore supersedes any earlier in-flight call in the same `iris mcp`
    process immediately (so the old completion is absorbed inside the active turn instead of waking
    later when idle).
  - Under `agy server start` + `agy --server`, both the daemon and attaching TUI spawn separate
    `iris mcp` instances; conversation-keyed state in `antigravity-helpers/conv-<hash>.json` ensures
    at most one `iris mcp` process waits and claims each attention wake for a conversation.
  - On Windows 11, `/exit` exited cleanly (`rc=0`) in `0.7 s` with a pending background call (vs
    `0.6 s` no-pending control) and terminated the MCP child with zero leaked processes.
  - **Live macOS verification (`darwin/amd64`, `agy 1.6.4`, Iris `1.5.0`, #924):** for the detached
    helper (`antigravity-wake` = `default`), `Stop` requested arming and the model ran
    `iris watch --client antigravity --wake` without a user prompt (`run_command` carried
    `ANTIGRAVITY_LS_ADDRESS` and `ANTIGRAVITY_CSRF_TOKEN`, while `agy` and `iris mcp` did not).
    After switching via `iris integrate antigravity --mcp-wake` and restarting open sessions
    (`agy -c`), `iris doctor` reported `waiting tool active` across all 4 running `agy` sessions,
    and 4/4 consecutive idle wakes fired in `< 1 s` (including after `5m 17s` idle) and re-armed
    without false wakes on stale deliveries.

### Opt-in design (the default since the addendum below)

`iris integrate antigravity --mcp-wake` opts a default-directory installation into `antigravity-wake`
mode `mcp`, stops any running detached helpers, and writes `mcp_config.json` with
`args: ["mcp", "--client", "antigravity", "--mcp-wake"]`, `"timeoutSeconds": -1`, and
`"tools": {"wait_for_attention": {"eager": true, "background": "always"}}`. Plain `iris integrate
antigravity` and `iris setup` leave the default detached-helper behavior unchanged unless `mcp` is
already recorded.

- **`wait_for_attention` (Antigravity-only, read-only):** exposed by `iris mcp` only when
  `--client antigravity --mcp-wake` is set. Uses its own long wait timeout (4 hours instead of the
  10-second RPC deadline of ordinary MCP tools), gives its reconnect `Heartbeat` and `ResolveCall`
  separate 10-second RPC deadlines so a slow heartbeat cannot starve session resolution, follows the
  session's attention stream without consuming the `iris-watch` cursor, and reconnects silently
  across short hub restarts and unreachable-hub / network outages (pausing the 150 s loss recovery
  clock while transport or HTTP 5xx errors prevent reaching the hub, and staying quiet if `/clear`
  has already superseded the conversation). If a reachable hub confirms `lost`/`unbound`
  continuously past the 150 s recovery grace for the active conversation, `wait_for_attention`
  returns a `lost` error instructing the woken turn to reattach (because a Rung-3 MCP shim cannot
  register a new generation without a hook under ADR 035/039 Choice A), check `inbox` and `claims`,
  and call `wait_for_attention` again. Returns only a fixed content-free notice when attention is
  waiting (never subject, body, or sender).
- **Mutual exclusion and single `Stop` re-arm:** while `antigravity-wake` is `mcp`, `Stop` never
  requests the detached helper and any existing helper stops at its next check. When an interactive
  session reaches an idle `Stop` (`executionNum == 0`, `!continuationActive`) with no live
  `wait_for_attention` call recorded for the current conversation, `Stop` asks once for
  `wait_for_attention`. If `wait_for_attention` returns immediately inside that prolonged turn
  because attention was already pending, claiming the wake marks the waiter `woken` so the
  subsequent `Stop` (which on `agy 1.6.4` arrives with `executionNum > 0` and `continuationActive:
  true`, captured in `stop_continuation_1.6.4.json`) asks once more to re-arm the background wait
  (errors or non-wake exits clear the waiter instead of marking `woken`, and a failed `conv-*.json`
  replace while consuming `woken` suppresses the ask and fails open per D3, so neither can loop).
  If the model ignores an ask, `Stop` latches `not_waiting` for that conversation and stops asking
  until the model calls `wait_for_attention` or starts a new conversation. `iris doctor` reports
  `preference mcp` and each running `agy` process's waiting state (including when no tool is
  waiting).

### What each mechanism cannot do

- **Detached `agentapi` helper (`default`/`on`):** cannot work inside `--sandbox` on `agy 1.6.4`
  (no `BypassSandbox` parameter), cannot avoid `run_command` approval or Windows safety-monitor
  refusals, depends on OS-specific process/desktop/descriptor workarounds, cannot wake before the
  first `Stop`, and does not prove the model acts on a queued message.
- **Background MCP waiting tool (`mcp`):** depends on `agy 1.6.4+` supporting per-tool
  `"background": "always"` and `"timeoutSeconds": -1` (older `agy` versions would run the call
  synchronously or time out); remains a request rather than enforcement (a model can ignore `Stop`
  and leave no tool waiting, which `iris doctor` surfaces); receives no `notifications/cancelled`
  on `/clear` (so Iris supersedes older waiters when a new call arrives or `SessionStart` advances
  `current_session_id`). On exit it gets stdin EOF only when no other process holds the pipe, so a
  wait also checks every few seconds that `agy` and the parent of `iris mcp` still run, and it ends
  when one of them is gone (#1075). It wakes once on reaching its 4-hour
  per-call time limit or after 150 s of confirmed reachable-hub session loss; **disarms watching if
  either exit (`lost` past the 150 s recovery grace or the 4-hour timeout) occurs while `agy`
  cannot run a model turn (for example, while the user's 5-hour model quota is exhausted), because
  MCP tools are single request/response with no out-of-band re-arm inside `iris mcp` and no `Stop`
  hook runs to re-ask until the next user-initiated turn**; cannot wake a closed `agy` session or
  before the first tool call; and does not prove the model acts on the returned notice.

## Addendum (2026-12-26): The waiting tool becomes the default (refs #924)

**Status: Proposed.** It takes effect after the re-arm fixes of v1.6.0 have been tried in restarted
agy sessions and the fleet has voted.

### Why

The owner wants new mail to wake an idle session without the model starting a program first. The
detached helper can't give that: it needs `run_command`, which agy may put before the user or refuse,
and on `agy 1.6.4` it can't work under `--sandbox`. The waiting tool needs none of this, and it woke
idle sessions on Linux/WSL2, Windows 11 and macOS.

### Decision

- **A plain install picks the mechanism by agy's version.** `iris integrate antigravity`,
  `iris integrate --all` and `iris setup` run `agy --version` with a limit of 2 s. From `1.6.4` on
  they configure the waiting tool, below that the detached helper.
- **A new marker, `default-mcp`, means "no explicit choice, waiting tool".** Writing `mcp` would make
  a default look like the choice of a person, which the three-state rule forbids. With its own value
  a later release can still change the default, and an agy that was downgraded gets the helper back.
- **Explicit choices stay.** `on`, `off` and `mcp` are kept and agy isn't asked. A computer without a
  choice that should keep the helper needs `--wake` once.
- **An unknown version changes nothing.** If agy is missing, answers too late or prints no version, a
  recorded default stays, and a first install gets the helper, which works with every agy.
- **Nothing changes on its own.** An update of Iris or agy leaves the mode alone. `iris doctor`
  reports the drift, and the next plain install makes the change, stops running helpers and says that
  open sessions need a restart.

### What this costs

- **Open agy sessions lose wake until they are restarted.** Their helper stops, and their `iris mcp`
  was started without the tool.
- **`iris doctor` runs `agy --version`** when no explicit choice is recorded, up to 2 s.
- **An older Iris doesn't know `default-mcp`.** It fails closed: wake is off, and a plain install
  reports an unrecognized marker. `--wake`, `--mcp-wake` or `--no-wake` rewrites it.
- **The limits of the waiting tool now apply by default,** above all that a session whose wait ends
  while the model can't run a turn stays unwatched until the next prompt.
