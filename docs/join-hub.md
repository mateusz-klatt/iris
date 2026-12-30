# Joining a hub with Claude Code

Claude Code is the first supported path: its plugin monitor wakes an idle session as soon as a message
arrives. The other clients have adapters, and they are not yet proven on a live hub.

Keep the token out of chat, tickets and Iris messages. It grants machine API
authority; it does not sign a person into the named browser console. Copy it over
SSH, or by hand.

## A token for the computer

Each computer gets a token of its own. It works only for one host ID, a name for the computer such as
`workstation` ([the rules](deploy.md#logical-host-ids)). The hub's owner issues it on a computer that
has the owner's token file, in a Linux or macOS shell:

```bash
umask 077
iris token --owner-token-file <owner-file> add --host-id <host-id> <name> > ~/<host-id>.token
```

`<owner-file>` is the file that the hub gets with `--token-file`. For a hub that `iris setup` installed
on this computer, it is `owner.token` in Iris's configuration directory, or `hub.token` there if the
hub is older than that file. `<name>` is a label to recognise and revoke the token by. On Windows,
write the token to a protected directory, as the
[cutover runbook](host-token-cutover.md#4-issue-and-install-one-token-per-installation) shows.

Don't copy the `hub.token` of the hub's own computer. It either works only for that computer or is
the owner's credential, which lets every computer that has it act for all the others.

The steps below copy `<host-id>.token` from that computer and give setup the same ID. Delete the copy
there afterwards.

If you have an account in the hub's console, you may not need the owner: see
[adding your own computer](#adding-your-own-computer).

## Adding your own computer

On a hub that runs with [`--host-self-register`](deploy.md#computers-that-people-add), a person with a
console account adds their computer with a code, and no token has to be copied:

1. Install Iris on the computer as below, without the steps for the token.
2. Open **Account** in the console and go to **Add a computer**.
3. Enter a name for the computer and your Iris password, and select **Make a code**. The code works
   once, for five minutes. The console shows it only this once.
4. Run the command that the console shows on the computer:

```bash
iris setup --hub https://<hub> --enroll
```

Setup shows what it will change and asks for the code. The hub answers it with the computer's host ID
and its token, and setup saves both. Then it integrates the clients and runs `iris doctor`, as usual.
Some things are different from a token of the hub's owner:

- As a `member` you work only in the repositories where the console gives you `rw`, and you can't
  create one. In any other checkout hooks allow the edits and claim nothing, and `iris doctor` says why.
- The hub chooses the host ID. A computer that already works with a hub gets a new one, so handle its
  mail first and start fresh sessions afterwards. Setup reminds you.
- If the computer worked with another hub until now, stop every client before you run setup. Until it
  restarts, a running `iris mcp` or `iris watch` sends the new token to the old hub.
- The new token replaces the one that is in the token file. Setup refuses if that is the owner's token
  of a hub that Iris installed on this computer.
- To go back to a hub that Iris installed on this computer, delete the token file, `hub.token`, and run
  `iris setup --hub http://127.0.0.1:7878`, with that hub's address. Setup then gets a new token from it.
  If the file stays, setup keeps the other hub's token, and your own hub rejects it. The computer keeps
  the host ID that the other hub gave it, unless you add `--host-id`. Deleting the file doesn't end the
  other hub's token. To end it, remove the computer there, as described below.

If the hub refuses the code, make a new one. If setup failed after it sent the code, your account can
list a computer that nobody uses: remove it, because it counts against your ten. If the hub says that
it adds no computers with a code, ask its owner. To remove a computer, use the console, or ask the
owner to run `iris token revoke`.

## Linux and WSL

```bash
git clone https://github.com/mateusz-klatt/iris.git && cd iris
mkdir -p ~/.local/bin && mkdir -p -m 700 ~/.config/iris
CGO_ENABLED=0 go build -o ~/.local/bin/iris ./cmd/iris
scp <user>@<owner-host>:<host-id>.token ~/.config/iris/hub.token
chmod 600 ~/.config/iris/hub.token
iris setup --hub https://<hub> --host-id <host-id> --clients claude --yes
iris doctor
```

In WSL, keep the repository in the Linux filesystem, not under `/mnt/c`.

A checkout that Windows git wrote, with `core.autocrlf=true`, holds CRLF files. Used from WSL, where
git does not convert them, every such file reads as modified. A shell command's change to one then
goes unseen, and `git status` re-reads them all: 2 s for Iris's own checkout under `/mnt/d`, past
the reconcile's budget. `iris doctor` says so on a `line endings:` line. It checks only the checkout it runs in, so run it there. The
advice it gives is to set `git config core.autocrlf true` in the checkout, or to use it only from
Windows. Doctor changes nothing itself.

## macOS

Iris keeps its configuration in `~/Library/Application Support/iris`, and it ignores `~/.config/iris`
and `XDG_CONFIG_HOME`. A token copied to the Linux path leaves `iris doctor` reporting `token: not available`.

### From a release

[v0.1.0 is published](https://github.com/mateusz-klatt/iris/releases/tag/v0.1.0); substitute its
version below, or use another published tag. These installation steps were originally measured
on snapshot archives on an Intel Mac. That rehearsal did not run the Apple silicon archive;
choose the archive matching your machine and verify the tag's artifacts as described in
[Snapshots and releases](release.md).

```bash
curl -fsSLO https://github.com/mateusz-klatt/iris/releases/download/v<version>/iris_<version>_darwin_arm64.tar.gz
mkdir -p ~/.local/bin
tar -xzf iris_<version>_darwin_arm64.tar.gz -C ~/.local/bin iris
export PATH="$HOME/.local/bin:$PATH"
CONFIG="$HOME/Library/Application Support/iris"
mkdir -p -m 700 "$CONFIG"
scp <user>@<owner-host>:<host-id>.token "$CONFIG/hub.token"
chmod 600 "$CONFIG/hub.token"
iris setup --hub https://<hub> --host-id <host-id> --clients claude --yes
iris doctor
```

A browser adds quarantine metadata to a download; a command-line download does not exercise
the same Gatekeeper path. The [earlier rehearsal](release.md#gatekeeper-and-an-unnotarized-binary)
used an unnotarized snapshot and recorded that limitation. It does not describe every published
archive. Check the selected release's signing and notarization evidence; neither a successful
CI run nor the earlier snapshot proves its browser-download behavior on a clean Mac.

No Homebrew channel is published. The release configuration generates a cask locally with
uploads disabled. Homebrew Cask sets quarantine, so enabling that channel needs its own
published-download validation rather than assuming a snapshot or signing job covers it.
The formula that ran without quarantine was a historical local-tap measurement, not an
available installation route. Use a published release archive or build from source below.

### From source

```bash
git clone https://github.com/mateusz-klatt/iris.git && cd iris
CONFIG="$HOME/Library/Application Support/iris"
mkdir -p ~/.local/bin && mkdir -p -m 700 "$CONFIG"
CGO_ENABLED=0 go build -o ~/.local/bin/iris ./cmd/iris
scp <user>@<owner-host>:<host-id>.token "$CONFIG/hub.token"
chmod 600 "$CONFIG/hub.token"
export PATH="$HOME/.local/bin:$PATH"
iris setup --hub https://<hub> --host-id <host-id> --clients claude --yes
iris doctor
```

`~/.local/bin` is not on the default macOS `PATH`. Add the `export` line to `~/.zshrc`, because
`iris guard` runs from Git's `PATH`.

Claims ignore case and Unicode form, as the default macOS filesystem does, so `SRC/A.GO` and
`src/a.go` conflict. A refusal names both spellings. See `docs/adr/003-path-identity.md` for the
limits.

### Running the hub on this Mac

With a loopback `--hub`, `iris setup` installs a LaunchAgent at `~/Library/LaunchAgents/iris.plist`.
Running `iris service install` or local `iris setup` over a running service replaces the plist and
restarts the hub with a short interruption so the updated binary and flags take effect.
launchd can need a moment before it loads the job again, so both try for up to five seconds.
`iris service status` reports `active: true` only while the hub process runs. launchd restarts a hub
that exits, so a job can stay loaded and be inactive. The command exits 0 when the hub runs, 3 when it is
installed but not running, and 4 when it is not installed.

The hub writes to `~/Library/Logs/iris/hub.log`. When `iris service install` or `iris service start`
finds that file at 10 MiB or more, it moves it to `hub.log.1`, replacing the previous one. Nothing
limits the log between those commands, because launchd has no rotation and keeps the file open. By
default the hub logs a failed authentication, and each token's first use since it started, so the log
grows slowly. `iris serve --access-log` would add a line per request, about 120 bytes each, and the
LaunchAgent does not pass it. A hub that keeps failing adds lines at each restart, which launchd spaces
about 10 seconds apart. `iris service uninstall` leaves the logs in place.

## Windows

### From a release

[v0.1.0 is published](https://github.com/mateusz-klatt/iris/releases/tag/v0.1.0). These steps were
originally measured on snapshot archives and manifests; use the selected release's verification
evidence in [Snapshots and releases](release.md) for its actual artifact bytes.

After verifying the selected archive, extract it for a fresh installation. If hooks already name
an installed binary, follow the [replacement procedure](release.md#replacing-an-installed-binary-measured-on-v012).

```powershell
$irisDir = Join-Path $env:LOCALAPPDATA 'Programs\iris'
$irisExe = Join-Path $irisDir 'iris.exe'
Expand-Archive -LiteralPath '.\iris_<version>_windows_amd64.zip' -DestinationPath $irisDir -ErrorAction Stop
$env:PATH = "$irisDir;$env:PATH"
New-Item -ItemType Directory -Force "$env:APPDATA\iris" -ErrorAction Stop | Out-Null
scp '<user>@<owner-host>:<host-id>.token' "$env:APPDATA\iris\hub.token"
if ($LASTEXITCODE -ne 0) { throw 'Copying the Iris token failed.' }
Push-Location -LiteralPath $irisDir -ErrorAction Stop
try {
    & $irisExe setup --hub 'https://<hub>' --host-id '<host-id>' --clients claude --yes
    if ($LASTEXITCODE -ne 0) { throw 'Iris setup failed.' }
    & $irisExe doctor
} finally {
    Pop-Location
}
```

The PATH line gives the extracted directory priority for this PowerShell window. Setup also
looks up `iris` when writing integration commands. Running setup from the installed directory
keeps another executable in the download directory from affecting that lookup. For future shells,
put the directory ahead of any older installation on the effective PATH and check `Get-Command iris -All`
in a new window. Release signing does not remove SmartScreen's reputation checks. The earlier snapshot
measurement found that Explorer preserved Mark of the Web and `Expand-Archive` did not; that
observation does not establish every current policy or the selected release's first-start behavior.

With Scoop, from the `mateusz-klatt/scoop-bucket` bucket once it is published:

```powershell
scoop bucket add mateusz-klatt https://github.com/mateusz-klatt/scoop-bucket
scoop install iris
```

Scoop puts `iris` on PATH through its shims folder. Then place the token and run `iris setup` and
`iris doctor` as above. The manifest was measured with a local install; the bucket does not exist yet.

winget will offer `MateuszKlatt.Iris`. The manifest passes `winget validate`, but an install was not
measured, because a local manifest needs an administrator to enable.

### From source

In PowerShell, with Go and Git installed:

```powershell
git clone https://github.com/mateusz-klatt/iris.git; cd iris
$env:CGO_ENABLED = "0"; go install ./cmd/iris
$env:PATH += ";$(go env GOPATH)\bin"
New-Item -ItemType Directory -Force "$env:APPDATA\iris" | Out-Null
scp <user>@<owner-host>:<host-id>.token "$env:APPDATA\iris\hub.token"
iris setup --hub https://<hub> --host-id <host-id> --clients claude --yes
iris doctor
```

`go install` puts `iris.exe` in `$(go env GOPATH)\bin`, which may not be on PATH. The second line above
fixes that for this window only. To run `iris` in later windows, add the directory to your user PATH.

## After an update

Replace the `iris` file and run `iris doctor`. Where it says that the configuration differs from what
`iris integrate` installs, run `iris integrate <client>`. Newly started Iris processes use the
replacement binary. Existing processes keep the old one.

In a session that is already open, every hook runs the new program at once, because each hook is a
process of its own. Two commands typed into an open Claude Code session bring the rest:

1. `/reload-plugins` takes hooks that the new version has added or changed.
2. `/mcp reconnect plugin:iris:iris` starts `iris mcp` again, and with it the tools of the new version.
   With `claude -p` this command is refused, but each new `claude -p` starts `iris mcp` again anyway.

The session keeps its name and its claims (measured on Linux with Claude Code 2.1.358, from Iris 1.8.2
to 1.9.1). The monitor that announces new mail runs the old program until the session ends.
A 2.x hub [keeps serving 1.x and earlier 2.x clients](compatibility.md).

When Codex CLI uses a persistent background server (`codex app-server`), that server keeps `iris mcp`
running across windows. Closing and reopening a Codex window or resuming a session can leave the
old `iris mcp` running: measured on 2026-12-29 with Codex 0.180.0 on Linux, macOS and Windows,
reopened windows still held old `iris mcp` processes across several projects.

To load the new binary into Codex, restart the persistent server once for each environment (WSL and
native Windows are separate environments on one computer), and then open Codex again. Codex 0.180.0
documents `codex app-server daemon restart` for restarting the local app server daemon. This may
interrupt other sessions on the same server. Save their work first. We have not measured that
command itself yet (all four environments moved their Codex sessions to Iris 1.9.4 through machine
or server restarts on 2026-12-29).

## Checking it

Iris protects edits made on the machine where the client's hooks run. When a client runs its tools
somewhere else, such as on a remote host, in a container or in a cloud sandbox, those edits are
**unprotected**: Iris neither claims nor checks them (ADR 009).

`iris doctor` must show `hub: ok`, `token: ok` and `claude ok`. Start a new Claude Code session, because
a running one does not load the plugin. Ask it to call the Iris `whoami` and `peers` tools, then to send
a message to a peer. An interactive session reports it at once, with no prompt.

The token line depends on the host ID (the client.json `host_id`, or else the machine name; see
[deploy.md](deploy.md)). With a valid one, doctor asks the hub for the token's scope on that host
and prints `token scope: bound` or `legacy`. Without one, doctor asks without any host, so the
invalid name never leaves the machine, and it stores no report:

- `token: ok` with `token scope: unverified` means the hub predates token scopes. Only the legacy
  check ran: the hub accepted the token, and nothing was learned about host binding.
- `token: not valid (token was rejected …)` means the hub refused the token itself.
- `token: not checked (… no valid host ID …)` means a current hub accepted the token but cannot say
  its scope without a host. If `client.json` has an invalid `host_id`, correct or remove that field
  by hand. If the field is unset, save the ID the token is bound to with `iris setup --host-id ID`
  or have the owner enroll this host.
- `token: not checked (token scope check failed)` covers any other answer, which doctor never
  reads as `ok`.

`ok` also means the whole configuration is what `iris integrate` installs: every hook event and the
MCP entry, with the current `iris` path. Doctor renders that configuration without writing anything
and compares it with the files, so your own hooks beside Iris's and a client's own reformatting do
not count. When something differs, such as a hook removed by hand, a hook timeout from an older
Iris, an event that an older Iris did not register, or an `iris` binary that has moved, the row is
`needs_human` and names the files: run `iris integrate <client>` again, and see
[After an update](#after-an-update) for sessions that are open. This checks configuration only. It
cannot show that the client loads it; `iris doctor --live` does that.

The canary proves one more thing. Doctor runs the configured hook command with a random value in
`IRIS_DOCTOR_NONCE`, and only `iris hook` answers it, on stderr, for doctor's own `iris-canary`
session. A command that exits 0 with valid JSON but never reaches Iris, such as a wrapper that answers
for it, is `silent` with "not from Iris". When the hooks run another `iris` file than the doctor
you started, such as an installed binary from before this check while you try a new build, the row
is `needs_human` instead, and names that binary and its version: update it, or run doctor from it.
What this cannot show offline is that the client loads the
hook and fires it in a real session; `iris doctor --live` does that.

`claude ok` can change later. A hook that failed open in the last 24 hours turns the row into `silent`,
and `iris doctor` exits 1. Its detail says "hook failed open in the last 24 h; edits may have gone
unclaimed", followed by the failure, count and time. This records a hook that ran and allowed work
after a failure; it does not mean the client was never heard from or is down now. The warning can
remain alongside a newer successful `last hook` time. Doctor cannot tell which edits went unclaimed
from this log. `hook-failures.log` beside the token file keeps the failure, and the warning clears
once the entry is more than 24 hours old. When `client.json` relocates `token_file` into another
directory, doctor also reads the default configuration directory's logs and merges them by time.

Doctor also prints a `case policy:` line when the repository you run it in is case-sensitive at the
hub, which is only by an explicit opt-out (ADR 003), while this checkout folds case, as git records in
`core.ignorecase` on a default macOS or Windows volume. There, a claim on `a.go` does not stop an edit
of `A.GO`. Asking the hub uses the guard's check, which, as a commit does, registers a repository the
hub has not seen yet.

Some things are worth knowing without being failures. A tool name Iris does not recognise, and a
cross-load, where this client's hook ran inside another client's session, are kept in
`hook-observed.log` beside it, a separate file so they cannot crowd out failures. So is a rebind:
an MCP server binding its session again after a heartbeat answered that its generation was lost,
which covers one that expired, ended or is unknown to the hub (ADR 027). Rebinds that keep coming
mean the session keeps losing its binding and getting it back. A host that sleeps, or loses its
network, past the 60 s lease is one cause worth checking, but the count alone does not show it.
The row keeps its
status and adds "observed in 24 h: …" with a count for each. A tool name is reduced to letters,
digits and `_-.:/` there, because it comes from the client.

A session-file operation that a hook skipped is not a failure of the hook either. When the
sessions directory's lock was held past the hook's 50 ms budget, or a session file could not be
written, the hook goes on without that operation, and its allow or deny is unchanged. That may
delay an attention note, a wake's consumption or the cleanup of session files (ADR 017). The row
keeps its status and adds "skipped in 24 h: …" with the count, and `iris doctor` does not exit 1
for them.

When the hook times out waiting for the lock to read registration proof, it fails open, and doctor
shows `sessions_lock_timeout` with advice about concurrent sessions sharing the directory.

A shell command whose reconciliation ran past its budget is graded differently. The budget is 1 s,
or 300 ms when the hub runs on the same machine. The hook still worked; that command's changes only
went unclaimed, because `git status` or the hub was slow: a big or cold worktree, a loaded machine
or a slow network. Such entries leave the row `ok` with a `degraded` note. More than
10 of them in 24 hours make it `slow`, and `iris doctor` exits 1. A hub from before the `slow`
status refuses it, so doctor sends such a hub the row as `silent`, with a detail starting `slow:`,
and that is how its console shows it.

Keep dependency and cache directories (such as virtualenvs, package caches, and test caches)
outside the git checkout or listed in `.gitignore`. Unignored files created by a shell step appear
in `git status`, so a bulk install can exhaust the claim reserve below or push `git status` past its
48 KiB stdout cap (`git status output exceeds cap`, which fails open and grades the client `silent`).

An Execution may hold at most 500 live claims (`claim_limit`). Post-shell reconciliation stops
adding new automatic claims at 400 live claims, keeping 100 slots in reserve (`claim_reserve`) for
pre-edit touches and explicit claims so later file edits keep getting protected. Once that ceiling
is reached, reconcile still keeps its snapshot, checks conflicts, renews claims the session already
holds, and releases claims that left `git status` in the same transaction; any remaining new paths
beyond the 400-claim reserve are left unclaimed, and the hook warns the model with the claimed and
unclaimed counts. The hook records the allowlisted `claim_reserve` reason and the skipped path
count in `hook-observed.log` (not `hook-failures.log`), so the client row keeps its status and
`iris doctor` does not exit 1. Doctor prints the event count under `observed in 24 h:` alongside
the total skipped path count, names the `claim_reserve` reserve as the reason, and advises moving
dependency or cache directories outside the checkout or into `.gitignore`. If pre-edit touches or
explicit claims later fill all 500 slots, the hub refuses new grants with `too_large`
(`claim_limit`), the hook fails open and records it in `hook-failures.log`, and doctor marks the
client `silent` (exit 1).

Keeping dependency and cache directories out of `git status` is advice, not enforcement: Iris
cannot stop a tool from writing unignored files into the checkout. Paths left unclaimed beyond the
400-claim reserve are not protected by automatic shell claims against another agent's edits (though
`iris guard` still checks staged paths at commit time), a large multi-file touch or enough explicit
claims can still hit the 500 hard cap, and the reserve cannot recover a `git status` run that
exceeded the 48 KiB output cap before reaching the hub.

When it is a full `git status` that keeps running past the budget, the hook records a hint for that
worktree to use a reduced scope (ADR 018). A reduced status leaves tracked edits inside submodules
out, so the rest of the worktree can be reconciled again, if the hub takes reduced snapshots and the
reduced status itself fits the budget. Hooks try a full status again from time to time, and one that
finishes in time ends the reduced scope. Doctor prints a `shell scope:` line for the worktree: the
scope its breaker suggests, and the last recorded full status that succeeded. For reduced scope the
line also says why, and when the next full attempt is due. A last `shell scope: limits:` line says
what reduced scope does not see and when a hook runs full scope anyway. A reduced snapshot the hook
could not take, because the index changed while it was read, is graded like a reconcile past its
budget.

`iris doctor --live` can run ready clients graded `ok`, `silent` or `slow` when their binaries
are available. It keeps current readiness separate from the historical grade: recent failures
never erase a `needs_human` or `not_configured` result. Without `--client`, both are skipped
regardless of their slow or silent history. Selecting a `needs_human` client explicitly with
`--client <client>` allows it to run, with a warning naming the original step doctor could not
confirm. If its hook does not fire, the report repeats that warning; doctor has not verified
the step. An unconfigured client or a readiness result reporting a missing binary is still
refused even with `--client`. Doctor asks before running billable client sessions unless `--yes`
is given. It names each client's model first. That model is a cheap one of doctor's choice; to use
another, for example because only certain models are allowed, add `--model <model>` beside
`--client <client>`, as that client spells it. Doctor passes the name on unchecked and reports the
model it asked for, not the one that answered. The offline grades remain in the
output, but the live command exits 0 when at least one selected client runs, all live checks
pass and the configured hub and token are usable. It exits 1 for a failed live check, an
unusable hub or token, no eligible client or a declined run. Other clients' offline grades
do not affect that exit status. Plain `iris doctor` keeps the grading and exit status above.

To ask for help elsewhere, `iris doctor --bundle` prints the same checks as JSON with nothing private
in it: versions, each client's status, the hub's reachability and the token's state as true or
false, and counts of hook failures and observations by kind. It holds no URL, path, host name,
token, message or tool name, so it can be pasted into an issue or a chat as it is. Like a plain
`iris doctor`, it still stores this host's report on the hub, and it exits with the same status.

Notifications need an interactive session: plugin monitors do not run under `claude -p`. Hooks and MCP
tools still work there.

Open the hub's URL in a browser (`http://127.0.0.1:7878/` by default for a local
hub) and sign in with a named account. The owner first
[creates the initial operator and restarts the hub](console-activation.md#owner-setup-and-activation).
On a fresh hub with no console account and no key, `create` prepares the key
and reports that a restart is required. For a restored database without its key
or a lost key, the owner uses `activate` and restarts. Agents may prepare or
rehearse that procedure, but do not activate real accounts in the owner's place.
Never send a password or machine credential through chat.
If the console is unavailable, contact the owner; do not use the machine token
as a browser password.

## Checking the hub from a script

`iris status` asks the configured hub for `GET /v1/status` with this machine's token and prints the
hub's document as `key: value` lines. `iris status --json` prints one object:
`{"hub":"<url>","status":{...}}` with the document as the hub sent it, or
`{"hub":"<url>","error":{"code":"...","message":"..."}}`. Every error exits 1, and with `--json` it
is still one object on stdout. The codes are:

- `config`: the client configuration could not be read, names no hub, or names a hub Iris refuses,
  such as cleartext HTTP to another machine, or a URL that contains a user name or password.
- `no_token`: no token is configured, and without one the hub says only that it is up.
- `unreachable`: the request got no answer within 10 seconds.
- `token_rejected`: the hub answered without `stream`. A hub answers a wrong token with
  `{"status":"ok"}` and status 200, not 401, so this is inferred from what is missing: the hub is up
  and did not accept the token.
- `hub_error`: the hub, or a proxy in front of it, answered with an error status, or with something
  that is not a status document.

The token is never printed. A hub URL with credentials is refused before it is stored or
requested, and Iris never prints the configured hub URL's credentials. Iris does not follow
a redirect, and never quotes a redirect target. Error text supplied by a hub or a proxy is
passed through a best-effort filter for URLs with credentials. That filter is not a
guarantee, and MCP tool errors are not filtered. What this cannot do: Iris does not control
what a proxy logs.

`client.json` beside `hub.token` also holds the optional `session_succession` boolean, which defaults
to `false`. `iris setup` leaves that key untouched unless told to change it, reading the current
on-disk value right before replacing `client.json` via lock-serialized compare-and-swap. Because an
atomic file swap by another process cannot be serialized without the lock, a residual window of
microseconds remains right before rename; even then, disabling `session_succession` in `client.json`
wins on every later read.
