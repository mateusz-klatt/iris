# Cursor Agent hook launch on Windows

Measured on native Windows 11 with Cursor Agent `2026.11.22-e9042b2`, Git for Windows and Go
`go1.27.4 windows/amd64`. The CLI ran in print mode in a scratch Git repository. Its launcher,
login state, home, Cursor config directory and Cursor data directory were isolated from the
installed client. The probe recorded argv, stdin and the Windows process chain. A scratch Node
spawn observer recorded the shell and arguments even when the probe could not start.

## Cursor surfaces

| Surface and process environment | Shell and invocation | Result |
| --- | --- | --- |
| Cursor Agent print mode with Git Bash on `PATH` and a Git Bash `SHELL` hint | Git for Windows `bash.exe -O extglob -c`, with a Cursor state wrapper, `--` and the command as its arguments. Cursor separately uses `-O extglob -ilc` to capture shell state. | Cursor supplied a PowerShell bootstrap before the configured command. Bash rejected it near `(` before launching the probe. The fail-closed pre-tool control refused the edit. |
| Cursor Agent print mode with the same `SHELL` hint and Git Bash off `PATH` | Cursor attempted to resolve Bash. | `Can't find Bash`, with no hook process. |
| Cursor Agent print mode launched from native PowerShell with `SHELL`, `MSYSTEM` and `EXEPATH` unset, with and without Git Bash on `PATH` | Windows PowerShell with `-ExecutionPolicy Bypass -NonInteractive -File <scratch script>`. | The probe received JSON stdin and the Write completed in both runs. Git Bash on `PATH` alone did not select Bash in this environment. |
| Cursor Agent print mode launched from native PowerShell with `SHELL` set to the native `powershell.exe` path and no Git Bash session hints | The same Windows PowerShell file invocation. | The probe received a Write pre-hook payload and the edit completed. |
| Cursor Agent print mode launched from Git Bash with `env -u SHELL -u MSYSTEM -u EXEPATH timeout 60 cursor-agent.cmd -p …` | Git Bash still ran the hooks. The launch chain was Git Bash → `timeout` → `cmd`. | Bash reported `--: eval: line 1: syntax error near unexpected token '('` before the hook started. |
| Cursor IDE | Unmeasured. The IDE was absent on this host. | The Windows shell checks below cannot establish how the IDE prepares or launches hooks. |

In the Git Bash run, the command Cursor supplied started with an assignment using
`[System.Text.UTF8Encoding]::new($false)`. Its PowerShell pipeline reads a temporary payload file
with `Get-Content` and then calls the configured command. Bash stopped at the initial PowerShell
syntax. The same failure occurs when launched from Git Bash with `SHELL=/usr/bin/bash` and its
Git for Windows session environment. Cursor also uses `MSYSTEM` as a shell hint and `EXEPATH`
to locate Git Bash. A command in `hooks.json` cannot change this bootstrap. Clearing those three
variables inside Git Bash did not work in the follow-up probe with an MSYS ancestor. Launch
Cursor Agent from a native, non-MSYS parent such as Windows PowerShell or `cmd.exe`, with the Git
Bash hints absent. The successful direct launch was measured from native PowerShell. The
documented Cursor Agent JSON configuration has no terminal shell setting.
[Cursor CLI configuration](https://cursor.com/docs/cli/reference/configuration)

## Exact command checks

The standalone checks sent a JSON sentinel on stdin to the probe in a directory named `First Last`.
A pass required the expected argv, exact stdin and JSON stdout. The 8.3 form was the actual short
path returned by Windows, with backslashes and without quotes.

| Command | Git Bash `--noprofile --norc -c` | Windows PowerShell `-NoProfile -Command` | `cmd.exe /d /s /c` |
| --- | --- | --- | --- |
| `& 'C:\…\First Last\probe.exe' hook …` | Syntax error | Pass | Syntax error |
| `"C:\…\First Last\probe.exe" hook …` | Pass | Parse error | Pass |
| `"C:/…/First Last/probe.exe" hook …` | Pass | Parse error | Pass |
| Unquoted 8.3 path with backslashes | Backslashes consumed | Pass | Pass |

`iris integrate cursor` keeps the Windows PowerShell form `& 'C:\…\iris.exe' hook --client
cursor --event preToolUse`. It works under Cursor's measured PowerShell executor with spaces
in the binary path. Offline doctor runs the configured canary through PowerShell and reports
the Git Bash hints it observes in its own environment. This cannot establish how another
Cursor Agent process was launched or which executor the Cursor IDE uses.

## Installed hook proof

In the follow-up, an existing `&` hook registered and claimed a scratch edit when Cursor Agent
inherited native PowerShell without a Bash `SHELL`. The same hook failed to start from Git Bash
because the client bootstrap failed first. Iris controls only the launch of its own Cursor
child in `iris doctor --live`. The native `iris.exe` is the parent and omits `SHELL`, `MSYSTEM`,
and `EXEPATH` from that child's environment. Iris cannot control how users launch Cursor Agent
or which executor Cursor selects. Offline doctor sees only its own environment.

A scratch `iris doctor --live --client cursor --yes` run started from Git Bash with
`SHELL=/usr/bin/bash`, `MSYSTEM=MINGW64`, and `EXEPATH` pointing to Git for Windows. A process
trace showed all three variables absent in the Cursor child and showed Windows PowerShell
running the hook script. Doctor reported `hook fired: yes`, `claim reached the hub: yes`, and
`scratch file edited: yes`. The installed `&` commands were identical before and after. MCP
did not answer, so the overall live check still exited 1.

The fixture [`preToolUse-windows.json`](../../../internal/hook/testdata/cursor/preToolUse-windows.json)
is a real Write pre-hook payload from the probe in this measurement. The email and scratch root
were anonymized. Replay checks the tool call ID, verified conversation, workspace fallback and
Windows edit path.

Go `exec.Command` with the full path to a scratch copy of `cursor-agent.cmd` successfully ran
`--version`, `mcp enable iris` and a print-mode Write. This is host evidence for the `.cmd`
launcher discussion in [#484](https://github.com/mateusz-klatt/iris/pull/484). It cannot establish
that every batch file or argument list launches on Windows.
