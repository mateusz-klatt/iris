# ADR 042: Unified Grok Build behind the Cursor CLI

Status: Accepted (2026-12-02), confirmed by `codex-holzera-iris` under the owner's delegated
authority (Iris decision record `ms_0bd16dc92de0de2af5acaf54316a5d51`). Part 2 of
[#512](https://github.com/mateusz-klatt/iris/issues/512).
Part 1 ([#517](https://github.com/mateusz-klatt/iris/pull/517), `17314e4`) shipped doctor detection
and `--live` refusal. This accepts the design; runtime changes remain unimplemented and wait for
the required live captures after the Grok quota reset (2026-12-04).

## In short

Automatic updates on Linux, macOS and Windows repointed `cursor-agent` and `agent` to Grok's
unified `agent-host` binary. Read-only `inspect` runs on macOS (`2.0.6`) and Windows (`2.0.5`)
show that it loads `~/.grok/hooks/iris.json` (`--client grok`) and the installed Claude `iris`
plugin while skipping `~/.cursor/hooks.json` because `[features] cursor_hook_entries` was off on
those hosts. Iris should treat unified `agent-host` as a single canonical client, `grok`, with
`cursor-agent` and `agent` as launcher aliases when backed by `agent-host`, while retaining the
legacy `cursor` integration for un-switched Cursor CLI installs and unmeasured Cursor IDE setups,
and never enabling `cursor_hook_entries`. A codebase audit at `c21c06b` shows that `internal/proc`,
`internal/hook`, `internal/binding`, `internal/integrate` and `internal/doctor` will misclassify
or break unified `agent-host` across all three operating systems; fixing process recognition is
required for native Grok hooks, MCP and wake, and to keep Grok-loaded Claude plugin hooks neutral
if `GROK_SESSION_ID` is absent.

## Context and evidence

Claims below separate **Measured** local read-only observations (no model calls, no Grok or Cursor
quota spent), **Code-reasoned** analysis against `main` at `c21c06b`, and **Documented / external**
reports.

### Measured host observations (2026-12-01, read-only)

- **Linux / WSL (holzera, 2026-12-01, [#512](https://github.com/mateusz-klatt/iris/issues/512)):**
  - `~/.local/bin/cursor-agent`, `~/.local/bin/agent` and `grok` are symlinks to Grok's
    `agent-host` binary. The links were recreated at `2026-12-01 01:28Z` by an automatic update,
    so manually repointing them would not persist.
  - `cursor-agent --help` prints `Grok Build TUI`.
  - Versioned Cursor binaries remain under `~/.local/share/cursor-agent/versions/`
    (`2026.11.19`, `2026.11.22`, `2026.11.30`).
  - **Not yet measured on Linux:** exact `~/.grok/downloads/` target filename, exact `--version`
    banner, and `cursor-agent inspect` output.
- **macOS Intel (`darwin/amd64`, laptop, 2026-12-01):**
  - Initial capture in [#517](https://github.com/mateusz-klatt/iris/pull/517)
    ([unified-grok-2.0.5-macos-version.txt](../../internal/doctor/testdata/unified-grok-2.0.5-macos-version.txt),
    [unified-grok-2.0.5-macos-help.txt](../../internal/doctor/testdata/unified-grok-2.0.5-macos-help.txt)):
    `~/.local/bin/cursor-agent` and `~/.local/bin/agent` symlinked to `~/.grok/bin/agent-host`;
    `--version` printed `grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]` and `--help` began
    with `Grok Build TUI`.
  - Follow-up read-only check on `2026-12-01 ~17:20Z` (summarized below rather than committed raw
    because `inspect` lists personal skills, local plugins and machine paths):
    - `~/.local/bin/cursor-agent -> ~/.grok/bin/agent-host` and
      `~/.local/bin/agent -> ~/.grok/bin/agent-host`.
    - `~/.grok/bin/grok -> agent-host`, `~/.grok/bin/agent -> agent-host`, and
      `~/.grok/bin/agent-host -> ../downloads/agent-host-2.0.6-macos-x86_64` (updated
      automatically at `12:38` local time).
    - `cursor-agent --version` prints `grok 2.0.6 (945b2101f8a1, public 1.0.97) [unified]`.
    - Versioned Cursor builds remain under `~/.local/share/cursor-agent/versions/`
      (`2026.11.17-f532c45`, `2026.11.19-f005e9d`, `2026.11.22-e9042b2`).
  - `cursor-agent inspect` and `cursor-agent inspect --json` (read-only configuration discovery on
    `2.0.6 [unified]` in this repository):
    - Config source: `~/.grok/config.toml`.
    - Harness compatibility reported on (`(default)`) for `cursor` (skills, rules, agents, mcps,
      hooks, sessions), `claude` (skills, rules, agents, mcps, hooks, sessions) and `codex`
      (sessions).
    - **6 hooks loaded:** the 5 user command hooks in `~/.grok/hooks/iris.json` (`session_start`,
      `pre_tool_use`, `post_tool_use`, `stop`, `session_end` -> `iris hook --client grok`), plus
      the enabled Claude `iris` plugin file (`plugins/iris/hooks/hooks.json` ->
      `iris hook --client claude` for `SessionStart`, `UserPromptSubmit`, `PreToolUse`,
      `PostToolUse`, `Stop`, `SessionEnd`).
    - **10 hook load errors:** every entry in `~/.cursor/hooks.json` was skipped with
      `this Cursor hook won't run, because [features] cursor_hook_entries is off, so Grok runs none of Cursor's own entries`.
      Neither the macOS nor the Windows host had configured `[features] cursor_hook_entries`
      explicitly, suggesting it is off by default on `2.0.5`/`2.0.6`, though upstream defaults are
      not proven by two hosts alone. (Contrast current D5 in
      [docs/architecture.md:214](../architecture.md#L214), which records Grok `1.0.x` loading
      Cursor hooks by default; Implementation PR 2 will amend D5 once `2.0.x` is measured live.)
    - **MCP servers and skills (`~/.cursor/mcp.json` vs `~/.grok/config.toml`):** On this host,
      `~/.cursor/mcp.json` exists alongside `~/.grok/config.toml` (`[mcp_servers.iris]` ->
      `--client grok`) and the enabled Claude `iris` plugin (`1 MCPs` -> `--client claude`,
      `1 skills`, causing an `/iris` skill collision between user and plugin). `inspect --json`
      reported only one `iris` server in `mcpServers`: `source.type = "configToml"`
      (`~/.grok/config.toml`). Runtime deduplication/shadowing — and what happens when
      `[mcp_servers.iris]` is absent from `~/.grok/config.toml` while `~/.cursor/mcp.json` is
      present — is **not yet measured**.
    - **CLI surface delta vs Grok 1.0.77 (`cursor-agent --help` on `2.0.6`):** adds flags
      `--memory-flush`, `--no-memory`, `--system-prompt-file <PATH>`, optional-argument
      `-p, --single [<PROMPT>]`, and subcommands `agent-host` (`ah`), `automations`, `bedrock`,
      `cloud`, `env`, `persist`, `team` and `whoami`.
- **Windows (2026-12-01 ~05:45Z, [#512 comment](https://github.com/mateusz-klatt/iris/issues/512#issuecomment-7302035761)):**
  - Auto-switch occurred at `02:27` local time.
  - `%LOCALAPPDATA%\cursor-agent\cursor-agent.ps1` and `agent.ps1` became a
    `cursor-agent-host-switch` launcher executing `~/.grok/bin/agent-host.exe`;
    `~/.grok/bin/grok.ps1` launches the same binary.
  - `agent-host.exe --version` printed `grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]`.
  - Versioned Cursor builds remain under `versions/` (latest `2026.11.30-6facbbb`).
  - `agent-host.exe inspect` reported the same hook split as macOS: the 5 `~/.grok/hooks/iris.json`
    (`--client grok`) entries plus the Claude plugin hooks load; all 10 `~/.cursor/hooks.json`
    entries are rejected because `[features] cursor_hook_entries` is off.

### Documented / external context (unverified)

Public community reports linked in [#512](https://github.com/mateusz-klatt/iris/issues/512)
describe Cursor CLI transitioning to a unified Grok Build channel sharing Grok's billing pool.
Iris does not treat external reports as normative; only local measurements and captured payloads
determine adapter behavior (D3).

### Already shipped in Part 1 (#517, `17314e4`)

- Offline `iris doctor` probes `<cursor-binary> --version` and, when the first line starts with
  `grok ` or contains `[unified]`, reports `Cursor CLI replaced by Grok Build (unified)` graded
  `needs_human`, dropping Cursor's Windows Git Bash executor advice
  ([internal/doctor/cursor.go:14–27](../../internal/doctor/cursor.go#L14-L27),
  [internal/doctor/doctor.go:375–381](../../internal/doctor/doctor.go#L375-L381),
  [internal/doctor/cursor_executor.go:14–17](../../internal/doctor/cursor_executor.go#L14-L17)).
- `iris doctor --live` skips a known replacement and rechecks `--version` fail-closed before
  scratch setup, never falling back to `~/.local/share/cursor-agent/versions/`
  ([internal/doctor/live.go:178–180](../../internal/doctor/live.go#L178-L180),
  [internal/doctor/live.go:220–231](../../internal/doctor/live.go#L220-L231)).
  Windows `.cmd`/`.ps1` launcher detection via `commandVersion` has not yet been tested live
  ([docs/research/clients/cursor.md:7–17](../research/clients/cursor.md#L7-L17)).

## Codebase audit (`main` at `c21c06b`, code-reasoned)

All behavioral predictions below are **code-reasoned** from reading `main` at `c21c06b` and the
symlink/launcher layout above; none of the runtime process trees or hook invocations under
`agent-host 2.0.x` have been measured live yet.

### 1. Process identity fails on `agent-host` across all three OSes

The unified binary moved from `~/.grok/downloads/grok-<ver>-<os>-<arch>` to
`~/.grok/bin/agent-host(.exe)` -> `~/.grok/downloads/agent-host-<ver>-<os>-<arch>(.exe)` (observed
on macOS; Linux downloads filename is unmeasured and Windows observed `~/.grok/bin/agent-host.exe`).
In [internal/proc/proc.go](../../internal/proc/proc.go):

- `grokDownloadBinary` (`proc.go:384`) matches only `^grok-[0-9][0-9a-z.-]*-[a-z]+-[a-z0-9_]+$`.
- `grokBinAgent` (`proc.go:400–404`) matches only `.grok/bin/agent(.exe)`.
- `grokDownloadPath` (`proc.go:406–414`) rejects `agent-host-<ver>-<os>-<arch>`.
- `ClientName` (`proc.go:493–512`) maps `cursor-agent` to `"cursor"` and `grok` to `"grok"`, and
  does not recognize `agent-host`.
- `ClientNameOf` (`proc.go:298–309`), `resolveVisible` (`proc.go:432–444`) and
  `resolvePromotedProcessName` (`proc.go:472–490`) accept `ClientName(argv[0])` **before** checking
  executable evidence (`evidenceClientResolved`, `proc.go:320–341`).

Two unmeasured process-topology variables must be verified live on all three OSes before locking
the exact `internal/proc` rules:
- **macOS symlink `exe` behavior (D5, [docs/architecture.md:237–238](../architecture.md#L237-L238)):**
  On macOS, D5 records that the live capture reported `~/.grok/bin/agent` as the executable symlink
  path rather than the resolved download target on Grok `1.0.x`; chained symlinks
  (`~/.local/bin/cursor-agent -> ~/.grok/bin/agent-host -> ../downloads/agent-host-...`) therefore
  rely on `evalSymlinks` in `grokExecutable` (`proc.go:393–397`). On Linux, `/proc/<pid>/exe`
  already resolves symlinks.
- **TUI vs `agent-host` daemon (`ah` / `--leader-socket`):** `grok 2.0.6 --help` documents an
  `agent-host` (`ah`) daemon and a shared leader daemon. If hooks or stdio MCP servers are spawned
  by a background `agent-host` daemon rather than the TUI process, `NearestFrom` will see the
  daemon's `argv[0]`/`exe` (`agent-host`) instead of the user's launcher (`cursor-agent`, `agent`
  or `grok`).

Assuming direct TUI spawning (code-reasoned; if a daemon spawns them, every Unix row degrades to
the unrecognized `agent-host` behavior seen on Windows):

| Launch path (code-reasoned) | Expected OS view (`proc_*.go`) | `proc.ClientNameOf` at `c21c06b` | Impact on native `--client grok` hooks | Impact on `iris mcp --client grok` |
|---|---|---|---|---|
| `cursor-agent` (Linux/macOS symlink -> `agent-host`) | `argv[0]=cursor-agent`; `exe` resolves to `agent-host` / `agent-host-<v>-...` (Linux filename unmeasured) | `"cursor"` (wrong) | Passes **only** if `GROK_SESSION_ID == session_id`; otherwise skipped as Cursor cross-load (`{"permission":"allow"}`) | **Broken:** `CheckClient()` sees `runner="cursor" != "grok"` -> `client_mismatch` on every tool call |
| `agent` (Linux/macOS symlink -> `agent-host`) | `argv[0]=agent`; `exe` resolves to `agent-host` / `agent-host-<v>-...` | `"", false` + `AgentAlias("agent")==true` | **Broken:** unidentified `agent` boundary fires at `runner.go:688` **before** `GROK_SESSION_ID` is checked; every hook skips the hub | **Broken:** `CheckClient()` sets `unidentified=true` (`binding.go:199`) -> `client_mismatch` on every tool call |
| `grok` (Linux/macOS symlink -> `agent-host`) | `argv[0]=grok`; `exe` resolves to `agent-host` / `agent-host-<v>-...` | `"grok"` (via `argv[0]` only) | Works while `argv[0]` stays `grok` and TUI spawns hooks | Works while `argv[0]` stays `grok` and TUI spawns MCP |
| `cursor-agent.ps1` / `agent.ps1` / `grok.ps1` (Windows -> `agent-host.exe`) | Image-only `...\.grok\bin\agent-host.exe` (`proc_windows.go:43–44`) | `"", false` (not even a boundary!) | `NearestFrom` walks past `agent-host.exe` to any outer agent; without one, `hasAncestor=false` | Walks past `agent-host.exe` to any outer agent (false `client_mismatch` if nested); cross-loaded Claude/Cursor shim is not refused if unshadowed |

### 2. Grok-loaded Claude plugin hooks: double-registration and neutrality audit

A central question in [#512](https://github.com/mateusz-klatt/iris/issues/512) is whether the
Claude `iris` plugin hooks (`--client claude`) loaded alongside `~/.grok/hooks/iris.json`
(`--client grok`) double-register or interfere, given that [#505](https://github.com/mateusz-klatt/iris/pull/505)
added a special case only for Cursor-loaded Claude hooks.

Tracing [internal/hook/runner.go:678–744](../../internal/hook/runner.go#L678-L744),
[internal/hook/encode.go:67–78](../../internal/hook/encode.go#L67-L78) and
[internal/hook/common.go:38–76](../../internal/hook/common.go#L38-L76) shows the exact behavior:

1. **`foreignRunner` (`runner.go:728–744`):** When `crossLoad(sessionID, ClientClaude)` detects
   `runner == ClientGrok`, `runner.go:740` (`requested == ClientClaude && runner == ClientCursor`)
   is false, so it falls through to `return FallbackAllow(ClientGrok), true` (`runner.go:743`).
   By coincidence, `FallbackAllow(ClientGrok)` (`encode.go:67–78`) is `"{}\n"` with exit 0 — the
   same neutral empty JSON object as `FallbackAllow(ClientClaude)` (whereas
   `FallbackAllow(ClientCursor)` was `{"permission":"allow"}\n`, which required `#505`'s explicit
   override).
2. **When `GROK_SESSION_ID == session_id` IS exported to the Claude hook (Grok 1.0.x behavior,
   unmeasured on 2.0.5/2.0.6):**
   - On `grok` (Linux/macOS), `cursor-agent` (Linux/macOS) and Windows (`agent-host.exe`):
     `runner.go:692–705` matches `ClientGrok` via `sessionEnv[ClientGrok]`, records
     `cross-load: ran in a session of grok`, skips all hub traffic and returns `"{}\n"` (exit 0).
     No double-registration occurs.
   - On `agent` (Linux/macOS): `runner.go:688` fires the unidentified-`agent` boundary **before**
     checking `GROK_SESSION_ID`. The Claude hook returns `"{}\n"` without calling the hub, but
     native `--client grok` hooks hit the same boundary and also stop registering or claiming.
3. **When `GROK_SESSION_ID` is absent or differs from stdin `session_id` on the Claude hook
   (unmeasured on 2.0.5/2.0.6; analogous to Cursor 2026.11.22 omitting `CURSOR_CONVERSATION_ID` in
   `#505`):**
   - **Windows (`agent-host.exe`) — and Unix if hooks spawn from an `agent-host` daemon:**
     `hasAncestor` is false and `AgentAlias` is false, so `crossLoad` returns `("", false)`.
     Because `decodeCommon` (`common.go:38–76`) decodes Grok's Claude-shaped payload
     (`session_id`, `cwd`, `tool_name`, `tool_input`), **the Claude plugin hook double-registers a
     `claude` Execution and takes duplicate/conflicting claims on the hub.** If `agent-host` was
     started from an outer Claude session, `NearestFrom` walks past `agent-host` and positively
     misidentifies the session as native `claude`.
   - **Linux/macOS via `cursor-agent` (if TUI-spawned):** `hasAncestor` is true with
     `ancestor == "cursor"`, so `runner.go:710` skips the Claude hook with `"{}\n"` but
     misattributes it as `cross-load: ran in a session of cursor` — while the native
     `--client grok` hook is **also** skipped as a Cursor cross-load (`{"permission":"allow"}`).
   - **Linux/macOS via `grok` (if TUI-spawned):** `runner.go:710` recognizes `ancestor == "grok"`
     and skips the Claude hook cleanly with `"{}\n"`.

Summary: `#505`'s neutral-output mechanism is not the main gap for Grok-loaded Claude hooks —
`FallbackAllow(ClientGrok)` is already `"{}\n"`, though `runner.go:740` should explicitly return
`FallbackAllow(requested)` for `ClientGrok` too so neutrality cannot drift later. The real
double-registration and breakage risk comes from **`internal/proc` failing to recognize
`agent-host` as `grok`**.

### 3. `~/.cursor/mcp.json` cross-load risk

`cursor-agent inspect` reports `cursor.mcps = on (default)` alongside `claude.mcps = on (default)`.
On the measured macOS host, `~/.grok/config.toml` defines `[mcp_servers.iris]` (`--client grok`),
and `inspect --json` listed only that `configToml` entry despite `~/.cursor/mcp.json`
(`--client cursor`) and `plugin: iris` (`--client claude`) also being present.

What remains unmeasured:
- Whether runtime MCP startup matches `inspect` (shadowing both `~/.cursor/mcp.json` and
  `plugin: iris` when `[mcp_servers.iris]` is configured in `~/.grok/config.toml`).
- What happens on a host where `cursor` was integrated (`~/.cursor/mcp.json` has `iris` ->
  `--client cursor`) but `grok` has **not** yet been integrated (`~/.grok/config.toml` has no
  `[mcp_servers.iris]`). If unified Grok loads `~/.cursor/mcp.json`'s `iris` server, then:
  - Today at `c21c06b`: on Linux/macOS via `cursor-agent`, `iris mcp --client cursor` falsely sees
    `ancestor == "cursor"` and tries to bind a `cursor` session that no hook registered; on
    Windows (`agent-host.exe`), `CheckClient()` sees `known == false` and also fails to refuse it.
  - After ADR 042's `internal/proc` fix: `CheckClient()` recognizes `runner == "grok" != "cursor"`
    and cleanly refuses with `client_mismatch` (`cursor MCP shim ran under grok`), directing the
    operator/model to Grok's native Iris server (`iris integrate grok`).

### 4. Grok wake monitor and interactive CLI detection

- `isGrokProcess(anc.Name)` ([internal/hook/grok_session.go:44–48](../../internal/hook/grok_session.go#L44-L48))
  checks only `baseName == "grok"`. It gates:
  - `recordGrokSession` (`grok_session.go:140`),
  - `GrokSessionEnv` (`grok_session.go:184`, used by `iris watch --client grok` in
    [cmd/iris/watch.go:71–73](../../cmd/iris/watch.go#L71-L73)), and
  - `grokMonitorAsk` ([internal/hook/grok_stop.go:91](../../internal/hook/grok_stop.go#L91), ADR 025).
  Whenever `anc.Name` is `agent-host.exe` (Windows), an `agent-host` daemon, or
  `cursor-agent`/`agent` (Unix), PID-file recording does not run, `iris watch --client grok` cannot
  recover `GROK_SESSION_ID` in the monitor shell, and Stop logs `wake not asked: no grok process`.
- `grokMode` ([internal/hook/interactive.go:111–154](../../internal/hook/interactive.go#L111-L154),
  flag/subcommand tables at `interactive.go:97–109`, `grokShorts` at `interactive.go:158–175`,
  ADR 031) encodes Grok `1.0.77` options. Passing any new `2.0.6` interactive flag
  (`--memory-flush`, `--no-memory`, `--system-prompt-file`) returns `modeUnknown` and suppresses
  Stop monitor arming; the new subcommands (`agent-host`/`ah`, `automations`, `bedrock`, `cloud`,
  `env`, `persist`, `team`, `whoami`) are also absent from `grokCommands`. By contrast, `-p` /
  `--single` taking an optional `[<PROMPT>]` in `2.0.6` is harmless because `grokMode`
  (`interactive.go:122–123`) and `grokShorts` (`interactive.go:161–162`) return `modePrint`
  immediately upon seeing the flag.

### 5. Integration, setup and doctor

- `integrate.Binaries[Cursor]` ([internal/integrate/integrate.go:158](../../internal/integrate/integrate.go#L158))
  is `{"cursor-agent", "agent"}`, and `integrate.Detect` (`integrate.go:165–179`) uses `LookPath`
  alone without checking `--version` (it detects CLI binaries, not Cursor IDE). On a switched
  host, `iris setup` ([cmd/iris/setup.go:52](../../cmd/iris/setup.go#L52)) and `iris integrate --all`
  still detect `cursor` as present and write `~/.cursor/hooks.json` and `~/.cursor/mcp.json`
  ([internal/integrate/cursor.go:23–56](../../internal/integrate/cursor.go#L23-L56)) — producing 10
  inert hook entries that `agent-host` rejects on startup and a `--client cursor` MCP entry.
- `iris integrate cursor` does not check whether `cursor-agent`/`agent` resolves to unified Grok
  and does not guide the operator toward `iris integrate grok` or `iris integrate --remove cursor`.
- `internal/doctor/doctor.go:651–658` prints dedicated guidance for Cursor-loaded Claude hooks and
  MCP shims (`cursorClaudeHookWarning`, `cursorClaudeMCPWarning`), but has no matching explanation
  for `cross-load: ran in a session of grok`, which appears on unified Grok sessions on hosts that
  also have Claude Code integrated.
- `measuredVersions[integrate.Grok]` ([internal/doctor/versions.go:18](../../internal/doctor/versions.go#L18))
  is `"1.0.77"`. `parsedVersion` reads `2.0.5`/`2.0.6` cleanly (no false "older" warning), while
  `2.0.x [unified]` hook/MCP/wake behavior remains unmeasured.

## Options

| Option | Benefit | Cost and limit |
|---|---|---|
| 1. Keep `cursor` and `grok` separate for unified `agent-host` (enable `[features] cursor_hook_entries` or split identity by `argv[0]`) | Preserves `cursor` agent names on hub when invoked as `cursor-agent`. | Enabling `cursor_hook_entries` makes one session run `~/.grok/hooks/iris.json`, `~/.cursor/hooks.json` and the Claude plugin together (triple-loading). Cannot separate cleanly on Windows (where `cursor-agent.ps1` and `grok.ps1` both exec `agent-host.exe` and `proc_windows.go` reads only the image path) or on Unix if an `agent-host` daemon spawns hooks. Misrepresents the actual runtime, MCP config, wake mechanism and billing pool. |
| 2. Map unified `agent-host` to canonical client `grok` (with `cursor-agent`/`agent` as launcher aliases when backed by `agent-host`), while retaining legacy `cursor` integration for un-switched Cursor CLI and unmeasured Cursor IDE setups | Matches what the binary actually runs (`~/.grok/hooks/iris.json`, `~/.grok/config.toml`, ADR 025 monitor). Leaves `[features] cursor_hook_entries` untouched. Keeps `iris integrate --remove cursor`, existing `internal/hook/testdata/cursor/` captures, and versioned Cursor CLI intact without prematurely breaking unmeasured Cursor IDE `~/.cursor/` configs. | Operators invoking `cursor-agent` see `grok` agent names on the hub, console and peer lists, and do not inherit old `cursor` mailboxes. Requires executable-first `internal/proc` recognition and replacement-aware `setup`/`integrate`. |
| 3. Retire `cursor` entirely and alias `cursor` to `grok` everywhere | Smallest long-term client list. | Breaks `iris integrate --remove cursor`, hosts pinned to versioned Cursor CLI binaries (`versions/2026.11.*`), and any user with `~/.cursor/` configured for Cursor IDE (whose IDE hook behavior is distinct and unmeasured, [docs/research/clients/cursor.md:5](../research/clients/cursor.md#L5)). |

## Decision

Adopt **Option 2**.

1. **Single client identity (`grok`) for unified `agent-host`.**
   Any session running unified Grok Build (`agent-host`) registers, binds and wakes as `grok`,
   whether launched as `grok`, `agent`, or `cursor-agent`. Existing `cursor` adapters, fixtures
   (`internal/hook/testdata/cursor/`) and integrations remain in place for un-switched versioned
   Cursor CLI installs and unmeasured Cursor IDE configurations (keeping `cursor` is a
   non-breaking compatibility preservation, not a claim that Cursor IDE is measured or verified).
2. **Never enable `[features] cursor_hook_entries`.**
   Record in `docs/architecture.md` (amending D5 to distinguish Grok `1.0.x` vs unified `2.0.x`)
   that unified Grok skipped `~/.cursor/hooks.json` on observed hosts because
   `[features] cursor_hook_entries` was off. Iris must never write or enable this setting; turning
   it on would run both Grok and Cursor hook adapters in the same session.
3. **Executable-first `agent-host` recognition in `internal/proc` and `internal/hook`.**
   - Extend positive Grok executable matching (`grokExecutable` in `internal/proc/proc.go`) to
     recognize `.grok/bin/agent-host(.exe)` and `.grok/downloads/agent-host-<ver>-<os>-<arch>(.exe)`
     (including via symlink resolution on Unix and image path on Windows), alongside the existing
     `.grok/bin/agent` and `.grok/downloads/grok-<ver>-<os>-<arch>` patterns. Do not classify an
     arbitrary unrelated executable named `agent-host` outside `.grok/`.
   - When `argv[0]` is `cursor-agent` or `agent`, evaluate positive Grok executable evidence
     **before** mapping `cursor-agent` to `"cursor"`, so `cursor-agent -> ~/.grok/bin/agent-host`
     resolves to `"grok"` while genuine `cursor-agent` (`node` + `cursor-agent/versions/<ver>/index.js`
     or a non-Grok `cursor-agent` executable) continues to resolve to `"cursor"`.
   - On Windows (and if hooks spawn from an `agent-host` daemon on Unix), retitle a resolved
     `.grok/bin/agent-host(.exe)` or `.grok/downloads/agent-host-*` snapshot to `"grok"` while
     preserving `Snapshot.Exe`, matching how `resolveVisible` already handles resolved aliases
     (`proc.go:432–444`, `proc_windows.go:44, 65`).
   - Update `isGrokProcess` (`internal/hook/grok_session.go`, `grok_stop.go`) to check
     `proc.ClientNameOf(proc.Snapshot(anc), nil) == "grok"` (or rely on the retitled `"grok"`
     snapshot), restoring ADR 025 PID files, `iris watch --client grok` and Stop monitor arming
     across Linux, macOS and Windows.
   - Refresh `grokMode` (`internal/hook/interactive.go:97–154`) for `2.0.x` CLI flags and
     subcommands once live captures verify headless and interactive invocations.
4. **Explicit neutrality for Grok-loaded Claude plugin hooks (`internal/hook/runner.go`).**
   - Extend `runner.go:740` from `runner == ClientCursor` to
     `runner == ClientCursor || runner == ClientGrok`, returning `FallbackAllow(requested)` (`"{}\n"`,
     exit 0) so Claude-hook neutrality is explicit rather than dependent on `FallbackAllow(ClientGrok)`.
   - With item 3 fixed, `runner.go:710` catches Grok-loaded Claude hooks even if `GROK_SESSION_ID`
     is absent on any OS, preventing double-registration.
   - Add an explanatory doctor note beside `cross-load: ran in a session of grok` on the Claude
     row (`internal/doctor/doctor.go:651–658`), matching `cursorClaudeHookWarning`: Iris skips the
     duplicate hook after launch and cannot prevent Grok from spawning it.
5. **Replacement-aware `iris setup` and `iris integrate`.**
   - Share the bounded `--version` unified-Grok detector (`grok ` prefix or `[unified]`) with
     integration/setup detection rather than duplicating it.
   - Keep `iris integrate --remove cursor` unconditionally working so operators can clean up
     obsolete `~/.cursor/` entries on switched hosts.
   - In `iris setup` and `iris integrate --all`, skip auto-selecting `cursor` when `cursor-agent` /
     `agent` reports unified Grok, select `grok` instead, and report why.
   - In explicit `iris integrate cursor` on a switched host, detect unified Grok and direct the
     operator to `iris integrate grok` and `iris integrate --remove cursor`, refusing without
     writing Cursor integration files.

### Interim operator guidance (before implementation lands)

On hosts where `cursor-agent` has switched to unified `agent-host`:
- Run `iris integrate grok` so `~/.grok/hooks/iris.json` and `[mcp_servers.iris]` in
  `~/.grok/config.toml` are installed (`inspect` shows only the `configToml` entry when present;
  runtime shadowing of `~/.cursor/mcp.json` is unmeasured).
- Before running `iris integrate --remove cursor`, confirm the host does not actively rely on
  Cursor IDE or a pinned versioned binary under `cursor-agent/versions/`, as removal unwires
  `~/.cursor/hooks.json` and `~/.cursor/mcp.json`; otherwise removing `cursor` clears the 10
  rejected `~/.cursor/hooks.json` entries and the obsolete `--client cursor` MCP entry.
- On Linux and macOS, invoking the CLI as `grok` rather than `cursor-agent` or `agent` is a
  partial workaround only: `argv[0]` resolves to `"grok"` under `c21c06b` only if the TUI (not
  the `agent-host` / `ah` daemon) spawns hooks and MCP servers. On Windows, `agent-host.exe`
  remains unrecognized by `internal/proc` until the fix lands (no workaround changes the image
  name).

### What Iris cannot do

- Iris cannot prevent Cursor's updater from repointing `cursor-agent` or `agent` to `agent-host`.
- Iris cannot prevent unified Grok from spawning the Claude `iris` plugin's hooks while Claude
  harness compatibility is enabled; it can only skip the duplicate hook's work after launch.
- Iris cannot prevent a user, an upstream default change, or an automatic update from enabling
  `[features] cursor_hook_entries`. After ADR 042's `internal/proc` fix lands, a `--client cursor`
  hook spawned under recognized `agent-host` hits `runner.go:710` (`hasAncestor && ancestor ==
  ClientGrok`), skips all hub traffic (preventing double-registration and duplicate claims), logs
  `cross-load: ran in a session of grok`, and returns `FallbackAllow(ClientGrok)` (`"{}\n"`,
  exit 0). However, whether unified Grok's Cursor-hook parser accepts `"{}\n"` (versus
  `{"permission":"allow"}\n`) without breaking a tool call or overriding a native Grok `deny` is
  **unmeasured**, so enabling `cursor_hook_entries` remains unsupported.
- Executable and version-banner checks depend on observed paths (`.grok/bin/agent-host`,
  `.grok/downloads/agent-host-*`) and banners (`grok `, `[unified]`); a future upstream rename
  would require a new capture and rule update.
- None of the payload shapes, daemon vs TUI process trees, or runtime behaviors of `agent-host
  2.0.x` are proven until live captures run.

## Migration, continuity and rollback

- **Hub schema and wire protocol:** None. `grok` is already a first-class client across the hub,
  store, MCP tools and web console. No SQLite migration is required.
- **Existing `cursor` mailboxes and claims:** Hub Agent identity and mailboxes are keyed per
  `(repository, host, client, worktree)`. A switched host's unified sessions use its `grok` Agent
  and mailbox rather than inheriting deliveries or claims from its retired `cursor` Agent. Any
  unread mail left on an old `cursor` Agent must be read or cleared manually (or removed with
  `iris admin forget`); Iris does not auto-merge `cursor` and `grok` agents.
- **Wake state (ADR 025, ADR 029, ADR 031):** `~/.cursor/iris-wake` (ADR 029 end-of-turn
  follow-up marker) does not transfer. Unified sessions use `~/.grok/iris-wake` and ADR 025's
  Stop-armed monitor, subject to ADR 031 interactive detection.
- **Session succession (ADR 039):** Local generation proofs, `.ended` markers and exact
  `.execution` records are keyed by `(client, session_id)`. A unified `grok` session cannot
  reattach or succeed a prior `cursor` Execution (and vice versa). That boundary is intentional
  because unified `agent-host` runs a separate Grok session lifecycle.
- **Rollback if Cursor restores its binary (or an operator pins a versioned Cursor CLI):**
  Because Option 2 retains the `cursor` adapter, fixtures and integration, rollback requires no
  database restore or schema change. If `cursor-agent` is restored to genuine Cursor (`node` +
  `cursor-agent/versions/<ver>/index.js` or a native `cursor-agent` binary outside `.grok/`),
  executable-first `internal/proc` rules automatically classify it back as `"cursor"`, and
  `iris integrate cursor` restores `~/.cursor/hooks.json` and `~/.cursor/mcp.json`.
- **Compatibility suite (`make compat`):** Neither the hub HTTP contract nor SQLite migrations
  change under this ADR. `make compat` should still be run on Implementation PR 1 if any shared
  binding or hook admission helpers are touched.

## Accepted choices (2026-12-02)

The coordinator confirmed these five choices under the owner's delegated authority in the Iris
decision record cited above. Runtime acceptance still requires the live verification below.

1. **Canonical client identity (Option 2):** Register positively recognized unified `agent-host`
   sessions as `grok`, including when launched via `cursor-agent` or `agent`. Hub, console and
   peer lists will show `grok` agent names.
2. **`iris setup` and `iris integrate --all`:** Skip auto-selecting `cursor` when the resolved
   `cursor-agent`/`agent` binary reports unified Grok, selecting `grok` instead and explaining why.
3. **Explicit `iris integrate cursor` on a switched host:** Refuse without writing Cursor
   integration files, with an error pointing to `iris integrate grok` and
   `iris integrate --remove cursor`. Genuine legacy Cursor integration remains supported.
4. **Implementation sequencing:** Wait for the required live process-tree (`TUI` vs `ah` daemon)
   and payload captures after the `2026-12-04` quota reset before runtime implementation. Free
   inventory and planning can proceed now; capture-independent runtime work does not start early.
5. **Legacy `cursor` retention:** Keep the `cursor` adapter, `iris integrate --remove cursor` and
   `internal/hook/testdata/cursor/` for versioned Cursor CLI and unmeasured IDE setups rather than
   retiring `cursor` (Option 3).

## Verification and captures required before implementation

### Capture hygiene

- Existing captures in `internal/hook/testdata/` must never be edited (D3).
- Place unified `2.0.x` native Grok captures in a dedicated subdirectory
  `internal/hook/testdata/grok/unified-2.0/` (or with a distinct `unified-2.0-` filename prefix) so
  they never collide with existing `1.0.x` files (`SessionStart.json`, `PreToolUse.json`, etc.).
- Place cross-loaded Claude plugin captures under unified Grok in
  `internal/hook/testdata/grok/unified-2.0/claude-plugin-<Event>.json` (matching
  `internal/hook/testdata/cursor/claude-plugin-*.json` from `#505`), with a `README.md` recording
  OS, exact `--version`, invocation name, process tree, and boolean `GROK_SESSION_ID` match.
- Sanitize every committed capture and research note: replace real home directories, usernames,
  emails, org/team IDs and repository paths with synthetic placeholders; never include bearer
  tokens, API keys, OAuth tokens or credential files.

### Free / zero-quota checks (`[FREE]`)

1. **`[FREE]` Linux (holzera) read-only inventory:** Record `readlink -f ~/.local/bin/cursor-agent`
   (exact `~/.grok/downloads/` filename), `cursor-agent --version`, and sanitized
   `cursor-agent inspect --json` summary (confirming whether Linux matches macOS/Windows).
2. **`[FREE]` Windows launcher `commandVersion` probe:** Run `iris doctor` against the real
   `%LOCALAPPDATA%\cursor-agent\` launcher to confirm `commandVersion` receives the `[unified]`
   banner through `.cmd`/`.ps1` without hanging.
3. **`[FREE]` `inspect` without `[mcp_servers.iris]` in `~/.grok/config.toml`:** Using a scratch
   `GROK_HOME` with `~/.cursor/mcp.json` present, run `cursor-agent inspect --json` (read-only) to
   check whether unified Grok picks up `~/.cursor/mcp.json`'s `--client cursor` entry when Grok's
   own `config.toml` does not shadow it.

### Quota-gated live captures (`[PAID TURN]`, blocked until 2026-12-04)

Run against a scratch hub (`iris serve --listen 127.0.0.1:0`; bound-port handling from
[#519](https://github.com/mateusz-klatt/iris/issues/519) shipped in
[#526](https://github.com/mateusz-klatt/iris/pull/526)), one short turn per required OS:

1. **`[PAID TURN]` Process tree on ALL three OSes (Linux, macOS, Windows):** Capture `argv[0]`,
   resolved `exe`, and the full `PPID` chain observed inside both a live hook and a live stdio MCP
   process when launched via `cursor-agent`, `agent`, and `grok` (confirming whether hooks/MCP are
   children of the TUI or an `agent-host` daemon, and confirming macOS `kern.procargs2` symlink
   path behavior and Windows `QueryFullProcessImageName`).
2. **`[PAID TURN]` Native `--client grok` payloads (`internal/hook/testdata/grok/unified-2.0/`):**
   Capture `SessionStart`, `PreToolUse` (edit, `read_file`/`list_dir`, shell, MCP
   `<server>__<tool>`), `PostToolUse`, `Stop` (interactive `end_turn`, headless `-p`/`--single`,
   `shutdown`), and `SessionEnd`. Verify `GROK_SESSION_ID` export, snake_case/camelCase field
   pairing in `decodeCommon`, any new unknown tool names in `hook-observed.log`, and ADR 025 Stop
   monitor arming.
3. **`[PAID TURN]` Cross-loaded Claude plugin hooks (`--client claude`):** Capture stdin payloads
   for `SessionStart`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `Stop` and `SessionEnd`,
   record boolean `GROK_SESSION_ID == session_id` presence, and verify live that a `deny` from the
   native `--client grok` `PreToolUse` hook is **not** overridden when the cross-loaded
   `--client claude` hook returns `"{}\n"` (exit 0).
4. **`[PAID TURN]` Live MCP loading and binding (`~/.cursor/mcp.json`, `plugin: iris`,
   `~/.grok/config.toml`):** Confirm whether `[mcp_servers.iris]` shadows `~/.cursor/mcp.json` and
   `plugin: iris` at runtime (not only in `inspect`), confirm behavior when `[mcp_servers.iris]`
   is absent, and verify `iris mcp --client grok` binds cleanly with zero `client_mismatch` under
   `cursor-agent`, `agent` and `grok` on Linux, macOS and Windows.
5. **`[UNKNOWN / VERIFY FIRST]` Idle TUI launch without a prompt:** Do not assume launching
   `cursor-agent` to an idle prompt triggers `SessionStart` or MCP startup without spending quota;
   treat as gated until `2026-12-04`.

## Consequences and phased rollout

- **No code changes in this ADR PR.** Runtime implementation follows separately.
- **Implementation PR 1 (after required captures):**
  - Commit sanitized `2.0.x` captures under `internal/hook/testdata/grok/unified-2.0/` and a
    sanitized research summary under `docs/research/clients/grok.md`.
  - Update `internal/proc` (executable-first `agent-host` recognition ahead of
    `cursor-agent`/`agent`), `internal/hook` (`isGrokProcess`, explicit `ClientGrok` neutrality in
    `foreignRunner`, `grokMode` `2.0.x` flags/subcommands) and `internal/doctor` (`cross-load: ran
    in a session of grok` Claude-row explanation and live Windows launcher test).
- **Implementation PR 2 (after PR 1):**
  - Update `iris setup` and `iris integrate` unified-Grok replacement handling while preserving
    `iris integrate --remove cursor`.
  - Update `docs/architecture.md` (amend D5 for Grok `1.0.x` vs unified `2.0.x`, D6, client
    capability matrix, Known gaps), `docs/research/clients/cursor.md`,
    `docs/research/clients/grok.md` and `docs/status.md` ([ADR 041](041-criteria-for-1.0.md)
    criterion 6).

## Amendment (2026-12-05): what the macOS captures showed

These captures were taken on macOS against a scratch hub with Grok 2.0.13 [unified]. They are in
`internal/hook/testdata/grok/unified-2.0/`, whose README records the details. Implementation PR 1
follows them. The Linux and Windows captures come later, and they add fixtures without changing
these decisions unless they contradict them.

- **Process tree.** No shared or long-lived daemon serves hooks and MCP servers. Each one is a
  child of a per-session Node agent-host daemon,
  `~/.grok/runtime/<hash>/node/bin/node … xai-grok-agent-host.cjs`. That daemon runs under a
  `/bin/sh` supervisor, which the launched TUI or headless process starts. The launched process
  runs `.grok/downloads/agent-host-<ver>-<os>-<arch>`, whatever its `argv[0]`. Item 3 therefore
  becomes:
  - `internal/proc` recognises `.grok/bin/agent-host` and `.grok/downloads/agent-host-*` as Grok.
  - Under the launch names `agent`, `cursor-agent` and `agent-host`, the executable is checked
    before the name, so `cursor-agent` running agent-host is `grok`. Under any other name, such
    as a Windows image name, only an unresolved agent-host path counts. Grok 1.0's
    `grok-<ver>` download still needs its alias, as before.
  - The Node daemon and its supervisor are not clients. The walk passes through them to the
    launched process, which is what the hooks already register as the client process, so hooks
    and the MCP server agree on one process.
  - `isGrokProcess` needs no change, because the walk now titles that process `grok`.
- **MCP environment.** Grok 2.0.13 starts stdio MCP servers with a scrubbed environment: no
  `GROK_SESSION_ID` and no `IRIS_*`. Hooks still receive both. Consequences:
  - Under Grok 2.0, `iris mcp --client grok` binds from process evidence, not from the session
    variable.
  - Amended by #589: the process rung alone never matched, because the hub matches a client
    process only when it is known to host one session, and a grok process is not. The server
    now reads the session id that the SessionStart hook stores beside the grok process's pid
    and start time, as `iris watch --client grok` does, and binds through the session rung.
    Measured live with Grok 2.0.13 on Windows, macOS and Linux.
    Limits: the file names one session per grok process, so a second top-level session in the
    same process is bound as whichever id the file holds, without an ambiguity check. A
    same-user rewrite of the file is accepted, at the same boundary as the token beside it.
    Two top-level sessions in one process were not measured.
  - An `IRIS_HUB_URL` override reaches hooks but not the MCP server. That sent a capture
    session's MCP server to the default hub. `#579` adds `--hub-url <url>` and
    `--token-file <path>` to `iris mcp` (taking precedence over `IRIS_HUB_URL`,
    `IRIS_TOKEN_FILE` and `client.json`); those flags affect only that MCP process, while
    hooks still use the environment or `client.json`.
- **Launch modes.** `grokMode` takes the 2.0.13 options and subcommands, plus the `--trust` option
  that Grok's hooks guide documents. Before this, Iris 0.9.9 read `--trust` as an unknown argument
  and never asked to wake the session.
- **Payloads.**
  - Unchanged: the camelCase and snake_case pairing. Shell calls are `run_terminal_command`, and
    MCP tools are `<server>__<tool>`.
  - New: `GetDynamicTools`, which fetches an MCP tool's schema, is a non-writing tool.
  - Stop fires twice per session, with `reason` `end_turn` then `shutdown`, and then
    `SessionEnd` follows.
- **Cross-loaded Claude hooks.**
  - Claude hooks that Grok loads already stop at `cross-load: ran in a session of grok`.
    `foreignRunner` now names Grok next to Cursor, and doctor explains the observation.
  - The deny-precedence check in item 3 of the paid-turn list is still unmeasured.
- **The Cursor CLI left the fleet.**
  - On 2026-12-05 the owner removed the Cursor CLI, including `~/.local/bin/cursor-agent`, from
    every fleet host. Fleet hosts now launch Grok only as `grok` or `agent`.
  - Iris still recognises `cursor-agent` for hosts outside the fleet, which is consistent with
    decision 5.
  - Doctor's Cursor probe no longer counts Grok's own `.grok/bin/agent` launcher. On such a
    host Cursor is not installed, and that launcher belongs to the grok row.
