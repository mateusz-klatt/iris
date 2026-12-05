# Unified Grok Build 2.0 captures: Linux

These are the Linux counterpart to the macOS captures in the parent directory, for
[ADR 042](../../../../../../docs/adr/042-unified-grok-build-cursor-cli.md) and issue #512, part 2.
They are new files and change none of the existing captures.

## Where they come from

- **Host:** Ubuntu on WSL2, kernel `6.6.87.2-microsoft-standard-WSL2`, x86_64. Taken on
  2026-12-05.
- **Binary:** `grok --version` printed `grok 2.0.13 (c886b8920efa, public 1.0.104) [unified]`. The
  executable is `~/.grok/downloads/agent-host-2.0.13-linux-x86_64`. `~/.grok/bin/agent` is a link to
  `agent-host`.
- **Launch names:** only `grok` and `agent` could be recorded. The owner removed `cursor-agent` from
  every fleet host earlier the same day.
- **Payload files:** they come from the headless run
  `grok --trust --always-approve -p "…"`. The prompt asked for one shell call (`uname -s`), one file
  read, one `iris__whoami` MCP call and one file write. For each event and tool, the first
  invocation is kept. The model's later retries after the failed `whoami` are left out.
- **Headless `agent` run:** under `~/.grok/bin/agent`, the payloads had the same shape. They are not
  committed separately.
- **No interactive or Claude-compatibility captures:** no interactive TUI run and no
  `claude-plugin-*` capture was taken on Linux. The macOS set covers those shapes.

### How they were recorded

- **Recorder:** a hook in `<project>/.grok/hooks/*.json` read stdin, recorded the payload and
  answered `{}`. That is the same route Iris's `~/.grok/hooks/iris.json` takes.
- **Hooks used a scratch hub only:**
  - Hooks receive Grok's full environment. `IRIS_HUB_URL`, `IRIS_TOKEN_FILE` and `IRIS_STATE_DIR`
    pointed at a scratch hub on loopback, and `XDG_CONFIG_HOME` pointed at a scratch `client.json`.
  - The recorder confirmed the scratch URL in every hook.
  - The scratch hub's access log shows all the traffic.
- **MCP isolation:**
  - Grok 2.0 starts stdio MCP servers with a scrubbed environment. On this host, `iris mcp` received
    only `HOME` plus what its own command line set. No `IRIS_*`, `GROK_*`, `CLAUDE_*` or `XDG_*`
    variable reached it.
  - The project's `.grok/config.toml` therefore replaced the user's `iris` MCP server with
    `/usr/bin/env IRIS_HUB_URL=… IRIS_TOKEN_FILE=… IRIS_STATE_DIR=… iris mcp --client grok`.
  - `grok inspect` showed that project entry as the only `iris` server before the run.
  - `/proc/<pid>/environ` of the running `iris mcp` showed the scratch URL.
- **Sanitized:**
  - The workspace path is `/workspace/project`, and the home folder is `/home/user`.
  - The transcript project slug is `workspace-project`.
  - Each payload was rewritten as indented JSON with its keys sorted. The values are as Grok sent
    them.

## Payloads

The shapes match the macOS captures:

- **Field names:** most camelCase and snake_case keys come in pairs. Some keys, such as
  `workspaceRoot`, have no snake_case twin.
- **Tool names:** shell calls are `run_terminal_command`, and MCP tools are `<server>__<tool>`.
- **`GetDynamicTools`:** it appears before the first MCP call.
- **Stop:** it fires twice, first with `reason: end_turn` and then with `reason: shutdown`.
  `SessionEnd` follows with `reason: shutdown`.
- **Session ID:** `GROK_SESSION_ID` was set in every hook's environment and equalled the payload's
  `session_id`.

## Process tree

It is the same shape as on macOS:

```
hook or `iris mcp --client grok`
└─ node  ~/.grok/runtime/<hash>/node/bin/node … (the agent-host daemon)
   └─ /bin/sh -c <supervisor script> grok-agent-host-supervisor ~/.grok/agent-host/daemon-<pid>.sock …
      └─ the headless process: argv[0] is the launch name (`grok` or `agent`), and the executable is
         agent-host-2.0.13-linux-x86_64
```

On Linux, `/bin/sh` is `dash`.

## What Iris 0.9.9 did with them

| Launch name | Hooks | `iris mcp --client grok` |
|---|---|---|
| `grok` | registered (`client: grok`) | `unbound` (still binding), then `unbound` (no positive binding), then `lost` when the model passed the session ID as an execution handle |
| `agent` | not registered: unidentified agent | `client_mismatch`: an unidentified agent process is running it |

This is the same as on macOS for these two launch names.
