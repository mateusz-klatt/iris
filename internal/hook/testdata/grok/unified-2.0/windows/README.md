# Unified Grok Build 2.0 captures: Windows

These are the Windows counterpart to the macOS captures in the parent directory and the Linux ones
in `../linux`, for [ADR 042](../../../../../../docs/adr/042-unified-grok-build-cursor-cli.md) and
issue #512, part 2. They are new files and change none of the existing captures.

## Where they come from

- **Host:** Windows 11 Pro 10.0.26300, x86_64. Taken on 2026-12-06.
- **Binary:** `grok --version` printed `grok 2.0.13 (c886b8920efa, public 1.0.104) [unified]`.
  `~/.grok/bin/grok.exe` is a symbolic link to `~/.grok/bin/agent-host.exe`.
- **Launch name:** only `grok` was recorded. `cursor-agent` was removed from every fleet host on
  2026-12-05, and `agent` was not run on Windows.
- **Payload files:** they come from the headless run `grok --trust --always-approve -p "…"`,
  started from Git Bash. The prompt asked for one shell call (`git status`), one file read, one
  `iris__whoami` MCP call and one file write. For each event and tool, the first invocation is
  kept. `Stop-print.json` is the Stop with `reason: end_turn`.
- **No interactive capture:** no TUI run was recorded on Windows. The macOS set covers that shape.

### How they were recorded

- **Recorders:**
  - Native files: a hook in `<project>/.grok/hooks/*.json`, in Grok 2.0's
    `{"type":"command","command":…,"args":[…]}` form. That is the same route Iris's
    `~/.grok/hooks/iris.json` takes.
  - `claude-plugin-*` files: a hook in `<project>/.claude/settings.json`. That is Grok's
    Claude-compatibility path, which also loads the Iris Claude plugin's hooks.
  - Each recorder read stdin, recorded the payload and its process ancestry, and answered `{}`.
- **Hooks used a scratch hub only:** Grok passes its full environment to hooks, and
  `IRIS_TOKEN_FILE` pointed at a scratch hub on loopback, with `client.json` beside it. The
  recorder confirmed that value in every hook.
- **MCP isolation, verified before the first turn:**
  - Grok 2.0 starts stdio MCP servers with a scrubbed environment (#579).
  - The project's `.grok/config.toml` therefore replaced the user's `iris` MCP server with an entry
    that sets `env = { IRIS_TOKEN_FILE = <scratch token> }` itself.
  - A probe run first replaced `iris mcp` with a recorder. It confirmed that the MCP child received
    the scratch `IRIS_TOKEN_FILE`.
  - `GROK_CLAUDE_MCPS_ENABLED` and `GROK_CURSOR_MCPS_ENABLED` were `false`, so no Claude or Cursor
    compatibility MCP server was loaded.
- **Sanitized:**
  - The workspace path is `C:\workspace\project`, and the home folder is `C:\Users\user`.
  - The transcript project slug is `C-workspace-project`.
  - Each payload was rewritten as indented JSON with its keys sorted. The values are as Grok sent
    them.

## Payloads

The shapes match macOS and Linux, with these differences:

- **`AwaitShell`:** about a minute after the shell call, Grok called `AwaitShell`, whose input is
  only `block_until_ms` (4000). Its PostToolUse reported only the time waited
  (`runtimeMs: "4000"`) and no command output. The shell call itself had finished in the
  foreground (`isBackgrounded: false`). This tool does not appear in the macOS or Linux captures.
  Iris treats it as a wait: it starts nothing, so it makes no hub call. A run in which `AwaitShell`
  waits for a backgrounded command and returns its output was not captured.
- **No native `Stop-shutdown`:** the native hook recorded only the `end_turn` Stop, then
  `SessionEnd`. The Claude-compatible hook also recorded `Stop` with `reason: shutdown`. It was not
  measured whether this differs between runs.
- **Shared with the other systems:** shell output in `PostToolUse-run_terminal_command.json` is an
  array of byte values, as on macOS and Linux.
- **Field names and session ID:**
  - camelCase and snake_case keys come in pairs, as on the other systems.
  - `GROK_SESSION_ID` was set in every hook's environment and equalled the payload's
    `session_id`, for native and Claude-compatibility hooks alike.

## Process tree

```
native hook or iris mcp (command + args)        Claude-compatible hook (command string)
│                                               └─ pwsh.exe -NoProfile … -Command "& …"
└─────────────────────────┬─────────────────────────┘
   node  ~/.grok/runtime/<hash>/node/bin/node.exe … host-dist/bin/xai-grok-agent-host.cjs
         --listen npipe://grok-agent-host-<id> --stop-on-stdin-close --local-loop
         --grok-host-server ~/.grok/bin/grok.exe …
   └─ ~/.grok/bin/grok.exe --trust --always-approve -p "…"
```

What the tree shows:

- **Hooks:** native hooks and MCP servers are direct children of the Node agent-host daemon.
- **Claude-compatible hooks:** the daemon runs them through
  `pwsh -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "& …"`, so their parent is
  `pwsh.exe`, and `node.exe` is one level higher.
- **No supervisor:** unlike on macOS and Linux, there is no `/bin/sh` supervisor. The daemon is a
  direct child of `grok.exe`, and it listens on a named pipe rather than a Unix socket.
- **Image path:** the recorder read each ancestor's image path from `Win32_Process`, which gave
  `~/.grok/bin/grok.exe` for the launched process, not the `agent-host.exe` it links to. What
  `QueryFullProcessImageName`, which Iris uses, returns for it was not recorded separately.

## What Iris did with them

- **Hooks:** Iris 0.10.0 hooks registered the session in the scratch hub. It held two Executions,
  one agent and one claim afterwards.
- **`iris mcp --client grok`:** `iris__whoami` answered `unbound` ("Iris is still binding this
  session; retry in a few seconds"), recorded as `PostToolUseFailure`. In later runs without the
  recorders, it stayed unbound with hooks and MCP server both built from `main` at 85d87fa, which
  includes ADR 042 PR 1: a second call about 15 seconds later answered "no positive binding".
  MCP binding for Grok 2.0 on Windows does not work with these builds; #589 tracks it.
