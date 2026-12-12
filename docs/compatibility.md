# Iris 1.x compatibility and rollback

Beginning with Iris 1.0, releases in the 1.x series preserve the published contracts below.
A change that breaks a contract requires a new major version. New tools, routes and optional
fields can be added when existing requests and responses remain usable with their documented
meaning. See the [client status](status.md) for measured integrations and platform limits and
[ADR 041](adr/041-criteria-for-1.0.md) for the release criteria.

## Client support in 1.0

Iris 1.0 supports Claude Code and Codex CLI on Linux, macOS and Windows.

Antigravity CLI, Grok (standalone), Grok Build (unified), and Kimi Code are unsupported in 1.0
because they are out of use and no live clients are available to measure later versions.
Cursor Agent (legacy) is unsupported in 1.0 because no Cursor client is installed on the fleet.
GitHub Copilot CLI is unsupported in 1.0 because access is unavailable until 2027-01-01.
All six integrations remain in Iris and may still work. A 1.x release can add support once the
integration has been measured live on Linux, macOS and Windows.

## Compatibility across upgrades

- **MCP tools.** Keep published tool names, argument names and types, the accepted form of each
  call, and the meaning of documented results and errors. Calls such as `send` with an existing
  retry key and `ack` with an existing delivery attempt keep their documented behaviour.
  See [MCP tools](api.md#mcp-tools).
- **HTTP API.** Keep published paths and methods, the supported request and response shapes, and
  the status and machine-readable `error.code` for documented outcomes. The contract includes
  authentication, object scope and retry semantics. Use `error.code` to handle failures in clients.
  See the [hub API](api.md).
- **Hook outputs.** Preserve the documented decision encoding for Claude Code and Codex CLI on
  Linux, macOS and Windows, including the exit status and output channels each client uses for
  allow and deny. Keep the client's valid allow fallback and the hook's internal deadline for
  failures described by D3. The same contract applies to an integration from the 1.x release that
  adds it to the supported list. Before 1.0, a `lost` claim refusal changed from allow to deny
  for Claude Code and Codex calls with an ID as described in rule 8 of D3. The hook decides this
  alone, so it needs no newer hub. See the
  [adapter contract](architecture.md#d3-one-hook-path-with-per-client-adapters) and [fixtures](../internal/hook/testdata/).
- **`client.json`.** Keep accepting supported existing keys and values with their documented
  meaning, including `hub_url`, `token_file`, paths relative to `client.json`, and the default for
  an omitted `session_succession`. New settings may be added with defaults compatible with
  an existing file. See the [deployment guide](deploy.md) for configuration resolution.
- **Database schema.** The hub applies its ordered migrations to an existing supported 1.x
  database on the documented upgrade path. The upgrade preserves durable state and its meaning
  under the documented retention rules. The schema may change between releases, so select a
  rollback method for the exact release pair. See [retention and restore](deploy.md#retention-and-restore-adr-006).

## Rollback in release notes

Each 1.x release's notes state the previous release or commit covered by the rollback, the schema
before and after the upgrade, and which of these procedures to use.

- **Image-only rollback.** Start the specified previous image, pinned by digest, with the live
  database. Use this procedure when the release notes confirm that the previous hub can safely
  use the state left by the upgrade and the two releases have the same migrations. Writes
  committed since the upgrade remain in the database.
- **Rollback with a backup restore.** Stop the hub and restore a copy of the compatible pre-deploy
  backup before starting the specified previous image. The restored hub applies its recovery
  rules to the data in the backup. Writes committed after that backup are lost from the restored
  database.

Before deploying, record the running image and version and take the pre-deploy backup described in
the [deployment runbook](deploy.md#deploying-the-public-hub-from-a-release-image). Follow the
runbook to check the migration files in the two exact release trees. If the deployed pair differs
from the one stated in the release notes, check the exact pair before starting an older hub.

If the hub enforces host-bound tokens, both procedures must preserve the enforced service setting
and deployment marker. Use an enforcement-aware image and prepare the copy for enforced restore
before starting a hub on it. A pre-enforcement image requires a separate deployment with its
matching pre-migration backup. See [ADR 040 enforcement and restore](adr/040-host-bound-tokens.md#enforcement-and-restore).

For a restore, rehearse on a copy and follow the runbook for marking the copy, recovering sessions
and protecting named browser authentication. Apply the
[console rollback boundary](console-activation.md#rollback-while-preserving-the-browser-boundary)
to either procedure when the hub serves a public address.
