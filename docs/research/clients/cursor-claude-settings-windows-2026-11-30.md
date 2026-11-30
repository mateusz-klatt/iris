# Cursor Agent loads Claude Code settings hooks on Windows

Measured on native Windows 11 with Cursor Agent `2026.11.22-e9042b2` and Iris
`6d66ef5` for [#502](https://github.com/mateusz-klatt/iris/issues/502).

The probe launched a scratch copy of the versioned `node.exe` and `index.js` from native
PowerShell with the Git Bash hints `SHELL`, `MSYSTEM` and `EXEPATH` cleared. Each run had
its own Git repository, `HOME`, `USERPROFILE`, `APPDATA`, `LOCALAPPDATA`,
`CURSOR_CONFIG_DIR`, `CURSOR_DATA_DIR`, token, and loopback Iris hub with access logging.
Only Cursor login state was copied from the installed profile, including the opaque Windows
DPAPI files. There were no configured MCP servers in the probe. A native recorder saved
argv, stdin, selected environment values, executable ancestry, and Iris's output and exit
status. It ran the scratch Iris binary with those same arguments and input and forwarded
Iris's output to Cursor.

Cursor always had its native `.cursor/hooks.json`. A settings-only run used
`.claude/settings.json` with Claude-style nested command arrays. No Claude invocations
were seen with matcherless groups during a run that completed the Write. Adding
`"matcher": "*"` to those groups reproduced the cross-load with no plugin installed.
An independent positive control used a scratch enabled Claude plugin with matcherless
groups and saw the same four Claude event names.

## Settings-only baseline

The print-mode prompt requested a Write to `iris-502-probe.txt`. The Write succeeded and
Cursor also attempted a Read, which reached the native failure hook. Counts below exclude
the synthetic canary run by doctor after Cursor.

| Cursor argv event | Claude argv event | Calls per integration | Payload |
| --- | --- | --- | --- |
| `sessionStart` | `SessionStart` | 1 | `hook_event_name: "sessionStart"` |
| `preToolUse` | `PreToolUse` | 2 | `hook_event_name: "preToolUse"`, one Write and one Read |
| `postToolUse` | `PostToolUse` | 1 | `hook_event_name: "postToolUse"`, successful Write |
| `sessionEnd` | `SessionEnd` | 1 | `hook_event_name: "sessionEnd"`, `reason: "error"` |

Cursor additionally ran its native `afterFileEdit`, `afterAgentThought`, and
`postToolUseFailure` hooks. The configured Claude `PostToolUseFailure` and `Stop`
produced no recorder entries in this run. The CLI exited 1 after the Write and reported
`RetriableError: WritableIterable is closed` following stream reconnections. This run
proves the Write succeeded and the listed hooks fired even though the print turn failed.

Each pair above received byte-identical JSON. The scratch Iris argv was
`hook --client cursor --event <Cursor event>` and
`hook --client claude --event <Claude event>`, respectively. All five Claude invocations
ran with the scratch `.claude` directory as their working directory. Their ancestry was
`iris-base.exe ← probe.exe ← powershell.exe ← node.exe ← pwsh.exe`. The Node image was
`…\cursor-agent\versions\2026.11.22-e9042b2\node.exe` with matching `index.js` as its
script argument. Iris's Windows image-only walk already identifies this image as Cursor.

The Claude payload carried equal `session_id`, `conversation_id`, and `generation_id`,
with `workspace_roots` and no `cwd`. The Windows Write path was in `tool_input.file_path`.
The Claude adapter accepts the shared id, tool fields and requested event. It leaves the
working directory empty because it does not use `workspace_roots`. The Cursor adapter
recovers the working directory from that array. The Claude invocations carried
`CURSOR_PROJECT_DIR` and `CLAUDE_PROJECT_DIR` pointing at the scratch repository,
`CURSOR_VERSION`, `CURSOR_RIPGREP_PATH` and `CURSOR_USER_EMAIL`, plus the configured
`CURSOR_CONFIG_DIR`, `CURSOR_DATA_DIR` and `CURSOR_INVOKED_AS`. No invocation had a
nonempty `CURSOR_CONVERSATION_ID`, `CLAUDE_CODE_SESSION_ID`, `CURSOR_PLUGIN_ROOT`,
`CLAUDE_PLUGIN_ROOT` or `CURSOR_TRANSCRIPT_PATH`.

Base Iris identified the foreign runner before repository or hub work and returned
`{"permission":"allow"}` with exit 0 and empty stderr for all five Claude invocations.
The scratch hub had one Cursor Execution and one Cursor auto-claim for
`iris-502-probe.txt`, with zero Claude Executions or claims. The five Claude entries
in `hook-observed.log` were `cross-load: ran in a session of cursor`. Doctor displayed
the count of five on the Claude row and its existing plugin warning, even in the
settings-only run. The warning's per-project MCP setting could not control these hooks.

The new `claude-settings-*-windows.json` fixtures in
[`internal/hook/testdata/cursor/`](../../../internal/hook/testdata/cursor/) capture the
four Claude argv events above, selecting the Write for `PreToolUse`. Only `user_email`
was replaced. The fixture filenames use the event passed in argv.

This measurement covers the named version and Windows CLI print mode. It cannot
establish which hooks fire in the IDE, in other CLI modes, or on other operating
systems. Iris can skip the duplicate's work after launch and cannot prevent Cursor
from starting it.
