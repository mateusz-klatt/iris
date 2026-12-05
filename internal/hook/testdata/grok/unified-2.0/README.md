# Unified Grok Build 2.0 captures

These are live captures for [ADR 042](../../../../../docs/adr/042-unified-grok-build-cursor-cli.md) and issue #512, part 2. They are new files, and none of the Grok 1.0 captures in the parent directory changed.

## Where they come from

- **Host:** macOS 26 (Darwin 25.6.0), Intel x86_64. Taken on 2026-12-05.
- **Binary:** `agent-host --version` printed `grok 2.0.13 (c886b8920efa, public 1.0.104) [unified]`.
  `~/.grok/bin/agent-host` links to `../downloads/agent-host-2.0.13-macos-x86_64`, and
  `~/.local/bin/cursor-agent`, `~/.local/bin/agent`, `~/.grok/bin/agent` and `~/.grok/bin/grok`
  all lead to it.
- **`cursor-agent` is gone from the fleet:** later on 2026-12-05 the owner removed the Cursor CLI,
  including `~/.local/bin/cursor-agent`, from every fleet host. The `cursor-agent` captures here
  are historical evidence, and that launch name can no longer be captured on fleet hosts.
  Captures from other operating systems cover `grok` and `agent` only. Iris still recognises
  `cursor-agent` for hosts outside the fleet.
- **Payload files:** the files without a prefix come from the headless run
  `cursor-agent --trust --always-approve -p "…"`, which made one shell call, one file read, one
  `iris__whoami` MCP call and one file write. `Stop-interactive.json` comes from the interactive TUI
  (`grok --trust --always-approve --no-alt-screen`, one prompt, then `/quit`).
- **Same shapes from other launch names:** the headless runs under `grok` and `agent` produced
  payloads of the same shape. They are not committed separately.

### How they were recorded

- **Hook files:**
  - Native files were recorded by a hook in `<project>/.grok/hooks/*.json`, which is the same
    route Iris's `~/.grok/hooks/iris.json` takes.
  - `claude-plugin-*` files were recorded by a hook in `<project>/.claude/settings.json`. That is
    Grok's Claude-compatibility path, which also loads the Iris Claude plugin's hooks.
  - Each recorder read stdin and answered `{}`.
- **Scratch hub, hooks only:** Iris's own hooks ran against a scratch hub. Grok passed the
  `IRIS_HUB_URL` and `IRIS_TOKEN_FILE` values to every hook, and the hooks' registrations are in
  the scratch hub's database.
- **The MCP server did not:** Grok 2.0.13 starts stdio MCP servers with a scrubbed environment, so
  `iris mcp --client grok` never saw those variables. It used the default hub from `client.json`,
  which is #579. The coordinator confirmed that nothing was written there. The MCP column below is
  therefore what the default hub answered for a session registered elsewhere. `unbound` under
  `grok` reflects that split, not a binding defect.
- **Sanitized:**
  - The workspace path is `/workspace/project`, and the home folder is `/home/user`.
  - The transcript project slug is `workspace-project`.
  - The recorder rewrote each payload as indented JSON with its keys sorted. The values are as
    Grok sent them.

## Payloads

- **Field names:** every payload carries both camelCase and snake_case keys.
  `hook_event_name` has the PascalCase value (`SessionStart`) and `hookEventName` the snake_case
  one (`session_start`).
- **Shell calls:** the tool is `run_terminal_command`.
- **MCP tools:** they are named `<server>__<tool>`, such as `iris__whoami`.
- **`GetDynamicTools`:** it appears as a tool call before the first MCP call. Iris logs it as
  `unknown tool GetDynamicTools`.
- **Stop:** it fires twice per session. The first has `reason: end_turn`, in both headless and
  interactive runs. The second has `reason: shutdown`. Then `SessionEnd` follows, with
  `reason: shutdown`.
- **MCP failures:** a failed MCP call arrives as `PostToolUseFailure` with an `error` string.
- **Session ID:** `GROK_SESSION_ID` was set in every hook's environment and equalled the
  payload's `session_id`, for native and Claude-compatibility hooks alike.

## Process tree

The tree was the same for `cursor-agent`, `agent` and `grok`, with only the launch name changing:

```
hook or `iris mcp --client grok`
└─ node  ~/.grok/runtime/<hash>/node/bin/node … host-dist/bin/xai-grok-agent-host.cjs
         --listen unix://~/.grok/agent-host/daemon-<tui pid>.sock --stop-on-stdin-close
         --grok-host-server <launch path, e.g. ~/.local/bin/cursor-agent> …
   └─ /bin/sh -c <supervisor script> grok-agent-host-supervisor <socket> …
      └─ TUI or headless process, argv[0] = the launch name, executable agent-host-2.0.13-macos-x86_64
```

What the tree shows:

- **Parent:** hooks and stdio MCP servers are children of a per-session Node "agent-host" daemon,
  not of the TUI.
- **Lifetime:** the daemon runs under a `/bin/sh` supervisor started by the TUI, and stops when the
  TUI closes its stdin.
- **No shared daemon:** none was running before the session, and each run started its own.

## What Iris 0.9.9 did with them

Iris's hooks and MCP server behaved differently depending on the name Grok was launched under:

| Launch name | Native `--client grok` hooks | Cross-loaded `--client claude` hooks | `iris mcp --client grok` | Stop wake |
|---|---|---|---|---|
| `cursor-agent` | registered (client PID = TUI) | skipped: `cross-load: ran in a session of grok` | `client_mismatch`: "cursor is running it" | `wake not asked: no grok process` |
| `grok` | registered | skipped, as above | `unbound` (default hub; see above) | `wake not asked: unknown argument` |
| `grok` (TUI) | registered | skipped, as above | (not called) | `wake not asked: unknown argument` |
| `agent` | not registered: `cross-load: stopped at an unidentified agent` | not registered: same | `client_mismatch`: "an unidentified agent process" | (no registration) |

These are the gaps that ADR 042's implementation pull request 1 addresses: executable-first
recognition of `agent-host`, `isGrokProcess`, and `grokMode` for the 2.0 flags.
