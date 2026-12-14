# Host-token cutover

Use this runbook to move an existing hub from compatibility to enforcement
under [ADR 040](adr/040-host-bound-tokens.md). The owner approves the window
and handles production secrets. An agent can check the inventory and exercise
coordination. Keep token values out of command arguments, terminals, chat,
Iris messages and tickets. Copy protected files through a private channel.

## Who does what, and what was rehearsed

The agent can inventory installations, check doctor and exercise coordination.
The owner handles these actions in order:

1. Check the owner inventory and take a private backup (steps 1–2).
2. Approve a short restart and separate the hub's owner file if it is shared
   with the local client (step 3). Skip the restart if the files are already separate.
3. Issue and transfer tokens, install them after staging checks, and remove old
   owner copies from clients (step 4). Revoke legacy labels after their last
   consumer passes the live checks (step 5).
4. Approve the cutover window, stop the hub, rotate the owner secret, and start
   with enforcement (step 6). Check owner access and console sign-in (step 7).

Only steps 3 and 6 interrupt the hub in a planned cutover. In each, downtime
runs from the stop until the hub is ready again. Step 8 covers recovery if needed.

`TestCompatHostTokenCutover` passes with real Iris binaries against scratch hubs
on native Windows and macOS, and on Linux in the `compat` job. It uses v0.1.15,
v0.1.17, v0.1.19 and current.

The container commands of steps 1, 2, 4, 6, 7 and 8 were run on 2026-12-12 with
Docker Compose against a scratch hub, in an image without a shell. They have not
been run against a production deployment, and that hub had no console key or
clients. The service managers, moving a container's owner file in step 3, WSL,
wake and console sign-in were not exercised.

## 1. Inventory the hub and installations

Use an enforcement-aware Iris release on the hub and a current CLI for
inventory and doctor. Record the deployed version, service or image, listen
address, database, owner file, console key and marker paths. Keep the existing
public URL, proxy, TLS and console settings.

The Unix examples use these paths. Substitute the recorded values. Run the
networked owner commands from a profile with the correct hub URL.

```sh
db=/srv/iris/iris.db
owner=/srv/iris/owner.token
client_token=/srv/iris/client/hub.token
key=/srv/iris/iris.db.console.key
marker=/srv/iris/host-tokens
listen=127.0.0.1:7878
iris version
```

Expect the planned release. Stop if the deployed release or paths differ.
The default key path is the database path plus `.console.key`. The default
marker is `host-tokens` beside the owner file. Use the actual paths if
`iris serve` overrides either one.

A started service can report `active: true` before the hub answers, or while it
is about to refuse. Define this check and use it after every start:

```sh
wait_hub() {
  for _ in $(seq 30); do
    iris healthcheck --url "http://$listen/v1/status" 2>/dev/null && return 0
    sleep 1
  done
  echo "the hub did not answer" >&2
  return 1
}
```

On Windows, set the same paths as PowerShell variables: `$Db`, `$Owner`, `$Key`,
`$Marker`, `$Listen`, and `$Backup` in step 2. `iris service install` restarts a
running managed hub (with a short interruption) and waits for it to answer there.

**Owner.** Use the *current* owner path, even if it is still named `hub.token`.

```sh
iris token --owner-token-file "$owner" list
```

For a container, the owner file exists only in the volume. Run the owner
commands inside the running container instead, so the secret stays there:

```sh
owner_in_container=/data/owner.token
hub_in_container=http://127.0.0.1:7878
owner_token() {
  docker compose -f iris-compose.yml exec -T -e IRIS_HUB_URL="$hub_in_container" iris \
    /iris token --owner-token-file "$owner_in_container" "$@" </dev/null
}
owner_token list
```

Use the actual owner path and the address the hub listens on inside the
container. From here on, replace `iris token --owner-token-file "$owner"` with
`owner_token`. The output of
`owner_token add` goes to the host's shell, so the redirection in step 4 writes
the new token to a private file on the host.

Expect `host_token_mode` with `"compatibility"`, the owner's
`legacy_owner_last_machine_use`, and one row per label. Each row starts
with its label and `active` or `revoked`. Read `host_id`, `last_used`,
and `last_machine_use` where present. Times are UTC. `never` means the
hub has no timestamp. A missing mode means the response lacks policy
metadata. Confirm the CLI version, URL and owner path before proceeding.
If the hub already reports `"enforced"`, use the post-cutover checks.

Run `iris doctor` on every installation. Expect `hub: ok` and record the
local host ID from the token scope line. Check the effective configuration
under the account that runs the client, including GUI, WSL and service
accounts. A mismatch or unavailable scope needs investigation before issuing
its replacement. List idle installations and wake-only clients too. No
recent legacy use cannot establish that an idle client has migrated.

A client whose `hub.token` holds the owner secret has no row in the list. Only
`legacy_owner_last_machine_use` hints that one exists, and it cannot say which
or how many. `token scope: legacy` in doctor marks a client on the owner secret
or on an unbound label. Give each of them a bound token in step 4.

Keep the exact logical ID each installation already sends. Windows and WSL
on the same PC keep the shared ID `home` and receive distinct labels
`home-windows` and `home-wsl`. This preserves existing sessions, mail and
claims. Each label can be revoked separately. Either installation can act for
the other installation's sessions because they share an ID. Giving one a
different ID later is a [host rename](deploy.md#logical-host-ids). Start fresh
sessions under the new ID. Old handles, mail, claims and local session proof
do not move to it.

## 2. Take a private backup

**Owner.** Take a new snapshot here and repeat this step immediately before
the cutover window. Keep each snapshot in a new protected directory on
independent storage. Record its time and which marker was present.
Set `backup_key` and `backup_marker` to the recorded `key` and `marker` paths;
use an empty value only after confirming that file is absent.

```sh
backup="/mnt/private-backup/iris-$(date -u +%Y%m%dT%H%M%SZ)" && (
  set -eu
  umask 077
  backup="$backup"
  db="${db:?}"
  owner="${owner:?}"
  backup_key="$key"       # set to "" only after confirming no console key exists
  backup_marker="$marker" # set to "" only after confirming no marker exists
  mkdir -m 700 "$backup"
  iris admin backup "$db" "$backup/iris.db"
  install -m 600 "$owner" "$backup/owner.token"
  if [ -n "$backup_key" ]; then
    install -m 600 "$backup_key" "$backup/iris.db.console.key"
  else
    echo "skipped console.key (deployment has none)"
  fi
  if [ -n "$backup_marker" ]; then
    install -m 600 "$backup_marker" "$backup/host-tokens"
  else
    echo "skipped host-tokens (deployment has none)"
  fi
  iris admin restore-check "$backup/iris.db" "$backup/check"
)
```

The backup prints the schema and table counts. Expect the restore check to
pass and leave the archived database unchanged. Stop if the block fails.
Archive service settings and, for containers, the compose file and image digest privately. A live database
file copied by itself can omit WAL data. Use `iris admin backup`.

For a container, match `db_in_container`, `key_in_container` and
`marker_in_container` to the running container's arguments and state, with
`owner_in_container` from step 1 (updated in step 3 if moved). Use an empty
value for the key or marker only after confirming that file is absent.

```sh
backup="/mnt/private-backup/iris-$(date -u +%Y%m%dT%H%M%SZ)" && (
  set -eu
  umask 077
  backup="$backup"
  snapshot="/data/iris-cutover-$(date -u +%Y%m%dT%H%M%SZ).db"
  db_in_container=/data/iris.db
  owner_in_container="${owner_in_container:?}"
  key_in_container=/data/iris.db.console.key # set to "" only after confirming no console key exists
  marker_in_container=/data/host-tokens      # set to "" only after confirming no marker exists
  mkdir -m 700 "$backup"
  compose() { docker compose -f iris-compose.yml "$@"; }
  compose exec -T iris /iris admin backup "$db_in_container" "$snapshot"
  compose cp "iris:$snapshot" "$backup/iris.db"
  compose cp "iris:$owner_in_container" "$backup/owner.token"
  if [ -n "$key_in_container" ]; then
    compose cp "iris:$key_in_container" "$backup/iris.db.console.key"
  else
    echo "skipped console.key (deployment has none)"
  fi
  if [ -n "$marker_in_container" ]; then
    compose cp "iris:$marker_in_container" "$backup/host-tokens"
  else
    echo "skipped host-tokens (deployment has none)"
  fi
  chmod 600 "$backup"/*
  iris admin restore-check "$backup/iris.db" "$backup/check"
)
```

Verify the database and owner token in the protected directory, along with
the console key and marker if present. Stop if the block fails.

This leaves `/data/iris-cutover-*.db` in the volume, and the Iris image has no
command to delete it. It holds the token digests from before the cutover. Never
restore it without step 8. Have the owner remove it later with the helper image
from step 6, by its exact name, once the copy on the host has passed its check.
See the [container deployment backup](deploy.md#deploying-the-public-hub-from-a-release-image).

On Windows, run the same `iris admin backup` and `iris admin restore-check`
commands with Windows paths. Set an owner-only ACL on the backup directory
before copying with `Copy-Item -LiteralPath $Owner -Destination
"$Backup\owner.token"`. Use the same command for the console key, deployment
marker if present, and service settings. The ACL example in step 4 applies
to the directory as well. Check the ACL and backup before proceeding.

## 3. Separate the hub owner file from the local client

**Owner.** If the hub reads the local client's `hub.token` at startup,
copy it to a new owner-only path before replacing the client's file. Until
now `$owner` names that shared file. Keep the same secret in this step, and
choose a new path that does not exist. `iris service install` restarts the
managed hub with a short interruption so the running process switches to the
new path. On a user-managed service:

```sh
owner_new=/srv/iris/hub-owner.token
test ! -e "$owner_new" &&
  install -m 600 "$owner" "$owner_new" &&
  iris service install --listen "$listen" --db "$db" --token-file "$owner_new" --require-host-tokens=false &&
  wait_hub &&
  iris token --owner-token-file "$owner_new" list &&
  owner=$owner_new && marker="$(dirname "$owner_new")/host-tokens" ||
  echo "STOP: the owner file was not separated"
iris service status
```

Expect the list, no `STOP` line, and `active: true`. Record the new owner path for
later backups. The default marker path is now `host-tokens` beside the new owner
file. If a custom service sets `--host-token-marker`, keep recording that path.

After a `STOP`, do not continue to step 4. If the new path already existed,
nothing has changed. Choose another path. If the service fails on the new file,
reinstall it with the previous `--token-file`. The shared file still holds the
owner secret, because nothing has replaced it yet.

On Windows, copy into an owner-only directory using the ACL procedure in
step 4. Check first that the new path does not exist, run `iris service install`
with the new `--token-file` (stop any unmanaged hub on that address first if
install reports one), then `iris service status`, and stop at the first failure. Run the
owner list with the new file. Only when it succeeds, set `$Owner` and `$Marker`
to the new paths.

On a container, stop it as in step 6. Use the helper command there with the
protected copy of the current owner file as its source and the new path as its
target. Change the `--token-file` argument to the new path, keep the existing
console key and all other settings, and recreate the container. Set
`owner_in_container` to the new path, wait until
`docker compose -f iris-compose.yml ps iris` shows `healthy`, and run
`owner_token list`.

If the hub and the local client already use separate files, skip this step and
its restart. The two files can still hold the same value, which makes that
client an owner-token user. It needs its own bound token in step 4 like any
other installation.

## 4. Issue and install one token per installation

**Owner.** Verify the exact ID out of band. On the owner station, repeat
the following commands with a unique label and a new staging filename.

```sh
umask 077
mkdir -m 700 "$HOME/iris-cutover-stage"
(set -C; iris token --owner-token-file "$owner" add --host-id home home-windows > "$HOME/iris-cutover-stage/home-windows.token")
(set -C; iris token --owner-token-file "$owner" add --host-id home home-wsl > "$HOME/iris-cutover-stage/home-wsl.token")
iris token --owner-token-file "$owner" list
```

Create the staging directory once. The mint commands should exit zero with
no token displayed. Expect both labels active with `host_id="home"`.
Adding a label that is already active is refused with `conflict`. Keep the
installed credentials in place and reconcile the inventory if issuance fails.
If issuance succeeded but the staged file was lost, revoke that label and
issue a replacement. Transfer each staged file to its own
installation's owner-only directory, for example `scp "$stage"
operator@client.example.net:iris-cutover-stage/home-wsl.token` after the
recipient creates the private directory. Use an approved private transfer
for native Windows. Remove staging copies once verification succeeds.

On WSL or Linux, set
`client_token="${XDG_CONFIG_HOME:-$HOME/.config}/iris/hub.token"` for
the default path. Run the following in the WSL distribution or Linux account
that uses the credential. Store it on that account's local filesystem.
On macOS, set
`client_token="$HOME/Library/Application Support/iris/hub.token"`.
On the hub's machine, use its **client** path after step 3. For a managed
client, run the same commands as its service account, using the path that
the service resolves. Kimi and Antigravity use the OS account's pinned
`hub.token` for wake. On Linux and WSL that is under the account home at
`.config/iris`, regardless of `XDG_CONFIG_HOME`. On macOS it is under the
account's `Library/Application Support/iris`. On Windows it is under the
account profile's `AppData\Roaming\iris`, even if `APPDATA` points
elsewhere. Keep that file for pinned wake. For any custom installation use
its effective `token_file` path.

The temporary `IRIS_TOKEN_FILE` points both commands at the staged token and
makes them look for `client.json` in the same directory. Check that the adjacent
profile has this installation's hub URL and logical ID. If the normal profile
is elsewhere and there is no adjacent `client.json`, put a temporary copy
there for these checks. Leave any existing profile in place. Check any
`IRIS_HUB_URL` override too. It takes precedence over the profile.

```sh
stage="$HOME/iris-cutover-stage/home-wsl.token"
install -m 600 "$stage" "$client_token.new"
IRIS_TOKEN_FILE="$client_token.new" iris doctor
IRIS_TOKEN_FILE="$client_token.new" iris token list
```

Require the staging copy to succeed. Expect the intended hub, `token: ok`
and `token scope: bound` with the expected ID. The list command must fail
with `forbidden`. That refusal confirms the staged token lacks owner access.
If either check differs, leave the original file in place and compare the
profile and ID with the inventory. Remove any temporary profile copy before
the final doctor run. Only after both checks pass:

```sh
mv -f "$client_token.new" "$client_token"
iris doctor
```

Expect the same hub and bound scope from the ordinary configuration. If the
post-replacement check differs, compare the effective token path, hub URL and
host ID with the staging check. Restore a previously working client token
only while the hub still accepts it, or have the owner issue the right binding.
A current client can save its existing ID
with `iris setup --host-id home` using its usual flags. Read the plan before
confirming. Leave the ID unchanged. Older clients use the OS hostname and
need an upgraded binary if they must send a different ID.

**Owner.** On native Windows use PowerShell 7 and a local NTFS path. Stage
the incoming file inside a directory accessible only to the client account.
Set its ACL before transferring it. For the default Iris token path:

```powershell
$Token = Join-Path $env:APPDATA 'iris\hub.token'
$StageDir = Join-Path $env:USERPROFILE 'iris-cutover-stage'
New-Item -ItemType Directory -Path $StageDir -ErrorAction Stop | Out-Null
$Sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
$Acl = [Security.AccessControl.DirectorySecurity]::new()
$Acl.SetOwner($Sid)
$Acl.SetAccessRuleProtection($true, $false)
$Acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new(
    $Sid, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
Set-Acl -LiteralPath $StageDir -AclObject $Acl -ErrorAction Stop
Get-Acl -LiteralPath $StageDir | Format-List Owner,AccessToString
```

Expect only the client account in the access list. Stop if another identity
has access.

If this Windows machine is the owner station, issue each token here in place of
the Unix commands above. The file inherits the directory's access list:

```powershell
$Issued = Join-Path $StageDir 'home-windows.token'
if (Test-Path -LiteralPath $Issued) { throw 'This staging file already exists.' }
iris token --owner-token-file $Owner add --host-id home home-windows |
    Set-Content -LiteralPath $Issued -NoNewline -ErrorAction Stop
if ($LASTEXITCODE -ne 0) { throw 'The token was not issued.' }
```

If writing the file fails, the label may already be active without a saved
token. Run the list, revoke that label and issue it again.

After private transfer to `$StageDir\home-windows.token`, stage
beside the destination and explicitly protect that file before copying the
secret into it. The same adjacent-profile and URL checks apply. If recovering
a failed attempt, choose a fresh staging name.

```powershell
$Next = "$Token.new"
New-Item -ItemType File -Path $Next -ErrorAction Stop | Out-Null
$FileAcl = [Security.AccessControl.FileSecurity]::new()
$FileAcl.SetOwner($Sid)
$FileAcl.SetAccessRuleProtection($true, $false)
$FileAcl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($Sid, 'FullControl', 'Allow'))
Set-Acl -LiteralPath $Next -AclObject $FileAcl -ErrorAction Stop
Get-Acl -LiteralPath $Next | Format-List Owner,AccessToString
[IO.File]::WriteAllBytes($Next, [IO.File]::ReadAllBytes((Join-Path $StageDir 'home-windows.token')))
$SavedTokenFile = $env:IRIS_TOKEN_FILE
try {
    $env:IRIS_TOKEN_FILE = $Next
    iris doctor
    iris token list
} finally {
    Remove-Item -LiteralPath Env:IRIS_TOKEN_FILE -ErrorAction SilentlyContinue
    if ($null -ne $SavedTokenFile) { $env:IRIS_TOKEN_FILE = $SavedTokenFile }
}
```

Expect the intended hub, `token: ok` and `token scope: bound (local host "home")`.
Expect list to fail with `forbidden`. If either check differs, leave the original
file in place. Remove any temporary profile copy before the final doctor run.
Only after both checks pass:

```powershell
[IO.File]::Move($Next, $Token, $true)
Get-Acl -LiteralPath $Token | Format-List Owner,AccessToString
iris doctor
```

Expect an owner-only ACL after replacement, then `token: ok` and
`token scope: bound (local host "home")`. Stop on an ACL or replacement
error. If a reader holds the old file open, retry after that request or
stop the affected client under its normal supervisor. Keep the same path.

**Owner.** After the checks pass, remove every remaining copy of the old owner
secret from the client, including old `scp` files, saved token files and client
backups. Keep the hub's designated owner file and the protected recovery archive
in owner custody, outside the client profile.

## 5. Exercise each client and revoke legacy labels

In a test repository, start a session in the installed client and check
for its Iris handle. Use the client's normal edit tool to write
`iris-cutover-check.txt`. Call MCP `whoami {}` and `claims {}`. Expect the
same execution and a claim for that exact file. From a peer session call
`send {"to":["<agent-name>"],"subject":"cutover check","body":"probe"}`.
Expect the receiving watch to announce new mail and `inbox {}` there to
return the subject. Also exercise the installed wake path if that
installation uses it. Keep an existing session open when testing a
same-path rotation. Hooks, MCP and heartbeats read the replacement on their
next request.
An open watch keeps its original bearer until it reconnects. Restart the
watch through its normal client to check the replacement before revocation.
A revoked named token closes its open watch. A still-running watch can
reconnect with the replacement. Restart MCP and watch if the configuration
path, hub URL or saved host ID changes.

If any check fails, keep that installation on the inventory and fix it
before revoking the credential it still needs. Compare the handle, claim,
watch announcement and inbox separately. A valid hook response alone
cannot show that a claim was made.

**Owner.** Revoke each legacy named label only after its last consumer moves.

```sh
iris token --owner-token-file "$owner" revoke legacy-label
iris token --owner-token-file "$owner" list
```

Expect `revoked legacy-label`, then zero `active` rows with
`host_id=unbound`. Repeat the live checks on the migrated installations.
If a client fails, issue a matching bound replacement and verify it.
An owner token has no named row to revoke. Rotation in step 6 ends access
for any installation that still uses it.

## 6. Stop, rotate and start with enforcement

**Owner.** Approve the window only after all installations passed step 5,
the inventory has no active unbound labels, and the fresh backup and restore
check succeeded. Record the maintenance window and pause coordination. Set
`before=$backup` now, once. In PowerShell, use `$Before = $Backup`. It names the
pre-cutover backup in every later check.

For an Iris-managed hub on systemd, launchd or Windows, use
`iris service stop`, then `iris service status`. Expect `active: false`
and exit 3 for a stopped installed service. For a successful status read,
Iris prints `installed:` and `active:`, with manager details when available.
Exit 0 means installed and active, 3 means installed and inactive, and 4
means no registration. An error reading settings or status exits 1.
On Windows, Iris uses a [per-user HKCU Run entry](adr/001-windows-user-autostart.md)
and a detached process. Its active value comes from an HTTP readiness probe
that needs a saved host and a nonzero numeric port. Require a successful stop
before rotating, since a failed probe can report inactive while a process
still runs. For a container, use
`docker compose -f iris-compose.yml stop iris`, then
`docker compose -f iris-compose.yml ps -a iris`. Expect `Exited`.
If the service still runs, resolve that before replacing the owner file.

**Owner.** Rotate the stopped hub's owner file. Keep its protected path,
ownership and console key. On a Unix host, as the service account:

```sh
umask 077
next=$(mktemp "$owner.new.XXXXXX") &&
  openssl rand -hex 32 > "$next" &&
  mv -f "$next" "$owner"
```

On Windows, protect `$Next = "$Owner.new"` as in step 4 with the service
account's SID and run the following in PowerShell 7:

```powershell
[IO.File]::WriteAllText($Next, [Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32)))
[IO.File]::Move($Next, $Owner, $true)
Get-Acl -LiteralPath $Owner | Format-List Owner,AccessToString
```

For a container, generate `owner.next` in the protected host directory
with `(umask 077; openssl rand -hex 32 > "$backup/owner.next")`.
The Iris image has no shell. Use a preapproved, local helper image pinned
by digest. In this example `$helper` is that image and `$volume` is the
verified existing Iris volume name. The default container UID/GID is
`65532:65532`.

```sh
docker run --rm --pull never --network none \
  --mount "type=volume,source=$volume,target=/data" \
  --mount "type=bind,source=$backup/owner.next,target=/run/owner.next,readonly" \
  --entrypoint /bin/sh "$helper" -ec \
  'umask 077; f=$(mktemp /data/.owner.XXXXXX); cp /run/owner.next "$f"; chown 65532:65532 "$f"; chmod 600 "$f"; mv -f "$f" /data/owner.token'
```

Use the actual owner path and service UID if they differ. Expect exit zero
with no secret displayed. Stop on any write, ACL or ownership error.
If owner commands run on another station, keep an owner-only copy of the new
file there. With `owner_token` none is needed there.

After step 7 passes, set `backup_marker="$marker"` again (or for a container,
set `marker_in_container` to the container's published marker path) so the new
backup includes the enforcement marker, and repeat step 2's copies into a new
directory so it also holds the current secret. Set `backup` to that directory,
and leave `$before` as it is. Do not run step 2's restore check on that
archive: it reports `FAIL` for any enforced snapshot with active tokens. Run the
three commands of step 8 instead, which prepare and check a separate copy. Keep
the pre-cutover backup too. Only then remove `owner.next` and any other transfer
copy.

**Owner.** For an Iris-managed hub, start with the saved listen, database
and owner paths:

```sh
iris service install --listen "$listen" --db "$db" --token-file "$owner" --require-host-tokens &&
  wait_hub && iris service status
```

On Windows, installation already waits for the hub:

```powershell
iris service install --listen $Listen --db $Db --token-file $Owner --require-host-tokens &&
    iris service status
```

Expect `installed`, then `installed: true` and `active: true` with exit 0.
If it fails, inspect the service and hub logs before retrying. For a hand-managed
hub, append `--require-host-tokens` to the recorded `iris serve` command
and keep all existing arguments. Put the marker outside retargetable
database directories. For a container, add `--require-host-tokens` as a
separate item in the existing compose `command` list, then run:

```sh
docker compose -f iris-compose.yml up -d --no-build --pull never iris
docker compose -f iris-compose.yml ps iris
docker compose -f iris-compose.yml logs --tail 40 iris
```

Expect a running container and a listening line, followed by healthy
status. If the hub reports active unbound tokens, stop the service with
the command above. Record
whether there is already an enforcement marker and use step 8.

## 7. Check the cutover

**Owner.** Check the new owner file and the quarantined backup of the old one.

```sh
iris healthcheck --url "http://$listen/v1/status"
iris token --owner-token-file "$owner" list
iris token --owner-token-file "$before/owner.token" list
```

For a container, run the health check inside it:

```sh
docker compose -f iris-compose.yml exec -T iris /iris healthcheck --url "$hub_in_container/v1/status" </dev/null
```

Healthcheck exits zero. The first list shows `"enforced"`; the second
must fail with the hub's `unauthorized` answer. A local error such as a missing
file proves nothing about the old secret. On Windows, run the same three commands
with `$Listen`, `$Owner` and `"$Before\owner.token"`. Confirm the protected `host-tokens` marker
exists at its recorded path. Run step 5's coordination checks with bound
clients. From a private owner shell, point a one-off doctor at the rotated
owner file with `IRIS_TOKEN_FILE="$owner" IRIS_HUB_URL="$hub" iris doctor`,
where `$hub` is the configured URL. Expect `hub: ok` and a rejected
token for coordination. In PowerShell, set those two variables in a
separate shell and close it after the check. For a container, run the
old-secret check from the host with the backup copy, and the doctor check inside
the container. Expect the same two results:

```sh
docker compose -f iris-compose.yml exec -T -e IRIS_HUB_URL="$hub_in_container" \
  -e IRIS_TOKEN_FILE="$owner_in_container" iris /iris doctor </dev/null
```

Open the console at the recorded public URL and sign in with a named operator.
Verify the console and repository access before ending the window. Keep the flag
in the service command. Repeat the health and inventory checks at the next planned restart.
Expect `"enforced"`. Stop and investigate if any check differs.

If a host was forgotten, hooks still allow edits, but registration can
return no handle and edits can go unclaimed. MCP and watch lose working
coordination. Run `iris doctor`; expect a rejected token and, after a
failed hook, the recorded reason where available. **Owner.** Issue its
bound replacement with step 4. Keep its logical ID. Repeat step 5 with a
fresh session if its old one cannot bind.

## 8. Recover

**Owner.** Before enforcement is recorded, fix the blocker in
compatibility. Verify that the failed start left no marker and that the
database was in compatibility. Reinstall the service with its recorded
arguments and `--require-host-tokens=false`, or remove the added item
from the container command and use step 6's compose command. Start with
the separated owner file. Keep a rotated owner secret if it is already
in use. Expect owner list to report `"compatibility"` before resuming.

**Owner.** After enforcement, keep the service setting, marker and current
owner file. For a binary rollback, use an enforcement-aware release and
the supported procedure for the exact release pair. For a database
restore, work on a fresh stopped copy:

```sh
work="$backup/prepared-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -m 700 "$work" &&
  install -m 600 "$backup/iris.db" "$work/iris.db" &&
  iris admin mark-restored --require-host-tokens "$work/iris.db" &&
  iris admin restore-check --require-host-tokens "$work/iris.db" "$work/check"
```

Expect successful preparation and an enforced restore check without
`FAIL`. This revokes all copied named tokens, including bound tokens.
Keep the archive unchanged. Follow the
[database restore procedure](deploy.md#retention-and-restore-adr-006)
and the [console isolation and fresh-key recovery procedure](console-activation.md#restore-a-database-with-browser-access-isolated)
before replacing the live database. Start with enforcement, issue fresh
tokens, and repeat step 7 before reopening. An older rollback CLI such as
v0.15.0 prints no mode in `iris token list`. Use a current CLI, or read
`host_token_mode` from `GET /v1/tokens` with the owner token. A failed check
means the prepared copy stays offline. A restore loses writes after its
snapshot.

Scratch rehearsal outcomes explain the recovery boundary. Removing only
the external marker leaves SQLite enforcement in place and a current hub
recreates the marker on start. A marked pre-cutover backup under the kept
deployment marker refuses to start while copied named tokens are active.
A complete pre-cutover copy with its old owner file, console key and no
enforcement marker can start in compatibility in a separate directory.
Keep such a copy isolated and loopback-only. It can accept the old owner
and pre-backup client credentials. An unmarked raw restore can revive
bound credentials, so use the marked restore procedure for the live hub.
