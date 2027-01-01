# Iris architecture

Status: baseline, 2026-11-06. It is built from `docs/spec/requirements.md` and from
measurements on the seven target clients, kept in `docs/research/clients/`. Each decision
says what it rests on. Later changes go in `docs/adr/`.

Claims are labelled by strength. **Measured** means observed on an installed client, on Linux
unless another platform is named. **Documented** means vendor documentation or source only.

## 1. Shape of the system

```
 agent session (any client)
   ├─ hooks ───────  iris hook   ──┐
   ├─ MCP ─────────  iris mcp    ──┤  HTTP + bearer token      ┌────────────┐
   └─ monitor ─────  iris watch  ──┤  (WebSocket for watch)    │ iris serve │── SQLite
 git commit ───────  iris guard  ──┘                           │  + web UI  │
 browser ──────────────────────────────────────────────────────┘────────────┘
```

One Go binary plays every role. One `iris serve` per deployment owns the database. Everything
else is a short-lived or per-session client of it. There is no per-host daemon in the first
versions: every client process talks to the hub directly.

## 2. Decisions

### D1. One hub, reached over HTTP

`iris serve` is the only writer of SQLite. Clients reach it at a configured `hub_url`, by
default `http://127.0.0.1:7878`, with a bearer token from a user-only file. The same transport
works on every platform; Unix sockets and named pipes would fork the code and stop at the
WSL and container boundaries.

Loopback is a default, not a topology. WSL in NAT mode, containers and other machines need a
configured URL. The token must never travel in the clear, so clients refuse an `http` URL unless
the host is literally `127.0.0.1` or `::1`, and `iris serve` refuses a non-loopback listen
address without a certificate. A listen address is a host and a port. The host is empty, a hostname, an IPv4 address or a
bracketed IPv4 or IPv6 address. The port is decimal, empty, which like 0 asks for a free
port, or a service name such as `http-alt` (ASCII letters in either case, digits and
hyphens, with a letter), which `net.Listen` looks up locally, ignoring case. A refused listen
address is not quoted. A remote hub therefore means TLS or an SSH tunnel.

Before opening the database, `iris serve` checks that the port can be bound (closing that probe
listener at once), loads any configured TLS certificate and key, and prepares the owner token.
It binds the port again and starts serving requests only after the store and handler are ready.

Hub URL validation refuses userinfo before saving the configuration or sending a request. The
unauthenticated `iris healthcheck --url` accepts HTTP or HTTPS and also refuses userinfo
before sending a request.

What Iris controls is how it renders a hub request's outcome, and there it repeats nothing
the server sent outside a JSON body. Every hub request, including `iris status`, healthcheck,
doctor, restore-check and the watch and wake stream handshakes, refuses a redirect (a 301,
302, 303, 307 or 308 with a non-empty `Location`, the answers net/http would follow) in the
transport, before the client interprets `Location` as a URL, and reports a fixed redirect
error. Any other 3xx is an ordinary answer, and Go neither follows nor quotes its `Location`. An error status whose body is not Iris's JSON error envelope is shown as its number
and Go's own phrase for it, never the received reason phrase. An envelope's code and message
are shown instead, and an MCP tool error adds its details, all redacted as below. A request with no usable answer (a failed or timed-out connection, a status,
header or trailer line that is not valid HTTP, or a body that cannot be read) is reported as
fixed text, because the HTTP client's own error quotes the request URL and the malformed
line, and a `Location` in that line can carry credentials. net/http also logs, quoted, bytes a peer sends when no request
is waiting for them. Hub clients keep no connection alive, which leaves only the moment
before a fresh connection's first request is registered, and the `iris` process replaces
that log line with fixed text. The filter matches Go's wording of the message, so a Go
release that rewords it would pass it through.

The guarantee does not cover free-form text inside a response body: a hub error message, or
a status field that healthcheck prints. That text leaves the client through one redaction step:
the CLI's error line, status in text and JSON, healthcheck, doctor including a live run's
client output, setup, the hook's failure-log labels (`payloadShape` tool and field names and
the event name) and unknown-tool line, and MCP tool errors. It first removes the userinfo of
every authority after `//` (outside an opaque URL in the same token whose password carries
`//`), wherever the URL starts in the text, including `user:password` credentials whose
password carries `/`, `?`, `#`, a space or `|` before `@host`. That pass does not parse: any
`//` counts, so a path with `//` in it or an authority URL with both credentials and `@` in its
path may lose a part that looks like userinfo; conversely, a password that starts with decimal
port digits before `/`, `?`, `#`, a space or `|` (`https://user:80/secret@host` or
`https://user:80|secret@host`) looks like `host:port` (such as
`https://hub.example:8443|contact=me@example.com`) and is left alone, and an unquoted password
containing `@` before a space or `//` stops at the first `@host` rather than crossing into later
words or adjacent `//` authorities. It then hides an opaque URL that
carries `@` (`https:user:pass@host`) wherever it starts in a token, from its scheme to the
token's end; text such as `key:value@thing` is hidden too. Structured values, such as a hub's
error details or a status document, are redacted string by string. Credentials in any other
form are not recognised. Iris does not control records kept by a proxy, the hub, or the
operating system, or what Go itself writes outside these paths.

On Windows, `iris service status` probes the saved listen address for readiness only when it
has a host and a non-zero decimal port; for any other value, a named port included, status
shows a fixed note instead. The probe's client stops at the first response through
`CheckRedirect`, keeps no connection alive, uses only the status code, and discards any
request error unread. The database stays on a local disk of the hub, because WAL does not work across
network or `drvfs` mounts.

`iris agent`, the per-host process in early drafts, is deferred. Its jobs are done by the
per-session `iris mcp` and `iris watch` processes.

The public MCP connector reaches the same hub at the configured public origin's `/mcp` URL.
It uses stateless Streamable HTTP with JSON replies and OAuth connector access tokens.

### D2. Four surfaces, each with an honest guarantee

| Surface | Purpose | Guarantee |
|---|---|---|
| MCP tools | Explicit actions by the model | Universal, but only when the model calls them |
| Client hooks | Automatic binding, context, pre-edit check | Blocks a visible edit tool; fails open by design |
| `iris watch` | Attention | Best available per client, see D7 |
| Git guard | Last checkpoint before history | Cooperative: `--no-verify` bypasses it |

Claims are advisory outside mediated actions. Iris never says that a file is protected, only
that a conflict was prevented or reported.

### D3. One hook path with per-client adapters

Every client runs `iris hook --client <c> --event <e>`. The event is passed in argv because
Copilot and Antigravity do not name it on stdin. An adapter decodes client JSON into a
canonical `Event` and encodes a canonical `Decision` back. Native HTTP or MCP-tool handlers are
not used; they would be a second code path on the most fragile surface.

An adapter owns event names, the tool taxonomy, path extraction, decision encoding and
tolerance of unknown fields. It does not own claim logic, repository identity or messaging.
Payloads have no schema version, and measured payloads have already diverged from vendor
docs, so the captured fixtures in `internal/hook/testdata/` are the contract. Adapters require
only a session id and tolerate everything else. Unknown tools pass through, and the hook
reports their names so that `iris doctor` can show drift after a client update.

Claude Code's `AskUserQuestion` and Codex's `request_user_input_async` carry questions and answer
options. The hook allows them without calling the hub or recording an unknown tool. Each name is
known only to the adapter for the client that produced its capture.

- Claude Code 2.1.339 ran `claude -p` with Haiku and a scratch MCP permission host to make
  `AskUserQuestion` available. The project-scoped hook saved `PreToolUse` and deferred the question,
  so there was no `PostToolUse` event.
- Codex CLI 0.174.0 ran `codex exec` with GPT-6 Luna and
  `tools.experimental_request_user_input.enabled=true`. The project-scoped hooks captured
  `PreToolUse` and `PostToolUse`. The tool response was an acknowledgement that Codex accepted the
  question for delivery.

Hard rules for `iris hook`, because failure semantics differ between clients:

| Client | Hook exits 1 | Timeout | Measured deny |
|---|---|---|---|
| Claude Code | allowed | allowed | JSON |
| Codex | allowed (measured) | allowed (measured) | JSON |
| Copilot | **denied** (measured) | allowed | JSON |
| Antigravity | **denied** (measured) | **denied** (measured) | JSON |
| Cursor | allowed unless `failClosed` | unknown | JSON |
| Grok | allowed unless `failClosed` | allowed | JSON with exit 2 |
| Kimi | allowed | allowed | exit 2 with stderr |

1. Everything is caught. A failure of any kind produces that client's valid allow output. A damaged
   local generation file or `.ended` marker closes registration but also returns allow; a confirmed
   ended generation keeps D9's deliberate pre-tool refusal, and rule 8 denies one refusal of a claim.
2. The hook exits with a non-zero code only for a deliberate deny on a client whose contract
   requires it. On Unix, if the client has already closed stdout or stderr when a non-empty
   response is written, `SIGPIPE` terminates the process instead (see rule 3).
3. A 1.5 s internal deadline ends the hook's work, followed by up to 50 ms for best-effort failure
   logging. The hook then writes any non-empty stdout and stderr synchronously. A pipe with
   enough free space can accept the response before the client reads it. If either pipe fills
   and the client stops reading it or never reads it at all, the internal budget cannot bound
   output delivery or process exit. Exiting during a write could leave a client that resumes
   reading with partial JSON. Kimi also uses stderr to carry denial text. If the client closes
   stdout or stderr before that write completes, Go's `SIGPIPE` runtime rule on descriptors 1
   and 2 terminates the hook on Unix with signal 13 (which a shell reports as status 141), even
   if the parent process ignored `SIGPIPE`: an allow on a closed stdout does not exit 0 (on
   Copilot and Antigravity the D4 guard's fallback `echo` hits the same closed pipe), and a Grok
   or Kimi deny ends by signal 13 instead of exit 2. On Windows a write to a closed pipe returns
   an error that the hook ignores, so the process still exits with its chosen code, though the
   unread bytes never reach the client.

   The client-side timeout is set to 3 s explicitly, because defaults reach 600 s. Antigravity's
   is 10 s, because there a timeout kills the hook and fails the tool call, MCP tools included
   (measured on 1.5.3). The longer timeout gives the internal deadline time to fail open when the
   client drains the output. If the hook is still hung or blocked on output when Antigravity
   times out, the tool call still fails. The guard in D4 cannot turn a client-side timeout into
   an allow.
4. Non-mutating tools return without touching the network.
   SessionStart and SubagentStart use registration's peers and claims for context. Other hook
   registrations, as well as the MCP and watch registrations, ask the hub to omit the lists
   while keeping identity, capabilities and attention. An older hub ignores that header
   and can still send a reply too large for the hook to read. A hub that bounds the lists tells
   SessionStart how many entries it left out. The hook points to Fleet and Claims in the Iris
   console for the rest.
5. Outside a git worktree the hook registers, renews, tells attention and ends the session on
   the outside route, and an edit or a shell command there makes no request and takes no claim
   (ADR 034). When an Antigravity hook payload supplies no usable workspace path, it takes that
   same outside route and sends its validated absolute hook process directory as metadata only, so
   the process directory never selects a repository or takes claims. The hook follows this same
   path in a checkout when `IRIS_EPHEMERAL=1` is set (D14). A hub without that route gets nothing,
   as before. `iris doctor`'s canary, which runs in an empty directory, reaches no hub.
6. A fallback to allow caused by a failure is recorded in `hook-failures.log`, without payload
   content, and `iris doctor` reports it. Recording is best effort. The recorder gets up to 50 ms
   after the 1.5 s work deadline, including up to 15 ms for any `client.json` lookup, before the
   hook proceeds to output delivery. The recorder writes only beside an existing configuration
   directory and never creates it; `iris integrate`, `iris setup`, `iris serve` and token placement
   create that directory in the foreground, so a hook failure goes unlogged when that
   directory does not exist (for example, if it was removed or hooks were configured
   without running `iris integrate`). When `IRIS_TOKEN_FILE` is unset and `client.json` is
   unreadable or stalls past the lookup budget (2 s for `iris integrate`, which a person waits
   for, and 15 ms for the recorder), `iris integrate` creates only the default
   fallback directory (leaving any relocated directory named inside `client.json` uncreated), and
   the hook recorder likewise falls back to `hook-failures.log` beside the default token path
   rather than a relocated `token_file` inside `client.json`. When `client.json` relocates
   `token_file` into another directory, `iris doctor` (and `iris doctor --bundle`) reads both the
   relocated and default logs and merges them by time. A
   failure graded `silent` is described as a fail-open in the last 24 hours, warning that edits may
   have gone unclaimed. This history cannot establish current client downtime or identify which
   edits went unclaimed. A silent fail-open once hid a real bypass: Copilot sends no tool call id,
   the hub refused the request, and the edit went through a live claim. Failure texts never echo
   untrusted messages or payloads: a `too_large` hub refusal records only its allowlisted
   `details.limit` (`hub request failed: too_large (claim_limit)`,
   `hub request failed: too_large (request_body_limit)`, or `hub request failed: too_large (unknown)`
   when omitted or unrecognized), and a `git status` aborted at its stdout cap records the fixed
   reason `git status output exceeds cap` rather than a bare child exit error (`*exec.ExitError`).
   When a hook run times out or fails, its `hook-failures.log` line also carries `timings` (always
   on, no switch; a hook that finishes in time writes nothing new): `phase` (`local`, `dns`,
   `connect`, `tls`, `first_byte`, or `read`), `attempt` (the 1-based hedged attempt that answered,
   or `1` when none did), optional `startup_ms` (from OS process creation to `main()`), and
   whole-millisecond durations (`local_ms`, `dns_ms`, `connect_ms`, `tls_ms`,
   `first_byte_ms`, `read_ms`). From the start of the tracker in `Runner.Run`, `local_ms` covers
   time before, between and after hub requests. The `local` object attributes that time to input
   and decoding (`input_ms`), repository discovery (`repo_ms`), git status up to process start
   (`git_status_start_ms`) and from start through waiting for the result (`git_status_run_ms`),
   listing gitlinks (`git_links_ms`), reading the staged diff (`git_diff_ms`), client process
   lookup (`client_proc_ms`), lock acquisition (`lock_wait_ms`), state files (`state_ms`), and
   the remainder (`other_ms`). Every interval is assigned once. A lock wait inside a state-file
   operation counts toward `lock_wait_ms`. Git invocation counts (`git_status_count`,
   `git_links_count`, `git_diff_count`) include launch failures. The durations sum to `local_ms`,
   with rounding differences included in `other_ms`. `startup_ms` is measured separately.
   The recorder gives its lookup up to 5 ms of its existing budget and can omit the field
   if process creation time is unavailable or appears later than entry to `main()`.
   `net/http/httptrace` provides the HTTP phases (`connect` counts overlapping dial attempts so it
   starts at the first attempt and ends when a connection succeeds or the last attempt fails;
   `first_byte_ms` starts when the request is written without error and ends at the first response
   byte; `read_ms` covers reading the response body). The HTTP phases do not add up to the total
   elapsed time because request writing and the interval between the first byte and completed
   headers are not measured. An attempt whose transport returns an error stops its open spans
   immediately and ignores later callbacks. Once a response body finishes reading without error,
   `phase` returns to `local`; on a transport or read error, `local_ms` still resumes counting
   while `phase` keeps the phase in which the request failed. If a hook makes a second hub request
   (such as a shell reconcile fallback), `timings` describes the last request started while
   `local_ms` still covers all time outside requests. When Go's HTTP/2 transport retries a request
   by itself inside one attempt (for example after `GOAWAY` or `REFUSED_STREAM`), the recorded
   phases are approximate. A phase that never began is omitted, whereas a phase that began and
   finished in less than a millisecond is `0`. Callbacks are tracked per attempt under a lock, and
   on timeout the snapshot uses `TryLock` so it returns immediately without waiting for any
   callback, lookup, or handshake (omitting `timings` if a lock is held). The object contains only
   fixed words and numbers (never URLs, paths, commands, names, or external error text). These
   durations describe wall time. They cannot establish whether a slow git status was caused by
   scheduling, antivirus scanning or repository I/O, whether a slow connection was caused by
   packet loss or a slow peer, or whether the hub spent time on CPU or waiting for a database lock.
   In a Windows directory whose path has a name ending in a dot or a space, Iris doesn't start
   `git`, because Git for Windows fails there or answers for the directory without that ending,
   whether `core.protectNTFS` is on or off (#768). The log then says `git cannot work in a Windows
   directory whose path has a name ending in a dot or a space`, and no shell change there is
   claimed. Edits are, because Iris finds the checkout of an edited file without git. Three gaps
   stay with such names. A start directory that itself ends in the dot or space means the directory
   without that ending, because Windows reads it that way. An edit below `C:\outer\child `, from a
   session in another checkout, names the checkout `C:\outer` as `\\?\C:\outer`. And a repository
   without a remote whose main checkout has such a name counts as two, because its linked worktrees
   name the common directory without `\\?\`, so claims in the one and in the others don't meet.
   The hook records each distinct edit path it cannot claim on the route it uses as `unusable
   edit path` or `edit path outside worktree`. For the first kind, Claude Code and Codex also get a
   short notice in the allowed edit's context, naming at most three paths, on every such edit
   (#752). It is information, not enforcement: the decision is the same without it. A deny or ask
   leaves it out, and so does a hook that fails open for another reason, such as an unreachable hub.
   The other clients have no context field for an allowed edit that is measured to reach the model,
   so their output is unchanged and the model is not told. Neither is it told about a path outside
   the worktree. `iris doctor` reports the refusal counts from `hook-observed.log`.
   Unknown tools, cross-loads, and shell reconcile skips (`shell
   reconcile skipped (claim_reserve): <count> path(s)` at the headroom ceiling, `shell reconcile
   skipped (unusable_path): <count> path(s)` for unusable status names, or `unknown` when omitted
   or unrecognized) are not
   failures, but doctor reports them too, from `hook-observed.log` (gap review
   C4), using the same relocated-plus-default merge. Neither is a session-file operation a hook
   skipped, such as a told state its lock budget kept it from writing: the hook's allow or deny is
   unaffected, and doctor counts them beside the row's status (ADR 017).
7. A client that provides no tool call id gets one derived from a hash of the raw payload, spelled
   `payload:<hex SHA-256>`. Before a claim touch, a verified client conversation namespaces either
   that fallback or the supplied call ID. The hub's `tool_call_id` is the lowercase hex SHA-256 of a
   fixed domain prefix `iris.hook.claim-retry.v1` plus NUL, followed by the client, conversation ID
   and call ID, each encoded as its decimal byte length, a colon and its bytes. The raw conversation
   ID therefore never appears in the retry key (its existing registration use is unchanged). The key
   is stable across retries in one conversation, but differs between conversations even when the hub
   gives them the same idle Agent slot and they reuse a positional or conversation-local call ID.
   An event without a verified client conversation ID is **namespace unverified** and keeps today's
   raw key, including the `payload:` fallback when that applies.

   The canonical event's `ConversationID` is this client-owned identity, never an Iris Agent or
   Execution ID. It is captured before any subagent-specific `SessionID` rewrite. The captured
   contract behind that decision is:

   | Client | Capture field | Per-conversation evidence in `internal/hook/testdata/` |
   |---|---|---|
   | Claude Code | `session_id` | `SessionStart` and `PreToolUse-write` / `PostToolUse-write` agree; the built-in-tool and Windows captures have different IDs. |
   | Codex | `session_id` | `SessionStart` and the apply-patch pre/post captures agree; `SessionStart-resume` and `UserPromptSubmit-queued` share a different resumed conversation ID. |
   | Copilot | `sessionId` | `sessionStart`, `preToolUse-apply_patch`, `postToolUse-apply_patch` and `sessionEnd` agree; `preToolUse-view` is a different captured conversation. |
   | Cursor | `conversation_id`, equal to `session_id` | `sessionStart`, `preToolUse` and `sessionEnd` agree; the Claude-plugin pair and `stop` carry other conversation IDs. A mismatched or missing `conversation_id` is unverified. |
   | Antigravity | `conversationId` | `pre_tool_use` and `post_tool_use` share both this ID and conversation-local `stepIdx` 3; the wake and stop captures include other conversation IDs. |
   | Grok | `session_id`, equal to `sessionId` | `SessionStart` and `PreToolUse` / `PostToolUse` agree; the shell and subagent-parent captures have different IDs. |
   | Kimi | `session_id` | `sessionstart`, `pre_tool_use_bash` and `posttooluse` agree; the real `/clear` capture `sessionstart_clear` has a new ID. Its `tool_call_id`, for example `Write_0_a89dd82f`, is positional. |

   For Antigravity, `post_tool_use_wake` and `stop_continuation` share `conversationId`, and the Stop
   names `executionNum` 1. The research log records continuation executions 0 through 4 in one run,
   while A6 measures `conversationId` as stable within a session and across `--conversation` resume.
   The saved `stop.json` (`executionNum` 0) is from a different conversation, so the captures do not
   directly prove a same-conversation 0-to-1 transition. That limit is not hidden by treating the
   per-execution `executionNum` or `ANTIGRAVITY_TRAJECTORY_ID` as the namespace.

   A tool call already in flight across an Iris CLI upgrade gets a fresh namespaced key on its new
   delivery. That is harmless: the new key is a new idempotent operation and takes or arbitrates its
   claim normally rather than replaying the old operation. It does not extend exactly-once replay
   across an upgrade.
8. Claude Code and Codex CLI edits are denied when the hub refuses their claim with `lost` (#464).
   The hub then no longer accepts this session's claim: it ended, or the session has to register
   again, as after a hub restart, when the old claim can still reserve the path. The denial tells
   the model to make the same edit again: the new call has a new ID, and its hook registers the
   session and asks for a fresh claim. Two refusals can still follow, each with its own text:
   another session holds the path, or the hub has just restarted and this session has no proof of
   its generation. The second ends within about two minutes of the restart (D9).

   This is safe only where no two calls in a conversation share an ID. If two did, an identical
   later edit would be taken for a retry of the first, and get `lost` once that claim had ended. The
   `PreToolUse-*-repeat-*` and `-shell-*` captures show a new ID for each repeat, from Claude Code
   2.1.346, 2.1.357 and 2.1.358 (`toolu_` and 24 letters or digits) and Codex CLI 0.177.3 and 0.180.0
   (`exec-` and a random UUID, or a bare version 7 UUID for a patch extracted from a shell command).
   For 0.180.0 a scripted local provider supplied distinct call IDs outside both formats. The real
   CLI assigned its own IDs, including after resume. Each extracted patch named its shell call as
   parent. Neither vendor promises this behaviour. The denial needs all four conditions below.
   - the client is Claude Code or Codex;
   - its conversation is verified (rule 7);
   - the ID comes from `tool_use_id`, and no other ID field disagrees;
   - the ID has the captured shape, and a bare UUID comes with `parent_tool_use_id`.

   `key_reused` still fails open. The hub compares a retry with what it knows of the checkout, so if
   the recorded remote changes between two copies of one request, the second copy gets `key_reused`
   although the first may have taken the claim. A retry after the session's lease ended can differ in
   the same way, because its session has a new generation. A denial would stop these genuine retries.

   An ID of another shape, every other client and every other failure keep the fail-open answer,
   recorded as in rule 6. Copilot and Antigravity send no call ID of their own that would do, Kimi's
   are positional, and Cursor and Grok have no capture of a repeated identical edit yet.

A hook is a new process, so every call starts with DNS, TCP and TLS. Against the public hub a lost
packet on any of them outlasted the deadline, and the edit went through without a claim: 3.7% of
requests in one measurement took over 1.3 s, while the hub answered in milliseconds. A hook
therefore sends a second request at 300 ms, on its own connection and resolver, and uses whichever
answers first. Measured the same way, none took over 1.3 s. This is safe because session
registration, `touch` and session end can be repeated. Reconcile is not repeated, full or reduced:
a second copy of a snapshot would find nothing changed and could answer first. A network that is
down for the whole 1.5 s still fails open, and that is recorded as above.

For reconcile the hook sends the snapshot once. If DNS or TCP setup is still pending at
300 ms and the deadline leaves time, a second dial uses its own resolver for the same target
chosen by the HTTP transport, including a proxy. Only the first successful connection goes to
the transport for any proxy handshake, TLS and the request. DNS and TCP timings can overlap
and stop at the first successful connection. This cannot help a slow handshake or hub reply.

A shell or Code Mode call is reconciled within its own budget, inside the 1.5 s: 300 ms when the
hub is on this machine (a loopback address or `localhost`), and 1 s otherwise. A reconcile makes
several hub calls on a new connection. Across a network the old 300 ms ran out routinely: 32
times in 45 minutes on a Mac 60 to 80 ms from the hub. Each time, that command's changes went
unchecked and unclaimed. The larger budget also leaves room for a second connection attempt
at 300 ms. A hub name is not resolved to decide this, so a name that points at this machine
gets the larger budget, which costs only time.

Target latency is p95 under 50 ms on Linux and macOS and under 150 ms on Windows, measured in
CI with the real binary.

Fail-closed is an opt-in per repository, and only on clients that support it. Copilot always
fails open on a timeout, so Iris cannot promise fail-closed there.

### D4. A missing binary must not brick a client

On Copilot and Antigravity any non-zero hook result denies the tool, so removing the binary
without removing the hooks, or a crash of the Go runtime, would stop those agents from doing
anything. For these two clients `iris integrate` writes a guarded command. A deliberate deny on
these clients is JSON with exit 0, so a non-zero status can only mean a crash or a missing
binary, and either one must become the client's recorded allow output:

```sh
if [ -x /path/to/iris ]; then /path/to/iris hook --client copilot --event preToolUse;
elif command -v iris >/dev/null 2>&1; then iris hook --client copilot --event preToolUse;
else false; fi || echo '{}'
```

The guard runs the path recorded at integration first, and `iris` from `PATH` only if that path
is gone. An earlier guard tested only `command -v iris` and then ran the recorded path. When the
client's `PATH` lacked that directory, every hook was skipped without a trace: measured with
Copilot on macOS, no session reached the hub and `hook-failures.log` stayed empty, because iris
never started. On Windows the guard uses `if exist` and then `where` in a `cmd` shim for
Antigravity, and `Test-Path`, then `Get-Command`, plus `$LASTEXITCODE` in Copilot's `powershell`
field. The guard is covered by tests on each OS. Other clients use direct exec. Integrations refer to the stable
command path, never a versioned package directory.

### D5. Clients load each other's configuration

Grok loads Claude and Cursor hooks, plugins and MCP servers by default (measured). Cursor
exports `CLAUDE_PROJECT_DIR` and loads Claude hooks from enabled plugins and from
[`settings.json` on Windows](research/clients/cursor-claude-settings-windows-2026-11-30.md).
Environment variables also leak across nesting: a Copilot session
started from a Claude session still carries `CLAUDE_CODE_SESSION_ID`, and Cursor's hook shell
merges that inherited variable too (measured).

So `--client` selects a parser, and the hook then confirms who is really running it. Environment
markers alone are not proof: a profile can export them, and `GROK_HOOK_EVENT` is also set on
Claude hooks that Grok runs. A client counts as the runner only when its session variable equals
the session id on stdin, for example `GROK_SESSION_ID` equal to `sessionId`. Cursor 2026.11.22
omits `CURSOR_CONVERSATION_ID` from a cross-loaded Claude hook, so Cursor is also confirmed by a
nearest `cursor-agent` ancestor or, with no recognized client ancestor, by `CURSOR_PROJECT_DIR`
together with `CURSOR_VERSION`. Cursor's `agent` and Grok's `agent` share `argv[0]` (the
basename `agent`, or the invoked path) and are different executables. Measured on Linux on
2026-11-23, `~/.local/bin/agent` is a symlink to `cursor-agent/versions/<ver>/cursor-agent`;
static evidence from `cursor-agent` 2026.11.22's launcher on Linux and macOS shows both `agent`
and `cursor-agent` symlinking to that shell script, which sets `CURSOR_INVOKED_AS` and runs
`exec -a "$0" "$SCRIPT_DIR/node" [$NODE_FLAGS | --use-system-ca] "$SCRIPT_DIR/index.js" "$@"`
(so `index.js` is not necessarily `argv[1]`). The same day on Linux, `~/.grok/bin/agent` and
`~/.grok/bin/grok` symlinked to `~/.grok/downloads/grok-<ver>-<os>-<arch>` (static binary); on
macOS, `~/.grok/bin/agent` and `grok` symlink to `../downloads/grok-<v>-macos-x86_64` (a Mach-O
binary; live macOS capture reports `~/.grok/bin/agent` as the executable symlink path).
Positive executable evidence takes precedence: at the `agent` alias (never by `grok*`
basename on other processes), an observed executable matching `.grok/bin/agent`, matching
`grok-<ver>-<os>-<arch>` under `.grok/downloads/`, or resolving by symlink to
`.grok/downloads/grok-<ver>-<os>-<arch>` (never `argv[0]` alone) is Grok regardless of
`argv`, while native `grok` keeps its `comm`/name recognition; it is Cursor when the
executable is `node` under `cursor-agent/versions/<ver>/` or its basename is
`cursor-agent`, or when any `argv` entry is `…/cursor-agent/versions/<ver>/index.js` while
the executable is `node` or unreadable/unknown. Anything else named `agent` stays an
unidentified boundary: the walk stops, checked before any session-variable match, and the
hook and shim refuse without assigning a client. On `--client claude`, the marker pair
still recognizes an unresolved `agent` when the executable does not, and never relabels a
process the executable already identified.

Linux reads `/proc/<pid>/exe` and `/proc/<pid>/cmdline`. macOS reads `kern.procargs2`, which
carries the executable path and all arguments; for Cursor's launcher `p_comm` is `node`, and
`argv[0]` plus any `index.js` past node flags are visible only there. If macOS refuses that
buffer, only `p_comm` remains, and Iris does not guess a client for `node`. Windows keeps today's
image-only walk (`QueryFullProcessImageName` without reading the command line), so an `index.js`
argument is invisible there; an `agent` image outside a Cursor or Grok path stays unidentified.
The nearest recognized client wins. One matching the requested client, with no unresolved `agent`
between, keeps a real nested session native.
- **A Claude hook** (`claude` or `claude-code`): walks with the marker pair, and markers never relabel a known third client or a process identified by its executable.
- **Every other client:** the walk ignores inherited markers, while executable and launcher evidence still identifies Cursor and Grok. With no unresolved `agent` boundary, the marker pair alone still identifies Cursor, as in v0.1.13, unless the requested client was recognized.

An inherited `CLAUDE_CODE_SESSION_ID` never outranks Cursor's or Grok's process evidence, or Cursor's markers.

A cross-loaded hook exits 0 without calling the hub, whether or not the runner has its own
integration. It normally prints the runner's allow output. A Claude hook loaded by Cursor
prints Claude's empty allow object, which leaves Cursor's native hook to decide permission.
At an unidentified `agent` boundary the hook also prints the invoked client's allow output.
`iris doctor` reports cross-loads. Iris can skip duplicate work after launch and cannot
prevent the client from spawning the hook. Hub idempotency is per client, session, event and
tool call. Configuration of a client is written only for that client.

### D6. Binding a tool call to an Execution

Hooks always receive a session id. The problem is the stdio MCP process, which often does not.

| Client | Id in stdio MCP env | Hook and MCP share parent |
|---|---|---|
| Claude Code | `CLAUDE_CODE_SESSION_ID` | yes |
| Copilot | `COPILOT_AGENT_SESSION_ID` | yes |
| Grok | `GROK_SESSION_ID` in 1.0; none in Build 2.0, which reads the hook's pid file instead (#589) | yes |
| Cursor | no | yes, through a shell |
| Antigravity | no | yes, through a shell |
| Kimi | no | yes, through a shell |
| Codex | no; each tool call measured (0.167.0) names its session in `_meta` | yes for `exec`; **no** for app-server, where threads share one pid |

The Grok cell is the stdio MCP child. Grok's `monitor` shell does not inherit
`GROK_SESSION_ID` (measured on 1.0.77). `iris watch --client grok` reads the session id the
hook stored for that grok process ([ADR 025](adr/025-grok-stop-monitor.md)).

At MCP startup, a recognized nearest client that does not match `--client` identifies a cross-loaded
shim. Cursor's MCP stdio environment has no `CURSOR_PROJECT_DIR` or `CURSOR_VERSION` (measured).
The executable and launcher evidence in D5 distinguishes Cursor's `agent` from Grok's `agent`
without those markers: Cursor's `node` under `cursor-agent/versions/<ver>/`, an `index.js`
argument there (even past `--use-system-ca` or other node flags), or a `cursor-agent` executable
is Cursor; on the `agent` alias, an observed `.grok/bin/agent`, `.grok/downloads/grok-<ver>-<os>-<arch>`,
or symlink resolving there is Grok (never promoting arbitrary `grok*` processes), and native
`grok` keeps its `comm`/name recognition.
For `--client claude` only, `CURSOR_PROJECT_DIR` together with `CURSOR_VERSION` still recognizes
an unresolved `agent` (or a non-client helper with no recognized client ancestor). Cursor
cross-loads Claude plugins only (measured), so for any other client a marker pair in the shim's
environment was inherited, for example by Grok started from a Cursor terminal, and is ignored.
An unidentified `agent` stops the walk and the shim refuses every rung without assigning a client,
including through an inherited `IRIS_EXECUTION` or session id. A recognized nearest client that
matches `--client`, with no unresolved `agent` between, keeps a real nested session native despite
inherited markers. Cursor's or Grok's process evidence, and Cursor's markers on `--client claude`,
outrank an inherited `CLAUDE_CODE_SESSION_ID`.

Before any binding or generation-proof check, a cross-loaded or unidentified-`agent` shim refuses
every rung and never registers or heartbeats. Its stdio server stays up; tool calls answer typed
`client_mismatch`. When the runner is a known client, the error directs the model to that client's
native Iris server; an unidentified `agent` names no client. One observation goes to the log doctor
reads. Linux, macOS and Windows see only the evidence D5 lists; a signal the OS does not provide
is not guessed.

`iris mcp` resolves its Execution at the first tool call, by this chain, and outside Codex and id
mode also on its heartbeat tick (see below):

1. `IRIS_EXECUTION`, when a launcher set it.
2. The client's own session id variable. The variable for the client named on the command line
   wins over any inherited one.
3. The nearest client process. A hook records `(host, pid, start time)` of its nearest
   non-shell ancestor at `SessionStart`, and the shim looks up its own parent. The walk stops
   at the first client process; walking further bound the wrong session in a measurement. Hook
   `single_session` classification comes solely from `proc.SingleSession` on that verified ancestor
   ([ADR 036](adr/036-single-session-clear-supersession.md)): `cursor-agent` (excluding Cursor IDE
   `cursor`), `antigravity`/`agy`, `kimi`/`kimi-code`, and Linux `codex exec` via
   `/proc/<pid>/cmdline`. This rung applies to those positively identified single-session
   processes, or to one top-level session as Claude does (`single_session: false`, whose subagents
   register under a parent and are not matched). Two live top-level sessions of one process are
   ambiguous. On `/clear` within a positively identified single-session process, an initial
   top-level `SessionStart` (`supersede_process`) atomically ends any active predecessor root of
   another `session_id` on that exact `(host, client, pid, start time)` together with its active
   recursive `parent_id` descendants, revokes their claims, requeues each ended Execution's
   inflight mail, and reuses the superseded root's non-retired `Agent` mailbox within the same
   `(repository, worktree)`, leaving Rung 3 unambiguous while a monotonic same-process `rowid`
   guard refuses stale re-registration of older session ids on that process. Rung 3 is skipped for
   Codex app-server, Cursor IDE and anything else that multiplexes sessions,
   because a second thread that has not registered yet would bind to the first one. For Claude
   this rung is what ties an MCP server to its hooks: on `--continue` Claude Code starts the MCP
   server with another session id than its hooks get (`docs/research/clients/claude-code.md`).

   For Antigravity, the hook adapter decodes `rootConversationId` and sets `ParentSessionID` when it
   is non-empty and differs from `conversationId`, attaching direct and nested subagents under the
   root conversation without superseding it or mutating the process wake state. Rung 3 and
   `checkProcessSuperseded` leave linked Antigravity children out while keeping exact
   `session+process` lookup working; on older hubs (`v1.9.4`/`v1.10.0`) a linked `single_session`
   child still appears in Rung 3, so a process-only lookup returns `ambiguous` while the child is
   active (swap the hub first). On the MCP side, `wait_for_attention` rejects a non-root
   `antigravity.google/conversation_id` under `setupMu` (which also stops a stale conversation from
   cancelling a replacement after `/clear` and drops a request already cancelled while queued).
   Limits: a payload without `rootConversationId` is still treated as a new top-level conversation;
   without an active main conversation in the same repository, the child stays unregistered and its
   hooks fail open; a finished hook-only child remains visible as a peer until its 15-minute lease
   expires or a genuine new root ends the family; and an MCP call without conversation metadata
   falls back to the main conversation (measured on `agy 1.6.5`: direct and nested subagent MCP
   `tools/call` `_meta` include `antigravity.google/conversation_id`,
   `antigravity.google/parent_conversation_id` and `antigravity.google/root_conversation_id`, while
   main calls include `conversation_id` and `root_conversation_id` without `parent_conversation_id`;
   if a future call omits `conversation_id`, `wait_for_attention` still falls back to the main
   conversation and would replace its wait). A delayed registration or session-addressed shell
   reconcile for a retained, ended Antigravity child returns `lost` with `superseded_process`
   when the ended root and child match the checkout and exact process and a newer hook-attested
   root now owns that process. Already-affected Antigravity sessions persisted
   `parent_id = NULL` and require restarting `agy`.

   Follow the [deployment runbook](deploy.md#deploying-the-public-hub-from-a-release-image)
   when rolling back this support to v1.10.1. That hub can count a retained linked child as a
   newer conversation and refuse warm reattachment of its root even when the migrations match.
4. An explicit handle. The `SessionStart` context gives the model its handle, and every Iris
   tool accepts an optional `execution` argument.
5. Otherwise the tool returns a typed `unbound` error that says how to proceed. Iris never guesses.

In the runs measured on Codex 0.167.0, each tool call named its session in `_meta.sessionId` and
its thread in `_meta.threadId`, and in every path compared the call's session id matched the
hooks' session id (ADR 017). Unless a live `IRIS_EXECUTION` binds it, the first call decides the shim's
mode for its life. If that call names a session, the shim enters id mode: it binds every call by
the session the call names, as rung 2, and never by the client process or a handle. If it names
none, the shim keeps the chain above. A root thread's shim keeps and renews its session's binding.
A sub-agent's calls name the root's session and the sub-agent's thread, so the sub-agent's shim
looks each call up and renews nothing: a Codex sub-agent is its root session to Iris. In id mode,
a call that names a session without a single usable Execution gets a typed `unbound` error that
names no cause and points to `iris doctor`.

None of this is authority. Across a host the boundary is the OS user (D12), so binding gives
correct attribution, not a security property.

The remote MCP connector uses the approving console account and its live repository grants.
It uses no Execution binding or lease.

The session's hook is its registrar: one session is one Execution and one mailbox. An MCP server
usually starts before the `SessionStart` hook has run, so when no rung finds the session its
first bind keeps looking, with backoff, for 15 s. After that grace period, a shim with neither
hook generation proof nor a local `.ended` marker can register an MCP-only Execution so that
messaging still works, for example in an untrusted folder. It needs a session it can name by id
or as a single-session process. If the hook registers later, the shim's heartbeat finds the
hook's Execution for the same client process, moves to it and ends its own, handing over the
mail its stray mailbox received meanwhile, so a slow hook cannot leave the session split either.
A message that both mailboxes have arrives once: the hub settles the stray copy as a duplicate of the
other one, and the sender's receipts show it with that one's state (ADR 005).
With `IRIS_EPHEMERAL=1` in the shim's environment (D14), fallback registration skips checkout
discovery and uses the host's outside-git context, just as the hook does. The opted-in fallback
requires the outside route. The legacy fallback that creates a folder project (ADR 034) still
applies to ordinary launches outside git.
A first tool call that ends during the grace period asks the model to retry because Iris is still
binding the session. After a loss the shim waits for an eligible binding or uses exact generation
proof for reattachment (D9).
A Codex root thread's shim in id mode waits the same grace period on its first bind. Id-mode
shims never register a fallback Execution, adopt one or hand over mail. An opted-in
root can create a successor with exact proof under D9.

A lost registration does not move a session out of its repository
([ADR 049](adr/049-session-place-after-a-loss.md)). When a hook registers a session with no active
Execution, its newest Execution is `lost` (not `ended`, including an ended hookless succession
child), and the newest Execution of that host, client and session id that a hook has seen is
`lost`, belongs to a repository rather than its host's outside-git context, has no parent, runs one
top-level session (marked single-session except Cursor, or Claude Code), and names the same client
process (same pid and start times within two seconds, both known), a request from another checkout
or from outside git returns the new Execution to the lost one's repository, worktree, worktree key,
branch and mailbox without learning aliases from the request. A registration on the outside route
can therefore create an Execution in a repository (amending ADR 034 decision 2). A request from the
same checkout (by worktree path or worktree key) registers as usual so a re-cloned directory or
rewritten history is resolved afresh. If the lost Execution has no worktree key (for example after
hookless succession), it takes the key from the session's newest earlier Execution in that
repository at the same worktree, if any. This does not protect sessions in a shared process without
a single-session mark (such as Codex app-server or Cursor), processes the hook cannot identify, or
a clock step past two seconds on Linux.

A shim also looks on its heartbeat tick ([ADR 027](adr/027-shim-binds-on-its-tick.md)). Without
that, one that had no tool call yet, or lost its generation and had no call since, renewed
nothing. The session then ran on the hook-only lease, and idle past it between hooks it took a new
generation at every hook: measured, one session took nine in four hours. While a shim holds no
binding, owns no fallback and has no handover pending, each 20 s tick:
- looks the session up as a call without a handle would, through rungs 1 to 3;
- binds only an Execution live at the hub, which the same tick then renews.

The tick never registers, never binds by a handle, never binds an Execution found lost, and never
decides how calls bind. A failed lookup changes nothing, so a confirmed loss stays confirmed until
a bind succeeds. The tick is a plain shim's only. These are left as they were:
- Codex, whose calls can name their session;
- a process a call put in id mode;
- `iris watch`, whose own loop binds afresh.

Positive evidence does not say why a client started a process. One started to list tools, or for
a single turn, that lives past a tick binds its session and puts it on the 60 s lease of D8, as
a single Iris call always has.

Adoption keeps the original handover source, generation and destination until the hub confirms
the end. Failed calls retry that same idempotent end, including when it committed but its response
was lost. The destination becomes the binding immediately; both it and a still-live fallback are
renewed while handover is pending. A monitor follows the new binding even while its old stream
remains live, without announcing a loss. Retry state lasts only for the client process: if it ends
before handover commits, the fallback mailbox still holds the mail. A genuine lease loss can
still prevent handover; retries never revive a lost generation.

A worktree is one directory however it is reached. Hooks, the shim and the guard name the
worktree root by device and inode as well as by path, and the hub keeps the first path a host
named for that directory: a bind mount or a symlink that gives the same directory another path,
as `/mnt/d/projects/iris` and `/home/klattm/projects/iris` on one host, is made that first path,
so it is the same worktree, the same agent and the same claims. A remount or a reboot can give a
device and inode to another directory, so a path folds only when its repository, by remote and
root commit, is the one the first path was seen with. On Windows the id is the volume serial
number and the 128-bit file id, so a junction, a mapped or subst drive, or a path spelt in another
case is the same worktree too (measured on NTFS). The 128-bit id is unique on ReFS and Dev Drives
as well, where the older 64-bit file index is not guaranteed to be. A file system without it, such
as FAT or UDF (measured on a UDF disc), falls back to the serial and the 64-bit index. On a network
drive either id is only as good as the server, so two directories there could in principle share
one, which the repository check above limits to the same repository. ReFS itself was not measured.
Every path from an older client is keyed on itself, as before.

### D7. Attention: instant where possible, honest everywhere

The hub exposes one stream per Execution: a WebSocket and `iris watch`, which prints the same
frames. A frame says only that something changed, never what:

```json
{"stream":"<uuid>","cursor":123,"kind":"inbox_changed"}
```

Streams observe committed-change hints rather than polling (ADR 016). One hub worker
coalesces commit bursts within 10 ms of their first change and performs at most one expiry
sweep per second while streams exist. A no-op sweep does not wake the sockets. A burst wakes
every console, but an agent's stream only when its next read has another result: the agent has a
new event, or the stream may no longer read. Each
observation validates and reads in one transaction; a full event page drains immediately,
and transport pings perform no store query. Subscribe before observing state so a commit
between a read and its wait cannot be lost. Durable cursors and reset snapshots remain
authoritative; hints are neither acknowledgements nor message contents.

Lease, claim, receipt and absolute console-session deadlines use that shared sweep.
Their observation can wait for its interval, coalescing, scheduling and store contention;
this is not a hard real-time guarantee. Ticket rotation signals affected sockets in memory.
A named console keeps observing revocation while a network write is stalled and queues a
frame only after admission commits. Already admitted frames can be in transit. Steady
expiry work uses live-row indexes; a real loss still visits deliveries assigned to that
Execution.

Each client gets the strongest tier it has:

| Tier | Mechanism | Clients |
|---|---|---|
| Instant, idle session | Plugin monitor running `iris watch` | Claude Code (measured: 0.3 s from line to model turn) |
| Loaded root | Own queue command after a native status check | Codex, enabled by default; [ADR 023](adr/023-default-codex-wake-after-idle-check.md) |
| Loaded foreground session | Copilot CLI extension runs `iris watch` and submits a fixed automation message through its SDK | Copilot CLI (experimental; [ADR 024](adr/024-copilot-extension-wake.md)) |
| Asked at a user prompt | Model keeps one managed background task, `iris watch --client kimi --once`, whose end opens a turn | Kimi, on by default on Linux after its native acceptance, off on macOS and Windows until theirs; [ADR 030](adr/030-kimi-one-shot-wake.md) |
| Asked at Stop | Model starts a persistent `iris watch` in the `monitor` tool | Grok, enabled by default; [ADR 025](adr/025-grok-stop-monitor.md) |
| Asked at Stop, loaded idle session | Model starts a detached `iris watch --client antigravity --wake` helper, which agy may ask the user to approve depending on its permission mode; helper sends a fixed message through `agy agentapi send-message` | Antigravity, enabled by default; [ADR 028](adr/028-antigravity-idle-wake.md) |
| End of a turn | `stop` prints `followup_message` when attention is newer than told and `loop_count` is 0 | Cursor, on unless `--no-wake`; [ADR 029](adr/029-cursor-stop-followup.md) |
| Instant, armed by the model | `Monitor` tool with a `ws` source | Claude Code |
| Instant, Iris-owned session | App-server or ACP control of a session Iris started | Codex (measured), Copilot, Cursor, Antigravity, Grok, Kimi (later) |
| Next turn | Hook context at prompt or post-tool | All, with client-specific limits |
| Human | Web UI and desktop notification | All |

A request that asks the model to arm wake goes only to an interactive session
([ADR 031](adr/031-wake-only-in-interactive-sessions.md)). Grok's and Antigravity's Stop read the
verified client process. A print-mode run, a subcommand such as a protocol server, or arguments Iris
cannot read or does not know get no request, and the observed log says why. When the arguments
leave the mode to the input, the process must read a terminal. Linux checks the client's own input.
macOS checks whether the client has a controlling terminal. Windows reads the client's own
`StandardInput` through its PEB and duplicates it. Kimi's request and Copilot's extension follow
the same rule before their wake is on by default.

On Claude Code the plugin monitor is the default. It needs no re-arming and fires while the
session is idle, and it gets `CLAUDE_CODE_SESSION_ID`. The monitor event passes through
`UserPromptSubmit`, so the same hook can add a bounded inbox digest at that moment. It does not
run under `claude -p`.

Codex's MCP child learns its own root thread from a tool call, follows that binding's attention
stream and enables idle wake by default. It checks that exact thread through
`codex app-server proxy`, then rereads authoritative attention and told state before
admission. It accepts `idle` and `systemError`. A wake after `systemError` has one
queue attempt without resume. Active, unloaded or unknown status and a failed
probe defer without consuming wake quota. This changes no other client's tier. `iris integrate codex
--no-wake` writes `--wake=false`; setup and reintegration preserve it. Older bare MCP entries
cannot distinguish the previous default-off state from an old explicit off choice, and take
the new enabled default. The [Codex wake guide](codex-wake.md) explains that migration.

Copilot CLI's user-scoped extension joins the live foreground session, starts `iris watch` with
that session's id, and submits a fixed automation message for content-free attention lines. It
waits for a known active turn to settle; a session initially active when the extension joins
uses the SDK's enqueue mode. The extension requires Copilot CLI's experimental extensions to be
enabled and the workspace to be trusted; `iris integrate` does not change that setting. It does
not start a closed or unloaded session. A queued wake can still be empty if the current turn
handles the same attention first. The [Copilot wake guide](copilot-wake.md) describes setup and
limits. On Linux with Copilot CLI 1.0.109 the [measurement](research/clients/copilot-extension-wake-2026-11-12.md)
woke an idle session about 0.12 s after a send, and a busy one 130 to 145 ms after its turn ended.
Other CLI versions, macOS, Windows and Copilot's command sandbox were not measured. Each file the
extension writes carries a digest header, so Iris replaces or removes only a file it wrote and
nobody edited.

Kimi wakes through [ADR 030](adr/030-kimi-one-shot-wake.md)'s one-shot watcher; the
[Kimi wake guide](kimi-wake.md) records setup and limits. ADR 026's route through the local
`kimi web` API is retired: it could not reach a session open in the TUI. Each Kimi SessionStart the
hub accepts records its native session id under `kimi-wake/` in the OS account's Iris directory.
The record sits beside the pid and start time of its single-session Kimi process, so the one-shot
watcher binds to that session alone. `/clear` points the process at its new session.
SessionStart also clears that session's latch, and removes the state of Kimi processes that have
ended.

When `kimi-wake/preference` reads `on`, a user prompt that starts a turn asks the model, in the
ADR's exact words, to start the watcher. Kimi 2.6.1 never runs Stop hooks, so the ask cannot come
at the end of a turn. The prompt asks only when no watcher is live and no request is pending. A
request still pending at the next such prompt was not answered, so it latches `failed` instead of
asking at every turn. A steer typed into a running turn neither asks nor judges. No prompt hook runs
on a task-notification turn, so re-arming after an attention exit rests on the model. The ask reads
local files and the process table, calls no hub and asks nothing on any failure.

Integration writes the preference and keeps it in its manifest. `--wake` writes `on`, `--no-wake`
writes `off`, and integration without either keeps the recorded choice or, where there is none,
writes `default`, which is off until the native acceptance. An integration from before ADR 030
recorded the choice in its MCP arguments: `--wake` or `--wake=true` there becomes `on`, and the
arguments become `mcp --client kimi`. `--wake` requires the environment's configuration directory
to be the pinned one, because the hooks and the watcher read only that. While the preference is
`on`, integration also installs a native skill saying what each exit means. A skill file that
already holds other text is left alone and gets none, because Kimi reads a skill's frontmatter only
at the top of the file. Otherwise integration takes back exactly the text it wrote, and a copy
someone changed stays. `--no-wake` and removal stop every watcher whose recorded pid and start time
still match a running process. A stop is asynchronous on Windows, so they wait up to two seconds
for the watcher to end before they latch its record `disabled`, and they report one still running
then. A watcher that is not stopped finds the preference off at its next 20-second check.

The watcher, `iris watch --client kimi --once`, accepts only that exact command. It reads the hub
configuration and its state from the pinned directory, never from its environment, because a model
starts it. Before any hub call it claims its record. Another live watcher makes this one a
duplicate. Otherwise the claim clears the request and any latch: a watcher's start counts as an
explicit start.

It then looks up, and never registers, the Execution a hook registered for its Kimi process and
session, and requires the hub's combined match (#335). The returned generation must pass the
local hook-file and `.ended` checks in D9 before the watcher accepts it. A watcher with no record
takes the hub's high-water mark as a baseline and announces no history.

It follows the stream without a `consumer_id`. Every 20 seconds it tries to renew only its pinned
generation as a shim, so the session is not marked monitored, and checks its Kimi process, the
preference and the session map. It checks local generation files before and after the heartbeat.
A read error before the heartbeat skips renewal for that tick. The watcher exits `Lost` if the
local check vetoes the pinned generation or the hub refuses to renew it as `lost`. Event reads
that a recovering hub refuses are retried.

Before a line, an authoritative read and the session's told state decide what is new:
- Mail fetched or told is checkpointed silently.
- Availability already emitted or told is not repeated.
- A told identity above the hub's high-water mark comes from before a restore and covers nothing.
- The 30-second coalescing window carries over between watchers through the record.

No checkpoint ever passes attention still held. The watcher prints one fixed line, saves the cursor
at the hub as `iris-watch`, records what it emitted and gives up the record, then exits 0. If saving
fails after the print it exits 15, and the next watcher replays.

Every other outcome has its own exit code and a fixed line saying not to re-arm:

| Code | Outcome | Latch |
|---|---|---|
| 10 | disabled: wake off, process or session changed, or stopped | `disabled` |
| 11 | duplicate | none |
| 12 | failed | `failed` |
| 13 | expired after 24 hours | `expired` |
| 14 | lost | none |
| 15 | not completed | none |

A latch never replaces a live watcher. `iris mcp --client kimi` no longer starts the ADR 026 web
worker; an old `--wake` is accepted and does nothing.

Cursor's `stop` hook is an end-of-turn follow-up, not an idle wake ([ADR 029](adr/029-cursor-stop-followup.md)).
It prints a fixed `followup_message` only when the newest attention identity is newer than the
one recorded for that session, and only when `loop_count` is 0. Printing records the identity.
A later `stop` of that follow-up prints nothing. A session that has not started a turn does not
fire `stop`, so mail that arrives while it sits idle waits for the next prompt. `cursor-agent -p`
and `--print` get no follow-up. The mode is the shared interactive check ([ADR 031](adr/031-wake-only-in-interactive-sessions.md)):
the cursor-agent process's arguments and whether it reads a terminal. An unreadable or unknown
argument is not interactive, and the observed log says why. The hook fails
open: a miss prints `{}` and does not deny the stop. A missing marker means on. `iris integrate
cursor --no-wake` writes off, and a plain reinstall leaves that choice. `--wake` writes on.

Grok's monitor shell does not inherit `GROK_SESSION_ID` (measured on 1.0.77). After the hub
accepts a top-level SessionStart, the hook stores the session id beside that grok process's
pid and start time, and `iris watch --client grok` reads the file when the variable is empty.
`iris mcp --client grok` reads it the same way: Grok Build 2.0 starts MCP servers without the
variable (#589), and rung 3 does not apply to a grok process, which is not known to host one
session. The server looks for the file beside the token it resolved, so `--token-file` moves it
with the token, and binds only after a hook ran under that token directory. What it cannot do:
the file holds one session per grok process, and a later top-level SessionStart replaces it. If
one grok process hosts two top-level sessions, a server that binds after the second
SessionStart binds as the second, whichever session started it, and the hub does not call that
ambiguous: a session-id bind checks client, host, state and lease, not the process or
`hook_seen`. A server already bound keeps its Execution. The file is trusted at the same
OS-user boundary as the token beside it: a same-user rewrite is accepted as that session id.
Interactive Stop on `end_turn` asks the model to start that watch once, in the `monitor` tool, with
persistent set, until a background task of type `monitor` exists. The ask sees the task's
description, not its command, so a different monitor satisfies it. This is a request, not a
check of the command. `shutdown` and `channel_closed` are left alone. `iris integrate grok
--no-wake` records a local off choice that Stop reads without calling the hub; setup and
reintegration preserve it. A missing marker means on, including integrations installed before
this choice existed. A headless launcher can suppress the request for its process with
`IRIS_GROK_NO_WAKE=1` ([ADR 031](adr/031-wake-only-in-interactive-sessions.md)).
The [Grok wake guide](grok-wake.md) says what this cannot do. Grok is not
marked single-session, and its MCP child does not run a wake worker.

Antigravity passes `ANTIGRAVITY_LS_ADDRESS` and `ANTIGRAVITY_CSRF_TOKEN` only to `run_command`
shells, not to hooks or MCP servers (measured on 1.5.8). Fresh `iris integrate antigravity` and
`iris setup` enable wake by default on the OS account's default Iris directory. They ask agy for its
version and write `default-mcp` to `antigravity-wake` from 1.6.4 on, or `default` for an older or
unknown one, while `--wake` (`on`), `--mcp-wake` (`mcp`) and `--no-wake` (`off`) record explicit
choices that `setup` and reintegration preserve (`--wake` refuses split directories, and `--no-wake` and
`--remove` always also disable and stop helpers in the pinned default directory).

With `default-mcp` or `mcp`, `iris mcp` offers the read-only tool `wait_for_attention`, which agy
runs in the background, and an idle `Stop` asks for it once if no call is waiting. It needs no
`run_command`. The rest of this section is about the detached helper. When that is
enabled (`default` or `on`), an idle `Stop` (`fullyIdle`, `NO_TOOL_CALL`, `executionNum == 0`,
`!continuationActive`) on that default directory asks the model once per conversation to start a
detached `iris watch --client antigravity --wake` helper with `BypassSandbox: true`. Iris writes no
`command(...)` allow rule and does not decide whether arming asks the user: agy's permission mode
and safety monitors do, and they can also refuse the request before asking (in `auto` mode on
macOS, `agy 1.5.9` asked nothing). A denial or preflight error latches `failed` on that
`(agy pid, start_ms)`, never overwriting an already-live helper. The helper accepts only that exact
`argv`, loads hub configuration from
the OS account's default Iris directory without environment overrides, resolves `<agy-exe>` from the
verified `agy` ancestor process image, pins `ANTIGRAVITY_LS_ADDRESS` (`127.0.0.1`, `::1`, or
`localhost` dialed directly against literal loopback IPs without DNS) to a reachable literal
loopback `host:port`, keeps `ANTIGRAVITY_CSRF_TOKEN` in scrubbed subprocess `Env` alone, stops
immediately if `/clear` switches `current_session_id` or `--no-wake` / `--remove` turns wake off,
and submits a fixed content-free prompt through `<agy-exe> agentapi send-message` when the
conversation is recorded idle. Because delivery enters `transcript_full.jsonl` as a `SYSTEM` /
`SYSTEM_MESSAGE` step (`sender=system` in `-i` mode, `sender=<conversationId>` in `-p` mode) without
firing `BeforeAgent`, both `PostInvocation` and the helper's poll loop advance a bounded `4 MiB`
transcript cursor to consume the wake guard on exact whole-message match.

On Windows, measured on `agy 1.5.8`:

- agy runs each command in a job that ends with the command and forbids breakaway, so the helper
  is created under the verified `agy` process rather than the command.
- agy destroys the command's temporary desktop when the command ends. Inheriting that desktop
  caused `agentapi send-message` to fail loading `user32` with `0xC0000142`; removing the console
  did not fix it. When the launcher's desktop is another one, Iris creates the helper on
  `<winsta>\Default` in the same window station (the bare `Default` when agy names the desktop
  alone, as 1.5.8 does), refusing malformed values. Empty or `Default` values inherit.
- `agentapi send-message` starts without a console only to avoid a visible console window on
  `<winsta>\Default`.

Wake depends on agy running in no job and on agy's own desktop being `<winsta>\Default`. Its LLM
safety monitors can refuse a `Stop`-requested arming without asking the user, and are
nondeterministic. Iris latches `failed` and does not ask again in that agy process; the user can
still arm by asking the model to run the command. Iris does not reword its request to get past a
safety classifier.

The [Antigravity wake guide](antigravity-wake.md) and [ADR 028](adr/028-antigravity-idle-wake.md)
record setup and limits.

The runner starts no automatic ten-minute second wake for unchanged attention. Hook reminders
below remain. Native status and queue admission are not atomic: a person can start a turn or
fetch mail between them, so the queue can still run later and find no work. Iris does not
cancel it or promise zero billable empty turns. It keeps the existing unknown-outcome guards
and does not add a listener for a closed or unloaded session. Earlier opt-in native research
remains evidence for the earlier implementation, not proof of this idle gate on every platform.

Every wake costs a model turn, so `iris watch` coalesces events and reports only what needs
attention: new mail, and a claim someone is waiting for. The session context tells the model
what an Iris notification means, because without it the model correctly declines to act on an
unexplained background line (measured).

After a confirmed generation loss (D9), the plain monitor gives the session one lease interval
(60 s) to replace it without spending a model turn on a stop/resume pair. The monitor retries
binding and follows a replacement from its own cursor. Mail still needing attention can wake the
session normally from the replacement's reset snapshot or replay. The grace does not keep the
lost Execution live, preserve its claims, or create a replacement. Only a hook registers a
replacement, so the grace helps a session that is working. An idle session runs no hook, and its
loss is still announced after the grace; the heartbeat budgets in D8 are what keep it from being lost.

The next-turn tier says counts, never content. A hub that names attention gives the newest
pending event an identity. A hook says its note when that identity is newer than the one the
session was last told, and a prompt hook says it once more if it is still the newest ten minutes
later (ADR 017, decisions 4 and 5). What a session was told lives in a file beside its
generation and changes only under the sessions directory's lock.

A release wakes only a session that was waiting for it. When the hub refuses an Execution's
touch or claim because another Execution holds the path, it records that Execution as a
**waiter** on the path and kind it asked for. The waiter lasts one hour, whatever the blocking
claim's expiry, because that expiry is itself a release the waiter must hear about. It is
cleared when the Execution takes the path.
After any release (by the holder, by an operator's revoke, or by expiry), each live waiter whose
path no longer overlaps a claim of an unrelated Execution gets one `claim_available` event,
addressed to it alone, and is cleared. Overlap follows ADR 003's path identity, prefix claims
included. A waiter still blocked by another holder keeps waiting. No other agent gets an event:
before this rule, every release woke every session at the cost of a turn (measured on two hosts).
Until v1.9.1 the hub still wrote `claim_released` to every agent in the repository. No client used it,
and it made up 97% of the events on the owner's hub (#974). The console follows the claims
themselves, so it shows every release at once. A refused explicit claim still returns its conflict,
but only after the waiter it leaves is committed. A shared resource (D10) can be reserved for four
hours, so there the waiter lasts until one hour after the end of the reservation that refused it, and
a renewal moves the waiter on.
A session's first monitor has no saved cursor, so it starts at the newest event, and is told about
mail still waiting. It would therefore miss a path freed for the session before it connected. So
it starts just before the newest such `claim_available` instead, provided that event is at most an
hour old and no live claim overlaps its path now. When mail is waiting too, it starts before that
mail's newest events as well, so the replay announces both and no reset follows. If those events
are gone or older than an hour, the monitor falls back to the reset, which announces the mail but
not the path. The replay is at most the agent's last hour of events. It can cost duplicate wakes:
a prompt hook may already have told the session, a replacement monitor without a saved cursor
replays the window, and a stale `claim_available` in it names a path no longer free. A reset after
an expired cursor still counts mail only (see `docs/api.md`).

Commit precedes notification: the event table is the outbox. Delivery is at-least-once with a
per-consumer cursor. A cursor that has expired gets a reset plus a snapshot, never a silent gap.
A wake-up never acknowledges a message.

`iris watch` authenticates with the normal token. The `Monitor` tool cannot send headers, and its
URL and subprotocols end up in the transcript, so it uses a **wake ticket** instead: a fixed
`iris.wake` subprotocol plus a random base64url ticket, never a query string. A ticket comes from
an MCP tool, reads one Execution's stream only, must be used within two minutes, and serves one
socket. Ticket expiry applies only to the handshake; an established socket keeps delivering frames
until a newer ticket for that Execution rotates it, the Execution is lost or ends, or the issuing
host token is revoked. Disconnects and hub restarts also end the socket. Arming another Execution
does not revoke it. A stolen ticket used before expiry can therefore keep its already-open socket
for the remaining life of the Execution, indefinitely while that Execution stays live and neither
rotation nor revocation occurs; the two-minute limit cannot bound that connection's lifetime.
Notifications and digests carry the `kind` only.

### D8. Liveness comes from the MCP process

A stdio MCP server normally follows the client process that launched it. `iris mcp` and plain
`iris watch` send a heartbeat every 20 s for their positively bound Execution generation, subject
to the local `.ended` veto in D9. In id mode (ADR 017), a Codex sub-agent's `iris mcp` renews
nothing, and neither does a call that names a session other than its shim's.
Before renewing a fallback Execution, the client may look for the hook's Execution and hand over
to it (D6). That attempt has a separate five-second deadline. A heartbeat gets up to 10 s; a
transient failure gets one retry after 5 s if time remains, with the next regular tick as the
retry deadline. A `lost` or `unauthorized` reply does not get the short retry. The shim stops on
stdin EOF or when its immediate OS parent process is gone, checked before the next renewal or
retry, so an orphan cannot keep sending heartbeats. The parent is checked by identity, because
on Windows a process keeps its parent pid after the parent dies (found by CI). A heartbeat
reporting a lost generation drops the binding and keeps the MCP process available for a fresh
bind (D9). Its next tick looks for the session's current Execution (D6, ADR 027).

Once the hub authenticates and decodes a heartbeat, renewal uses its own 30 s budget, including
the writer-lock queue, instead of giving up when the client disconnects. Other operations keep
their request cancellation. This cannot save a heartbeat that never reaches renewal (for example
when the named bearer check is still waiting for the writer), interrupt unresponsive I/O, or
renew a generation the hub already considers lost. The lease and stall credit below are unchanged.

An Execution shown as `active` has not been ended or expired by the hub, including during D9's
recovery window; the hub does not check whether its client process is alive. Ending a session
changes only that Execution. In particular, a Codex
`exec` started through a Claude Code MCP bridge registers as a separate Codex session, without
an Iris parent link to Claude. Its `iris mcp` checks its immediate OS parent, normally Codex or
its launch shell, rather than the outer Claude session. An outer session ending therefore does
not establish whether Codex is
still running, and Iris does not terminate delegated clients. On Windows a private-hub
[measurement](research/clients/codex-parent-ended-windows.md) observed a dead Codex process still
shown as `active` until its lease expired.

An Execution in heartbeat mode has a 60 s lease, including after its shim or watch process
exits. A hook-only Execution that has not entered heartbeat mode has a 15-minute lease, renewed
by hook activity, because no hook fires during a long model call. That is also how long a dead
session of that kind can hold a claim. A claim can remain live while its Execution is live and
its own expiry, if set, has yet to pass. Renewing the Execution's lease leaves the claim's own
expiry in place. A successful touch can extend an automatic claim's expiry (D10).

`Stop` is a turn boundary and releases nothing. `SessionEnd` is a best-effort speed-up: it
does not fire reliably, and it has a 1 to 1.5 s budget. Leases are measured on the hub's
monotonic clock within one boot. Claim expiries must survive a restart, so they use the hub's
wall clock. Client clocks are never trusted.

While the stream expiry sweep is armed, a gap of more than 5 s on the hub's monotonic clock since
the previous expiry run counts as a hub stall, whether the first expiry after it arrives from the
sweep or from a domain call. Active, non-recovering Executions whose deadlines fell due during
that gap move to `min(now + 20 s, lease_renewed_tick_ms + lease + 60 s)` instead of being
marked `lost`, giving queued heartbeats one 20 s client interval to land; a committed renewal
restores the full cap (up to 60 s past the 60 s heartbeat lease, or 60 s past the 15-minute
hook-only lease). Read-only merge liveness checks (`merge` and `merge_outside`, which skip
`expire`) share this same eligibility predicate without writing state or advancing the baseline,
so a merge during a stall still detects collisions on executions eligible for credit. With no
stream armed, a quiet gap expires leases without credit. What this cannot do: a hub stall longer
than about 120 s since the last committed heartbeat (the 60 s lease plus the 60 s cap, or
16 minutes for a hook-only lease) still loses sessions; a stall of a client, network or machine
while the hub's sweep keeps running on time is not credited; and the credit never moves
`recovery_deadline`, never uses wall-clock time, never credits an execution already due before
the gap, and never revives a `lost` row.

A `SessionEnd` hook calls atomic `POST /v1/sessions/end` instead of registering first
([ADR 036](adr/036-single-session-clear-supersession.md)): it never allocates on exit, ends a
top-level root together with its active recursive `parent_id` descendants in one transaction,
requires exact `generation` proof except for a non-recovering generation-1 Execution, replays
idempotently across a lost response so `.ended` and matching local proof are updated from the
returned generation without a second delivery requeue, and carrying stale remembered proof is never
retried without that proof so a delayed end cannot end a healthy replacement generation. Against an
older hub without `POST /v1/sessions/end`, the hook falls back to legacy register-then-end only when
local `generation > 0`, skipping registration when proofless rather than creating a phantom exit
generation.

### D9. Domain model and storage

`docs/research/reference-schema.sql` is the starting point, and it passed 23 reference checks
in Python. The Go implementation must repeat them on `modernc.org/sqlite`. The main entities:

- **Agent**: a durable mailbox, identified by repository, host, client and worktree, with a
  slot number for concurrent sessions. The default name is `<client>-<host>-<worktree>`.
- **Execution**: one session. A resumed session keeps its Execution while the lease holds, and
  otherwise gets a new generation. Subagents link to a parent and do not conflict with it.
- **Claim**: held by an Execution, with a monotonic fence token. A reservation of a shared resource
  is one too, in a record of its own that is no project ([ADR 056](adr/056-named-resources.md)).
- **Message** and **Delivery**: one Delivery per recipient, so groups need no second mechanism.
- **Vote** and **VoteBallot**: the options and the deadline of a message that asks for a vote, and one
  place for each voter ([ADR 052](adr/052-votes.md)). Iris counts the ballots, and a result decides
  nothing.
- **ScopedNote** and **NoteRevision**: a handoff of a repository or a preference of a console account, and one
  row for each of its versions ([D18](#d18-notes)). `NoteRevision` is an ordinary table with a unique index on
  note and sequence, and its rows never change.
- **PersonDelivery**: one per console account a message names
  ([ADR 046](adr/046-mail-to-a-person.md)), with when that person read it. It reaches no agent,
  and every use rechecks that the account can read the message's current repository.
- **Event**: the ordered log and outbox. **Cursor** per consumer. **Operation** for idempotent
  retries, keyed by principal and client-chosen key, with a request hash so a reused key with a
  different request returns 409. A send repeated by a later generation of the same session is the
  same request. Console accounts and connectors have a table of their own for this,
  `ConsoleOperation`.
- **RetryClock**: the saved value of the clock that dates these retry records and decides their
  age ([ADR 047](adr/047-retry-clock.md)). It counts only the time that the hub has been running,
  so no jump of the wall clock makes a record older. A record lives for 24 hours of that time. Each
  retention sweep and a clean stop save the clock. After a crash it resumes from the newest record
  or the last save, whichever is later. At each start the hub dates the records that an older hub
  left without a time, as new.

Every state change happens in one `BEGIN IMMEDIATE` transaction under `Store.mu`. Marking a thread
read is an exception: it takes one transaction for each batch of messages. An OS file lock
stops a second hub on the same database. Read-only console snapshots run outside `Store.mu` (item 5 below).
Each of the hub's connections keeps up to 256 prepared statements for later calls with the same text
(`internal/store/statements.go`), because SQLite otherwise spends about half of a request on parsing and
planning (#974). So a statement's text should not contain its values.
The hub, backup and restore commands escape database paths in SQLite file URIs so filename
characters such as `?` and `#` stay part of the path.

The hub logs one diagnostic after each committed generation replacement, naming the prior
Execution and generation, the replacement, the registration operation and source, and whether
the prior Execution ended or lost its lease or recovery window. A lost Execution from an earlier
epoch without recovery evidence is labelled `prior_lost`: its cause was not persisted, so the
current epoch mismatch cannot identify it. No payload, token, path,
client/session/host name or message content is logged by this diagnostic. Ordinary registration,
resume, reattachment and heartbeats preserve the generation and stay quiet; rolled-back changes
emit nothing. A hook that retries with `generation:0` sends its retained proof as
`retry_generation`. The hub logs the floor and enforces it in the registration transaction.
Older clients that omit it are logged as registering without proof. The diagnostic records what
led the store to replace the generation and cannot establish a network or client failure.

Ordinary monotonic lease expiry logs `session lease expired` once per Execution after the
transaction commits and releases the writer lock. It names the Execution, `heartbeat_mode`,
`renewal_age_ms`, `overdue_ms` and `expire_gap_ms` (since the preceding expiry tick or sweep
arming). Boot-epoch and recovery-deadline losses do not produce this line. Renewal handling
over 2 s logs `heartbeat slow` with writer wait and total renewal time; on success it also
names the Execution. These times distinguish a long interval between expiry runs from
renewals spending time in the hub. They cannot establish why a heartbeat never arrived.

A transaction that holds the writer for more than 500 ms emits one `write slow` line after
unlock. It names a fixed operation and reports `lock_wait_ms`, `held_ms`, `begin_ms`, `body_ms`,
`commit_ms` and a boolean `error`. Begin includes getting a connection from the pool. Body
includes lease expiry and the search index flush. Commit measures the SQL `COMMIT` call alone.
Held time also includes post-commit publication and connection cleanup, so the three timings
can add up to less than `held_ms`. Time spent waiting alone triggers no line. The diagnostic
contains no identifiers, paths or error text, and it locates elapsed time without identifying
its cause.

The hub also logs a `writer summary` once a minute for each nonempty group. Both reconcile
routes share one group. Heartbeat and history sweep each have their own, and all remaining
operations share `other`. Each attempt enters one interval when the caller leaves the queue
or releases the writer. A request can make several attempts. A busy writer that has not yet
finished is absent until a later interval. Startup discards earlier counts and shutdown can
lose the last partial interval.

The summary separates callers canceled or timed out before acquisition from those that took
the writer, including failed writes. Queue exits contribute only to `abandoned_wait`. Acquired
waits over 100 and 500 ms are counted separately from holds over 500 ms. Each duration has a
total and a maximum in whole milliseconds, converted after aggregation. The hub counts a
successful commit as late only if COMMIT returned after the store context's known deadline.
Cleanup and response delivery can still miss a deadline after an on-time commit. A request
can have no server deadline, and a heartbeat can have its own budget. These counters cannot
recover the caller's deadline from the network.

Reconciles answered without the writer are not in that summary. At the same interval a
`shell read summary` line counts them, and the reason for each one that went to the writer
([ADR 058](adr/058-unchanged-shell-reconciles.md)).

Changes from the reference schema:

1. Delivery has a recipient, and a message can have several.
2. Claims survive a hub restart as recovery reservations, because an upgrade must not drop
   every claim in the system. At startup the boot epoch increases, and each active Execution
   without a `recovery_deadline` gets one, persisted, 120 s ahead. A recovering Execution's
   claims still block others, but it may do nothing until it reattaches with the same session
   and generation, which clears the deadline and grants a lease in the new epoch. A heartbeat
   from `iris mcp` or `iris watch` carries that proof if the sender retains the binding, so those
   idle sessions can reattach too. An unbound shim needs the hook's live generation file to
   reattach. Codex id-mode sub-agent and foreign-session lookups renew nothing. At the deadline,
   the recovering Execution is lost. Repeated restarts cannot extend the window, because an
   existing deadline is never moved, and an expired generation is never revived. A failed preflight
   bind, TLS key-pair load or token preparation leaves the database untouched.

   A hook is a new process for every tool call, so it keeps the last generation for its session
   in a file beside the token and sends it as that proof. Without proof, a recovering session's
   edit is refused instead of allowed: its claims still block others, and an allowed edit would
   be unclaimed. The file is protected as the token is: mode 0600 in a 0700 directory, and on
   Windows the token's owner-only DACL, which the directory passes to each file it creates. So
   anyone who can read that file can read the token, and the file proves no more than the token
   already does. That is protection from other users, not from an administrator, who can still take
   ownership of either file. Measured with a real Claude Code client before this change, a
   session's edits went through unclaimed for up to the full 120 s, and its claims were then
   lost. With a heartbeating `iris mcp` that was one edit. An `iris mcp` binds on its first tool
   call, or, outside Codex and id mode, on its heartbeat tick (D6, ADR 027), and only a bound one
   heartbeats. When a bound `iris mcp` refreshes on a tool call and `/v1/bind` answers `lost`,
   it checks the local `.ended` veto, then heartbeats with its exact remembered generation and
   retries `/v1/bind` if the heartbeat succeeds (under `session_succession`, process-bound
   hooked sessions reattach via positive-generation registration instead, while a process's
   own classified Claude Code synthetic MCP fallback uses that shim heartbeat and exact-pair
   rebind before its recovery deadline, or hands over on `end` to a live same-process
   destination; full tool-before-tick protection requires the upgraded client binary as well
   as the hub, #776). That lets an eligible Execution reattach on the
   tool call itself without waiting for the next 20 s tick.
   An unbound `iris mcp` (on a tool call or its heartbeat tick, excluding Codex id-mode sub-agents)
   may also read the hook's local generation memory for a positively identified, hook-registered
   session and send a reattach-only registration (`source: "shim"`, `generation > 0`): missing,
   malformed or mismatched memory never falls back to a generation-0 registration, and the hub
   refuses shim reattach for any Execution without `hook_seen_ms > 0` or past its 120 s deadline.
   `iris watch` heartbeats immediately on reconnect and on `reset` frames while keeping its
   periodic heartbeat and reconnect backoff, and never revives a terminal Execution. A heartbeat
   that finds its generation lost, as after a
   laptop sleeps past the lease, drops the binding while preserving the last session identity and
   hook evidence and keeps the process running: a client does
   not restart an MCP server or monitor that exits, so it showed the server as failed and the
   session went deaf. A `lost` answer does not permanently latch out later permitted rebind or
   memory-reattach attempts (for example, after a hook registers a new generation and a later hub
   restart leaves it recovering); `ended` stays terminal and is never revived. Legacy tools answer
   `lost` until the shim's tick or a call binds or reattaches to the session's current Execution.
   A Codex id-mode root without a cached binding,
   or a sub-agent lookup, answers `unbound` when its session has no single usable Execution (or
   `lost` when local generation memory is malformed or refused).
   An Execution found lost is never bound again, by
   whatever route it comes back, so no process speaks for a stale identity. `iris watch` keeps
   trying a fresh bind with backoff. If no replacement binds within the 60 s grace (D7), it
   says once that notifications stopped and says when they resume. An unreplaced loss is also
   said once if the monitor ends during the grace. Without heartbeat confirmation, the monitor
   still allows 150 s of lost answers for restart recovery. In the restart measurement, with
   and without `iris mcp`, all 16 edits stayed claimed by the same Execution. With the file
   removed, the edit was refused and nothing went through unclaimed.

   After a generation-related registration `409 lost`, a hook with remembered generation G
   retries once only if the hub reports a valid `highest_generation` of at least G. This is the
   maximum of all retained generations for the same host, client and session ID. The retry
   sends `generation:0, retry_generation:G` and the hub checks both the retained history and
   the resulting binding against G inside registration. The check covers outside-git and
   combined shell registration. If the retry is unsafe, the hook keeps G, records
   `restore_floor_refused` for doctor, and fails open without claiming or reconciling the edit.
   If reading registration proof times out waiting for the sessions directory lock, the hook
   records `sessions_lock_timeout` for doctor and fails open without using that proof.
   The proofless-edit denial during recovery still applies. An unreadable or malformed
   generation file, including a dangling symlink, also fails open before registration. An
   unreadable or malformed `.ended` marker likewise stops every ordinary, combined shell or
   SessionStart registration, including a retry that could use retained live proof, and returns
   the client's allow output. Local doctor output names the damaged file as an observation, not
   a hook failure. It also names an `.ended` marker that contributed a generation or is damaged,
   and the `.ended` path when SessionEnd could not write that marker or take the sessions lock.
   Doctor re-reads every damaged marker named by an observation from the last 24 hours and,
   independently of observation age and the rolling log, scans the sessions directories beside the
   resolved and fallback token paths. A cleaned-absolute
   fast path and `os.SameFile` on directory Stat results deduplicate lexical, symlink and case
   aliases. One read-only worker performs every directory and observation-marker I/O, with
   incremental non-recursive reads across both directories sharing a 4096-entry cap. It publishes
   progressive snapshots under a mutex. The caller waits at most one second or the earlier parent
   deadline, then renders the latest snapshot; there are no per-read deadlines. At most one scan is
   in flight per process. A concurrent call returns incomplete immediately with "previous
   end-marker scan still running", so abandoned workers and open descriptors cannot accumulate.
   Suffix matching is case-insensitive. A candidate whose name differs from its lowercase canonical
   name is graded at that canonical hook path only when Stat and `os.SameFile` prove that both paths
   resolve to the same file; a case variant of another file is ignored. Before opening an examined
   entry, the worker requires a regular file or a symlink to a regular target. Hooks only ever write
   regular files, so a directory, FIFO, socket, device or other non-regular entry is never a valid
   marker and is damaged without being opened. A dangling link or a link to a non-regular target is
   damaged too. An entry or link that disappears between enumeration and metadata collection is
   absent, matching the hook, rather than damaged. Hook and doctor use one bounded generation-file
   reader for live proof and end markers. It opens with FILE_SHARE_READ, FILE_SHARE_WRITE and
   FILE_SHARE_DELETE on Windows. Elsewhere it opens with `O_NONBLOCK`, so a FIFO, or a symlink to
   one, never waits for a writer, and it checks the open descriptor before reading: only a regular
   file is read, and a symlink to a regular file is followed. It reads at most 64 bytes and closes
   the handle before parsing. Slow filesystem I/O can still outlast the hook deadline, and then the
   hook answers with valid allow output. The shared reader and native replacement preserve long paths with
   extended-length normalization, and the `os.Rename` fallback retains Go's own normalization. A
   read that fills the bound is damaged. Otherwise the hook's read rule
   applies: a positive generation is healthy;
   malformed or unreadable content is damaged. Current damage makes
   doctor exit 1 however old or evicted its observation is. Exhausting the entry cap, the outer
   deadline, cancellation, or a directory open or iteration error other than ENOENT marks the scan
   incomplete and also makes doctor exit 1, even when no damage was found. A directory failure does
   not stop the other directory's scan. A local-only note states why, gives the number found so far
   as a lower bound, and says plainly that more may be damaged. An observation not yet re-checked is
   unknown, not repaired. A matching retained observation supplies the client; otherwise doctor
   prints a clearly labelled local-only line without one. Repaired or archived files named by an
   observation remain history and do not fail doctor. A healthy or missing sessions directory adds
   nothing. The local detail states the blocked registration, absent binding, mail
   and claims, the continuing allow behavior, and the stop, verify, repair-or-archive and restart
   steps. Paths and the incomplete reason stay only in the local report; uploads and bundles carry
   the aggregate `current_damaged_end_markers` lower bound and an `end_marker_scan_incomplete`
   boolean.

   Doctor's questions to the hub share 20 seconds, so another program that holds the hub's port and
   never answers doesn't use up the time of the other checks.

   Only `iris doctor` (plain, `--bundle`, and the offline phase of `--live`) and `iris setup` call
   `doctor.Run` and reach this scan. Bundle formatting happens after that call. The diagnostic
   upload sends only the resulting redacted report. No MCP tool runs doctor, `iris watch` only
   recommends it, and hub doctor routes store or retrieve reports without scanning the host. An
   abandoned worker is read-only: it mutates no caller result, hub state or session files, and its
   late completion cannot change the returned report.

   On Windows, the shared session-file replacement used by Antigravity state and session memory
   calls FileRenameInfoEx with REPLACE_IF_EXISTS and POSIX_SEMANTICS. An Iris reader holding the old
   file open keeps its contents while later opens see the replacement. Readers outside Iris,
   including antivirus, indexers and editors, need not grant FILE_SHARE_DELETE and can still make
   that replacement fail. On Windows versions or volumes without POSIX rename, the helper falls back
   to MoveFileEx, where any held handle can still block replacement. With succession enabled,
   evidence holds check the same deadline before each replacement attempt, including the
   MoveFileEx fallback. Optional replacements skip retry sleeps. A required SessionEnd marker
   replacement can retry within the remaining hold budget and attempt cap. The other writers
   retain the v0.1.15 acquisition budget and per-rename retries. If the SessionEnd marker write
   fails, the hook preserves live proof and returns valid output. It records
   `SessionEvidenceWriteFailed` with succession on and the legacy damaged-marker observation
   with succession off. When the marker write succeeds with succession on, vetoed generation and
   exact-record files are retired independently and any leftover file that fails removal or misses
   the hold budget records `SessionEvidenceCleanupFailed` for `iris doctor` (with its path kept
   local and stripped from stored reports and bundles). Other systems keep
   `os.Rename`. Registration inspects local evidence under the sessions lock and releases it
   before dispatch. With succession off, fresh SessionStart and PreToolUse also take the lock.
   With succession on, optional publication prepares any needed temporary files before taking the
   final admission lock. Where a missed lock costs a claim (registration evidence checks, final
   admission and MCP evidence checks), the client waits until `min(now + 500 ms, caller deadline -
   reserve)`—the reserve wins, so a 50 ms wait applies only when at least 50 ms remain above the
   reserve, with a reserve of one third of remaining time capped at 400 ms (zero without a
   deadline)—and starts a fresh 50 ms hold budget immediately at lock grant (counting `.lock`
   timestamp I/O inside the hold), capped at the caller's deadline, checking the deadline after
   the final mandatory read as well. All mandatory reads finish before any cleanup, timestamp
   refresh or optional publication. Each step runs once: if the hold runs out before mandatory
   work finishes, the client releases the lock and returns the timeout without repeating (failing
   open or vetoing as before). Only an MCP tool call, which has ten seconds, then binds again, with
   growing pauses and for up to two seconds. Each attempt keeps these limits, so no hook waits
   longer for the lock. Other succession-evidence holds (SessionEnd marker write and
   cleanup, generation writes, opted-in pruning and shim publication) keep one 50 ms deadline from
   entry across wait and hold; after a missed succession-enabled inspection with retained proof,
   the D9 `retainGeneration` fallback enforces one monotonic deadline equal to `min(now + 50 ms,
   caller deadline - reserve)` across acquisition, both reads, timestamp refresh and replacement
   (including Windows rename retries), skipping work when no time remains above the reserve.
   Hook attention and told paths carry the caller's absolute deadline across directory and
   temporary-file preparation, `.lock` acquisition (capped at `min(50 ms, remaining)`), reads,
   timestamp refresh, replacement (write and Windows rename retries capped at `min(50 ms,
   remaining)`) and deferred temporary-file removal, skipping the step once the deadline expires,
   while hook failure logging keeps D3's up-to-50 ms window after the work deadline without
   running past `deadline + 50 ms`; succession-off inspection also stops before filesystem or lock
   work once the caller's deadline passes (and an expired context never switches succession off),
   with its D9 `retainGeneration` fallback capped at `min(now + 50 ms, caller deadline)`. Wake,
   other `retainGeneration` callers and callers without a deadline keep the 50 ms acquisition-only
   budget per acquisition (Codex wake consumption can acquire twice on a match; the background
   Antigravity wake scanner passes 1 s to `Sessions.Lock` on the shared sessions directory, and
   Antigravity helper lifecycle writes use 1 s on the helper directory lock). On Windows, unchanged attention files that confirm a regular, single-link, non-reparse
   file owned by the current user with a protected owner-only DACL and the exact expected bytes
   through one handle opened without write or delete sharing are kept in place (refreshing their
   timestamp every 24 hours) instead of replaced. Lock holds are short (0.7 ms median). On Windows
   under full CPU load (one repeat of 240 operations per cell), no edit hook ran past its 1.5 s
   deadline. With 8 parallel hooks no edit went through without a claim. With 24 parallel hooks,
   18 edits went through without a claim with 50 files in the sessions directory and 2 with 850
   files, against 68 and 43 with the previous 50 ms budget. The price is latency: p95 rose to
   846 ms and 414 ms, against 189 ms and 186 ms. ADR 039 gives the full table. The deadline bounds Iris waits and retries;
   it cannot interrupt a filesystem call that has already begun or guarantee acquisition or
   completion when the host scheduler starves hooks under full CPU load.
   Evidence-read or lock-budget timeouts during binding,
   succession publication, or wake inspection surface as transient `unavailable` errors rather
   than `lost` or malformed proof. SessionEnd can leave an in-flight request with an older floor.
   A readable marker vetoes hook proof and delayed generation writes at or below its value. A refusal can
   restore proof to a missing file only above the recorded end. Generation writes keep the highest
   proof and SessionEnd clears proof at or below the generation it ended. Every ordinary,
   outside-git, combined shell and SessionStart registration carries an unexpired marker as
   `ended_through`, including when live proof above it remains usable. A hook with absent proof,
   or a SessionStart whose proof the marker vetoes, sends `generation:0`; other hooks with vetoed
   proof refuse locally. A generation-zero request also sends the marker as the inclusive
   `retry_generation`, so an older hub that ignores `ended_through` retains #417's safeguard. A
   retry carries the newest observed marker in both fields. Unlike `retry_generation`,
   `ended_through` is strict: the hub requires retained history at least at the marker and a
   resulting binding strictly above it. It refuses an active Execution at or below the marker
   before renewal, and refuses a restored lower history or a candidate at or below the marker
   before insertion. Such a refusal carries `error.details.reason:"ended_through"`. Without that
   reason, a valid `highest_generation` strictly below the sent marker identifies an older hub's
   inclusive-floor refusal. Equal or higher generations keep D9's ordinary recovery handling.
   Retained terminal history at the marker
   still lets a normal SessionStart allocate its successor. A recovering Execution still requires
   exact live proof. An ordinary hook with stale proof makes no registration request and records
   the marker path for `iris doctor`. A registration response is checked against the marker again
   before its generation is remembered. With succession enabled, split shell and grouped edit
   paths also recheck evidence under the lock after intervening work and before their dependent
   request. The hub can commit a combined reconcile before the client rejects its reply. A
   mandatory local evidence failure follows D3 and records why. After admission, an opted-in
   hook records optional publication failures and continues the ordinary claim check.
   An older hook that omits the floor cannot get the server-side protection. End-marker cleanup
   under the sessions lock first retires the files vetoed by the marker, then removes the marker.
   With succession off, cleanup checks for the exact record by filename and leaves both the
   record and marker in place when the generation file is above the marker's floor. An opted-in
   attempt keeps the highest floors it has already observed through retry and repair.

   The shim, plain watch and Antigravity wake helper check same-session bindings against
   retained process proof and live hook-file proof. They also read the local `.ended` marker
   alongside any live file. A marker recording G vetoes bindings and heartbeats for G and
   earlier generations, even after a restore. The Kimi one-shot watcher checks its pinned
   generation on binding and before and after renewal. A `whoami` call that renews its own
   binding applies the resolver's generation check before and after the heartbeat. An unbound
   shim needs a live hook generation above G for reattachment. Either file blocks the first-bind
   generation-zero fallback. A Codex id-mode lookup checks the named session's end marker, and
   checks live proof for its native session. Generation refusals based on local files report the
   path in `iris doctor`. A read of handoffs ([ADR 057](adr/057-scoped-notes.md)) makes the same
   check, for a binding that the process keeps and for one that the hub finds. A kept successor
   that no hook has seen also needs its exact record, as it does for any other call. The read takes
   no sessions lock. It reports nothing either, because what a read leaves behind must not depend
   on what it found. The next ordinary call does. For deployment order and empty-hub recovery, see the
   [ADR 006 addendum](adr/006-retention-and-restore.md#addendum-of-2026-11-22-the-restore-generation-floor).

   MCP `lost` answers give fixed, conditional recovery guidance at the shim boundary, without
   changing the hub API or granting authority. They also cover a replayed claim whose cached
   fence is no longer live, so they do not assert that every such answer proves session loss.
   Reattachment needs a successful registering hook with remembered proof, a bound shim's or
   watch's heartbeat (periodic, on a tool-call refresh, or on watch reconnect/reset), or an
   unbound shim's reattach-only `generation > 0` registration from hook generation memory,
   before the recovery deadline. `SessionStart` registers;
   prompt registration depends on the client. A shell reconcile can register, but one whose
   budget ends before registration reaches the hub does not; the ADR 018 breaker only changes
   later hooks' scope. Plain binding lookups do not reattach on their own. A shim reattachment
   from memory never falls back to a generation-0 registration. After the
   deadline or `SessionEnd`, a registering hook must obtain a new generation. On the stage-1b hub
   (with migration 029 provenance across `sessions` and `succeed`, startup refusal of reverted
   ADR 037 schemas before WAL or startup writes, classified replies across session, outside,
   bind and opt-in heartbeat responses, and compatibility guards isolating hookless
   shim-succession children without `succession_proof:true`), the hub exposes
   `POST /v1/sessions/succeed/exact` (while the removed stage-1a route `/v1/sessions/succeed`
   returns `404 not_found` before any mutation) and enforces Choice A in registration: any
   non-hook `generation: 0` attach or replacement on `/v1/sessions`, `/v1/sessions/outside`, or
   session-addressed combined shell reconcile is refused with `409 lost` and session-scoped
   `highest_generation` whenever any retained row (`active`, `lost`, or `ended`) for
   `(host_id, client, session_id)`—or, when `client_pid > 0`, `client_pid_start_ms > 0`, and
   either `single_session` holds or `session_id` is synthetic/process-derived `mcp-<pid>-<start_ms>`,
   any retained row for `(host_id, client, client_pid, client_pid_start_ms)` (indexed by
   migration 030's `execution_process_hook` partial index)—has `hook_seen_ms > 0`. Requests with a
   distinct native `session_id` and `single_session: false` check same-session history only.
   With succession off, a fresh Claude `--continue` shim can use a distinct native-looking
   session alias after its hooked session is lost or ended. An opted Claude shim with a verified
   process tuple uses the process-scoped D6 fallback, so Choice A checks the retained hook row.
   Genuine hookless D6 bootstrap and positive-generation D9 reattachment remain available.
   Eligible opted shims admit a hookless succession child only against matching local shim lineage.
   After a dropped reply, a surviving predecessor record can authorize replay. If a registering
   hook reaches the child first, its D9 retry can establish the child's exact record from that
   same predecessor and run the ordinary claim check. Once the hub has seen the hook, a shim
   can renew the child without repairing the files. Publication checks that the predecessor
   still matches under the lock and commits the exact record before writing the generation
   file. An opted Rung-3 shim or process-bound wake helper uses positive-generation
   registration with its process tuple to reattach after a restart. Un-opted clients retain the
   v0.1.15 heartbeat recovery path.

   `session_succession` defaults to off. A hook uses its profile snapshot for the invocation, and
   long-lived processes reload the setting when they use it. Before the owner sets it to
   `true` in local `client.json`, upgrade every process that writes or prunes the shared sessions
   directory, including hooks, shims and watchers, or isolate older clients in a separate
   sessions directory. Once a hookless child exists, roll back the hub with a build that
   understands its provenance or restore the pre-029 backup. Restoring the backup discards
   changes made after it. See [ADR 039](adr/039-session-succession-client-admission.md).
   The [API recovery guidance](api.md#mcp-tools-answering-lost) lists the events and the binding-mode
   limits.
3. A claim has `origin` (`explicit` or `auto`) and an optional expiry instead of a mandatory
   renewed deadline.
4. A Delivery keeps four separate facts. `attempt` guards acknowledgements: each fetch raises it,
   and an acknowledgement must name the current one. `execution_id` is the Execution processing
   it. `attention` says the recipient still needs a wake. An `Ack` row means it is settled: by the
   recipient's acknowledgement, or by a mailbox handover that found the message in both mailboxes
   (D6). In the second case nobody has acknowledged the delivery, and the row's `duplicate_of` names
   the one that stays. If the message is later handed back to that mailbox, its copy opens again. A
   new delivery needs attention, and a fetch clears it. When the Execution that fetched it is no
   longer active, the delivery is freed, needs attention again, and one `inbox_changed` event
   wakes the recipient: the mail was fetched, but nobody may have read it (gap review A10). A
   delivery also keeps `attention_seq`, the cursor of the newest `inbox_changed` event for it. A
   trigger in the database sets it as the event is inserted, so the session's attention identity
   outlives the event, which retention deletes (ADR 017). Migration `050` also keeps `acked`
   (`0` or `1`, default `0`) synchronized with `Ack` via `AFTER INSERT` and `AFTER DELETE` triggers
   (the latter covers `sessions.go` reopening a handover duplicate copy) and indexes unacked rows in
   the partial index `delivery_unacked_recipient(recipient_agent_id) WHERE acked=0` so overview and
   fleet unread counts skip historical acknowledged deliveries without changing older hubs' writes
   (`#778`).

   Deliveries are recovered like claims. A hub restart no longer frees them: a recovering
   Execution keeps what it fetched, can acknowledge it after reattaching, and wakes no one for
   mail it already read. One that is lost at its deadline frees its deliveries then, and they
   are requeued as above. An acknowledgement made before a crash still cannot settle a fetch
   made after it, because that fetch raised the attempt. An `inbox` response lost while its
   session stays alive is recovered by the fetch receipt (ADR 010): the MCP server confirms each
   fetch it received, the mail keeps needing attention until then, and a receipt that never
   comes wakes it once. A tool result the client itself drops after the receipt is not covered.

   Sender receipts (ADR 005) add `unreachable: true` for an undelivered non-human recipient with
   no active Execution, the same definition used by delivery problems. Reachable, acked and
   handled recipients omit the field. Human recipients also omit it because the console can read
   their mail without a live Execution. This is computed when asked and changes no delivery state or
   timestamp. It describes now, cannot predict a reply, and leaves mail queued for a returning
   agent. A recovering Execution remains active until its recovery deadline, as above. A copy that a
   handover settled has the state, the time and the reachability of the copy that stays, and names
   that one's recipient in `duplicate_of`, so no receipt says `acked` before a reader does. Copies
   settled before the column existed, or by an older hub after a rollback, can't be told from
   acknowledged ones.
5. **Read-only console connection outside the writer lock.** Console read operations
   (`ui_overview`, `ui_deliveries`, `ui_threads`, `ui_thread`, `ui_message_search`,
   `ui_doctor_get`, `ui_events`, `ui_receipts`, console session lookups, and account listing) run
   in `BEGIN DEFERRED` transactions on a separate `*sql.DB` pool with `PRAGMA query_only=ON`,
   without acquiring `Store.mu` and without running `expire`. Each read transaction ends and
   materializes its result before the HTTP handler writes the response body. Console reads may
   observe a WAL snapshot that is slightly stale relative to a concurrent writer commit; this is
   allowed because console reads never decide leases, fences, or authority—every state transition
   and permission mutation remains serialized on the writer connection under `Store.mu` and
   `BEGIN IMMEDIATE`, and session revocation takes effect on subsequent WAL snapshots. Close
   refuses a console read that starts after it begins, cancels reads already in `readTransact`,
   and waits until they finish before closing either pool or releasing the database lock.
6. **Bearer tokens are checked by a read of their own.** Every request reads the token's current
   row, without a cache, on two read-only connections that console reads don't use, so it waits
   neither for the writer nor for a slow console page. A check that starts after a revocation has
   committed sees it. A machine operation checks the token again inside its own transaction, so a
   revocation between the two still refuses it. `last_used_ms` and `requests` are bookkeeping: the
   first use since the hub started is written at once, later ones at most once a minute per token,
   and also before the hub lists tokens and when it stops. That write waits at most 50 ms. If it
   fails, the request goes on and the count stays in memory. A killed hub loses it. Listing and reading
   handoffs isn't counted (D18).
7. **Background WAL checkpoint outside the writer lock.** One worker runs
   `PRAGMA wal_checkpoint(PASSIVE)` on a dedicated writable connection (`PRAGMA synchronous=FULL`,
   `PRAGMA wal_autocheckpoint=0`), without acquiring `Store.mu`. Commit notifications wake the
   worker. It starts a checkpoint when the `-wal` file grows by at least 4 MiB (~1,000 pages).
   It rechecks after 1 s when a checkpoint is incomplete or fails, when the WAL size cannot be
   read, or when a commit wake sees a WAL of at least 4 MiB without starting an immediate pass.
   A commit can publish frames whose bytes were already counted during a checkpoint. Under steady
   writes, new WAL frames can leave a tail during a background pass. The worker copies most
   frames ahead of time. The writer's automatic checkpoint
   (`PRAGMA wal_autocheckpoint=4000`, about 15.7 MiB with 4 KiB pages)
   typically copies the remaining frames and makes the WAL eligible for reset. The writer's
   commit therefore still syncs the database file from time to time. With
   `PRAGMA journal_size_limit=0`, SQLite truncates the WAL when the next writer reuses it
   after a reset, and commits extend the file again as new frames are appended.
   `Store.Close` cancels the worker and waits for any in-flight checkpoint to finish before closing
   connections and releasing the database lock. What this cannot do: a `PASSIVE` checkpoint still
   writes and `fsync`s the database file on the same disk as the WAL, so disk contention can still
   slow concurrent commits; and while an open read snapshot (such as a console read or `VACUUM INTO`
   backup) pins an older WAL frame, neither `PASSIVE` nor the writer's automatic checkpoint can move
   newer frames into the database file, so the WAL continues to grow until that reader closes.

### D10. Claim semantics

Claims apply to a repository across all worktrees and branches. A claim lies in the repository
of its file: the innermost checkout that contains it, which for a submodule's file is the
submodule's, wherever the session was started (ADR 033). Branch and worktree are
context, not an exemption: two worktrees editing one file will meet at merge time, which is
exactly the collision Iris exists to prevent. A narrower policy can be added per repository.
See [ADR 037](adr/037-worktree-scoped-auto-claims.md) for an opt-in per-repository narrowing of auto claims.
The setting is `claim.auto_scope` on the repository (`repository` by default, or `worktree`). The
owner sets it with `iris admin policy --repository <id> --claim-auto-scope repository|worktree`,
which posts `POST /v1/admin/policy`. A hook payload, message body or coordination envelope cannot
select it, and a change does not rewrite claims. `iris doctor`, run in a git checkout, reports the
scope in force. For `worktree` it says that a cross-worktree automatic overlap is advisory: the
edit is allowed, and the overlap can meet in one filesystem or at rebase or merge. An advisory
does not make concurrent edits safe, resolve their contents or prove that the work is disjoint.
Explicit claims and claims with no worktree key stay repository-wide. The same directory on two
hosts gets two keys. The exemption covers every worktree in the repository, including a human's or
an unrelated agent's. A hub that omits the setting is reported as unknown. Outside git, doctor
omits the line: no scope is in force. `GET /v1/claims` and the console name each claim's display
`worktree_path`, `branch` and `host`, and `effective_scope`. That scope is `worktree` only when the
policy is `worktree`, the origin is `auto` and the worktree key is set. An empty display path is an
unknown location. The console shows the policy per repository and has no control that changes it.
A session outside any git checkout takes no claim on a file: it belongs to its host's context of
sessions outside git, which is for mail only (ADR 034). It can reserve a shared resource.

**A shared resource is a name that one session at a time can reserve**, in every project on the hub
([ADR 056](adr/056-named-resources.md)): a computer for heavy work, or a browser. The reservation is
an explicit claim in one record without a checkout, so its fence, release, wake and end with the
session are those of a claim. It always has a time limit. An unknown name is refused with the list
of the known ones, unless the caller says that it is new. Only computers of the owner and of
operators can take one. It is an agreement between agents that ask: Iris stops no command,
measures no cores, memory or disk, and can't tell whether the work still runs when the time is over.

A claim is `exact` or `prefix`, on repository-relative POSIX paths, with overlap at component
boundaries, so that `src` does not cover `src2`. Paths that do not exist yet still conflict.
Explicit claim paths refuse `*`, `?`, `[`, `]` and `:`. To cover the contents of `src`, use a
prefix claim on `src`. To reserve a route such as `app/[slug]/page.tsx` before editing, use a
prefix claim on `app`. An empty prefix, meaning the whole repository, needs an explicit flag.

**A pre-edit hook checks and claims in one step**, so protection exists without the model doing
anything, and `explicit` claims are for planned work. The step is one idempotent transaction
over every path in the tool call, including both ends of a rename. It grants all missing claims
or none. Under `repository`, paths the caller already holds are reused. Under the `worktree`
opt-in, automatic reuse also requires the same worktree key. An `explicit` claim is never
downgraded. An `auto` claim lasts 10 minutes from the last touch. A retry does not extend it.

An `auto` claim means "this session has uncommitted changes here". When a shell command takes a path
out of the session's git status, by commit, stash or restore, the reconcile releases the session's
own `auto` claim on that path in the same transaction, and wakes whoever waited for it. Where the
repository folds case, the claim covers every spelling of the name, so it stays while another
spelling is still in the status. Under the default `repository` policy this release stays path-wide
across that session's matching claims, exactly as before. Under ADR 037's `worktree` opt-in it
releases only the claim with the status checkout's worktree key; the session's automatic claim on
the same path in another worktree stays. An `explicit` claim, and every other session's claim,
stays. Committed but unmerged work is git's business, not a claim's. This happens only at the
session's next shell reconcile: a commit made outside the session, or an edit-tool claim on a path
no shell command ever saw dirty, keeps its claim until it expires.

An exact SessionEnd atomically revokes the ended Execution's claims and incoming parent-release
credentials and wakes eligible waiters.
In an opted-in repository, ADR 037 also lets a live parent revoke a consenting delegate's automatic
claims in currently opted-in owning repositories. The hub binds the release credential to the
accepted pair of Executions. At use it requires that the delegate is active and that the parent's
exact Execution and generation are still live. A new parent generation needs a new credential.
Restart recovery follows the existing Execution windows. An unobserved SessionEnd relies on lease
or recovery expiry to close the credential's authority. The check cannot observe client process
exit directly. Claim ownership and conflict rules follow the delegate. Parent release leaves
explicit claims and claims in default repositories held. The guard is a pre-commit check and
cannot observe successful commits or identify the initiating Execution. D12 shell observations
remain the trigger for releasing paths that leave git status.

Each Execution is capped at 500 live claims (`claim_limit`). Pre-edit touches (`POST /v1/claims/touch`
and `POST /v1/claims/touch/files`) and explicit claims (`POST /v1/claims`, `POST /v1/claims/files`,
and `POST /v1/claims/batch`, up to 100 entries per batch per [ADR 043](adr/043-multi-path-explicit-claims.md))
may use all 500 slots; touching or upgrading already-held paths needs no new slot. Post-shell
reconciliation stops adding new automatic claims at 400 live claims (`claim_reserve`), reserving 100
slots of headroom so ordinary file edits and explicit claims keep succeeding after a bulk shell
step, while continuing to renew already-held paths, release paths that left status, and report
foreign conflicts atomically in the same transaction. Paths skipped beyond the reserve are left
unclaimed and reported by `skipped` and allowlisted `skip_reason` (`claim_reserve`). Keeping
dependency and cache directories outside the checkout or in `.gitignore` is advice, not enforcement;
paths beyond the reserve are unclaimed until touched, explicitly claimed, or staged and checked by
`iris guard`.

`claim.ignore` lists paths that never take an auto claim and only warn: by default lockfiles such
as `go.sum`, `package-lock.json`, `pnpm-lock.yaml` and `Cargo.lock`, changelogs, and generated
output. An `explicit` claim still applies to them.

The conflict action per repository is `deny` by default, or `ask` or `warn`. Refusing before the
edit is what Iris is for, so `deny` stays the default. The refusal helps the agent coordinate.
It names the path, the holder and the claim's own expiry when set. It explains that the claim
can lapse if the holder stops renewing, and gives one concrete next step:

```
Iris: src/api.go is held by codex-host-api (auto claim).
The claim expires at 2026-11-27T14:32:00Z and may end sooner if the holder stops renewing.
Message them with the send tool, or work on something else. Do not bypass this with a shell command.
```

Policies are checked against client capabilities. Codex does not support `ask` on a pre-tool
hook, so there `ask` becomes `deny` with the instruction to ask the human. A policy is never
silently weakened to an allow.

Registration lists provide context. The touch transaction decides from live claims in every
checkout it checks, including claims omitted from registration. A large touch refusal keeps its
action and the first conflicts, and counts the rest. The limit on reply details cannot change
which paths the hub checks, claims, or records a waiter for.

### D11. Repository identity and paths

The hub assigns a repository id. Aliases point to it: normalised remote URL, root commit, and
host plus path. A known root qualifies an alias (ADR 012): a unique repository with
that remote and root can join automatically even when the remote also names older
histories. Distinct repositories with the same remote and root remain ambiguous;
registration never chooses one by row order. Local and shared-git-directory aliases
are considered together, preferring a unique exact root. A request with no root
cannot distinguish histories and requires unambiguous continuity. An unknown-root
candidate can learn a known root only when no known root contradicts it.
When historical local aliases are ambiguous, an unknown-root request may reuse
the outcome of a prior unknown-root identity resolution for that host, canonical
path, shared git directory and remote (ADR 012). Without that record, the first
such request allocates one isolated repository; it never chooses an ambiguous
historical row. A known-root resolution clears a checkout outcome pointing
elsewhere. Refreshing an active Execution does not redirect checkout continuity;
the commit guard uses the same resolution as registration but never allocates: a checkout it
cannot place is refused as `ambiguous` or `not_found` (ADR 032). A repeated registration learns
aliases only from the Execution's own worktree, and an unknown-root allocation forced by ambiguous
candidates is isolated: it learns no alias another repository holds until it learns a root. This
cannot discover an unknown rewrite, join hosts or repair existing splits.
`git@host:owner/repo.git`, `ssh://` and `https://` are one remote. That covers the normal case across machines. Spellings that depend on one machine,
such as SSH aliases, `insteadOf` rewrites and relative remotes, stay scoped to that host and
path. A match on root commit alone, which is what forks look like, and unresolved
contradictions are only suggestions for a human. Without a remote the identity is
local to the path. A session outside any git checkout has no repository identity: it belongs to its
host's context, a record marked `outside:<host>` that learns no alias and that git resolution never
finds. An active Execution keeps its record across the two kinds (ADR 034), and after a loss the
same client process registering on the outside route still returns to its repository instead of
moving to the outside context ([ADR 049](adr/049-session-place-after-a-loss.md)). Codex's own memory
folder (`memories` in `CODEX_HOME`, or else in `~/.codex`) counts as outside git. Codex makes a git
repository there itself, anew every few days, and each history would otherwise become a project. Repeated
registration learns aliases but preserves its active
Execution, mailbox and claims. A changed known root requires operator repair.

A clone of a local folder belongs to the repository that the hub knows for that folder. If the address of
`origin` is a folder on the same computer, the client sends its path as `origin_folder`, and the hub looks it
up among the paths that it knows on that host, under the rules above. Only the client can tell a folder:
`D:/src/shop` is one on Windows, and an SSH host on Linux. A folder under another name than `origin` says
nothing, because it can be a second project, from which this one took something over.

The repository learns only the clone itself: its path together with the address of its origin. So an older
client, which doesn't send the folder, finds the clone at that path, too. The repository doesn't learn the path
alone, nor the root commit. The path is often a scratch folder, where another project's checkout can be next,
and a new history can begin in a clone. For the same reason, a live session in a clone teaches its repository
nothing (ADR 032).

To keep a clone apart from the folder's repository, remove the remote that names the folder, as with
`git remote remove origin`. The next session there then starts a repository of its own, unless a merge has given
the clone's path to the project. In that case remove the path's aliases as well. It isn't enough to remove
aliases on the hub: as long as `origin` names the folder, the next session joins again.

There are limits:
- As with a checkout at a reused path, the clone can join the project that was in the folder before, while a
  root commit is unknown.
- Another checkout that comes to the clone's path later counts as the clone if it has the same address, even
  under another name than `origin`.
- The hub knows a folder only by the paths that it learned. A clone that was made through another link or from
  another such clone stays on its own, and so does one that was opened before the folder.
- If an older client is the first to open the clone, or a new worktree of it, that checkout gets a repository of
  its own. The sessions after it stay there, and so do those in worktrees of the clone that nobody has opened
  yet, until `iris admin merge` joins the two. The merge brings the path alone along, so what is there later can
  join the project, as at any other path of it.
- If the address of `origin` changes while a session is open in the clone, or if `origin` is removed, the next
  session there may not meet that one.
- The client reads only the checkout's own config file, and expects it as git writes it. In a file that a person
  has changed it can miss a remote or a comment that git sees. It doesn't follow `include` and `insteadOf`.

`iris admin unalias --repository <id> [--dry-run]` removes exact aliases a repository learned from
another checkout (ADR 032). `iris admin merge --from <id> --into <id> [--dry-run]` explicitly repairs an existing
split, using the owner token and one transaction. It preserves mail, history,
Execution identities and all alias spellings. Mailboxes stay distinct and retain
their names; colliding mailbox slots receive deterministic free slots. Live
overlapping claims between unrelated Executions, incompatible repository policies
and distinct nonempty contacts refuse the merge, and so does a host's context of sessions outside
git: `iris admin merge --outside` moves a quiet folder project, as hubs before ADR 034 made for such
sessions, into its host's context and drops the folder's aliases. The destination's identity wins;
a source-only contact transfers. Dry run reports the move without expiring leases
or changing any record. It is a snapshot, so applying checks again.

A hook places each path of an edit in the innermost checkout that contains it, and a hub that
names `file_claims` claims each file in that checkout's repository: one it resolves, or one it
allocates when nothing matches, never one it would have to choose among ambiguous candidates
(ADR 033).

Hooks work out the worktree root and remote by reading `.git` files directly, because spawning
`git` on each hook is too slow, particularly on Windows. Root discovery follows at
most 128 loose first-parent commits; packed, long or unreadable histories report
an unknown root. It cannot distinguish a history rewrite in that case. Paths are stored
repository-relative with forward slashes and a per-repository case policy. The hub compares edit
and Git paths as literal names, including `*`, `?`, `[`, `]` and colons outside a leading
Windows drive prefix. It refuses empty and absolute paths, drive prefixes, `..` components,
backslashes and NUL. Edit touches also refuse other control characters.
Older hubs can still return `bad_request` for these literal names. A rejected touch has no
stored retry result, so the same request can be checked after upgrading the hub.
For compatibility with rebased Cursor Windows payloads, the Cursor adapter treats a backslash
immediately after the payload's POSIX working directory (its `cwd`, or else the first
workspace root) as a separator. Backslashes within a POSIX
filename remain literal and the hook cannot claim those names.
Antigravity runs hooks in `.agents/`, so its adapter takes the root from `workspacePaths`.
A `.git` that discovery finds but cannot stat, read or parse is a failure of its own, never the
absence of a checkout, so its session is not taken for one outside git (ADR 034).

Clients remove userinfo from discovered Git remotes before sending them. SSH URLs keep the login
name and lose a password, and scp-style login names stay. Local paths and file URLs stay as they
are. A remote whose credentials cannot be told from its address is treated as absent. So is an
`ext::` address, which is a command that can hold a secret in any argument, and an address with
another URL inside it and an `@` after that URL's `://`. The hub applies the same
rules to incoming checkout metadata, including claim groups, so older clients can keep using
their existing checkouts. A change to these rules can make more remotes absent, but not fewer. The hub
keeps no text of a remote that it recorded as absent, so a checkout whose remote counts again can
fail to match its own record.

Startup cleans stored remote fields and repository names in the same transaction, without
changing the schema version. It removes a `remote:` alias whose own text shows that it came from a
remote that is now absent. A repository name can contain an `@` from a folder or remote path.
Startup keeps that name when the repository's own stored paths support it. The hub
updates a cached refusal only when it can match the former name to the repository it renamed
in that start. Duplicate alias spellings in one repository coalesce. An alias
shared by distinct repositories remains ambiguous under the normal resolution rules. Existing
sessions keep their repository and claims through the normal recovery path. A new session with
only ambiguous evidence follows the existing isolation rules. The deployment guide explains
rollback behaviour and cleanup limits. [Git remote credentials](deploy.md#git-remote-credentials)

### D12. Shell edits

A shell command is visible only as a string, so a pre-tool hook cannot tell what it will
touch. The hook before the command sends a `git status --porcelain -z` snapshot to the hub.
It clears the receipt slot before starting its shell budget, under the outer hook deadline.
After a successful answer, it saves a local receipt for the snapshot within the same time
limit. With a matching receipt, the hook after the command uses the same scope and asks the
hub to compare. The hub can claim changes and warn about paths claimed from another worktree.
A path that leaves the status can release an automatic claim, as after a commit, stash or
restore. In a shared worktree the hub discards these snapshots because it cannot attribute
changes there.

Without a matching receipt, the hook after the command can send a new baseline. It
claims nothing, releases nothing and gives no shell conflict warning for that command.
A failed receipt write or a failed read of an existing receipt gets a bounded `shell receipt`
entry in `hook-failures.log`. Doctor counts these beside the client's status. A post hook
without evidence of a receipt has no receipt failure to record.
An automatic claim on a committed path can then stay until its normal expiry. The hub keeps
one baseline per session, so overlapping commands can replace each other's baseline.
Git status cannot say who wrote a file while a command ran.

[ADR 058](adr/058-unchanged-shell-reconciles.md) allows a combined hook reconcile
with a host-bound credential to answer from a read snapshot when the stored full
snapshot is identical and the ordinary writer would only refresh recent timings.
It returns current attention and the time left on the existing lease. Other
requests take the writer and renew the lease as before.
At the time limit Iris kills git's whole process group on Linux and macOS, so the status that
git runs inside a submodule stops with it. A process that has left the group, or work the kernel
will not interrupt, can still run past the limit, and the hook sends the kill without waiting to
see it land. On Windows that kill reaches only the process Iris started, often git's launcher. The
hook is in a job object of its own there, and Windows ends an unfinished git, with all that it
started, when the hook ends (ADR 018).

The hub skips unusable status paths, such as a Unix filename with a backslash or a leading drive
prefix, and still records the usable subset (empty when none are usable) as the baseline so later
changes to usable files are compared and claimed. Skipped paths get no comparison or claim; the
response names them in `unchecked_paths`, and the hook records the count in `hook-observed.log`,
where `iris doctor` reads it. The hook does not repeat an entry that its log has from the last hour
with the same client, names, worktree and count. Doctor, which looks back 24 hours, counts such
entries once, so a file that stays there is one observation however many commands run. Another set
of names is another observation. The `message` the model sees does not name them, so one odd file
does not repeat the same text after every command.

Status compares each path's two-letter code, not its content. A second change to a path that
was already dirty therefore goes unseen. When `HEAD` moved across a shell command and the status
gains newly-appearing staged-only entries (`M `, `A `, `D `, `R `, `C ` with `Y == ' '`),
[ADR 054](adr/054-staged-only-shell-reconciliation.md) runs one bounded read-only
`git --no-optional-locks diff-index --cached --raw --no-renames -z <before.HeadOID>` against the
staged evidence in the receipt and reports `staged_verified` and `staged_changed` on `after`.
The hub still records the complete status map for later edits and D10 release, while ignoring newly-appearing
staged-only paths that `diff-index --cached` proved unchanged in the working tree (such as
`git reset --soft HEAD~N`). When `HEAD` did not move (`git cherry-pick -n`, `edit && git add`,
`git rm`, `git mv`), no extra git call runs. A matching receipt can still support a comparison
when the staged evidence exceeds its size limit or the hook has no `HEAD` commit ID. Such a
comparison uses the status codes alone. A submodule is a single path in its superproject. It
shows ` M` once its tracked content changes, and nothing finer. Files that are only untracked
inside a submodule are left out (`--ignore-submodules=untracked`). Scanning large submodules
for them took one measured repository from 20 ms to 5.5 s, far past the budget, and a
reconcile past its budget detects nothing at all. A status the hook took in another checkout,
such as a submodule its working directory moved into, is not attributed: the hub keeps the
Execution's baseline and takes, renews and releases nothing for it (ADR 033).

[ADR 018](adr/018-reduced-reconcile-scope.md) adds a reduced snapshot, for a worktree whose full
status does not fit its budget. Its status runs with `--ignore-submodules=dirty`, which also
hides tracked edits inside submodules, and the snapshot names the literal gitlink paths in the index
that status read. An unusable gitlink path makes the scope invalid. The hub takes a reduced
snapshot only on `POST /v1/shell/scoped`, which a hub from before it
refuses, and compares two snapshots only when their scopes are equal, the submodule paths
included. Any other baseline is replaced and nothing is attributed. In reduced scope a named
submodule path that the status does not report is unknown, not clean. Nothing is released or
renewed for it, and an automatic claim there keeps its expiry. Reduced baselines are stored
apart from the full ones, which are all that an older hub reads, and this version clears them
whenever it starts. The first reduced snapshot after a start therefore only sets a baseline.

A worktree's breaker, a file beside the session memory, suggests the scope. It trips on four
facts: a full status started with at least half the budget left, or right after its hook had listed
the index and found no submodule; it had not passed the output cap; its attempt had recorded no
completion when the reconcile deadline passed; and the hook itself had not been cancelled. A status
that passes
the 48 KiB stdout cap stops reading and records
`git status output exceeds cap` in `hook-failures.log` instead of tripping the breaker or
recording a bare `*exec.ExitError`; if the reconcile deadline passes first, that deadline takes
precedence and records `shell reconciliation passed its deadline` while still leaving the
breaker untripped. A git that has just exited while its output is still being read can trip it
falsely. The breaker then suggests reduced scope. A full status is due again a minute after the
trip, and each one that fails doubles that time, up to ten minutes. A hook after a command tries it
when its reduced reconcile has ended in time and half of the budget is left. It has put its answer
aside by then, so a try that fails costs time and no snapshot. If hooks have found a full status due
for ten minutes and none had the time to try it, the next command begins with it in place of the
reduced one, once, and that can cost a snapshot. Either recovery try starts only after its booking
is written. A full status that finishes in time returns the worktree to full scope. The waiting
note belongs to one cooldown and updates a separate file. After a command, reading and updating the
note and writing the reset can run beside the request. The hook stops waiting for them at the
shell deadline. A combined reply publishes the session proof and saves any receipt before the hook
sets aside its answer and updates the capability cache. An after hook with a receipt uses the recorded
scope even if the breaker has tripped or recovered. A timeout on a pinned full status leaves an active
cooldown in place.
A valid snapshot with a different submodule set only sets a new
baseline. A failed gitlink listing or a failed or different index read after reduced status
leaves the hook without a snapshot. With hooks running at once, the breaker's
schedule is only approximate. A hook takes
the suggestion only when its hub said in an answer that it takes reduced snapshots, nothing in its
environment points git at another repository or index, and the index exists. If the index then lists
no submodule, both statuses look at the same files, and the same hook runs the full one. The breaker
keeps the identity of that index, and until the index changes, hooks there run full scope without
listing it. A hook sends a reduced snapshot only when the index, read before the gitlink listing and
again after the status, is one generation: the same file, size, modification and change times, and
checksum at its end. Where it has none to begin with, as on FAT, the same hook runs the full status.
It never resends a failed scoped call on the plain route. `iris doctor` shows what each breaker
suggests.

`iris guard` is a cooperative pre-commit check, installed per repository on request. It first
skips the checkout where each claim was made, including a claim made in the same submodule
checkout (ADR 033 and the #570 amendment to ADR 037). The guard cannot identify who started Git.
Under `repository`, it warns and allows an ordinary commit when every remaining overlap is an
automatic claim with a known worktree key distinct from the committing checkout's key and a
known branch different from the committing branch. The hub's keys distinguish hosts. The guard
reads the branch from the committing worktree's own HEAD. It omits the hint for detached or
unknown HEAD and for an observed merge or cherry-pick, where the staged-content rule still
applies. Explicit claims, missing worktree keys and missing or equal branch names still lead to
refusal outside the same-checkout exemption. The guard uses the last branch observed in the
claim's checkout. Each hook registration, edit, explicit claim and shell status there records it on
every live automatic claim made in that checkout, whichever session holds it. An empty branch makes
it unknown. So does a plain touch, which names no checkout, until the next observation there.

This changes only the commit checkpoint. Automatic claims still coordinate mediated edits
repository-wide under D10. Two branches can still diverge on the same file and conflict at
rebase or merge. The guard cannot predict that, and an unobserved branch change can make the
decision stale. An older guard omits the hint, and an older hub ignores it. Either combination
keeps the previous `repository` decision.

Under ADR 037's `worktree` opt-in, automatic overlaps between distinct, known worktree keys stay
advisory regardless of branch. Explicit and null-key claims, and checks from a checkout without a
key, still lead to refusal outside the same-checkout exemption. A guard that understands advisories
prints them and allows the commit when no real conflict remains.
A refusal names a worktree for the claim, and its branch when known (a detached HEAD has none),
explains the possible own-session case and gives the fence to release from the holding session
before retrying. When the claim records no single checkout, the worktree named is the holding
session's, which may not be where the path was claimed. The check response always includes
`claim_auto_scope` (`repository` or `worktree`). When the only overlaps are exempt,
`message` stays empty and `advisories` names each one by path, holder, worktree,
branch, repository and fence. `advisories` is omitted when there are none. A nonempty `message`
remains a refusal. Under `worktree`, a guard that reads only `message` allows an exempt overlap
without printing it. A hub from before the field omits `claim_auto_scope`, and doctor reports
that as unknown.

### D13. Security

ADR 014's named console uses a separate typed account path in the store.
It rechecks the persisted session, authentication version, enabled role and
repository predicates in the same transaction as the object operation. Members
default to no access; strict `ro` grants read, and `rw` adds send/reply with `rw`
on the explicit origin and every immutable agent recipient, and with `--notes`
recording handoffs (D18). Operators retain
global console authority but gain no owner-token powers. Access edits revoke
sessions atomically and cannot remove the last enabled operator. The named
transport boundary refuses mixed bearer/session credentials and bearer-only
browser requests. The named path issues opaque, hashed database sessions with a
twelve-hour absolute expiry,
bound CSRF challenges, password-attempt limits and owner provisioning/recovery.
Password work runs outside the store lock; issuance and password changes recheck
the verified account snapshot inside their committing transaction. Password and
access changes revoke every session. The frontend has login, logout,
profile and password forms, and an operator access editor for roles, disabled
state and explicit repository grants.

[ADR 019](adr/019-console-activation.md) makes browser authentication named-only.
[ADR 020](adr/020-named-login-only.md) removes the account importer and scrypt
verification. Only Argon2id passwords are accepted; stored hashes are never
converted. Owner `create` on a hub with no console account and no console key
makes an operator and records `owner_provision` in one transaction. It prepares
the key only after commit, then records `activation_prepared` in a separate
transaction only after key publication succeeds, and reports the account
creation, key preparation and required restart. A key preparation failure leaves
the operator without a key for recovery through `activate` and no preparation
audit row. Key publication and its audit are not atomic: an audit failure or
process exit can leave a usable key without that row. On every other hub `create` only
makes an account; an account without a key and a key without an account do not
trigger key preparation. Migration 024 drops only the two import ledgers;
accounts, grants, sessions and historical owner audit rows remain.
Startup loads an existing independent protected console key from
`<database>.console.key` or `--console-key-file`; a missing, unreadable, malformed
or owner-token-reusing key closes the browser gate while agents, authenticated
doctor uploads and owner setup/recovery continue. An enabled operator is
also required. Explicit owner activation verifies that operator's bounded
password, rechecks its snapshot transactionally and clears console sessions
before preparing key material. Success requires a restart and issues no cookie;
an already active process refuses activation without clearing sessions. Ordinary
restarts retain absolute expiry. Password verification does not impose the
fifteen-code-point minimum used for new passwords; short Argon2id credentials
retained through earlier upgrades still verify. Machine bearers grant no
browser authority. Open the hub's URL in a browser (`http://127.0.0.1:7878/` by
default for a local hub). Restore and rollback must preserve that boundary;
see [the operational procedure](console-activation.md).
For create/reset/activate, the CLI removes exactly one final LF or CRLF as input
line framing before the password bounds; every other byte is preserved, without
general trimming or normalization. The server still verifies submitted password
bytes exactly. The owner performs setup or recovery in their own terminal and
remains present through sign-in checks; whoever deployed restarts after key
preparation. Agents prepare and rehearse; real owner activation is not delegated.
Activation clears named `ConsoleSession` rows. Restoring a database can revive
named credentials, grants and sessions. An older binary can restore earlier
browser authority and must remain behind the rollback filter.

[ADR 045](adr/045-remote-mcp-connector.md) adds a fourth principal kind, `connector`, for a
remote MCP connector in claude.ai or ChatGPT. Such a connector is a person, not an agent. Its
opaque access token resolves to a grant and the grant to the console account that approved it.
That resolution runs in the operation's own transaction on every call. An expired token, a
revoked grant, and a disabled account or one without a console role are all `unauthorized`.
The console operation matrix then applies with the account's own role and repository grants. The
grant's scopes narrow it further: `iris.read` allows `ui_overview`, `ui_agents`, `ui_agent`,
`ui_claims`, `ui_deliveries`, `ui_threads`, `ui_thread`, `ui_receipts`, `ui_votes` and
`ui_message_search`, `iris.send` adds `ui_messages` on a hub that runs with
`--connector-send`, `iris.people` adds `ui_people` and `ui_mail` with `--connector-people`,
`iris.mark_read` adds `ui_read_to_you` and (for operators) `ui_read` with `--connector-mark-read`,
`iris.operate` adds operator-only `ui_doctor_get`, `ui_revoke` and `ui_presence` (plus claim
`fence` projection in `ui_overview`, `ui_agent` and `ui_claims` when the live account is an
operator) with `--connector-operate`, `iris.access` adds operator-only `ui_accounts` and
`ui_access` (refusing self-modification over `/mcp`) with `--connector-access`
([ADR 053](adr/053-connector-console-tools.md)), `iris.handoffs.read` adds listing and reading handoffs
with `--connector-handoffs`, `iris.handoffs.update` adds recording them with
`--connector-handoff-updates` (D18), and every other operation is
`insufficient_scope`. Accepted connector state changes are bounded by per-grant one-minute write
windows (`30/min` for `iris.mark_read`, `20/min` for `iris.operate`, `10/min` for `iris.access`,
`6/min` for `iris.handoffs.update`) and record the client's frozen name, a handoff with its version and
the others in `ConsoleAction.actor_connector`. A connector never acts as
an Execution and has no machine authority: it cannot acquire claims, settle agent `Delivery` rows,
open or cast votes, or manage OAuth grants, passwords or host enrollment. Only a
signed-in console session approves or denies a request, and no bearer can. A connector token cannot
do this either. The owner registers confidential clients, and any person may approve them. With
`--connector-self-register` a signed-in person who gives their password registers clients of their
own ([ADR 050](adr/050-self-service-connector-clients.md)). Only that account sees such a client's
consent page, approves it or holds its grants, and the hub refuses the client everywhere while the
account has no console access. The store checks this in every transaction that
reads the client, and so do the admission at start and the restore check. Client secrets are 384
random bits that the hub generates. Codes, access tokens, refresh tokens and client secrets are stored only as
SHA-256 digests. Client authentication compares digests in constant time in a read snapshot,
then rechecks the credential in the token transaction. A slow hash would let callers of the
token endpoint fill the console's password work pool. The authorization endpoint stores nothing: it signs the request
with HMAC-SHA256 under a key the hub makes at start, and the consent page sends the signed value
back. A code and each refresh
token are single use. A refresh token's successor never outlives it. Refresh replaces the
access token immediately and retains its previous digest only for revocation until its
original expiry. Reusing a code or a spent refresh token revokes
the grant, and so does a retry with a refresh token whose response was lost. A refused code
exchange revokes its grant too. An expired code or refresh token is unknown, so its replay revokes
nothing. Revoking a grant deletes it with its codes and refresh tokens, so a revoked credential
is simply unknown. Lists and counts show only grants that still hold a live credential. The
startup and hourly retention sweep deletes expired credentials and grants left with none, in
short batched transactions. Every connector expiry check uses a connector clock that follows
monotonic time while the hub runs. Each connector write and cleanup batch persists it, and a
start resumes from it. A wall clock that steps back revives no credential while the hub runs.
Across a restart, a revived credential works for at most its own lifetime (ADR 045). Disabling an account, changing
its password and an owner recovery revoke its grants in the transaction that ends its sessions.
An owner console activation revokes every grant, and removing a client revokes its grants and
refuses its signed requests. Approving or denying a signed request records its nonce until it
expires, so it is decided once. A restart ends the undecided ones. Code reuse, refresh-token reuse and RFC 7009 revocation are audited as console
actions without credential material. A restored
database cannot know which grants were revoked after its backup. So the first start that consumes
a restore marker, and `mark-restored --require-host-tokens`, forget every connector grant, code,
refresh token, replaced access-token digest, decided nonce and the request signing key.
The registered clients remain. An unmarked copy keeps its grants under either host-token
policy. Restore-check reports that production exposure before the scratch rehearsal revokes
credentials. Scopes limit what the hub returns.
They cannot limit what the assistant's model does with that data afterwards.

The trust boundary is the OS user on a host. What such a user can reach depends on the kind of
credential, never on the token's name, which only serves audit and rate limits:

| Credential | Hosts | Repositories |
|---|---|---|
| The owner's, or a host token without a host (compatibility mode) | all | all |
| A host token bound to a host ([ADR 040](adr/040-host-bound-tokens.md)) | its own | all |
| A host token of an operator's account ([ADR 051](adr/051-account-scoped-host-tokens.md)) | its own | all |
| A host token of a member's account (ADR 051) | its own | those that the account may use in the console, checked on each call |

Any process running as that OS user, including a hook
from a repository the user trusted, can read the bearer token and act as any Execution within
those limits. Agents under one user
are not isolated from each other, and Iris does not claim otherwise. Registration `source`,
session and process identities, and succession proof fields (`prior_generation`, `prior_execution_id`)
are self-declared evidence inside this shared bearer boundary: they prevent accidental races and stale
clients, not an adversarial bearer holder. Inside that boundary Iris relies on leases, delimited bodies
and text-free wake frames.

- **Credentials.** The token is in a user-only file: mode 0600, and an owner-only DACL on Windows.
  Never in hook environments.
- **Owner token.** The hub's own token file is the owner credential. Only it may create, list or
  revoke host tokens, merge repositories, or remove records with `iris admin forget`;
  a host token gets `forbidden`.
  Otherwise a host could mint itself more tokens or lock other hosts out. With
  `--host-self-register`, a person signed in to the console can also add and remove computers of their
  own ([ADR 051](adr/051-account-scoped-host-tokens.md)).
- **Network.** Bind to loopback by default, and see D1 for remote hubs. Check `Host` on every
  route. Validate a supplied `Origin` against the request's origin on console and machine
  routes. OAuth discovery, authorization, token and revocation skip that check while
  `--connectors` is on. Token and revocation require client credentials and refuse console
  cookies. Authorization signs a request that a signed-in person approves in the same-origin
  console. The canonical `POST /mcp` route accepts an absent `Origin` and validates a supplied
  one against the public origin, `https://claude.ai`, `https://chatgpt.com` and
  `https://gemini.google.com`. A non-browser
  client can omit or forge it. MCP requires a connector bearer and refuses console cookies. The web
  UI signs in with a named password and uses an `HttpOnly`, `SameSite=Strict`
  opaque session cookie, also `Secure` for HTTPS. Plain HTTP named authentication
  requires literal loopback; a public origin requires the trusted loopback TLS
  proxy configuration in ADR 002.
- **Repository-supplied configuration.** Project-level hooks and MCP servers are code. `iris
  integrate` writes user-level files only and never grants trust on a user's behalf. `iris doctor`
  reports trust state instead.
- **Prompt injection.** Bodies of up to 16 KiB are data, marked by sender and delimited wherever
  they reach a model. The two MCP surfaces wrap text differently:
  - **Remote MCP connector.** Each successful tool result leads with a top-level `notice` and
    places all externally supplied text inside `untrusted_data`, including account display text,
    repository and agent names, clients, senders, holders, participants, branches, worktrees,
    paths, subjects, bodies, snippets and per-host uploaded `doctor` report maps (wrapped
    wholesale in `hosts[i].untrusted_data` so host-chosen keys cannot collide with hub field
    names). Search hits and thread titles carry their message's
    sender attribution. Generated addressing IDs and structural fields stay outside the envelope.
    Argument and operation refusals return only error text, without a `notice` or `untrusted_data`.
  - **Local stdio MCP server (`iris mcp`).** `inbox`, `read`, `history` and `thread` put message
    subjects, bodies and person sender labels inside `untrusted_data`, while keeping `sender`,
    copied person labels and `from_repository` as plain fields. `inbox` and `read` lead with the
    top-level mail `notice`. That notice covers `untrusted_data.subject`, `untrusted_data.body` and
    `sender_display_name`; it does not name `from_repository` or `sender`. `history` and `thread`
    place a `notice` inside each item's `untrusted_data`. `peers`, `claims` and `claim` conflict
    errors return names, clients, holders, repositories, hosts, branches, worktrees and paths as
    plain fields under a leading top-level `notice`, so existing agents and scripts can read them
    where they are.
  - **Notes, on both.** The store already puts names, texts, sources and author names inside
    `untrusted_data`, and both surfaces add a `notice` (D18).
  Neither `untrusted_data` nor any `notice` controls how a model treats the data. They are advice
  to the model, not enforcement. Wake frames carry no text.
- **Denial of service.** Limits on claims per Execution, leases on everything, and a web UI that
  can revoke any claim. OAuth and unauthenticated MCP requests share a separate quota.
  MCP checks bearer shape and its index of committed digests before admitting a read-only
  snapshot. Candidates wait up to 200 ms for a lookup slot. Authenticated requests use their
  grant's quota, and each grant admits two concurrent tool calls. SQL selects the thread page
  before loading bodies and recipients. Capped Fleet and thread summary lists indicate omitted
  entries. MCP caps encoded tool text at 1,984 KiB and the whole response at 4 MiB.

### D14. Install experience

```
brew install mateusz-klatt/tap/iris     # or winget, scoop, apt, dnf
iris setup
```

`iris setup` detects clients and shows one screen: the hub URL, with a non-local hub entered here,
and the exact files it will write. It asks once, then installs the user service (launchd,
`systemd --user` or HKCU Run), gets this computer a token from a new local hub
([ADR 040](adr/040-host-bound-tokens.md#local-hub-setup)), integrates the clients, waits up to 15 seconds
for a restarted local hub to answer, and runs `iris doctor`. It ends with
the steps only a human can do, such as Codex's `/hooks` review, and reports `Iris inactive on
<client>` for each one left undone, so that a green finish is never false. `iris integrate
<client>` and `iris integrate --remove` do the parts separately; `iris integrate` also ends with
the client's step that only a human can do.
`iris setup --enroll` adds the computer to a hub that already runs
([ADR 051](adr/051-account-scoped-host-tokens.md)). It asks for a code from the console, saves the
host ID and the token that the hub answers, and installs no service. The console's Account page makes
the code, and lists and removes the person's computers.
Running `iris service install` (or local `iris setup`) over a running managed service replaces the
service definition and restarts the hub with the new binary and flags, causing a short
interruption. On Linux, `install` refuses a unit file without Iris's marker before changing or
stopping anything; otherwise it writes the unit and runs `daemon-reload`, `enable` and `restart`.
It also refuses a control character in any argument and a quote or backslash in the path of the
binary, because systemd can't start such a unit.
On macOS, `install` refuses a plist without Iris's marker before changing anything; otherwise it
writes the plist and runs `bootout` and `bootstrap`.
On Windows the `Iris` value under
`HKCU\Software\Microsoft\Windows\CurrentVersion\Run` runs the stable binary with
`service start`. The first real non-elevated Windows 11 setup measured access denied for
Task Scheduler's ONLOGON registration: it requires elevation. Installation reads and writes the Run
value first so a registry failure never stops a running hub, stops the managed hub identified by
the PID and creation time beside the database, refuses with instructions to stop any other hub
still answering on the listen address (restoring the previous Run value and starting no second
process), starts the new hub (restoring the previous Run value if spawning fails) and waits for
readiness. Because Windows identifies the managed hub from the PID file beside the target
database, changing `--db` to another path or file name cannot stop a hub started for the previous
database: if the listen address is unchanged, the probe refuses until that hub is stopped; if both
database and listen address change, the old process keeps running until stopped separately, and
install prints the command that stops it.
`service start` detaches `iris serve` without a console, logging beside the
database; `service stop` checks the pid file's process creation time before termination.
`iris service start` is a no-op if the hub is already running on every OS, and the database OS lock
still guards against two hubs.
The Run value starts at logon; it does not supervise or restart a crashed hub.
`iris service status` exits as `systemctl status` and LSB do, on every OS, so that scripts can rely
on it: 0 when the hub runs, 3 when it is installed but not running, 4 when it is not installed,
and 1 when the state cannot be read. A listen address has a hostname, an IPv4 address, a
bracketed IPv4 or IPv6 address, or an empty host for a wildcard bind. Hostname labels can contain ASCII
letters, digits, underscores and hyphens, so container service names such as `iris_hub` work.
An optional IPv6 zone can also contain dots. The port is decimal from 0 to 65535, with 0 or
an empty port requesting an ephemeral port, or a service name of ASCII letters in either case, digits and
hyphens with at least one letter. `iris serve`, local `iris setup`, and `iris service install`
and `start` refuse invalid addresses with fixed text. The Windows readiness probe also requires
an address that passes this check, has a nonempty host and a non-zero decimal port. Older Run
commands, plists and units can still hold an invalid address with credentials. Status shows a
fixed registration line on Windows and the `systemctl is-active` result on Linux. On macOS it
reads only the `key = value` lines at the top of the `launchctl print` block, up to the first
nested block. Later lines may come from a legacy multiline argument, which can close the
arguments block and imitate fields, so they are not used, even where launchd prints pid, runs
and the last exit code there. A key that appears twice is omitted. The running check uses that
state, and the summary renders a recognized state, or the fixed `state = other`, and parsed
integers for pid, runs and last exit code when they appear in those lines. Reinstalling
replaces saved service definitions. The operating system's own tools can still show their contents
until then.

Writes are idempotent, backed up and validated before saving, which matters because Kimi drops
its entire hooks section over one bad key (measured).

`iris integrate --remove` edits each file as it is now and takes out only what Iris wrote, so a
change made after install survives. A file Iris created goes if nothing else is in it. The backup
is used only to return the original bytes when nothing but Iris differs, and never if it holds Iris
entries of its own, because that would reinstall an older integration. Removal cannot keep the
formatting of a JSON file changed after install: keys come back sorted and indented by Iris's
writer, as they do on install. A file that no longer parses is refused and stays in the manifest
for a retry. A plugin skill somebody edited no longer matches its template, so it stays. A Copilot
extension file that no longer matches its digest stays too, emptied included; when the manifest
records it, the command fails until it is moved aside.

Clients that cannot be fully automated are reported truthfully. Codex needs its hooks reviewed
once in `/hooks`; project hooks need trust on Cursor, Copilot and Grok. Kimi has no project
hooks at all. Monitors require the Claude plugin, so `iris integrate claude` installs one,
generated from files embedded in the binary.

Codex records a review in its own `config.toml`, as one `[hooks.state."<hooks.json>:<event>:<group>:<hook>"]`
table with a `trusted_hash` per hook (measured on 0.167.0). Doctor reports Codex as ok only when
every Iris hook has such a table, keyed by the `hooks.json` path Codex builds from `HOME` or
`CODEX_HOME` and by Iris's position in each event. Otherwise it asks for the review, as before.
It does not check the hash, which could not be reproduced, and a table left by an earlier hook at
the same position would also pass. So the ok row says "hash not verified" and names
`iris doctor --live --client codex` as the proof that the hooks run. Iris never writes those
tables, because they are Codex's. Doctor also reports an Iris MCP table written before
`env_vars` and `default_tools_approval_mode` existed, and gives `iris integrate codex` as the fix.

For Codex, fresh integration and bare MCP arguments enable idle wake. An explicit
`--wake=false` argument survives setup and reintegration; `iris integrate codex --no-wake`
records it. An old omitted flag cannot preserve an old off preference, because earlier Iris
wrote identical arguments for default off and explicit off. This migration and the native
idle requirement are defined in [ADR 023](adr/023-default-codex-wake-after-idle-check.md).

Bridges such as claude-delegator and proxenos are expected to set `IRIS_EPHEMERAL=1` in the
client environment for throwaway checkouts. Only the exact value `1` opts in. An unset variable
and all other values retain the usual checkout discovery and hub requests. The hook and MCP
fallback both skip discovery with the opt-in and use the per-host `outside git on <host>` context.
The hook leaves tool edits and shell changes unclaimed. This is advisory coordination. It cannot
move an active Execution or prevent other tools from registering a checkout.

The stdio MCP process needs the variable in its own environment. Existing Codex, Cursor and
Copilot installations need `iris integrate <client>` again before starting a new session.

- Codex forwards the variable through `env_vars`.
- Cursor forwards `${env:IRIS_EPHEMERAL}` in its MCP `env` map.
  [Cursor MCP configuration](https://cursor.com/docs/mcp#config-interpolation)
- Copilot forwards `${IRIS_EPHEMERAL:-0}` in its MCP `env` map, defaulting to `0` when the variable
  is absent or empty. [Copilot CLI MCP configuration](https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-command-reference#local-server-configuration-fields)
- Claude Code and Antigravity use their inherited environment.
  [Claude Code measurements](research/clients/claude-code.md),
  [Antigravity measurements](research/clients/antigravity.md)
- Grok 1.0.x uses its inherited environment ([Grok measurements](research/clients/grok.md)).
  Unified Grok Build 2.0.13 launches stdio MCP servers from its per-session daemon with a
  scrubbed environment (no `GROK_SESSION_ID` and no `IRIS_*`), while hooks still receive the
  full environment ([ADR 042](adr/042-unified-grok-build-cursor-cli.md)). `iris mcp` accepts
  `--hub-url <url>` and `--token-file <path>`, which override `IRIS_HUB_URL`, `IRIS_TOKEN_FILE`
  and `client.json` in that precedence order (`flag (--hub-url)`). Those flags apply only to
  that MCP process; hooks and `iris watch` still read the environment or `client.json`.
- Kimi uses the inherited environment for local stdio servers, including the Iris integration.
  [Kimi stdio implementation](https://github.com/MoonshotAI/kimi-code/blob/main/packages/agent-core-v2/src/mcpCore/client-stdio.ts)

Codex's `[mcp_servers.iris]` table carries two more keys, both measured on Codex 0.167.0 and both
removed with the table:

- `env_vars = ["IRIS_HUB_URL", "IRIS_TOKEN_FILE", "IRIS_EXECUTION", "IRIS_EPHEMERAL", "CODEX_HOME"]`.
  Codex passes the full environment to hooks and a filtered one to MCP servers. Without this list
  an `IRIS_HUB_URL` override sent the session's claims to one hub and its messages and `whoami` to another.
- `default_tools_approval_mode = "approve"`. This approves the Iris server's tools without asking,
  and applies to no other server. Without it Codex asks before every Iris call, and with
  `approval_policy = "never"` it refuses them all. Iris tools act only on the hub, never on local
  files or a shell. The `writes` mode would ask only for tools not marked read-only, but Iris's
  tools carry no annotations, so `writes` refused even `whoami`.

Antigravity gets one rule for the same reason. In print mode agy 1.5.3 denies every tool that
needs a permission and stops with no output, so every Iris call from a headless session was
refused (measured). `iris integrate antigravity` adds `"mcp(iris/*)"` to `permissions.allow` in
the user's `~/.gemini/antigravity-cli/settings.json`, and `--remove` takes out exactly that entry.
The rule covers the Iris server alone. agy reads it only from the user settings, not from a
workspace `.gemini/settings.json` (measured), so a per-repository rule is not possible.
`mcp(iris/whoami)`, `mcp(iris/*)` and `mcp(*)` matched; `mcp(iris)` and `mcp(iris:whoami)` did not.
`iris integrate antigravity` (including `--wake`) adds no `command(...)` allow rule, because
Antigravity's `command(...)` matcher allows argument extension and `env` prefixes outside the
sandbox ([ADR 028](adr/028-antigravity-idle-wake.md)).

`iris doctor` runs offline by default: hub reachable, token valid, client version, configuration
present and complete, trust state, unknown tools seen, last hook received, and a synthetic canary
through the configured hook command. Complete means equal to what `iris integrate` would write,
rendered in a dry run that writes nothing (gap review C3). JSON is compared by value, and the
user's own handlers are kept by that render, so neither counts as a difference. The canary must also
come back with doctor's nonce, which `iris hook` writes to stderr only for the canary session, so a
command that answers without running Iris does not pass. Every installed command form carries that
stderr; a test builds iris and checks all of them on each operating system in CI. `iris doctor --live` runs the real client, on its cheapest model where
that model edits through the client's file editing tool. Codex uses `gpt-6.1-terra`, which used
`apply_patch` in 8 of 8 runs. `gpt-6-luna` wrote the scratch file through Code Mode's `js` tool
in every measured run, and no pre-edit hook sees that, so the check would fail for a reason
unrelated to Iris. `--model` beside `--client` names another model for that client, for an
installation that allows only certain ones. A live run is
billable, so it is opt-in: it names each client, binary and model first and asks, unless `--yes`
is given. Without `--client`, a client that still needs a person, such as Codex before its
hooks are reviewed in `/hooks`, is skipped with that reason: no trust is bypassed, and a run whose hook cannot fire
spends money to prove nothing. Doctor keeps current readiness separate from historical grades.
It checks the human step even when the canary fails: that failure stays visible, but does not
establish that the step is complete or permit a default live run of an unreviewed client.
Ready clients reported `silent` or `slow` still run: a silent grade may come from an old failure
in the log, and a slow grade means hooks ran but shell reconciliation often exceeded its budget.
Those histories never make a client ready when it needs a person or is not configured.

To detect a Cursor replacement, doctor runs only `<binary> --version` on the resolved
`cursor-agent` or `agent`. It cannot rule out the binary updating itself or making network
calls when started. The macOS capture from 2026-12-01 printed
`grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]`
([#512](https://github.com/mateusz-klatt/iris/issues/512)). A line starting with `grok `
or containing `[unified]` produces a "Cursor CLI replaced by Grok Build (unified)"
warning with the observed line and path. In offline mode, the finding is advisory.
Its `needs_human` grade alone leaves plain `iris doctor` at exit code 0.

The live check skips a known replacement and never falls back to a versioned Cursor
installation. Before scratch setup, it rechecks the selected path with the bounded
`commandVersion` probe. A timeout or probe failure makes the live check report
failed, with the detail "cursor-agent was not run live", and stop before `mcp enable`
or the headless run. The path can still be repointed between the recheck and either
invocation. A future banner without either marker would evade detection. The probe
cannot establish hook payload shape or client identity (#512 parts 2 and 3).

Every client runs on a named model, never its default, which can be expensive. Cursor gets
`--trust`, which trusts only
the scratch repository doctor created. Without it, a headless `cursor-agent` prints "Workspace
Trust Required" and exits 0 having run nothing. That is trust in a temporary directory Iris made,
not a bypass of trust in the user's own workspaces. Trust of that directory does not approve an
MCP call. Measured on macOS with cursor-agent 2026.11.22 in `-p` print mode, a call without
approval is rejected, and `--approve-mcps` alone is still rejected for each call. Doctor therefore
writes `<scratch repository>/.cursor/cli.json` before cursor-agent starts, and only inside that
scratch repository. The allow list is exactly `Mcp(<name>:whoami)` for the scratch server.
The deny list is the user's `permissions.deny` from `cli-config.json`. Measured on
cursor-agent 2026.11.22, a project permissions array replaces the global one, so an empty
project deny would drop global denials.
The user's other allows are not copied. The project file's schema is only `permissions`; a
`sandbox` key there is rejected and the process exits (measured), so sandbox and network
settings cannot be stored in that file.
Doctor names the server `iris-doctor-<24 hex digits>`, using the random part of the scratch
origin, and asks for that server's `whoami` by name. A generic request for Iris's `whoami`
can select the user's global `iris` server or Iris Cursor plugin. In the native Windows
measurement, the project `iris` server had a valid approval and listed 13 tools, but the
model chose `plugin-iris-iris` and Cursor denied the call. The live check compares the reply
with the scratch repository's ID. It cannot independently identify the server from Cursor's
plain-text reply. The offline check compares the user's files with what
`iris integrate cursor` would write and reports drift. When `.cursor/cli.json` already
exists in the scratch repository, doctor does not run cursor-agent
and leaves the file unchanged. The file is removed with the scratch repository. Output is per
client binary, not per vendor, because the Cursor IDE and `cursor-agent` differ.

The same cursor-agent does not pass its process environment to a stdio MCP server. Measured
by starting a server whose entry has no `env` block: the child received `HOME`, `LOGNAME`,
`PATH`, `PWD`, `SHELL`, `SHLVL`, `TERM`, `TMPDIR`, `USER` and `NODE_DISABLE_COMPILE_CACHE`,
and neither `IRIS_HUB_URL` nor `IRIS_TOKEN_FILE`, although the parent had set both.
`iris mcp` then loads `client.json` beside the default token and talks to the configured hub.
`whoami` returns that hub's repository id, so the MCP row stays "no" even though the tool
ran, and the scratch origin is recorded on the configured hub. Hooks still see the scratch
hub, because cursor-agent does pass the environment to them. Doctor cannot make a stdio
server inherit that environment, and it does not edit `~/.cursor/mcp.json`.

Doctor writes the project `.cursor/mcp.json` inside the scratch repository. Its named
server runs this Iris binary with args `mcp --client cursor` and an `env` block supplying
`IRIS_HUB_URL` and `IRIS_TOKEN_FILE` for the scratch hub. The server stays unloaded until
`cursor-agent mcp enable <name>`. Doctor runs that command and the agent with
`CURSOR_DATA_DIR` set to `<scratch repository>/.cursor-data` and
`CURSOR_CONFIG_DIR` set to `<scratch>/cursor-config`. That config directory is a sibling
of the scratch repository, so it is not the project's `.cursor`. `CURSOR_DATA_DIR` does
not move `hooks.json`, `cli-config.json`, or the global `mcp.json`. Measured in
cursor-agent 2026.11.22, `cli-config.json` is `<config dir>/cli-config.json`, and the
config directory is `CURSOR_CONFIG_DIR`, else `$XDG_CONFIG_HOME/cursor`, else `~/.cursor`.
An empty scratch config directory makes that binary write its defaults, including sandbox
mode `disabled`, network access `user_config_with_defaults` and an empty deny list, which
drops a user's stricter sandbox, network and deny settings. Doctor reads the user's
`cli-config.json` once through `os.Root`, from a regular file up to 1 MiB, and creates the
scratch `cli-config.json` with `os.Root`, `O_EXCL` and mode 0600. Both scratch files use the
same `permissions.deny` snapshot. The scratch global file also keeps `sandbox` (`mode`,
`networkAccess`, `networkAllowlist`, `readBoundary`) and `network.useHttp1ForAgent`. Its
allow list is empty. The project file allows only `Mcp(<name>:whoami)` and Cursor applies its
default `allowlist` approval mode. The copy omits auth, model, editor settings, approval
mode and grants, including the legacy `webFetchDomainAllowlist`. A linked, non-regular or
oversized config stops the run, as do unsupported permission, sandbox or network settings.
Cursor reads the user `~/.cursor/sandbox.json` independently of `CURSOR_CONFIG_DIR`. The
fresh scratch repository cannot test policy specific to the invoking project, and Doctor
cannot verify team-admin policy.
In a macOS `cursor-agent status` check with both variables set, `cli-config.json` was
created in the scratch config directory and the command stayed authenticated. On macOS
the default credential store is the keychain, domain `cursor`.
`AGENT_CLI_CREDENTIAL_STORE=file` reads `~/.cursor/auth.json`. Doctor does not set that
variable and cannot move the keychain.

The Windows live run described below left `cli-config.json`, `mcp.json`, and `hooks.json`
under `~/.cursor` untouched. Cursor still refreshed its own caches there, including
`plugins/marketplaces/.comms-plugin-blocks.v1.json`, `skills-cursor/.sync-manifest.json`,
and `skills-cursor/*/SKILL.md`.

Cursor loads the user MCP file from `~/.cursor/mcp.json` and loads installed plugins.
Neither directory override moves those settings. The unique project key leaves the global
`iris` entry and any Iris plugin intact. Global servers and plugins can still run and contact
the configured hub. Measured with a global-only `iris` entry, `mcp enable iris` exits 0
without writing an approval under `CURSOR_DATA_DIR`. For the project entry the file is
`<CURSOR_DATA_DIR>/projects/<slug>/mcp-approvals.json`. The slug is the physical project
path from `EvalSymlinks` of the scratch repository. Each run of characters other than
ASCII letters and digits becomes one hyphen, and hyphens at either end are removed.
Each id is the server name followed by a hyphen and the first 16 hex characters of
SHA-256 over the `JSON.stringify` form of `{path, server}`. This run's `server` contains
`command`, `args` (`mcp`, `--client`,
`cursor`) and `env` (`IRIS_HUB_URL`, `IRIS_TOKEN_FILE`). Doctor requires that id in the
approval file for that project. The read is rooted at the scratch repository via `os.Root`.
Doctor checks the data directory and both project path components are directories without
following a symlink. The opened file must be the same regular file that doctor first
checked, and doctor accepts up to 64 KiB, with one extra byte to detect larger files. On
Unix the open is nonblocking so replacing the approval file with a FIFO cannot stall
the check. The check verifies only this project server's approval.

The enable command is `mcp enable <name>`, with no `--approve-mcps` and no `--force`.
`LivePlans` resolves the binary with `LookPath` (`cursor-agent`, then `agent`) and both
subprocesses pass that path to `os/exec`. In the native Windows amd64 measurement on
2026-11-30 (Iris `c431a2d`, CGO disabled, cursor-agent 2026.11.22), Go 1.27.4 ran the
`cursor-agent.cmd` launcher for both `cursor-agent mcp enable iris` and the agent
invocation.

In two macOS live runs with cursor-agent 2026.11.22, Cursor approved and loaded the
project-only name alongside the global `iris` server and the Iris plugin. The reply matched
the scratch repository ID and all four checks passed in both runs. The top-level JSON files
under `~/.cursor` had the same contents before and after each run.

On native Windows on 2026-11-30, with Iris `ed17d23`, cursor-agent 2026.11.22 and `SHELL`
unset, the hook, claim and edit checks passed, and doctor found the scratch approval file.
The agent retried the `iris-doctor-<hex>` server's `whoami` call until doctor's timeout. A
manual probe on the same host found the cause: `cursor-agent mcp enable` and `mcp list-tools`
see the project server, but a `-p` run fails with "MCP server does not exist" (or "namespace
not found" for a wildcard allow). Cursor's Windows print-mode runtime does not load the
project `.cursor/mcp.json`, and no permission form changes that. The Windows Cursor MCP check
is therefore a measured Cursor limitation: in that measurement the hook, claim and edit
checks passed, and the MCP check still fails the run, so `doctor --live` reports Cursor as
failed on Windows until Cursor loads project servers in print mode.
[#501](https://github.com/mateusz-klatt/iris/issues/501)
When cursor-agent runs under Bash on Windows (`SHELL` pointing at bash, or a Git Bash parent
process), Cursor's own bootstrap fails before any hook runs; Iris cannot fix that, and the
live check cannot pass there. [#497](https://github.com/mateusz-klatt/iris/issues/497)

`.cursor`, `.cursor-data`, `cli.json` and `mcp.json` are created through `os.Root`, so a
symlink is not followed, including one whose target stays inside the root. Each file is
opened with `O_EXCL` and mode 0600. An existing file is not opened, so it cannot be
truncated. On Windows the directories receive the owner-only DACL from the token helper
before anything is created in them: mode 0700 does not mean owner-only there. On Unix that
helper does nothing and the mode bits are the protection. The scratch directory that holds
the hub token and database gets that same protection before either file is created: the
DACL on Windows, and the mode 0700 from `MkdirTemp` on Unix, where the helper does nothing.
If removing the directory fails, the result says so and is not ok: the token may still be
on disk.

On Windows, doctor assigns each live client and Cursor's `mcp enable` command to a separate
Job Object while the launcher is suspended. Doctor terminates the job on timeout or completion,
waits up to one second for its active process count to reach zero, then closes it. The job's
kill-on-close limit also applies if doctor exits after assignment. If doctor is killed before
assignment, the launcher can remain suspended. The job stops its members, including descendants
that inherit membership. It cannot stop processes started outside the job, for example by an
already running service, or guarantee that scratch files are immediately removable.
On Unix, cancellation while waiting for the launcher kills its process group. A process that
leaves the group is outside its reach. The one-second `WaitDelay` bounds the wait for an
inherited output pipe after cancellation or launcher exit.

On native Windows, Cursor Agent 2026.11.22 can select Git Bash and then give it a PowerShell
bootstrap. Bash fails before Iris starts. A direct launch from a Git Bash process tree still
failed after clearing `SHELL`, `MSYSTEM`, and `EXEPATH`. Iris controls only its own Cursor child
in `iris doctor --live`. The native `iris.exe` is the parent and omits those three variables
from its child's environment. Cursor used PowerShell in that measured launch. Iris cannot
control how users launch Cursor Agent or which executor Cursor selects. Offline doctor sees
only its own environment and cannot establish another process's executor.
[Windows Cursor hook measurements](research/clients/cursor-windows-hooks-2026-11-30.md)

The offline grades remain visible with `--live`, but its exit status reflects the selected
live runs and the configured hub, token and current end-marker health. It exits 0 only when at
least one client runs, every live result passes, the hub and token are usable, and the host scan
found neither current damage nor an incomplete result. A failed live result, no eligible client,
a declined run, current damage or an incomplete scan exits 1. Other clients' offline grades do not
fail a live run. Plain `iris doctor` still exits 1 when the hub or token is unusable or any client
is `silent` or `slow`.

Each live run happens in a scratch repository under the temporary directory, with no commit and
an origin of `https://example.invalid/iris-doctor-live/<random>.git`, never in one of the user's
repositories. The client talks to a hub that doctor starts in-process on loopback with its own
database and token, through `IRIS_HUB_URL` and `IRIS_TOKEN_FILE`, which take precedence over any
`client.json`. Both are deleted afterwards. A removal failure is part of the result, as above.
A client that passes its environment to its hook and its MCP server leaves no records on the
configured hub, and nothing needs `forget`. Codex
filters its MCP servers' environment, so its integration names these variables in `env_vars`.
Cursor's stdio server does not keep the process environment, as measured above. Without the
project `env` block, `iris mcp` uses `client.json` and the scratch origin is recorded on the
configured hub; the owner removes that repository with `iris admin forget`. The project file
supplies the two variables, so the server for that run uses the scratch hub.
An integration written before that keeps its MCP server on the configured hub until
`iris integrate codex` runs again (measured on macOS). The prompt asks the model to call `whoami` and to rewrite one file. The run reports
four facts: the hook registered the scratch session, the pre-edit hook was granted the claim,
the reply carries the scratch repository's id, which `whoami` returns and the hook's session context does not (the execution id is in that context, so echoing it would prove nothing), and the file holds the requested
line. Doctor drops any inherited `IRIS_EPHEMERAL` from the client's environment. Outside-git
registration would omit the scratch checkout's identity and leave the edit unclaimed, defeating
those checks. The scratch repository record belongs to the temporary hub.

Only sessions that the named client's own hook registered count, because Grok also loads
other clients' hooks (D5). If the scratch hub sees nothing from that hook, either the client
stopped before running it, which Cursor does with exit 0 in an untrusted workspace, or a client
that hides its environment from its hook reached the configured hub instead. Doctor then prints
the client's output and the marker origin, so the hub's owner can find that repository and
remove it with `iris admin forget`. Naming a client with `--client` selects only that client
and allows a `needs_human` client to run. The plan names the original readiness step doctor
could not confirm, even when the displayed grade is `silent` or `slow`; a missing hook repeats
that warning. Doctor does not claim the step was verified, and the override grants no trust.
An unconfigured client or a readiness result reporting a missing binary remains excluded,
including with `--client`.
Codex runs with `sandbox_mode="workspace-write"`, `approval_policy="never"` and the Iris tools approved for that
run only, never with full access. Codex records each directory it runs in as trusted, in
`config.toml`. Doctor removes that scratch table afterwards, but only if removing it gives back
the file's bytes from before the run. A file that changed in any other way meanwhile is left
alone, and the report says so. The run is limited per
client, three minutes by default.

### D15. Distribution

Names: the product and binary are `iris`. The bare package name is taken in Homebrew Cask,
Scoop Extras, AUR and npm, so commands always use a namespace: `mateusz-klatt/tap/iris`,
`MateuszKlatt.Iris`, and a dedicated Scoop bucket. `irisd` is free everywhere and stays in
reserve for any channel that needs a bare name.

| Stage | Contents | Needs |
|---|---|---|
| 0 | CI on three OSes, GoReleaser snapshots | Now, in a private repository |
| 1 | Releases, checksums, cosign keyless, SBOM, Homebrew tap, Scoop bucket, GHCR | Public release assets |
| 2 | winget, signed apt and dnf through Cloudsmith OSS, GitHub attestations | Public release URLs; a public repository for attestations |
| 3 | Apple notarization, Windows signing | $99 a year; SignPath Foundation, or Certum Open Source from €49 |

`.github/workflows/release.yml` runs only on a pushed `v*` tag in this repository,
and builds a draft release with cosign keyless signatures of the
checksums, an SBOM per archive and GitHub build provenance. The owner decides the tag and the
publication. He may name one session to carry them out for one release, and that session records
his order verbatim in the release records; no workflow gate enforces this ([release](release.md)).
The tag, Rekor entries, attestations and the final Windows ZIP bytes in the verification handoff
artifact are public before publication. [ADR 022](adr/022-release-container-image.md)
adds a separate job that publishes a signed, attested multi-architecture GHCR image after
release and Windows verification succeed; this image can be public while the release is a
draft. Snapshots and pull requests push no image. Homebrew, Scoop and winget stay
skipped. CI checks the configuration and the SBOMs on every pull request; keyless signing needs
a release's OIDC identity, so its first real run is the first tag.

Private release assets cannot serve package managers. The source repository need not be public
for stage 1 if the assets are public somewhere, but GitHub attestations on this plan need a public
attesting repository that truthfully built the artifact. Azure Artifact Signing is closed to
individuals in the EU, and Iris has no company behind it.

[ADR 021](adr/021-windows-release-signing.md) adopts the owner's Certum cloud certificate,
issued as "Open Source Developer", and repository-level secrets with no environment gate.
Proof run 43028728881 on 658cfc8 verified both timestamped Windows signatures. Vote 7 adopts
release integration and requires another proof after merge, through the Go helper in two
separate signing processes, before an rc1 tag. Windows tag builds fail closed on missing signing
configuration; Windows snapshots remain unsigned. GoReleaser signs before making archives,
checksums and cosign signatures, with all targets serialized. A secret-free Windows job checks
the handoff's original checksums, ZIP members, PE architectures, certificate pin and timestamps
after the draft exists. Same-run evidence cannot establish that the mutable draft assets stay
unchanged; holzera compares their Windows ZIP hashes with that evidence before the owner
publishes, under #271.

The helper gives ssign only the Certum email and TOTP seed, its cache directory, HOME and PATH.
This environment allowlist does not isolate malicious code sharing the runner's user and
filesystem. The release job, including GoReleaser, hooks and toolchains, is trusted as a whole.
Signing does not remove SmartScreen warnings at once, because reputation builds over time.

Homebrew is configured through GoReleaser's `homebrew_casks`, with `skip_upload: true`.
Keep uploads disabled until a real tag's CI run has signed and notarized the binaries and
verification has passed. A cask quarantines its binary, so the local notarization measurement
does not establish how a published download behaves on a clean Mac. Package managers own
upgrades, and the binary never replaces itself.

### D16. Web UI

The ADR 014 named account path applies repository visibility before search,
grouping, counts and pagination. Cross-repository envelopes retain the sender
name and body while hiding outside recipient state and repository metadata.
Authorship is immutable message metadata, not a continuing access grant. Named
sends retain account-scoped retry results for 24 hours of the hub's running time
and reauthorize current
objects before replay; repository repair refuses member grants of either mode.
Per-account persisted revisions exclude hidden repository activity and global
event cursors. Account sockets validate their session before each frame; frame
admission serializes with revocation, and access changes wake idle sockets to
close. A previously admitted frame may already be in transit. The frontend
distinguishes an ordinary signed-out named session from `X-Iris-Console-Mode:
closed`, which is set only when the console key is missing. The frontend
reports that sign-in is unavailable and asks the user to contact the owner. The
marker describes the hub and not the request: a closed hub also sends it over an
untrusted browser transport, and an open one refuses such a transport without
it. Browser authentication uses named accounts only. Account creation on a fresh
hub or explicit owner activation prepares a key for the next process; neither
hot-opens a console.

The transferred account forms retain the owner's export provenance (ADR 014's
inventory). Named-account locale choices are saved with profile revisions and
take precedence over browser preferences, which are used only while signed out.
Logout, password changes and session revocation unmount the console, close its
stream and discard prior-account drafts/data and cached locale. Reconnect checks
also compare the current account and authentication version before admitting a
new stream. HTTP reads carry the mounted session's synchronizer token, and the
hub rejects a token/cookie mismatch before serving data. Thus another tab
replacing the shared cookie causes the old console's next read to reset its
state even while its socket is live. Responses overtaken by a local session
change are discarded. Password validation counts Unicode code points and UTF-8 bytes.

The access editor is available only to named operators. Its account list
includes explicit empty or `ro`/`rw` grants with the same transaction's edit
revision, never credential fields. Access saves return the canonical updated
snapshot. Conflicts reload current state and discard stale edits for review;
the console and store both protect the last enabled operator, with the store
remaining authoritative under concurrent changes. Editing one's own access ends
that browser session. These controls do not change the startup gate; use the
owner setup and restart procedure in ADR 020 and the console runbook.

The account overview describes each visible repository with `console_access`:
`ro` or `rw`. A member who may write in any repository can start a message without
choosing one first. It starts in the repository the mailbox shows if they may write
there, otherwise in the first one where they may, and the mailbox stays as it is. A
reply goes from the repository the mailbox shows, or from its parent's when it shows
all of them. The form is there only if the member may write in that one, so a parent
whose repository they can't see needs a chosen repository. Both take explicit Agent
IDs in writable repositories, and a reply a parent in the scoped thread. Members
never call the shared read/ACK action and have no revoke/diagnostics/admin
controls. These controls describe current capabilities; every request remains
subject to store authorization. Messages show immutable person attribution
alongside the shared human transport and explain that replies use a shared mailbox.
A message may also name people ([ADR 046](adr/046-mail-to-a-person.md)). Each of them, member or
operator, marks their own mail read with an action of its own, which names the messages the console
showed. The shared mail's action below, with its watermark, leaves it unread.

An operator's explicit, visible thread open acknowledges only through a watermark. The console
sends `high_water_message_id` from the detail response that open loaded: the visible message
with the greatest Message `rowid`, not the last message in display order. It posts that id as
a path segment, `POST /v1/ui/threads/{id}/read/{message_id}`. The hub requires that message to
belong to the thread and be visible in the requested view, then acknowledges human deliveries
whose Message `rowid` is no greater than its `rowid`. This insertion-order bound excludes later
commits even if their wall-clock timestamps or random ids sort earlier. The console also names the
messages of that response with unread operator mail, and the hub acknowledges only those. The
watermark alone cannot tell what was shown: a merge can bring the source repository's mail below it,
in a thread the console already shows for the destination, and that mail stays unread until it is
shown. A console opened before this names none and acknowledges up to its watermark. Thread detail
orders messages by `(created_ms, rowid)`, and list titles select the first message in that same order.
The snapshot's high water is that response's maximum `rowid`, so a wall-clock step back does
not leave a message from the snapshot unread. A snapshot that omits `high_water_message_id` is
not acknowledged; the console asks the operator to reload and keeps that hint for the opening
across a passive refresh. v0.1.13 has no path-watermark route, so that post is an unknown console
route and acknowledges nothing. Its `POST /v1/ui/threads/{id}/read` still acknowledges the whole
thread and ignores a watermark, which is why the current console does not call it. That older
route remains on this hub for a tab opened before the change. An unknown thread is `not_found`.
An existing thread with no `last_message_id` is `bad_request` and acknowledges nothing; the error
tells the operator to reload the console. A passive refresh does not advance the mark or
authorize a read. Mail committed after the snapshot stays unread until the next explicit open.
There is no way to mark mail unread again. Loading an address that names a thread (reload, new
tab, pasted link, or browser history navigation) renders the thread without acknowledging it and
shows unread state with a visible "Mark as read" button for operators; missing and inaccessible
threads fall back to the list with one neutral notice, and the URL hash holds only view, thread/message
IDs, and the operator's mailbox filters (ADR 013 amendment).

The new-message recipient picker stores Agent IDs, not display names, and sends those IDs
through the existing address resolver. If a selected ID disappears from the directory, review
and send are disabled until the operator clears and selects again. An agent recreated under
the same name is a different recipient. Search changes visibility without changing selection.
"Select all shown" adds every non-human agent currently visible under the search and inactive
filters without changing hidden selections or adding `human`. Selection counts past the hub's
100-recipient limit alert the operator and block review, and the review step states how many
sessions receive the message and that wake may spend model budget in each.
Thread replies retain their explicit address field.

On a hub that names people, both forms also choose people, the sender included, from one repository,
and say there that such mail is not private. A reply answers the thread's last message. After an
agent's it suggests that agent. After one from the console it suggests the agents that it went to and
its author, or, after the sender's own message, whom it named; a reply to mail between people suggests
no agent.
A message that names anyone goes through `POST /v1/ui/mail`, so a hub rolled back under an open tab
refuses it whole. "Mail to you" lists the threads that name the reader, with its own unread count.
Opening a thread marks the unread mail to the reader among the messages it shows; a passive refresh
marks nothing.

The React frontend lives in `web/`, is built by Node at release time and embedded with
`go:embed`. It communicates with the Iris API.
The first screen with no sessions shows a live wait for the first session, next to each client's
status from the last doctor run (hook received, not configured, needs a human step), with a button
that reloads the last report. Doctor itself runs on each host, where the client configuration is,
so the console cannot run it; it says to run `iris doctor` on that computer, and shows when the
report was checked (gap review C4). A silent client must show its cause, not an empty table.

### D17. Removing records

Records outlive the sessions that made them, and measurement runs leave repositories and agents
nobody wants. `iris admin forget` removes one repository, or one agent whose sessions have ended,
with everything that refers to it, in one transaction. Alongside the automatic retention sweep of
[ADR 006](adr/006-retention-and-restore.md) (which prunes aged coordination records, retires
qualifying agents as tombstones, and removes repositories that have been empty or silent for 30 days
while preserving mail) and the routes that delete [notes](#d18-notes), it is the only operation that
deletes mail and arbitrary non-empty records,
so it is narrow: owner token only, a dry run first, and a refusal while anything it would remove is
in use.

R4 still holds. A delivery is never lost by accident; this removes it because the owner asked,
and reports how many. The event log stays consistent: events of the removed agent go, and other
agents' events about removed deliveries read as settled, so a watcher is neither woken nor reset.
The search index is updated in the same transaction.

### D18. Notes

Iris keeps two kinds of notes ([ADR 057](adr/057-scoped-notes.md)). A **handoff** belongs to a repository and
says where the work on one task stands. A **preference** belongs to a console account. A new session can have
another agent name, client and computer, and message history belongs to one agent, so history can't carry this.
The routes, limits and refusals are in [api.md](api.md#notes).

**Notes are off by default.** `iris serve --notes` turns them on for the whole hub. Without it nobody can read or
record one. Turning them off deletes nothing. The limits on history go on applying, and deleting and purging
still work.

**Where they live.** In the hub's database, in tables of their own. `ScopedNote` has one row for each note, with
exactly one owner: a repository or an account. `NoteRevision` has one row for each version. All notes of one
owner are a **scope**. The hub stores for each scope its creation generation, whether it is isolated and whether
it is being purged, and for a repository also what agents and assistants may do there. The store has one entry
point for them, `Store.Notes`. The local tools, the console and the connector all go through it, so all of them
check in [the same order](api.md#the-order-of-the-checks). No other request has a field for a note.

| Caller | Reads handoffs | Records handoffs |
|---|---|---|
| A live session with a host-bound token | in its own repository. A member's computer needs `rw` | the same |
| A person in the console | an operator, or a member with `ro` or `rw` | an operator, or a member with `rw` |
| A person's assistant | as its account, with `iris.read` and `iris.handoffs.read` | as its account, with `iris.handoffs.update` as well |

Only an operator in the console corrects, withdraws, deletes or purges handoffs, or changes what agents and
assistants may do with them. Preferences are open to their own account in the console and to nobody else. The
owner's token, tokens without a host, sessions outside Git (ADR 034) and the record of shared resources
(ADR 056) have no notes.

**What a note never does:**

- **It decides nothing.** No hook, guard, claim or permission check reads one. It authorizes no command, lifts no
  refusal, moves no claim and starts no session.
- **It reaches nobody by itself.** Hooks neither read nor write notes. A change makes no event, no mail and no
  wake. The tools and their descriptions are the same whether a repository has handoffs or not.
- **It shows up nowhere else.** Mail search, diagnostics and ordinary logs contain no note, and no refusal
  contains a name, a text or a source.
- **It proves nothing.** The author is the session or account that the hub accepted, not the process that wrote
  the text. Iris checks neither the text nor the commit that it names, and can't tell reliably whether a text
  holds a secret.

**A read doesn't wait for the writer.** Lists and reads run in a read-only snapshot, their access check included.
They write nothing, also when they are refused. So they don't count the use of a token, and a tool that reads
never registers, renews or recovers a session, as other tools do (D6). On the agent's computer the tool still
looks at the local record of the session, and changes nothing in it. The read is refused if the session has ended
there, if the process's own session has gone on to a later generation, or if the record is damaged. A successor that
no hook has seen also needs its exact record ([ADR 039](adr/039-session-succession-client-admission.md)), as for any
other call. One line can be written beside a read: that one process served two sessions
([ADR 017](adr/017-wake-codex-by-queue.md)). It depends on the session of the call alone, never on what the read
found.

**Versions, two times and one floor.** A change adds a version and alters none. A read takes the newest version
that was recorded by `recorded_at` and applies at `valid_at`. One lower bound, the floor, holds for both times.
It is the latest of its previous value, the start of the last recorded UTC day minus the age limit, and the
recorded time of the newest version that the count limit leaves out. Iris keeps every version recorded after the
floor and at most one older one, the one that applies at the floor. So what applies now survives, however old it
is. This holds only because no version can start or end in the future.

**The clock.** Only the hub's maintenance records a new UTC day, and the floor by age moves with it. Until then
lists, reads and new versions answer `temporarily_unavailable`, and sharing can't be widened. Deleting, purging and
narrowing go on. If the clock is ahead by more than the age limit, maintenance stops, and an operator has to
[check the clock](deploy.md#when-the-clock-has-jumped). Iris doesn't notice a smaller error, which can expire
history early.

**Two writers.** A change needs the current stream, and either the creation generation for a new name or the head
of an existing note. Of two changes at the same head one succeeds and one gets `conflict`. There is no retry key
(D9) and no stored copy of a text for a repeat. After a lost answer the caller has to read before it writes again.
Each local session and each assistant's grant can record six times in any minute, and people in the console have
no such limit. The count is in memory, so a restart resets it.

**Restore, merge and removal:**

- **A restore isolates every scope,** an empty one too. That happens at the first start on a marked backup, and
  at any start on a database whose notes belong to another stream. Nobody can then read or change the notes,
  sharing is off, and every creation generation changes. It happens with notes off too, and lasts over restarts
  until an operator [opens the scope again](deploy.md#restoring-a-backup-with-notes), with commands that work on the
  stopped database. Only a scope without notes can open. One with notes stays closed, because nothing in a restored
  copy shows what was deleted, corrected or withdrawn after the backup, and a file that somebody picks later can't
  prove it. An operator can give up the notes of one scope and open it empty, with the same commands or with a
  purge in the console.
- **An older hub that ran in between** on the same stream isolates nothing. It knows nothing of notes and can
  have merged repositories, so the next start turns sharing off and changes the creation generations, as a merge
  does.
- **A merge** is refused while the source owns notes. The notes of the destination stay, and its sharing goes off
  until an operator turns it on again.
- **A purge** closes the scope first. Then the hub deletes the notes in small transactions, and goes on after a
  restart. From the first commit on, the notes count as deleted.
- **A repository that ends,** by `iris admin forget` or because it was silent, is unknown to everybody from the
  first commit on. Its aliases, grants and sessions are gone, so a session from the same checkout starts a new
  repository with a new ID and no notes. The old row stays hidden until its last handoff is deleted. So with
  handoffs this takes more than the one transaction of D17. After a restore a silent repository whose handoffs are
  still closed doesn't end by itself.
- **Forgetting one agent** keeps the handoffs that it recorded.

**Deletion ends at the database.** SQLite can keep deleted bytes on free pages and in the WAL until it uses them
again, and a backup holds what was there when it was made. So notes belong only on a hub whose operator
[removes backups after 30 days](deploy.md#backups-with-notes).

## 3. Client capability matrix

| Capability | Claude | Codex | Copilot | Cursor | Antigravity | Grok | Kimi |
|---|---|---|---|---|---|---|---|
| Pre-edit deny, measured | yes | yes | yes | yes | yes | yes | yes |
| Session-start context | yes | yes | yes | yes | yes | partial | plugin only |
| Prompt context | yes | yes | partial | IDE only | yes | no | yes |
| Stop can continue | yes | yes | partial | partial | yes | partial | yes |
| Session end event | yes | yes | yes | yes | Stop only | yes | unreliable |
| Edit path form | field | patch text | field or patch | field | field | field | field |
| Hooks in headless mode | yes | yes | yes | yes | yes | yes | yes |
| Project hooks | trust | trust and review | trust | trust | no trust step | trust | none |
| User hooks need a step | no | review once | no | no | no | no | no |
| Wake idle session | yes, plugin monitor | owned sessions | owned sessions | owned sessions | Stop-armed helper ([ADR 028](adr/028-antigravity-idle-wake.md)) | Stop-armed monitor ([ADR 025](adr/025-grok-stop-monitor.md)) | prompt-armed one-shot task ([ADR 030](adr/030-kimi-one-shot-wake.md)), on by default on Linux only |

Codex can also write files from JavaScript. Its Code Mode `js` tool, `mcp__node_repl__js`, runs
code such as `fs.appendFile` (measured on 0.167.0). `gpt-6-luna` used it instead of `apply_patch`
for an ordinary edit, and with `js_repl = false` set. Codex fires PreToolUse and PostToolUse for
it, with the code in `tool_input.code`. Iris cannot tell from code which files it will write, so
the tool is reconciled like a shell: a write is detected afterwards, claimed automatically and
reported with a warning. It is not refused beforehand. This is detection, not prevention. A write
into a path someone else holds is reported, not stopped, and the pre-commit guard remains the
last checkpoint.

Claude Code on Windows has a `PowerShell` tool beside `Bash` (measured on 2.1.319). It takes a
command in `tool_input.command` and writes files as freely, as `Set-Content` does, so it takes the
same shell path: a write is detected afterwards and reported, not refused beforehand. Until this
was measured, the tool was unknown to Iris, so its writes went unreconciled and unreported.

A command can change files and then fail, as when an agent edits a file and runs the tests in one
command. Its files are claimed like those of a command that succeeds. What the client fires for it
differs:

| Client | After a command that failed | Evidence |
|---|---|---|
| Claude Code | `PostToolUseFailure`, and no `PostToolUse` | captured on 2.1.358 on Linux and macOS |
| Codex | `PostToolUse` | captured on 0.180.0 on Linux |
| Antigravity | `PostToolUse` | captured on 1.6.4 on Linux |
| Kimi | `PostToolUseFailure`, and no `PostToolUse` | documentation and program of 2.11.1, not captured |
| Grok | `PostToolUse` | documentation, not captured |
| Copilot, Cursor | not captured for a shell command | |

Iris registers the event for a failure in Claude Code, Kimi, Copilot and Cursor. In Grok it comes
only when a tool could not start or an MCP tool returned an error, so Iris does not register it
there. A client that fired both events for one command would get no second claim, because the second
finds nothing changed since the first.

## 4. Known gaps

- The test suite passes on Windows and macOS in CI, and some real clients have been measured
  there (Claude Code on Windows, Grok on macOS), but not every client on every system. For the
  combinations not yet measured, hook spawn cost under Defender, `cmd /c` quoting, and whether
  fail-open holds need real runs before any claim of support.
- Whether plugin monitors survive `--resume` and `/clear`, and at what rate monitors are stopped.
- Grok's SessionStart `systemMessage` is kept as a hook annotation and does not enter the saved
  system prompt or chat history (measured on 1.0.77). The native skill carries what a
  notification means. Whether Kimi's SessionStart context reaches the model is still unknown.
- The installed Grok wake path (ADR 025) has not been re-measured end to end. The line-to-turn
  primitive and the Stop continuation were measured on 1.0.77.
- The nearest-process rung has not been tried on a Cursor IDE session. A Codex session binds by
  the session its tool calls name (ADR 017). The session ids from tool calls and hooks were
  compared for `exec` and for threads the daemon loaded. The attention record describes them as
  matching for a new TUI thread. No comparison was made for a thread resumed or forked in the TUI.
- A tool result the client drops after the MCP server confirmed the fetch leaves that mail quiet
  until something else makes the model look (ADR 010). A response lost before the MCP server
  holds it is recovered.
- Shell reconciliation suppresses newly-appearing staged-only differences (`Y == ' '`) when `HEAD`
  moved and `diff-index --cached` proves the index entry still matches `before.HeadOID`
  ([ADR 054](adr/054-staged-only-shell-reconciliation.md)), eliminating false claims from commands
  such as `git reset --soft HEAD~N`. Remaining limits: `git reset --mixed HEAD~N` (`Y != ' '`),
  code transitions on paths already dirty before the command (`" M" -> "M "`, `"M " -> " M"`),
  a second consecutive `git reset --soft` changing an already-staged path's `X` code, and
  reftable or unborn `HEAD` repositories stay conservative.
- Codex's built-in clock, collaboration and web tools are classified by the names iris hook
  logged as unknown on a real host. No payload capture backs those names yet. Claude Code's
  Monitor, TaskStop and ScheduleWakeup are backed by captures from 2.1.319 on Windows; Agent,
  PushNotification and SendUserFile are backed by captures from 2.1.331 on Linux/WSL. CronCreate
  and CronDelete also have 2.1.331 captures, but they remain unknown because durable jobs write
  `.claude/scheduled_tasks.json`; the captures cover only session-only jobs. Antigravity 1.5.16
  captures on Linux/WSL back `read_file` as a read, `call_mcp_tool` as ordinary MCP dispatch, and
  `update_steps` and `search_web` as non-editing tools. `manage_task` deliberately stays unknown:
  `send_input` can resume a command that writes after `run_command` returns, while passive `list`
  and `status` actions must stay off the network. Per-action classification needs its own captures
  and design. Kimi Code 2.7.3 captures on Linux/WSL back `TodoList` and `FetchURL` as non-editing
  tools; all were recorded on 2026-11-25. FetchURL's saved `output_path` appears in `tool_output`, not its input arguments,
  and is not treated as an edit path. These aliases apply only to their capturing client: a
  same-named tool from another client remains unknown and observed.
- Grok 1.0.92 captures on macOS back these hook classifications.

  | Tool | Class | Capture evidence |
  |---|---|---|
  | `read_file` | Read | Path in `target_file` |
  | `list_dir` | Read | Path in `target_directory` |
  | `search_tool` | Other | Returns MCP tool schemas |
  | `<server>__<tool>` | MCP dispatch | `iris__send` names server `iris` and tool `send` |

  These rules apply only to Grok. Both parts of an MCP dispatch name must be nonempty. The hook
  allows these pre- and post-tool events without contacting the hub or observing an unknown tool.
- Claude Code's Monitor is reconciled like a shell, but its PostToolUse arrives at launch:
  measured on 2.1.319, 590 ms after the call, carrying only the task id, while the command ran
  on. A file its command writes later is not reconciled or claimed, and the same holds for Bash
  with `run_in_background`. The pre-commit guard is the checkpoint for those writes.
- Claude Code fires no event for a command that the user cancels while it runs
  ([documentation](https://code.claude.com/docs/en/hooks#posttoolusefailure)). The next command
  takes the files as it finds them for its starting point, so what the cancelled one had changed is
  not claimed. The pre-commit guard is the checkpoint for those writes too.
- Kimi does not wait for the hook of a command that failed (read in the program of 2.11.1). If the
  next command starts first, what the failed one had changed is not claimed, as above. If the hook
  is slower than the whole next command, the hub takes its older status for the newer one, and can
  release what that command has just claimed. Without the hook nothing of a failed command would
  ever be claimed.

## 5. Invariants the tests must prove

On `modernc.org/sqlite`, with real concurrency:

- Of concurrent overlapping grants, exactly one wins unless ADR 037 exempts two automatic
  claims with different, non-null worktree keys in an opted-in repository.
  A multi-path touch grant or explicit batch claim ([ADR 043](adr/043-multi-path-explicit-claims.md)) is all or nothing up
  to 500 live claims per Execution; post-shell reconciliation stops adding new automatic claims at
  400 live claims (keeping 100 slots in reserve for edits and explicit claims) and commits the
  claimed subset, renewals, releases, and baseline atomically in one transaction.
- Prefix, case-folding and rename boundaries hold across worktrees.
- A self-touch reuses a claim and never downgrades an `explicit` one. Under the worktree opt-in,
  automatic reuse and shell release use the checkout key. A replayed tool call does not extend an
  expiry or resurrect a revoked claim.
- A shell post hook needs a matching receipt to request comparison. With a valid snapshot but
  no receipt, or with a different snapshot scope, it only sets the baseline. A breaker change
  between hooks does not switch the scope of a matching pair.
- Exact SessionEnd releases the ended Execution's claims and revokes its parent-release credential
  once. `POST /v1/sessions/end` never allocates on exit, ends a top-level root and its active
  recursive `parent_id` descendants (including active grandchildren beneath an already-ended
  intermediate child) in one transaction, refuses proofless ends during recovery or above
  generation 1, replays matching retained `ended` generations (restricting proofless replay to
  generation 1) without a second requeue, claim release or event, and enforces member host-token
  repository write scope (ADR 036, ADR 051).
- On a positively classified single-session process (`proc.SingleSession`: `cursor-agent` — never
  Cursor IDE `cursor` — `antigravity`/`agy`, `kimi`/`kimi-code`, or Linux `codex exec`, with
  positive `client_pid` and `client_pid_start_ms`), same-session renewal and recovery run before
  supersession, a monotonic same-process `rowid` guard refuses top-level `hook` registration of any
  `session_id` older than an active top-level session on that process, and an initial top-level
  `SessionStart` (`supersede_process`, `generation == 0`, `retry_generation == 0`, with write
  permission on every superseded root's repository) atomically ends active predecessor roots and
  their active `parent_id` descendants, requeues each ended Execution's inflight mail once to its
  own recipient, revokes all their claims without transfer, and reuses the newest superseded root's
  non-retired `Agent` only within the same `(repository_id, worktree)` when idle (ADR 036). Parent release requires an accepted hub-issued link and its release credential for a live
  parent and active delegate. The credential loses authority when the delegate ceases to be active
  or the parent generation advances. A valid release revokes only that delegate's automatic
  claims in opted-in repositories and wakes eligible waiters.
- Expired, released, wrong-owner and old-epoch fence tokens fail. A lost lease cannot renew.
- Retries cannot double-send or resurrect a claim. A key reused with a different request gets 409.
- A failed transaction exposes nothing.
- A connector token acts only as its approving console account, rechecked on each call. Its
  scopes narrow the console matrix, and removing a `--connector-*` flag immediately strips that
  scope from issued and resolved tokens (`connectorScopesNow`). Non-operators never receive
  `iris.operate` or `iris.access`, an operator demoted to `member` immediately loses operator
  tools and claim `fence` visibility, `set_account_access` refuses self-modification over `/mcp`,
  and accepted connector writes record immutable `ConsoleAction.actor_connector` attribution
  (ADR 053). Consent, exchange, refresh and connector calls require the
  resource recorded at authorization to match the current public MCP URL. Reusing a code or a
  spent refresh token revokes the grant. Revoking a replaced access token before its original
  expiry revokes the whole grant.
  Disabling the account, changing its password, an owner recovery or activation, and consuming
  a restore marker each leave no connector grant of it usable (ADR 045).
- Notes (D18, ADR 057):
  - Only a caller who may read a scope now sees anything of it. The check runs in the same transaction as the read,
    for every page and every version. Without access the answer is the same whether a note exists or not.
  - Only the account itself, signed in to the console, reaches its preferences. No other account does, not even an
    operator's, and no machine credential or connector.
  - Listing and reading handoffs write nothing at the hub, refusals included: no token use, no session, no expiry.
    Nothing that is written beside them, on the hub or on the agent's computer, depends on what they found.
  - No event, mail, wake, hook output, search result, diagnosis, refusal or log line contains a note's name, text or
    source.
  - Of two changes at the same head exactly one succeeds. A create needs a free name and the current creation
    generation, so a late one can't bring a deleted note back. Every change needs the current stream.
  - Versions never change, and no sequence is used twice. The floor never moves back. A time before it is refused
    and never answered from what is left. What applies now survives both limits.
  - Only maintenance records a UTC day. A gap longer than the age limit waits for an operator, also at startup.
  - A start on a marked backup, or on a database whose notes belong to another stream, isolates every scope, turns
    sharing off and changes all creation generations in one transaction, also with notes off. If it fails, the
    stream, the marker and the notes stay as they were. Restarts and the switch don't end isolation.
  - The first start after an older hub on the same stream turns sharing off and changes all creation generations. It
    leaves isolation as it was.
  - Once a purge or a removal has begun, its notes count as deleted, also while rows remain and after a restart.
- In member thread searches, ordering, snippets and cursors are based on visible messages in
  chronological order. Changes in unreadable mail cannot affect a returned cursor through
  the FTS index's corpus-wide BM25 scores.
- `GET /v1/status` gives counts and the database size to the owner only. A host token gets the
  version, stream id and boot epoch, not a figure that another account's send changes.
- Deliveries survive a crash and deduplicate by id. A stale ack fails, and a repeated ack is harmless.
  An ack from before a restart cannot settle a fetch after it.
- A restart wakes no one for mail a live session already fetched. Mail whose fetching Execution is
  lost is requeued once, wakes its recipient once, and goes to the agent's next session.
- Cursors never regress. A reconnect neither loses committed events nor exposes another recipient
  or any content. An expired cursor returns a reset with a snapshot.
- Clock skew on clients cannot extend a lease.
- While the stream expiry sweep is armed, stall credit is bounded by
  `lease_renewed_tick_ms + lease + 60 s`, uses the hub's monotonic tick only, never applies to
  recovering, `lost` or `ended` rows or to an old boot epoch, and never renews or revives a
  `lost` row; merge liveness shares this predicate without advancing the baseline. A hub stall
  longer than about 120 s since the last committed heartbeat still loses sessions.
- Repeated restarts cannot extend recovery. An unattached Execution is lost at its deadline.
- The shim, plain watch, Antigravity wake and Kimi one-shot watch refuse bindings and heartbeats
  at or below the locally recorded `.ended` generation. The marker alone cannot reattach a
  restored Execution or authorize a first-bind generation-zero fallback.
- Ordinary, outside-git, combined shell and SessionStart hooks report an unexpired marker as
  `ended_through`; generation-zero requests also carry it as `retry_generation`, and the hub
  neither renews nor creates an Execution at or below the strict floor. A damaged marker closes
  every hook registration locally while returning the client's allow output. An old hook that
  omits the floor cannot receive this server-side protection.
- While the newest retained Execution is ended, or whenever any retained Execution (`active`,
  `lost`, or `ended`) for `(host_id, client, session_id)`—or for `(host_id, client, client_pid,
  client_pid_start_ms)` when `client_pid > 0`, `client_pid_start_ms > 0`, and either `single_session`
  holds or `session_id` is synthetic/process-derived `mcp-<pid>-<start_ms>`—has `hook_seen_ms > 0`
  (including when the active or newest retained row is an unhooked `mcp` or legacy generation,
  indexed by migration 030's partial index `execution_process_hook`), no generation-zero registration
  from a non-hook source, empty legacy source included, succeeds on `/v1/sessions`, `/v1/sessions/outside`,
  or session-addressed combined shell reconcile regardless of its retry floor, returning `409 lost`
  with session-scoped `highest_generation` (`0` when a synthetic session has only process history;
  requests with a distinct native `session_id` and `single_session: false` check same-session history only).
  The hub trusts the host-token holder for that host's sessions and `source` is self-declared: this
  closes the proofless fallback path of unmodified Iris clients and old or foreign non-hook clients,
  not a malicious host-token holder who can claim `hook` and already register sessions. The hub
  treats a Claude `--continue` alias `session_id` as a new native Rung-2 session when registration
  sends `single_session: false`. With succession off, a fresh MCP resolver can still register an
  unhooked `generation: 1` row under that alias after the hook's session is `lost` or `ended`.
  A fresh Claude resolver with succession enabled and a positive process tuple uses a
  process-scoped fallback so Choice A checks retained hook history for that process too.
  Genuine no-hook D6 bootstrap (zero retained `hook_seen_ms > 0` rows) and positive-generation D9
  reattachment remain intact; if retention sweeps all matching historical rows, the guard has
  nothing left to check.
- On the stage-1b hub (`POST /v1/sessions/succeed/exact`, while `/v1/sessions/succeed` returns `404
  not_found` before any mutation), succession creates or replays at most one live `G+1` child keyed
  by exact `(prior_generation, prior_execution_id)` from a lost, non-superseded predecessor
  with hook evidence or the [shared hookless proof](adr/039-session-succession-client-admission.md#proof-for-a-hookless-successor).
  The end floor must leave the required generations live. A shim must match the process when the
  request names it or `single_session` requires it. Like all session routes, `succeed` accepts a token without a host for
  any host whose proof it presents, and a bound one for its own host only. Created children preserve
  repository context and start with zero claims and `hook_seen_ms = 0`. They keep the predecessor's
  mailbox when it is nonretired. From an eligible retired predecessor they get a fresh Agent in
  the same repository. Replay permits that mailbox difference only for the live exact-succession
  child identified by its recorded predecessor id and `shim` / `shim_succession` creation
  provenance (ADR 006). Other mailbox differences are refused. Replays arbitrate before
  `expire()`, skip expiry sweeps and stall
  credit, enforce a strictly positive remaining lease, restrict replay to shim-succession (`shim` /
  `shim_succession`) or eligible hook-registered (`hook` with `hook_seen_ms > 0`) children, and
  return eligible live children without
  renewing leases, updating `last_seen_ms` or `hook_seen_ms`, granting claims, emitting
  `GenerationChange`, or emitting events, while recovering, ended, expired, superseded,
  ordinary-registration, or diverged
  children are refused (named bearer authentication still updates `HostToken.last_used_ms` and
  `requests` separately). Migration 029 records `prior_execution_id`, `creation_source` and
  `creation_proof` across `sessions` and `succeed`; `Store.Open` probes reverted ADR 037 schemas
  (`WorktreeIdentity`, `Repository.auto_claim_scope`, or `user_version` 29/30 without
  `prior_execution_id`) through a read-only VFS before opening writable handles, switching to WAL, or
  running any startup writes, leaving main, `-wal`, and `-shm` bytes unchanged on refusal.
- In ADR 039, bounded wait and grant-started hold budgets apply to claim-critical
  succession-evidence checks with no second try (and the D9 `retainGeneration` fallback bounds
  acquisition, reads, timestamp refresh and replacement at `min(now + 50 ms, caller deadline -
  reserve)`), other succession-evidence holds keep one 50 ms deadline across wait and hold, hook
  attention/told paths and succession-off inspection also stop at the caller's deadline across
  filesystem steps, lock waits, replacements and deferred temp removal (while hook failure logging
  stays within D3's 50 ms post-deadline window), and wake or non-deadline `.lock` writers keep
  v0.1.15's 50 ms acquisition-only budget per acquisition (the background Antigravity wake scanner
  passes 1 s to `Sessions.Lock` on the shared sessions directory, and Antigravity helper lifecycle
  writes use 1 s on the helper directory lock).
- An orphaned heartbeat cannot preserve ownership. A second, unregistered session in one process
  cannot bind to the first. In id mode, a tool call that names its session binds only that
  session's Execution, never through a handle.
- An ambiguous URL cannot join a repository automatically.
- A policy a client cannot express never becomes an allow. Under ADR 037, every real conflict still
  turns Codex `ask` into `deny` (R5).
- For every client, a crash, a timeout and a missing binary all leave the tool usable.
