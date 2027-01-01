# Iris compatibility and rollback

Iris 2.0.0 preserves the published 1.x contracts. A 2.x hub serves all 1.x clients and
clients from earlier 2.x releases. A 1.x hub continues to serve earlier 1.x clients.
Newer clients use the documented fallbacks on older hubs. Features that require a newer
hub are available only on a hub that supports them.

Breaking a published contract requires a new major version. A major release can also
preserve every contract, as 2.0.0 does. New tools, routes and optional fields can be
added when existing calls keep their documented behaviour. See the
[client status](status.md) for measured integrations and platform limits and
[ADR 041](adr/041-criteria-for-1.0.md) for the 1.0 release criteria.

## Client support in 1.0

Iris 1.0 supports Claude Code and Codex CLI on Linux, macOS and Windows.

Antigravity CLI is unsupported in 1.0 because no current version has been measured on macOS. It
passed the live checks on Linux (WSL) and Windows on 2026-12-12.
Grok (standalone), Grok Build (unified), and Kimi Code are unsupported in 1.0
because they are out of use and no live clients are available to measure later versions.
Cursor Agent (legacy) is unsupported in 1.0 because no Cursor client is installed on the fleet.
GitHub Copilot CLI is unsupported in 1.0 because access is unavailable until 2027-01-01.
All six integrations remain in Iris and may still work. A later 1.x or 2.x release can add support
once the integration has been measured live on Linux, macOS and Windows.

## Compatibility across upgrades

- **Stdio MCP tools.** Keep published tool names, argument names and types, the accepted form of each
  call, and the meaning of documented results and errors. Calls such as `send` with an existing
  retry key and `ack` with an existing delivery attempt keep their documented behaviour.
  See [MCP tools](api.md#mcp-tools).
- **Remote MCP connector.** Keep its published tool schemas, OAuth and JSON-RPC contracts.
  The hub's feature flags decide which tools it offers. The granted OAuth scopes and the person's
  own permissions decide which calls succeed.
  See the [remote connector API](api.md#remote-connector-clients).
- **HTTP API.** Keep published paths and methods, the supported request and response shapes, and
  the status, error format and each machine-readable `error.code` for documented
  outcomes. The contract includes authentication,
  object scope and retry semantics. Use `error.code` for hub JSON errors.
  Follow the documented OAuth, remote MCP, watch and named-console contracts where they apply.
  Reload open console tabs after changing the hub image.
  See the [hub API](api.md).
- **Hook outputs.** Preserve the documented decision encoding for Claude Code and Codex CLI on
  Linux, macOS and Windows, including the exit status and output channels each client uses for
  allow and deny. Keep the client's valid allow fallback and the hook's internal deadline for
  failures described by D3. The same contract applies to an integration from the release that
  adds it to the supported list. On Claude Code and Codex CLI, the hook denies an edit on a
  pre-edit claim refusal of `lost` when it verifies the conversation and the per-occurrence
  `tool_use_id` as specified in D3 rule 8. This includes a parent call ID for a Codex patch
  identified by a bare UUID. A `key_reused` claim refusal still allows the edit. See the
  [adapter contract](architecture.md#d3-one-hook-path-with-per-client-adapters) and [fixtures](../internal/hook/testdata/).
- **`client.json`.** Keep accepting `hub_url`, `token_file`, `host_id` and `session_succession` with
  their documented meaning. A relative `token_file` resolves beside `client.json`. An omitted
  `host_id` uses the OS hostname and an omitted `session_succession` defaults to off.
  Iris looks for `client.json` beside the path given by `--token-file`, then `IRIS_TOKEN_FILE`, then
  the platform default, so another token directory means another profile. For ordinary connections, flags override environment variables, which
  override that profile.
  Pinned wake uses the OS account's configuration. See the [deployment guide](deploy.md).
- **Command line.** Keep documented commands, flags and exit statuses, and the JSON output of
  `iris status --json`. Text meant for people can change.
- **Database upgrades.** Start the upgrade to 1.0.0 from the version named in its release notes.
  For later releases, follow the upgrade path and [rollback instructions](#rollback-in-release-notes)
  for the exact release pair.
  On documented upgrade paths the hub applies pending migrations in order. It preserves durable
  state subject to documented retention rules and migration exceptions. SQLite tables are internal.
  See [retention and restore](deploy.md#retention-and-restore-adr-006).

After replacing the client binary, restart the client sessions. Running MCP servers and
monitors keep using the old binary until they restart.

Release binaries target Linux, macOS and Windows on amd64 and arm64, and images target Linux
on amd64 and arm64. Pin deployment and rollback images by digest because tags can move.

`make compat` exercises the current build and selected pinned historical builds. It checks
mixed-version client and hub behaviour, migrations and backup restores. It cannot establish
compatibility for every client binary, mixed-version remote connectors or identical
`iris status --json` output. Rehearse the exact upgrade and rollback pair before deployment.

## Rollback in release notes

Each 1.x and 2.x release's notes name the exact rollback target and its image digest, the schema
versions before and after the upgrade, and which procedure to use.

- **Image-only rollback.** The migration files must match and the previous hub must be able to
  use the live state safely. Any exception requires a separate decision and a documented
  procedure for the exact pair. The [migration 053 exception](deploy.md#migration-053-rollback-exception)
  applies only to a healthy schema 53 database going back to v1.9.4 under the stated conditions.
  Starting the previous image with the live database keeps writes made since the upgrade,
  subject to normal startup recovery and retention.
- **Rollback with a backup restore.** Rehearse with the target version. Stop the hub and prepare
  a marked copy of the compatible pre-deploy backup before starting the previous image. Back up the
  current database to a separate place before replacing it.
  Writes committed after the backup are lost from the restored database.
- **Immediate rollback on the same hub.** If the operator prepared a
  [plain copy while the hub was stopped](deploy.md#going-back-with-a-plain-copy), follow that
  procedure. Keep the copy unmarked and review intervening access changes before reopening.
  This also loses writes committed after the copy. Don't do this with a copy that
  [holds notes](deploy.md#backups-with-notes): without a marker, deleted notes would come back.

For schema 55 going back to v2.0.1 (schema 54), restore a compatible pre-upgrade copy, with notes on or off.
For schema 54 going back to v1.10.1 (schema 53), do the same.
Never start v2.0.1 on a database with schema 55. It starts without a warning, but it knows nothing of notes. When
the newer hub is back, agents and assistants are shut out of the handoffs of every repository until an operator
turns [sharing](api.md#handoffs-and-preferences) on again. Nothing is deleted by that. While v2.0.1 runs there, its
hourly clean-up fails as soon as it wants to remove a repository that has handoffs.
Stop affected Antigravity sessions and their Iris helpers before switching versions. After
the previous hub and clients are back, start fresh Antigravity processes and conversations.

Before deploying, record the running image and version and take the pre-deploy backup described in
the [deployment runbook](deploy.md#deploying-the-public-hub-from-a-release-image). Follow the
runbook to check the migration files in the two exact release trees. If the deployed pair differs
from the one stated in the release notes, check the exact pair before starting an older hub.

Once the deployment enforces host-bound tokens, keep the enforced service setting and deployment
marker for every rollback. The target must support enforcement. Iris v0.15.0 supports it.
An image that predates enforcement can run only in a separate deployment with its matching
pre-migration backup.

For a backup restore into the enforced deployment, run
`iris admin mark-restored --require-host-tokens <database>` on the stopped copy using the
rollback target's binary. The command migrates the copy up to that binary's schema and revokes
copied host tokens. Start with the destination's current owner credential and enroll fresh host
tokens.
See [ADR 040 enforcement and restore](adr/040-host-bound-tokens.md#enforcement-and-restore).

On a hub binary with the remote connector, `iris admin mark-restored --require-host-tokens`
already removes copied connector grants during preparation. The first start that uses up the
restore marker begins a new event stream and removes any copied connector grants still present,
even when `--connectors` is off. People must approve their assistants again.
See the [restore runbook](deploy.md#retention-and-restore-adr-006) and
[named-console recovery](console-activation.md#restore-a-database-with-browser-access-isolated).

Apply the
[console rollback boundary](console-activation.md#rollback-while-preserving-the-browser-boundary)
to every procedure when the hub serves a public address.
