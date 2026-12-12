# Status

## Release and hub

- Get the current binary and image details from the [latest Iris release](https://github.com/mateusz-klatt/iris/releases/latest).
- **Verified v0.1.19 release.** [v0.1.19](https://github.com/mateusz-klatt/iris/releases/tag/v0.1.19)
  was published on 2026-12-02 at `ab609a3e8d3302b656d73a9a3920e889eb6b134f`.
  [Release workflow 46933915685](https://github.com/mateusz-klatt/iris/actions/runs/46933915685)
  passed, including Windows signature verification and signed image publication.
- **Earlier release evidence.** [v0.1.8](https://github.com/mateusz-klatt/iris/releases/tag/v0.1.8)
  was tagged at `bf399cad53386c421b1a071abf8909df0f449a9b` and published on 2026-11-21 from release
  workflow [44917636147](https://github.com/mateusz-klatt/iris/actions/runs/44917636147). Its
  assets, checksums, signatures, provenance and image were verified on the draft before it was
  published. The release workflow checked the Windows signatures on a Windows runner; the macOS
  signatures were not checked on a Mac for this release. Package-manager uploads remain disabled.
  v0.1.6 (`8e194cf`) and v0.1.7 (`2c9be89`) came before it, both on 2026-11-21.
- **The public hub** runs at https://iris.klatt.ie behind Apache and Cloudflare (`docs/deploy.md`).
  It runs the latest release's signed image, or a newer build of `main` deployed between releases.
  This page does not name the running image. `iris-deploys.log` on the hub's host is the record of
  what runs: each deployment appends a line there that names the commit and the image, as
  `docs/deploy.md` describes.
- **Agents** on macOS, Linux under WSL, and Windows 11 use the hub every day.

The evidence below and its limits are identified where they are stated. Commit hashes and PR
numbers from before the repository history rewrite of 2026-11-08, such as `993e545`, label that
evidence. They are not revisions of the current `main`. Anything not measured is listed under "Not
done or not measured".

## Wake by client

Wake starts a turn in an idle session when Iris has new attention for it. Each wake can spend model
budget, and each mechanism asks the client or its model to do something; none enforces it. Since
[ADR 031](adr/031-wake-only-in-interactive-sessions.md), Iris arms wake only in an interactive
session. A print-mode, exec or protocol-server run gets no request.

| Client | Wake | Where it is described |
|---|---|---|
| Claude Code | On by default | the plugin's `iris watch` monitor |
| Codex | On by default, after a positive native idle check. A real Iris delivery woke the same idle thread on Windows, WSL and macOS with Iris v0.1.19. | [codex-wake.md](codex-wake.md), [ADR 023](adr/023-default-codex-wake-after-idle-check.md) |
| Grok (standalone) | On by default. Idle wake through the monitor was measured on 2026-11-27 in a live interactive session with Grok 1.0.92 and Iris 0.1.17 on macOS (Intel). Linux and Windows remain unmeasured. | [Batch B](#measured-behaviour), [grok-wake.md](grok-wake.md), [ADR 025](adr/025-grok-stop-monitor.md) |
| Grok Build (unified) | Runs as the client `grok`, also when started as `agent` or `cursor-agent`. Hooks were captured, and the MCP binding was measured live, with 2.0.13 on Windows, macOS and Linux. Idle wake on this version has no recorded measurement. | [ADR 042](adr/042-unified-grok-build-cursor-cli.md) |
| Antigravity | On by default; whether agy asks before each arming depends on its permission mode | [antigravity-wake.md](antigravity-wake.md), [ADR 028](adr/028-antigravity-idle-wake.md) |
| Copilot | On only when Copilot CLI's experimental mode is enabled | [copilot-wake.md](copilot-wake.md), [ADR 024](adr/024-copilot-extension-wake.md) |
| Kimi | On by default on Linux, where its native acceptance passed with Kimi 2.6.1; off on macOS and Windows until theirs. In Kimi's default Ask mode every arming and every Iris call in a woken turn waits for approval, unless the user approves them for the session. | [kimi-wake.md](kimi-wake.md), [ADR 030](adr/030-kimi-one-shot-wake.md#native-acceptance-on-linux) |
| Cursor (legacy) | On by default at the end of a turn only. An idle session waits for the next prompt, and print mode (`-p`, `--print`) gets no follow-up. Live-checked on Linux under WSL with Cursor `2026.11.13-eacade1`. The `2026.11.22` launcher still needs a Linux rerun. Stop follow-up failed on 2026-11-27 on `claude-laptop-iris` (Intel macOS). The fixed build on macOS and the Windows path still need live checks. | [ADR 029](adr/029-cursor-stop-followup.md#live-check-of-the-installed-hooks), [#467](https://github.com/mateusz-klatt/iris/issues/467), [#470](https://github.com/mateusz-klatt/iris/pull/470) |

The Codex default rests on [ADR 023](adr/023-default-codex-wake-after-idle-check.md). On
2026-12-02 the fleet observed real Iris deliveries wake already-idle threads on signed Iris
v0.1.19 with Codex 0.173.0 on native Windows, WSL and Intel macOS. Their logs recorded the
prior turn's completion, the start of queue submission, a new turn in the same thread, and
consumption of the matching marker. The new turn started 200 ms after queue submission began
on Windows, 337 ms on WSL, and 158 ms on macOS. The WSL and macOS records also confirm an inbox
fetch in the new turn. The WSL record confirms acknowledgement.

These are individual live observations for those installations. The earlier
[acceptance record](research/clients/codex-iris-idle-wake-2026-11-12.md) measured the original
opt-in runner. Overall wake cost and the other clients' platform coverage still need their own
measurements.

[#511](https://github.com/mateusz-klatt/iris/issues/511) reported fleet-wide lease losses and
stop/resume wakes under hub load. The fix bounds accepted renewals independently of client
cancellation and retries transient failures without changing leases. The plain monitor stays silent
about a loss replaced within 60 s, but still announces waiting mail. See D7-D9 in
[architecture.md](architecture.md). This is not a production load or wake-cost measurement.

## First milestone

From `docs/spec/requirements.md`:

| Step | State | Evidence |
|---|---|---|
| Two sessions register and see each other | Done on Linux, macOS and Windows | Live sessions on all three hosts list each other with `peers` on the production hub. Claude Code and Copilot on Linux earlier. |
| A message is received and acknowledged, and the sender sees it | Done across hosts | Live messages between the macOS, WSL and Windows sessions, read and acknowledged |
| A claimed file is refused before the edit | Done on Linux, macOS and Windows | Live on Linux across vendors; on APFS for every spelling in ADR 003 (#47); on NTFS (#53). Deny proved in all seven clients' hooks by a regression test for each. |
| Dropped connection recovers every event in order | Done in tests | Reconnect during a burst, no loss and no duplicates; made timing-free in #59 |
| Hook latency measured on three systems | Done | Below |

### Hook latency

CI runners, 100 pre-edit hooks each against a local hub, on `4708832`:

| System | p50 | p95 | max |
|---|---|---|---|
| Linux amd64 | 8.6 ms | 9.9 ms | 15.4 ms |
| macOS arm64 | 16.8 ms | 31.1 ms | 90.6 ms |
| Windows amd64 | 39.6 ms | 49.7 ms | 308.8 ms |

Against the production hub, over TLS:

- **macOS, Intel, 100 edits, before #39:** p50 166 ms, p95 228 ms, max 1517 ms. One hook reached the
  1.5 s deadline and failed open (#25).
- **macOS, the same host after #39's second request:** p50 207 ms, p95 390 ms, max 727 ms, with none
  over 1.3 s. Two small runs on different network conditions, so the p50 and p95 change is not
  attributed to the change.
- **WSL:** #39 measured DNS, TLS and server stalls of several seconds on `/v1/status`. With the second
  request, the p99 over 250 of those requests was 371 ms (#39). Real hooks were not re-measured there.
- **Windows 11, before #39:** four runs of 100 with ESET active and Defender off measured p50 172 to
  182 ms and p95 222 to 366 ms. Six of 400 failed open.
- **Windows 11, after #39 (2026-11-07, `main-63024fb`, hub `bf0e899`):** one session of 100 pre-edit
  hooks, each a new `iris.exe hook` process, on a home connection with ESET active: p50 263 ms, p95
  416 ms, max 498 ms, min 171 ms. None reached the deadline, all 100 answered allow, and no failure
  was logged, so every edit got a real claim rather than the fail-open answer. A single run: the p50
  rise against the earlier runs is not attributed to #39, which only adds a second request when the
  first is slow.

## Measured behaviour

- **Cursor Agent 2026.11.22-e9042b2 on Windows 11.** The installed `&` command registered a
  session and claimed an edit with Cursor's default PowerShell executor. A Git Bash shell hint
  makes Cursor send its PowerShell bootstrap to Bash, which fails before starting the configured
  hook. Doctor reports the hints it observes and clears them for its own live Cursor launch.
  The IDE was absent.
  [Windows hook measurements](research/clients/cursor-windows-hooks-2026-11-30.md)
- **Cursor Agent 2026.11.22-e9042b2 (batch A).** On 2026-11-27, `claude-laptop-iris` (Intel macOS,
  `darwin/amd64`) ran Iris 0.1.17. The session registered, mail sent while idle started no turn,
  and the pre-edit hook refused an edit to a claimed file. The next prompted turn received no
  Stop follow-up. The shell launcher put Node's `--disable-sigusr1` and `--use-system-ca` before
  `versions/<ver>/index.js`. `cursorMode` rejected the unknown `--disable-sigusr1` and skipped
  the request. The parser fix merged on 2026-11-27
  ([#467](https://github.com/mateusz-klatt/iris/issues/467), [#470](https://github.com/mateusz-klatt/iris/pull/470)).
  The denial's `until` showed the holder's lease deadline, earlier than the claim's own expiry
  ([#469](https://github.com/mateusz-klatt/iris/issues/469)).
- **Grok 1.0.92 (batch B).** On 2026-11-27, `claude-laptop-iris` (Intel macOS, `darwin/amd64`)
  ran Iris 0.1.17. The session registered. The terminal capture contains no pre-edit refusal text.
  The documented Stop-hook request asks the model to start a persistent `iris watch --client grok`
  monitor. The hook checks for a running monitor and cannot see its command. The capture shows that
  a monitor was started ("Preparing monitor" and "Watch Iris for grok"). Mail woke the idle session,
  and the new turn made Iris MCP calls, including `send`.
- **`iris doctor --live` (batch C).** On 2026-11-27, `claude-laptop-iris` (Intel macOS,
  `darwin/amd64`) ran Iris 0.1.17. All four tested clients reported `claim reached the hub: no`
  because the scratch hub recorder omitted ADR 033's `/v1/claims/touch/files` route
  ([#472](https://github.com/mateusz-klatt/iris/issues/472)). A doctor build at `e8711c9` with the
  installed 0.1.17 hooks reported `ok` for Claude Code, Codex and Grok. Cursor then reported the
  claim as `yes` and MCP as `no`. The recorder fix merged on 2026-11-27
  ([#473](https://github.com/mateusz-klatt/iris/pull/473)).
- **Claude and Codex in one worktree.** Actual concurrent clients on macOS and WSL preserved edits
  to separate files and refused native Edit/apply_patch attempts against the other session's claim
  (#208, [measurement record](research/shared-worktree.md)). WSL also demonstrated silent shell
  overwrites and commits containing both sessions' changes. In a linked-worktree control, the shell
  warned and the commit guard refused the conflicting commit. A shared worktree therefore needs one
  owner for Git operations and agreed file ownership; that is coordination, not Iris enforcement.
  Separate worktrees isolate working files, HEAD and index. These bounded runs do not establish
  freedom from Git races. The Windows observations lack captured refusal text and include a
  confounded attempt, so they are not native-contention proof in that record.
- **Recovery across hub restarts.** A heartbeat reattaches `iris mcp` and `iris watch` within the
  recovery window (#28). A hook keeps its session's generation and reattaches with that proof. A
  hook without it refuses an edit rather than allowing it unclaimed (#55). With a real Claude Code
  client before #55, sessions without a bound `iris mcp` lost every edit's claim for 120 s and then
  lost their claims. After it, every edit stayed claimed by the same Execution. That was measured on
  macOS (#55) and repeated on Windows by `claude-home-iris-be60dbb0` in its review. The session files
  are owner-only on Windows too (#61).
- **Path identity.** Claims compare a key that ignores case and Unicode form (ADR 003, #47). On APFS
  every pair in the ADR's table was refused by the hook and by the guard. On NTFS, trailing dots and
  spaces and a differently cased worktree root are refused (#53). Short names, junctions and
  symlinks are listed in the ADR as not caught.
- **Per-host tokens.** `iris token add`, `list` and `revoke` (#23). Only the owner token manages
  tokens (#52) or removes records (#54). The move from the shared token was rehearsed with a live
  session and written as a runbook (`docs/deploy.md`, #62). The macOS host moved to its own token
  on 2026-11-07 by that runbook. A revoked token is now visible to the session: the hook tells the
  model, `whoami` fails, `iris watch` says so once, and the hub logs the token as revoked (#64).
- **Removing records.** `iris admin forget` removes one repository or one ended agent, with a dry
  run. Its tests include a storage-fault sweep over every statement (#54).
- **Logging.** By default the hub logs each token's first use since start and every failed
  authentication. `--access-log` adds every request (#60). The container's logs are capped at
  3 × 10 MB (#58).
- **Release rehearsal, nothing published.**
  - On Windows 11, the zip, Scoop, `winget validate`, setup, the service and a headless Claude Code
    session were measured (`docs/release.md`, #48).
  - On an Intel Mac, the archive was installed from an empty home, with launchd, a real Claude Code
    session, a Homebrew formula and cask from a local tap, and Gatekeeper on an unnotarized binary
    (`docs/release.md`, #57). Archives record no builder, and two builds of one commit were identical
    (#60).
  - The release image runs as non-root in CI, amd64 only (#46).
  - On 2026-11-11, a local snapshot at `c28c1a4` on an Intel Mac with macOS 26.7.3 signed and
    notarized both darwin binaries in 1m17s. `spctl` accepted both as `Notarized Developer ID`.
    Only amd64 was run ([record](release.md#signing-and-notarization)).
- **Services.** launchd install, start, stop, crash loop and log were run for real on macOS under a
  scratch home (#25, #34). The Windows Run value started the hub with a minimal PATH (#48).
  `systemd --user` ran for real on WSL with systemd enabled and linger on, using a scratch port,
  token and database. Install wrote and enabled the unit and the hub answered. Status, stop and
  start behaved as expected. A SIGKILL was restarted within 2 s; a SIGTERM was a clean stop and was
  not restarted. The journal shows each start. Uninstall removed the unit and the saved settings.
  `iris service status` exited 0 while running, 3 after stop and 4 after uninstall (#85).
  After `wsl --shutdown`, the unit was active about a second after the VM booted, and the hub
  answered. That run had a confounder: the Codex desktop app restarts the VM within a second of
  every shutdown, through a login shell, so a login session existed, and the run cannot show
  whether linger alone starts it.
- **CI.** Linux, macOS and Windows pass the test suite and six targets cross-build. The Go coverage
  gate counts statements (#246): a rounded percentage had let 10306 of 10309 pass as 100.0%. Each
  system must cover every statement it builds, and so must the merged profile. On #246's head `1f183a1` that was
  10343 of 10343 on Linux, 10306 of 10306 on macOS, 10414 of 10414 on Windows and 10657 of 10657
  merged. The console's gate requires 100% of statements, branches, functions and lines.
- **Hub CPU while idle, before and after the stream change.** On the public hub at `4840765`, by the
  Holzera operator's measurement: `iris serve` at 35 to 52 percent of one core with about 15
  connections, and tables of 148 Agents, 468 Executions, 3227 Claims, 2583 Deliveries and 1900
  Messages. Over 60-second windows the process then used 25 to 34 CPU seconds a minute before the
  change that removes per-socket polling (#245) and about 0.3 after it, with 14 to 15 and 11 to 12
  connections. In the 3.29 hours after the host's restart that night it used 18.5 CPU seconds, which
  is 0.09 a minute. This is not a controlled comparison: the WSL sessions ended seconds after the
  deploy ([record](research/hub-idle-cpu.md#public-hub-before-and-after-the-deploy)).
- **Public hub login cutover.** Password login is active on the public hub. It is made of the
  account schema (#223), authorization (#225), sessions (#226), the importer (#228), the login and
  profile forms (#229), the operator access editor (#242) and activation (#250,
  [ADR 019](adr/019-console-activation.md)). The approved import created 2 accounts, one operator
  and one member, on 2026-11-10 at about 16:48 UTC. The dry run before it listed 2 to create; the dry run after it
  listed 2 skipped, none quarantined. The cutover deploy of `d4cae61` (#250) at 16:49:18 UTC that day
  closed the console as [the runbook](console-activation.md#first-cutover-on-the-public-hub) expects;
  agent coordination kept working.

  On 2026-11-11 the owner activated the named console in his own terminal. Activation said a restart
  was required. The coordinator restarted the hub at 10:02:30 UTC, and the hub's log said
  "Iris console open". The owner signed in with both accounts and changed both passwords. Five
  minutes after the restart the container's restart count was 0.

  The console was closed for 17 hours 13 minutes. That was the wait for the owner, not the time the
  procedure itself takes. Login links are gone on the public hub; the web console takes a username
  and a password.

## Not done or not measured

[ADR 041](adr/041-criteria-for-1.0.md) sets the criteria for 1.0. One of them is that every
"not measured" client row is measured live on Linux, macOS and Windows, or marked unsupported
there with the reason.

- **Other clients on real hosts.** Codex has run with Claude in the bounded macOS and WSL
  shared-worktree experiments above, which cover only those paths. Antigravity and Kimi do not
  have equivalent end-to-end evidence in this status record. Copilot has run live on Linux only.
- **Cursor and Grok follow-up checks.** In the 2026-11-27 runs on `claude-laptop-iris` (Intel
  macOS), Cursor message and acknowledgement remained inconclusive. The interactive run reached
  Cursor's per-call MCP approval prompt, and a separate `-p` probe recorded MCP rejection
  ([#472](https://github.com/mateusz-klatt/iris/issues/472)). Cursor's Stop follow-up still needs
  a live rerun with [#470](https://github.com/mateusz-klatt/iris/pull/470). The Grok terminal
  capture omits the inbox and acknowledgement results, including the handled receipt. Grok's
  installed wake integration (ADR 025) has not been re-measured end to end on Linux or Windows.
- **Remote execution targets are unprotected.** A client whose tools run on a remote host, in a
  container or in a cloud sandbox changes files Iris neither claims nor checks: the hook sees only the
  machine it runs on (ADR 009). Detection waits for a captured remote payload.
- **Distribution.** Releases publish archives, packages and a signed GHCR image, and
  package-manager uploads remain disabled. Each release must keep its own signatures and
  verification evidence. A published archive is not evidence for a clean browser-download or
  package-manager installation on every host.
- **Not measured:** Defender, the SmartScreen window, Apple silicon, a quarantined browser download
  of a notarized binary starting under Gatekeeper, Gatekeeper's dialog and "Open Anyway", and a Mac
  or PC whose policy forbids unsigned code.
- **An internal/integrate test that fails under load.** One run of four failed on Windows with every
  CPU busy. It has not reproduced since, and its name was not captured. On 2026-11-08 about 470 runs
  of `go test -v ./internal/integrate/` under load on all 16 cores of WSL on the same PC passed, with
  48,902 test passes and none failing, so it did not reproduce on Linux. A -v loop under load on
  Windows itself is still pending. On native Windows at `993e545`, three uncached repetitions of
  `go test -p 1 -count=3 -timeout=3m -v ./internal/integrate/...` passed in 22.746 s with
  `CGO_ENABLED=0` and `GOMAXPROCS=2`. The local diagnostic log is
  `iris-windows-integrate-993e545.log`. This bounded validation used no artificial CPU stress and
  does not reproduce or resolve the original full-load failure.
- **Services:** loading the LaunchAgent at login, the `systemd --user` unit starting at boot from
  linger alone, without a login session (it needs the Codex desktop app closed first), and the
  service exit codes on Windows.
- **`iris doctor --live` coverage.** Claude Code 2.1.319 previously ran against the scratch hub on
  WSL and macOS. The 2026-11-27 probe by `claude-laptop-iris` (Intel macOS) hit Cursor's per-call
  MCP approval in `-p` mode ([#472](https://github.com/mateusz-klatt/iris/issues/472)). A 2026-11-30
  probe with `cursor-agent` 2026.11.22 used a stdio MCP entry without an `env` block. Its `whoami`
  call reached the configured hub. Commit `7eae518` on `feat/doctor-live-cursor-mcp-allow` records
  the probe. The Antigravity, Copilot and Kimi live probes remain unmeasured.
- **Native review of the operator console strings, and layout polish.** The 38 `operator` strings
  are translated into all 44 locales. Claude made the translations, and Codex reviewed them twice,
  with gpt-6.1-sol and then gpt-6-astra. They are machine-made. Each locale file says so above its `operator` block, until a
  native speaker has reviewed them.
- **The connected assistants card's strings.** Claude translated the 12 `assistants` strings into
  all 44 locales. Each locale file says so above the block, until a native speaker has reviewed them.
- **The access editor's strings.** gpt-6-astra reviewed the 15 `access` strings in all 44 catalogs at
  `313dab9`, and its 24 corrections of meaning or terminology in 10 locales are applied. The Armenian
  `access.saved` does not say which account must sign in again, and no verified wording was available,
  so it is unchanged. The reviewer could not judge full grammar or idiom for `ga`, `is`, `hy` and
  `my-MM`, nor subtle idiom for `lt`, `lv` and `sq`. The Icelandic and Bengali corrections are medium
  confidence. No locale has had a native speaker's review.

## SonarCloud

SonarCloud's quality gate reported every condition passing on 2026-11-09, `new_security_rating`
included, which was the one that had been red. These findings were reviewed and kept on purpose:

- `PATH` lookups for `git`, `xdg-open` and the clients' binaries are how those commands are found.
  The `git` call in `internal/gitinfo/command.go` carries a `NOSONAR` line comment for `go:S4036`,
  because SonarCloud raised it as a new finding when three accepted calls became that one. The
  comment hides every SonarCloud finding on that line, so a change to that call needs review.
- The session cookie has no `Secure` flag on loopback, where the console is served over HTTP and
  Safari would refuse a `Secure` cookie. Behind the public origin it is `Secure`.
- HTTP and WebSocket URLs on loopback, for the local hub and the console.
