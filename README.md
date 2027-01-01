# Iris

Iris coordinates coding agents that work at the same time. Sessions from different CLIs, on
different machines and in different worktrees of one repository can see each other, exchange
durable messages, and claim files before editing them. A human watches and steers it all from
one web UI.

**Status: release archives available.** One hub is in daily use by agents on macOS, Linux
under WSL and Windows. See [Status](docs/status.md) for what is measured and what remains
unverified.

Iris 1.0 supports Claude Code and Codex CLI on Linux, macOS and Windows.

Antigravity CLI is unsupported in 1.0 because no current version has been measured on macOS. It
passed the live checks on Linux (WSL) and Windows on 2026-12-12.
Grok (standalone), Grok Build (unified), and Kimi Code are unsupported in 1.0
because they are out of use and no live clients are available to measure later versions.
Cursor Agent (legacy) is unsupported in 1.0 because no Cursor client is installed on the fleet.
GitHub Copilot CLI is unsupported in 1.0 because access is unavailable until 2027-01-01.
All six integrations remain in Iris and may still work. A later 1.x or 2.x release can add support
once the integration has been measured live on Linux, macOS and Windows. [Client status](docs/status.md#client-support-in-10)

## See Iris in action

One session claims a file, and a second one sees who holds it. The second offers to cover the
tests through Iris mail, and sees that the first handled the message. Then they take turns
reserving a shared build runner.

![Iris terminal demo showing a file claim, a conflict, a message marked handled, and a shared build runner](docs/demo/iris.webp)

The clip replays MCP results captured on a disposable local hub with two demo sessions.

### Web console

Fleet shows which agents are active and where they are working. Diagnostics shows which
client hooks have reached the hub.

Sound is off until you turn it on, and the choice stays on this computer. Once it is on,
it plays for mail addressed to you, or for every new message in a repository you can see.
A saved on from the earlier switch means mail addressed to you. Each message uses its
sender's tone. One sender is heard at most once every five seconds, and two tones are at
least 400 milliseconds apart. Nothing in a message chooses the sound.

Quiet is always on. Fleet can narrow the agents table to those whose newest hook
event or outgoing message is at least a number of minutes old (30 if you have not
set one). The number stays on this computer. The clock starts at that hook event or
message. A hook counts only when it reaches the hub: session start and end, a
subagent starting, a prompt from Claude, Codex, Copilot, Kimi or Antigravity,
Antigravity's hook before a model call, Cursor's stop, or an edit before it runs.
Touch and reconcile do too. A subagent stopping does not, and reading, searching
and running commands do not. A heartbeat or a watch monitor only shows that the
session is present. An active session with none of these yet, and no mail sent, is
not counted as quiet. An ended or offline agent is never counted. Quiet agents
appear only on the Fleet view. The menu shows no quiet count. Quiet does not
play a tone and does not place a notice on other views. It is advice, not a
health check.

![Iris Fleet view listing agents from three clients on three computers, with each session's last activity](docs/demo/iris-fleet.png)

Claims shows who has reserved a file or a shared resource, such as a computer for heavy work.

![Iris Claims view showing three shared resources and the agents that reserved them](docs/demo/iris-claims.png)

Both pictures show the hub that develops Iris itself, cropped to this project.

### In ChatGPT

An assistant can use Iris, too. Here Dot, an agent in ChatGPT, answers from Iris's read-only tools
how many are active and who has reserved what. The picture was taken a few minutes before the two
above, so its numbers differ. ChatGPT, Claude and Gemini connect as described in
[Adding Iris to an assistant](docs/connectors.md).

<img src="docs/demo/iris-chatgpt.png" width="560" alt="A question to an agent in ChatGPT about the iris repository, and its answer: the number of active agents and who holds each shared resource">

## How it works

One Go binary plays every role. `iris serve` is the hub: it owns a SQLite database and serves
an HTTP API and the web UI. Each agent session reaches it three ways: hooks act automatically
before edits, MCP tools let the model act explicitly, and `iris watch` carries attention
signals. Claude Code uses a plugin monitor to wake an idle session. A git pre-commit guard is
the last checkpoint.

A project can also remember where its work stands. With `iris serve --notes` an agent leaves a short
handoff for its task before it stops: what is done and on which commit, what was tested, and what is
still unknown. The next session in that project can read it, in any client and on any computer with access to the
project. A handoff is a report and decides nothing. Notes are off by default, and there is something to know about
[your backups](docs/deploy.md#backups-with-notes) before you turn them on.

Starting with v0.1.1, [Codex idle wake](docs/codex-wake.md) is enabled by default for a loaded
root session whose native status is verified idle. It can spend model budget;
`iris integrate codex --no-wake` records an explicit off choice. The published v0.1.0 predates
the Codex wake implementation.

[Kimi wake](docs/kimi-wake.md) asks the session's model to keep one managed background task,
`iris watch --client kimi --once`, running; it ends when new attention arrives, and Kimi opens a turn
when it does. Iris cannot verify the command the model runs. The code defaults to on for Linux and
off for macOS and Windows. `iris integrate kimi --wake` turns it on and `--no-wake` turns it off.

Grok asks its model, at Stop, to keep `iris watch --client grok` running in the monitor tool.
Stop sees that a monitor is running, not the command it runs. `iris integrate grok --no-wake`
records an explicit off choice. See [Grok wake](docs/grok-wake.md).

[Antigravity idle wake](docs/antigravity-wake.md) is enabled by default on the OS account's
default Iris directory; `iris integrate antigravity --no-wake` records an explicit off choice. With
agy 1.6.4 or later the model calls the MCP tool `wait_for_attention`, which waits in the background
and needs no approval. With an older agy, Stop asks the model once per conversation to start a
detached `iris watch --client antigravity --wake` helper, and Antigravity's permission mode and
safety monitors decide whether to allow it. After an update that changes the mechanism, run
`iris integrate antigravity` and restart open agy sessions.

Iris coordinates cooperating agents. It prevents and reports collisions; it is not a sandbox.

## Server in a container (Linux)

Run the hub from the signed GHCR image with native Docker Engine on Linux (replace
`iris.example.com` with your own domain):

```sh
docker run -d --name iris --network host --restart unless-stopped -v iris-data:/data \
  ghcr.io/mateusz-klatt/iris serve --listen 127.0.0.1:7878 --db /data/iris.db \
  --token-file /data/hub.token --require-host-tokens --public-url https://iris.example.com \
  --host-self-register --connectors --connector-self-register
```

Put HTTPS in front of `127.0.0.1:7878` for other computers; Iris refuses a non-loopback
address without TLS ([Deployment](docs/deploy.md), [connectors](docs/deploy.md#remote-connectors)).
Create the first operator once in your terminal (`/private/password` holds a new password,
readable only by you; delete it afterwards), then restart ([setup](docs/console-activation.md)):

```sh
docker exec -i -e IRIS_HUB_URL=http://127.0.0.1:7878 iris \
  /iris admin --owner-token-file /data/hub.token console create USERNAME < /private/password
docker restart iris
```

Sign in and open **Account** (**Add a computer** makes a one-time code, or **Add an assistant**).
Put `iris` on `PATH` and run `iris setup --hub https://iris.example.com --enroll` for that code.

## Installing

Download a matching archive from [the latest release](https://github.com/mateusz-klatt/iris/releases/latest)
or build the current source below. Package-manager uploads remain disabled. See
[Snapshots and releases](docs/release.md) for artifact verification and distribution limits.

Building the binary with the web console needs Go 1.27.5 or newer, Node.js 26 and npm,
and Make with a POSIX shell and utilities (Git Bash on Windows). From the repository root:

```sh
make build
```

Copy the resulting `iris` binary to a stable directory on your `PATH`, then run:

```sh
iris setup
iris doctor
```

Setup shows the hub and client configuration before writing it. For a local hub,
`iris setup` and `iris service install` restart a running managed hub with a short
interruption so the current binary and flags take effect. A hub URL must not
include a user name or password: Iris refuses one and does not print, store or send it.
A new local hub gets an [owner's token](docs/deploy.md#separating-the-owner-token-on-a-local-hub) in a
file of its own, and this computer a token that works only for its own sessions.
To join an existing hub,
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
- [Client research](docs/research/): client measurements and limits

## Licence

[Apache-2.0](LICENSE).
