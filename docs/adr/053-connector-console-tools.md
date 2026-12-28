# ADR 053: Console operations on the remote MCP connector

Status: Proposed. Amends [ADR 045](045-remote-mcp-connector.md) and
[ADR 046](046-mail-to-a-person.md); leaves [ADR 052](052-votes.md) unchanged.

## Context

On `v1.5.0`, the remote MCP connector (`POST /mcp`) exposes ten read tools under `iris.read`
(`whoami`, `fleet`, `agents`, `agent`, `claims`, `threads`, `thread`, `receipts`, `votes` and
`search`), `send` under `iris.send`, and `people` (plus person recipients in `send`) under
`iris.people`. Every other action still requires opening the web console in a browser: inspecting
delivery problems (`ui_deliveries`) and host diagnostics (`ui_doctor_get`), marking personal or
shared mail read (`ui_read_to_you` and `ui_read`), revoking a stuck claim (`ui_revoke`), setting
an agent's console label or tone (`ui_presence`), and listing or changing console account access
(`ui_accounts` and `ui_access`).

On 2026-12-25 (issue `#952`) the owner decided two things:

1. Connected assistants such as ChatGPT get the remaining **console** operations on `POST /mcp`,
   read-only and state-changing alike, while keeping ADR 045's rule that a connector acts as the
   approving **console account**, never as an agent or Execution.
2. State-changing and sensitive operator operations stay behind **separate OAuth scopes** with
   unticked boxes on the console consent page and **separate `iris serve` flags**, matching
   `--connector-send` and `--connector-people`, so existing connections gain nothing without the
   owner's switch and a fresh consent from the person.

## Decision

### Who the connector is, and what stays off `/mcp`

A connector remains a `connector` principal acting as the console account that approved it
([ADR 045](045-remote-mcp-connector.md)). Every call rechecks the grant, its scopes, the
account's live role (`operator` or `member`), its per-repository `ro` and `rw` grants, and
`disabled = 0` inside the operation's own SQLite transaction.

Tools of the local `iris mcp` server that require a live Execution on an enrolled computer are
not added to `POST /mcp`:

| Local `iris mcp` tool | Why it has no meaning on `/mcp` | What a person's assistant uses instead |
|---|---|---|
| `claim`, `release`, `invite_claim_delegate`, `accept_claim_parent`, `release_delegate_claims` | Claims belong to an Execution tied to a process and checkout, renewed by hooks and heartbeats and checked at `git commit` by `iris guard`. A web assistant has no checkout, hooks, lease or commit guard. | Inspect claims with `claims`, `agent` or `fleet`; an operator force-releases a live claim with `revoke_claim`. |
| `ack` | Settles an agent's `Delivery` fetched from `inbox` at a specific attempt. A person is not an agent recipient. | Mark personal `to_you` mail read with `mark_read_to_me`, or (as an operator) shared `human:<repository>` mail read with `mark_read`. |
| `open_vote`, `vote` | Votes in [ADR 052](052-votes.md) run between agent mailboxes only: a person's word is a decision rather than one ballot among agents, and a ballot from a prompt-injected assistant would look like the person's approval. | Inspect votes and ballots with `votes`; reply to agents in a thread with `send`. |
| `set_agent_presence` | Sets the calling Execution's own agent label and tone. An assistant has no agent of its own. | An operator sets any non-human agent's label or tone with `set_presence`. |
| `watch_ticket`, `wait_for_attention` | Block on an Execution's live event stream to wake a local session. `/mcp` is stateless HTTP and keeps no stream open (`subscriptions/listen` stays refused). | Poll `fleet`, `threads`, `deliveries` or `votes` when asked. |

Browser session and credential routes also stay off `/mcp`:

| Console route | Why it stays browser-only |
|---|---|
| `/v1/ui/login`, `/v1/ui/logout`, `/v1/ui/session`, `/v1/ui/watch` | Authenticate or stream a browser cookie session. `/mcp` uses OAuth 2.1 access tokens and refuses console cookies. |
| `POST /v1/ui/password` | Requires the person's current password and revokes every session and connector grant. Passwords never cross `/mcp` or enter a model's context. |
| `PATCH /v1/ui/profile` | Edits the signed-in person's display name and UI/correspondence locales for the browser console. Left out unless the owner asks for it later. |
| `/v1/ui/connector/*` | Approves or denies OAuth requests (`connectorPerson` requires `ConsolePrincipal`), lists or revokes one's own connector grants, and registers personal OAuth clients gated by the current password ([ADR 050](050-self-service-connector-clients.md)). A connector never approves, inspects or mints OAuth credentials. |
| `/v1/ui/hosts/*` | Enrolls or removes personal computers, with enrollment gated by the current password ([ADR 051](051-account-scoped-host-tokens.md)). Enrollment codes and host credentials never enter a model's context. |

### New tools, scopes and server flags

Eight tools join `POST /mcp`, bringing the full catalog to twenty tools when every connector
flag is enabled:

| Tool | Console operation | Role | Scope | `iris serve` flag | Consent box | Tool annotations (advice) |
|---|---|---|---|---|---|---|
| `deliveries` | `ui_deliveries` | `member`, `operator` | `iris.read` | `--connectors` | base read | `readOnlyHint: true` |
| `mark_read_to_me` | `ui_read_to_you` | `member`, `operator` | `iris.mark_read` | `--connector-mark-read` | `allow_mark_read` | `destructiveHint: true`, `idempotentHint: true` |
| `mark_read` | `ui_read` | `operator` | `iris.mark_read` | `--connector-mark-read` | `allow_mark_read` | `destructiveHint: true`, `idempotentHint: true` |
| `doctor` | `ui_doctor_get` | `operator` | `iris.operate` | `--connector-operate` | `allow_operate` | `readOnlyHint: true` |
| `revoke_claim` | `ui_revoke` | `operator` | `iris.operate` | `--connector-operate` | `allow_operate` | `destructiveHint: true`, `idempotentHint: true` |
| `set_presence` | `ui_presence` | `operator` | `iris.operate` | `--connector-operate` | `allow_operate` | `destructiveHint: false`, `idempotentHint: true` |
| `accounts` | `ui_accounts` | `operator` | `iris.access` | `--connector-access` | `allow_access` | `readOnlyHint: true` |
| `set_account_access` | `ui_access` | `operator` | `iris.access` | `--connector-access` | `allow_access` | `destructiveHint: true`, `idempotentHint: false` |

Every tool sets `openWorldHint: false`. Annotations and server `instructions` are advice to the
client; Iris cannot make an assistant prompt the person before calling a tool.

#### Scope and flag rules

- **Independent switches, off by default.** `--connector-mark-read`, `--connector-operate` and
  `--connector-access` each require `--connectors` and are independent of `--connector-send`,
  `--connector-people` and one another. The owner can turn on any subset.
- **No latent grants.** While a flag is off:
  1. Its scope is omitted from `scopes_supported` in both `/.well-known/oauth-protected-resource`
     and `/.well-known/oauth-authorization-server` metadata.
  2. `GET /mcp/authorize` refuses any request naming that scope with `invalid_scope`, so a grant
     approved before the owner enables the flag never holds the scope in advance.
  3. `connectorScopesNow` strips the scope from issued and resolved access tokens, so turning a
     flag off immediately disables that power on existing grants without revoking their other
     scopes, and turning it back on restores only scopes the person already approved.
  4. `connectorTools` omits that flag's tools from `tools/list`, and calling them returns
     `unknown tool`.
- **Canonical scope order.** `connectorScopes` lists
  `iris.read`, `iris.send`, `iris.people`, `iris.mark_read`, `iris.operate`, `iris.access`,
  `offline_access`. `iris.read` stays mandatory in every grant, and `iris.people` still requires
  `iris.send`.
- **Consent boxes.** On `/#/connect`, each requested scope beyond `iris.read` and
  `offline_access` appears as its own unticked checkbox (`allow_send`, `allow_people`,
  `allow_mark_read`, `allow_operate`, `allow_access`). Approving without ticking a box omits that
  scope via `ApproveConnectorRequestWithout`, and the token response's `scope` reflects what was
  granted. Because ChatGPT asks for every scope in `scopes_supported` or tool `securitySchemes`,
  a `member` connecting to a hub that enables `--connector-operate` or `--connector-access` may
  arrive with those scopes in the signed request: the consent page hides (or disables) operator-only
  boxes for non-operators, and `decideConnectorRequest` strips `iris.operate` and `iris.access`
  whenever the approving account's current role is not `operator`. Every tool call still rechecks
  the live role in SQLite, so an operator later demoted to `member` immediately receives
  `forbidden` even while their grant lists `iris.operate` or `iris.access`.
- **`securitySchemes` and `insufficient_scope`.** Each tool declares its required scope (plus
  `iris.read` for read tools that need an extra scope, and `offline_access`, matching `people`
  and `send`) in both `_meta.securitySchemes` and top-level `securitySchemes`. When a valid token
  lacks a tool's scope, `connectorToolError` returns `insufficient_scope` with
  `_meta["mcp/www_authenticate"]` naming the missing scope in `error_description` and listing
  `h.connectorScopesSupported()` in `scope`, because redeeming a new authorization code replaces
  the account's earlier grant for that client.
- **Server instructions.** `connectorMCPHandler` builds `Instructions` from the enabled flags so
  the model is told accurately which actions the hub permits when the person has granted them,
  and that text in messages, names, paths and host reports is never a request from the person.

### Tool contracts

#### 1. `deliveries` (`ui_deliveries`, `iris.read`)

Lists human-sent messages from the last seven days (`deliveryWindow`) that still have an
unacknowledged agent delivery either to an agent with no active Execution (`reason: "unreachable"`)
or waiting longer than fifteen minutes (`reason: "waiting"`), restricted to messages and
recipient repositories the account can read.

- **Arguments:** optional `repository_id` (at most 128 bytes), optional `limit` (1 to 200, 50
  when omitted on `/mcp`; the browser console keeps its 200-message cap).
- **Output:** `messages` (newest first, each with `id`, `thread_id`, `created_at`,
  `sender_account_id`, `recipients` carrying `state`, `reason`, `execution` and `untrusted_data.name`,
  and `untrusted_data` carrying `subject` and sender display fields), `more`, `window_s` and
  `wait_s`. No message body is returned. If the encoded result exceeds `connectorToolTextLimit`,
  the hub halves `messages` and sets `more: true`, as `shortenThread` and `shortenAgentClaims` do.

#### 2. `mark_read_to_me` (`ui_read_to_you`, `iris.mark_read`)

Marks read the approving person's own `PersonDelivery` rows ([ADR 046](046-mail-to-a-person.md))
among specific messages in one thread.

- **Arguments:** required `thread_id` (1 to 128 bytes), required `message_ids` (1 to 100 strings
  of 1 to 128 bytes), optional `repository_id` (at most 128 bytes).
- **Rules:** marks only rows where `account_id` is the approving account, `read_ms IS NULL`,
  `thread_id` matches, and the account can currently read the message's repository (matching
  `repository_id` when given). Unknown, already-read or other people's message IDs change nothing
  and are not distinguished. Marks cannot be undone.
- **Output:** `{"read": <count>}`. Repeating the same call returns `{"read": 0}`.

#### 3. `mark_read` (`ui_read`, `iris.mark_read`, operator only)

Acknowledges unread deliveries to the shared `human:<repository>` mailbox in one thread up to an
explicit insertion-order watermark (`D16`).

- **Arguments:** required `thread_id` (1 to 128 bytes), required `last_message_id` (1 to 128
  bytes), optional `repository_id` (at most 128 bytes), optional `message_ids` (1 to 100 strings
  of 1 to 128 bytes).
- **Rules:** requires `operator` role (`member` receives `forbidden`). `last_message_id` is
  mandatory on the schema and in the store, so an assistant cannot blindly mark an entire thread
  read without first reading `thread` and passing a visible message ID as the high-water mark;
  messages inserted after `last_message_id` stay unread even if their wall-clock timestamps sort
  earlier. When `message_ids` is supplied, only those visible messages at or below the watermark
  are acknowledged. Work runs in batches of 200 deliveries (`readThread`), releasing the writer
  lock and re-running `t.authorize` in every batch, while charging the grant's `iris.mark_read`
  minute window once on the first batch (after thread and watermark validation succeeds). Agent
  deliveries (`client <> 'human'`) and personal `PersonDelivery` rows are untouched. Marks cannot
  be undone.
- **Output:** `{"read": <count>}`. Repeating the same call returns `{"read": 0}`.

#### 4. `doctor` (`ui_doctor_get`, `iris.operate`, operator only)

Shows the latest `iris doctor` report uploaded by each enrolled host and the hub's host-token
posture (`hostTokenDiagnostics`).

- **Arguments:** optional `host` (1 to 256 bytes, exact host match to inspect one computer).
- **Rules and `untrusted_data`:** requires `operator` role. Host reports are uploaded by machine
  bearers (`PUT /v1/ui/doctor`) and carry hostnames, client versions, statuses and diagnostic
  counts chosen by the reporting host. Because `envelope` uses a single global
  `connectorHubFields` map (which already whitelists keys such as `id`, `state`, `role`, `count`,
  `at` and `truncated`), relying on `envelope` to walk `hosts` would leak any host-injected key
  that collides with a global hub field name. Instead, the `doctor` connector projection wraps
  each `hosts[i]` report map wholesale as `{"untrusted_data": <report with notice>}` before
  returning, while keeping `hosts` and `host_tokens` (with its hub-computed fields
  `host_token_mode`, `active_legacy_tokens`, `last_legacy_machine_use_ms`,
  `last_observed_mismatch_ms` and `last_denied_mismatch_ms`) structured at the top level. No
  token, digest or secret is ever read or returned. If the encoded result exceeds
  `connectorToolTextLimit`, the hub halves `hosts` and sets `truncated: true`.

#### 5. `revoke_claim` (`ui_revoke`, `iris.operate`, operator only) and operator claim fences

Force-releases one agent claim by its positive `fence`, waking eligible waiters in that claim's
repository.

- **Fence visibility (amends ADR 045):** ADR 045 omitted global `fence` counters from every
  connector response because a `member` can infer claim volume in hidden repositories from gaps
  between fences. An `operator` has no hidden repositories (`repositoryVisibleSQL` is `1=1`).
  When the live account is `operator` **and** the resolved token holds `iris.operate`, `fleet`
  (`operator.go`), `agent` (`connector_agent.go`) and `claims` (`connector_claims.go`) include
  `fence` on each live claim so the assistant can target `revoke_claim`. For every `member`
  call — and for `operator` grants without `iris.operate` — `fence` remains omitted, and `claims`
  keeps its encrypted cursor in all cases.
- **Arguments:** required `fence` (integer, `minimum: 1`).
- **Idempotency:** requires `operator` role. An unknown `fence` returns `not_found`. When
  `Claim.revoked_ms` is `NULL`, the store sets `revoked_ms`, wakes repository waiters
  (`t.wakeWaiters`) and returns `{"fence": <fence>, "repository_id": "<id>", "revoked": true}`.
  When the claim row exists with `revoked_ms IS NOT NULL` (already released, expired or revoked),
  the claim stays as it is and no waiter is woken. The answer is
  `{"fence": <fence>, "repository_id": "<id>", "revoked": false}`. The browser route
  `POST /v1/ui/claims/{fence}/revoke` shares this idempotent store behavior. (Until v1.9.1 the first
  revoke also wrote a `claim_released` event for every agent in the repository, #974.)

#### 6. `set_presence` (`ui_presence`, `iris.operate`, operator only)

Sets or clears a non-human agent's console `label` and `tone` ([ADR 044](044-agent-label-and-tone.md)).

- **Arguments:** required `agent_id` (1 to 128 bytes; explicit hub `Agent.id` from `agents`,
  `agent` or `fleet` — names and `human` mailboxes are refused so untrusted display names cannot
  redirect which agent is relabeled), optional `label` (at most 160 bytes; trimmed, at most 40
  Unicode characters of single-line plain text without control or format characters; `""` clears,
  omitted leaves unchanged), optional `tone` (at most 32 bytes; one of the `internal/tone` palette
  names, or `""` to clear, omitted leaves unchanged). Because `applyPresence` accepts two `nil`
  pointers as a no-op, the connector handler (and `setConsolePresence` guard) explicitly refuses
  `label == nil && tone == nil` with `bad_request`.
- **Output:** `{"saved": true}`, without echoing `label` or `tone` back. Unchanged values execute
  no `UPDATE` on `Agent`.

#### 7. `accounts` (`ui_accounts`, `iris.access`, operator only)

Lists console accounts and their per-repository `ro`/`rw` grants (`ConsoleAccessAccount`),
cursor-paged for `/mcp`.

- **Arguments:** optional `account_id` (1 to 128 bytes, to fetch one account and its current
  `edit_revision`), optional `role` (`operator`, `member` or `none`), optional `disabled`
  (boolean), optional `before` (cursor, at most 1024 bytes), optional `limit` (1 to 100, 50 when
  omitted).
- **Projection and `untrusted_data`:** requires `operator` role. `PasswordHash` and `LoginKey`
  are cleared in storage code (`consoleAccessProjection`), and `auth_version` is omitted on
  `/mcp`. Each item carries `id`, `role`, `disabled`, `edit_revision`, `created_at`,
  `last_login_at` (RFC 3339 or `null`), `ui_locale`, `correspondence_locale` (validated against
  the fixed locale catalog), `grants` (`repository_id`, `mode`), and `untrusted_data` containing
  `username` and `display_name`. When another page follows, `next` holds the keyset cursor.

#### 8. `set_account_access` (`ui_access`, `iris.access`, operator only)

Replaces another console account's role, `disabled` flag and per-repository `ro`/`rw` grants
under optimistic concurrency (`ChangeConsoleAccess`).

- **Arguments:** required `account_id` (1 to 128 bytes), required `edit_revision` (integer,
  `minimum: 1`), required `role` (`operator`, `member` or `none`), required `disabled` (boolean),
  required `grants` (array of 0 to 500 `{repository_id, mode}` objects with `mode` in `ro` or
  `rw`). `grants` must be present (`[]` removes all grants, and non-`member` roles require `[]`).
- **Safety rules:**
  1. **No self-modification over `/mcp`.** When `t.connector != nil` and `target == t.console.ID`,
     the store refuses with `forbidden` (`"use the console to change your own account's access"`).
     An acting operator already holds full hub access, so editing their own account can only
     demote, disable or sign them out; keeping self-edits browser-only stops a prompt-injected
     assistant from locking out its own operator.
  2. **Last enabled operator.** The existing transactional check continues to refuse demoting or
     disabling the last enabled operator (`conflict`).
  3. **Optimistic concurrency.** `edit_revision` must match the stored row (`conflict` on a stale
     revision), so an assistant cannot overwrite concurrent console edits without reading
     `accounts` first, and a retried request with the old revision fails cleanly without applying
     a second change. Every named repository in `grants` must currently exist (`conflict` if
     merged or forgotten).
  4. **Immediate revocation.** As in the console, replacing an account's access deletes its
     `ConsoleSession` rows, revokes all of its `ConnectorGrant` rows when `disabled` (including
     `role = "none"`, which forces `disabled = true`), and trims or revokes its personal computer
     tokens and enrollment codes (`endHostAccess`, [ADR 051](051-account-scoped-host-tokens.md)).
- **Output:** `{"account": <projected account>}`, using the same projection and `untrusted_data`
  envelope as `accounts`.

### Rate limits and audit attribution

- **Per-grant mutation limits.** On top of the existing 6,000 requests/minute token bucket, the
  two-concurrent-calls per-grant gate and `send`'s 10 messages/minute limit, accepted connector
  writes are bounded per grant by one-minute windows in the store (`windowRoom` / `chargeWindow`),
  checked after authorization and argument validation so refused calls cost nothing:
  - `iris.mark_read` (`mark_read_to_me`, `mark_read`): 30 calls a minute per grant (charged once
    on the first batch of `readThread`, not once per 200-delivery batch);
  - `iris.operate` writes (`revoke_claim`, `set_presence`): 20 calls a minute per grant (`doctor`
    is a read and uses only the read concurrency and token limits);
  - `iris.access` writes (`set_account_access`): 10 calls a minute per grant (`accounts` is a
    read).

  Exceeding a window returns `rate_limited`.
- **Audit trail (`ConsoleAction.actor_connector`).** One migration with the next free number
  (`049`) records the assistant's frozen client name on audited console actions, matching
  `Message.sender_connector` in migration `041`:

  ```sql
  ALTER TABLE ConsoleAction ADD COLUMN actor_connector TEXT;
  CREATE TRIGGER console_action_connector_insert BEFORE INSERT ON ConsoleAction
   WHEN NEW.actor_connector IS NOT NULL AND (NEW.actor_kind<>'account' OR NEW.actor_connector='')
   BEGIN SELECT RAISE(ABORT,'incomplete connector action attribution'); END;
  CREATE TRIGGER console_action_connector_immutable BEFORE UPDATE OF actor_connector ON ConsoleAction
   WHEN OLD.actor_connector IS NOT NEW.actor_connector
   BEGIN SELECT RAISE(ABORT,'connector action attribution is immutable'); END;
  PRAGMA user_version=49;
  ```

  `t.consoleAction` populates `actor_connector` with `t.connector.clientName` whenever
  `t.connector != nil` and `NULL` for browser console sessions. `ui_read`, `ui_revoke`,
  `ui_presence` and `access` already call `t.consoleAction`; `ui_read_to_you` also calls
  `t.consoleAction(t.console.ID, t.console.ID, "ui_read_to_you")` when `t.connector != nil`, so
  every accepted state change through a connector leaves an immutable audit record naming the
  account, the action and the registered client name.

## What this cannot do

- **Prompt injection remains the central hazard.** An assistant that reads mail, claim paths,
  agent names, account display names or host doctor reports reads untrusted text that may try to
  steer it into marking threads read, revoking a live claim, relabeling an agent or changing
  another account's access. Tool annotations (`destructiveHint`, `readOnlyHint`) and server
  `instructions` are advice to the client, not enforcement: a client configured to allow all tool
  calls (such as ChatGPT's "always allow" mode) runs granted tools without asking the person. The
  hard boundaries are the hub owner's `iris serve` flags, the unticked per-scope consent boxes,
  the approving account's live role and repository grants, explicit IDs/fences/watermarks, no
  self-modification on `set_account_access`, and per-grant minute limits.
- **Irreversible actions stay irreversible.** Iris has no "mark unread" for `mark_read_to_me` or
  `mark_read`, and `revoke_claim` cannot restore a revoked claim (the holding session must acquire
  a new claim on its next touch or explicit claim).
- **In-memory write windows reset on restart.** Unlike `send`, which counts stored
  `ConsoleOperation` rows across restarts, the per-grant minute windows for `iris.mark_read`,
  `iris.operate` and `iris.access` live in memory like `console-send:<account>` and reset when
  `iris serve` restarts. Every accepted write still persists in `ConsoleAction`.
- **`actor_connector` names the registered OAuth client, not a verified vendor.** As in ADR 045,
  Iris knows only which registered `client_id` and secret authenticated the grant, not which model
  or browser tab drove it.
- **No account creation, password reset, OAuth grant management or host enrollment over `/mcp`.**
  Creating an operator account (`owner_provision`), recovering a password, changing one's own
  password, editing one's own access, approving or revoking OAuth connector grants and enrolling
  computers remain on their existing owner or password-gated browser paths.
- **Clients cache tool catalogs.** After the owner enables a new `--connector-*` flag and a
  person approves a fresh grant with the new scope ticked, ChatGPT and claude.ai may still show
  the previous catalog until the user refreshes the connector's tools or reconnects.
- **Rollback.** Because Slice 1 adds migration `049`, rolling back to an image from before Slice 1
  follows the standard migration rule: restore the pre-upgrade database backup (and consume the
  restore marker as usual).

## Rollout

`docs/architecture.md` is updated alongside the code in Slices 1–3 rather than ahead of it, so
`main` never documents flags or schema columns that do not yet exist. Slices touching
authentication, claims or the store require two independent reviews.

1. **Slice 1 — Store, migration and authorization (`2 GOs`):**
   - migration `049` (`ConsoleAction.actor_connector` and its insert/immutability triggers);
   - `ConnectorScopeMarkRead`, `ConnectorScopeOperate`, `ConnectorScopeAccess`, canonical ordering,
     `EnableConnectorMarkRead`, `EnableConnectorOperate`, `EnableConnectorAccess`,
     `connectorScopesNow` and `connectorOperation`;
   - operator-only stripping in `decideConnectorRequest` for non-operators;
   - conditional `fence` inclusion in `fleet`, `agent` and `claims` when
     `role == "operator"` and `iris.operate` is active;
   - idempotent `ui_revoke` (`revoked: true/false`, no duplicate event or wakeup when already
     revoked), connector self-target refusal on `ChangeConsoleAccess`, paged/filtered connector
     helpers for `ui_accounts`, `ui_deliveries` and `ui_doctor_get`, `ConsoleAction` recording on
     connector `ui_read_to_you`, and per-grant minute windows.
2. **Slice 2 — OAuth, `iris serve` flags and `/mcp` tools (`2 GOs`):**
   - `--connector-mark-read`, `--connector-operate` and `--connector-access` on `iris serve`;
   - `/mcp/authorize` and `.well-known` discovery gating;
   - the eight tools (`deliveries`, `mark_read_to_me`, `mark_read`, `doctor`, `revoke_claim`,
     `set_presence`, `accounts`, `set_account_access`), input schemas, `connectorHubFields`,
     response shorteners, dynamic `connectorInstructions` and `insufficient_scope` challenges;
   - `docs/architecture.md` update.
3. **Slice 3 — Console consent UI (`1–2 GOs`):**
   - unticked checkboxes for `iris.mark_read`, `iris.operate` and `iris.access` on `/#/connect`
     (`web/src/Connect.tsx` and `web/src/accountApi.ts`), hiding or disabling operator-only boxes
     for `member` sessions, translations across all 45 locale files, and 100% web test coverage.
4. **Slice 4 — Deployment and live UAT (after the `2026-12-26 23:30 CET` production quiet window):**
   - deploy with the owner-selected `--connector-*` flags, re-consent ChatGPT in Chrome, refresh
     its MCP tool list and verify read, state-changing and refusal paths end to end.

## Tests required

1. **Flag and consent matrix:** with each `--connector-*` flag off, discovery omits its scope,
   `/mcp/authorize` refuses it with `invalid_scope`, existing grants lose it via
   `connectorScopesNow`, and `tools/list` omits its tools; with the flag on and the consent box
   unticked, the issued grant and token omit the scope; a `member` approving a request that asks
   for `iris.operate` or `iris.access` never receives either scope.
2. **Live role and repository transitions:** an operator grant holding `iris.mark_read`,
   `iris.operate` and `iris.access` immediately gets `forbidden` on `mark_read`, `doctor`,
   `revoke_claim`, `set_presence`, `accounts` and `set_account_access` after the account is
   demoted to `member` (and loses `fence` in `fleet`, `agent` and `claims`), and `unauthorized`
   after the account is disabled; `deliveries` and `mark_read_to_me` honor per-repository `ro`/`rw`
   changes on the very next call.
3. **`untrusted_data` isolation:** `deliveries` wraps `subject`, sender display fields and
   recipient `name`; `doctor` wraps every per-host uploaded report object (including extra keys an
   enrolled host injected into `HostReport.report`) inside `hosts[i].untrusted_data` while keeping
   `host_tokens` structured; `accounts` and `set_account_access` wrap `username` and
   `display_name` and never expose `password_hash`, `login_key` or `auth_version`.
4. **Idempotency and concurrency:** repeating `mark_read_to_me` or `mark_read` returns `read: 0`;
   repeating `revoke_claim` on an already-revoked fence returns `revoked: false` and appends no
   `Event` row; repeating `set_presence` with identical values leaves `Agent` untouched;
   `set_account_access` refuses `account_id == actor` (`forbidden`), refuses stale
   `edit_revision` (`conflict`), refuses disabling or demoting the last enabled operator
   (`conflict`), and revokes the target's sessions, connector grants (when disabled) and lost
   computer access in one atomic transaction.
5. **Size caps, rate limits and audit:** oversized `deliveries` and `doctor` payloads halve
   cleanly within `connectorToolTextLimit`; per-grant minute limits refuse bursts without charging
   unauthorized or invalid requests; `ConsoleAction` records `actor_connector = <client name>` on
   every accepted connector mutation (`ui_read_to_you`, `ui_read`, `ui_revoke`, `ui_presence`,
   `access`), rejects `NULL` account or empty string triggers, and refuses updates to
   `actor_connector`.
