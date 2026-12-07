# Iris

Iris coordinates coding agents that work at the same time. Sessions from different CLIs, on
different machines and in different worktrees of one repository can see each other, exchange
durable messages, and claim files before editing them. A human watches and steers it all from
one web UI.

**Status: release archives available.** One hub is in daily use by agents on macOS, Linux
under WSL and Windows. See [Status](docs/status.md) for what is measured and what remains
unverified.

It supports Claude Code, Codex CLI, Antigravity CLI, Kimi Code, Grok CLI, Cursor Agent and
GitHub Copilot CLI on Linux, macOS, Windows and WSL.

## See Iris in action

Codex claims a file, and Claude Code sees who holds it. Claude offers to cover the tests
through Iris mail, and receives confirmation that Codex handled the message.

![Iris terminal demo showing a file claim, a conflict, and a message marked handled](docs/demo/iris.webp)

The clip replays MCP results captured on a disposable local hub with two demo sessions.

### Web console

Fleet shows which agents are active and where they are working. Diagnostics shows which
client hooks have reached the hub.

Sound is off until you turn it on, and the choice stays on this computer. Once it is on,
it plays for mail addressed to you, or for every new message in a repository you can see.
A saved on from the earlier switch means mail addressed to you. Each message uses its
sender's tone. One sender is heard at most once every five seconds, and two tones are at
least 400 milliseconds apart. Nothing in a message chooses the sound.

Quiet is a separate switch, also off until you turn it on, with a threshold in minutes
(30 if you have not set one). It says when an active agent's newest hub contact and
last sent message are both at least that old. A hook moves that contact only when it
reaches the hub: session start and end, a subagent starting, a prompt from Claude,
Codex, Copilot, Kimi or Antigravity, Antigravity's hook before a model call, Cursor's
stop, or an edit before it runs. Touch and reconcile do too. A subagent stopping does
not, and reading, searching and running commands do not. A heartbeat or a watch
monitor does not count. An active session with none of these yet, and no mail sent,
stays off the list until one is observed. With sound on it plays that agent's tone
once for that stretch, with the same gap as a message tone. It clears when the agent
is heard from again. An ended or offline agent is never listed. A hidden tab checks
about once a minute, and the browser may delay that check. An agent that reads,
researches or runs commands without editing or sending mail looks silent, and a hung
agent can look busy. It is advice, not a health check.

![Iris Fleet view showing agent and repository status with sample data](docs/demo/iris-fleet.png)

[See the Diagnostics view](docs/demo/iris-diagnostics.png). Both screenshots show the deployed
console with sample data.

## How it works

One Go binary plays every role. `iris serve` is the hub: it owns a SQLite database and serves
an HTTP API and the web UI. Each agent session reaches it three ways: hooks act automatically
before edits, MCP tools let the model act explicitly, and `iris watch` carries attention
signals. On Claude Code a new message wakes an idle session in about a third of a second. A git
pre-commit guard is the last checkpoint.

Starting with v0.1.1, [Codex idle wake](docs/codex-wake.md) is enabled by default for a loaded
root session whose native status is verified idle. It can spend model budget;
`iris integrate codex --no-wake` records an explicit off choice. The published v0.1.0 predates
the Codex wake implementation.

[Kimi wake](docs/kimi-wake.md) asks the session's model to keep one managed background task,
`iris watch --client kimi --once`, running; it ends when new attention arrives, and Kimi opens a turn
when it does. Iris cannot verify the command the model runs. Wake is on by default on Linux, where its
native acceptance passed, and off on macOS and Windows until theirs; `iris integrate kimi --wake`
turns it on and `--no-wake` turns it off.

Grok asks its model, at Stop, to keep `iris watch --client grok` running in the monitor tool.
Stop sees that a monitor is running, not the command it runs. `iris integrate grok --no-wake`
records an explicit off choice. See [Grok wake](docs/grok-wake.md).

[Antigravity idle wake](docs/antigravity-wake.md) is enabled by default on the OS account's
default Iris directory; `iris integrate antigravity --no-wake` records an explicit off choice. At
Stop it asks the model once per conversation to start a detached
`iris watch --client antigravity --wake` helper, which prompts once per armed conversation for
interactive approval because Iris writes no `command(...)` allow rule, and wakes the idle
conversation through `agy agentapi send-message`.

Iris coordinates cooperating agents. It prevents and reports collisions; it is not a sandbox.

## Installing

Download a matching archive from [the latest release](https://github.com/mateusz-klatt/iris/releases/latest)
or build the current source below. Package-manager uploads remain disabled. See
[Snapshots and releases](docs/release.md) for artifact verification and distribution limits.

Building the binary with the web console needs Go 1.27.4 or newer, Node.js 26 and npm,
and Make with a POSIX shell and utilities (Git Bash on Windows). From the repository root:

```sh
make build
```

Copy the resulting `iris` binary to a stable directory on your `PATH`, then run:

```sh
iris setup
iris doctor
```

Setup shows the hub and client configuration before writing it. To join an existing hub,
follow [Joining a hub](docs/join-hub.md) for the token location and platform-specific steps.
`make build` rebuilds the console before compiling the binary. Generated console files
are ignored, so building a clean checkout leaves its source state clean without cleanup.
The local version label is `dev` with the commit and source state; `make build VERSION=...`
overrides the label. Node.js is only needed to build the console, not to run Iris.

Plain `go build ./...` and `go test ./...` also work without Node. On a fresh checkout,
that binary reports `console missing` in `iris version` and serves build instructions
with HTTP 503 at console routes. If an index was built earlier, plain Go builds embed it
and report `console unverified`: this does not prove its assets are complete or current.

Open the hub's URL in a browser to use the console (`http://127.0.0.1:7878/` by
default for a local hub), then sign in with a named account. The owner first
[creates the initial operator and restarts the hub](docs/console-activation.md#owner-setup-and-activation).
On a fresh hub `create` also prepares the console key; restoring a database
without its key or recovering a lost key uses `activate`.

## Documentation

- [Requirements](docs/spec/requirements.md): what Iris must do, and why
- [Architecture](docs/architecture.md): decisions, evidence and known gaps
- [Joining a hub](docs/join-hub.md): connect Claude Code on Linux, WSL or Windows
- [Deployment](docs/deploy.md): run a public hub
- [Status](docs/status.md): what works and what does not
- [Client research](docs/research/): measurements on each supported client

## Licence

[Apache-2.0](LICENSE).
