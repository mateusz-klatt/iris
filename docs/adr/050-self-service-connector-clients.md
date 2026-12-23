# ADR 050: A signed-in person adds their own remote MCP connector client

Status: implemented (2026-12-23, issue #794); accepted on 2026-12-19 by the architect (WSL, Gemini
Carbon High). Amends [ADR 045](045-remote-mcp-connector.md).

## Context

In [ADR 045](045-remote-mcp-connector.md), only the hub's owner can register a confidential OAuth
client, by running `iris connector client add` on a machine that holds the owner token. That rule
existed because every client in ADR 045 is shared across the hub: any console account can approve
it, so the owner had to vet every client name and callback URL beforehand.

As a result, a person signed in to the console can approve and disconnect an assistant, but cannot
register one themselves. Whenever someone connects ChatGPT, Claude or Gemini, the hub's owner has
to run a command on the server and pass the client ID and secret out of band.

This ADR lets a signed-in person register, list and remove their own confidential connector clients
on the console's Account page, while confining each personal client to that account alone.

## Decision

### 1. Ownership and enforcement in the store

`ConnectorClient` gains a nullable column `owner_account_id TEXT REFERENCES ConsoleAccount(id)`,
with a partial index `connector_client_owner ON ConnectorClient(owner_account_id) WHERE owner_account_id IS NOT NULL`.

- **Shared clients (`owner_account_id IS NULL`).** Existing rows and any client added with
  `iris connector client add` (`POST /v1/connector/clients`). Their behaviour does not change: any
  enabled console account can approve them, and the owner CLI remains as before.
- **Personal clients (`owner_account_id = ca_...`).** Clients registered by a signed-in console
  account (`operator` or `member`). Only that account may view consent for the client, approve or
  deny it, list or remove it in the console, or hold grants issued through it.

Ownership replaces the owner's vetting of the client name and callback, so the store enforces it in
every transaction that reads or uses a client, never only in the browser UI:

1. **Authorization initiation (`CheckConnectorRedirect`, `RequestConnectorAuthorization` on
   `GET /mcp/authorize`).** When `owner_account_id IS NOT NULL`, the lookup joins `ConsoleAccount`
   and requires `a.disabled = 0 AND a.role IN ('operator', 'member')`. A disabled owner's client is
   refused with `invalid_client` (`400`, no redirect).
2. **Consent preview and decision (`ConnectorConsentRequest`, `ApproveConnectorRequest`,
   `ApproveConnectorRequestWithout`, `DenyConnectorRequest` via `decideConnectorRequest`).** After
   resolving the signed-in console account and verifying the signed request, the store checks
   `client.OwnerAccountID == "" || client.OwnerAccountID == account.ID`. A mismatch returns
   `404 not_found` (`"unknown or expired connector request"`) **before** both
   `persistConnectorClock()` and `INSERT INTO ConnectorRequestUsed`. Another person therefore learns
   neither the client's name nor its callback, cannot approve or deny-redirect it, cannot spend the
   owner's pending request, and causes no database write. (If a personal client's owner is disabled,
   `connectorRedirect` refuses with `400 invalid_client`, while an enabled account whose ID does not
   match an enabled owner's client gets `404 not_found`.)
3. **Client authentication (`authenticateConnectorClient` on `/mcp/token` and `/mcp/revoke`).**
   The lookup left-joins `ConsoleAccount` on `owner_account_id`, always runs the constant-time
   SHA-256 digest comparison first, and refuses with `invalid_client` when an owner is present and
   not eligible (`disabled != 0` or `role NOT IN ('operator', 'member')`).
4. **Code exchange, refresh, access resolution, startup admission and restore-check
   (`connectorCode`, `connectorRefresh`, `connectorAccess`, `loadConnectorAccess`,
   `CountCopiedConnectorGrants`).** Every query joins `ConnectorClient c ON c.id = g.client_id` and
   requires `(c.owner_account_id IS NULL OR c.owner_account_id = g.account_id)` alongside
   `a.disabled = 0 AND a.role IN ('operator', 'member')`. A personal client can never redeem a code,
   refresh a token, or authenticate `/mcp` for any account other than its owner. Because
   `CountCopiedConnectorGrants` inspects pre-migration backups without migrating them
   (`PRAGMA main.user_version >= 39`), it applies the `c.owner_account_id` filter only when
   `user_version` is at least ADR 050's migration version, leaving the existing schema 39 and
   pre-ADR-050 queries unchanged.

### 2. Hub-wide switch

Self-service registration is off by default, matching `--connectors`, `--connector-send` and
`--connector-people`:

- `iris serve --connector-self-register` turns it on. It requires `--connectors` (which requires
  `--public-url`); starting with `--connector-self-register` without `--connectors` fails at
  startup.
- `GET /v1/ui/session` adds two fields:
  - `"connector_self_register"`: boolean, whether the hub accepts new console client registrations;
  - `"connector_mcp_url"`: string, `<public-url>/mcp`, present when `--connectors` is on, so the
    Account page can show the exact server URL beside the one-time credentials.
- Turning `--connector-self-register` off (or turning `--connectors` off) refuses new console
  registrations (`404 not_found`) and hides the creation form. It revokes no existing clients or
  grants, and a person can still list and remove their own registered clients on the Account page,
  just as they can still list and disconnect connected assistants without `--connectors`.

### 3. Presets and callback URLs

On the Account page, a signed-in person picks an assistant preset and enters the callback URL shown
by the assistant:

| Preset | Default name (editable) | `auth_method` | Callback URL |
|---|---|---|---|
| ChatGPT | `ChatGPT` | `client_secret_basic` | Entered from ChatGPT's OAuth settings |
| Claude | `Claude` | `client_secret_post` | Pre-filled with `https://claude.ai/api/mcp/auth_callback` (editable) |
| Gemini | `Gemini` | `client_secret_post` | Entered from Gemini's connector settings |
| Other | Entered by the person | Person chooses `client_secret_basic` (default) or `client_secret_post` | Entered by the person |

Presets live only in the console form. The hub receives and stores the validated `name`,
`auth_method` (`client_secret_basic` or `client_secret_post`), and one `redirect_uri` stored as a
single-element JSON array in `ConnectorClient.redirect_uris`.

Any enabled account (operator or member) may supply any HTTPS callback URI that satisfies ADR 045's
`validRedirectURI`: absolute `https://`, at most 2,048 bytes, a host and non-blocked port browsers
accept, no userinfo, no fragment, and no query keys reserved for OAuth responses (`state`, `iss`,
`code`, `error`, `error_description`, `error_uri`, checked after percent-decoding). A new URI also
has no control characters and no `Bidi_Control`: any person may now choose one, and
`iris connector client list` prints it to the hub owner's terminal. Iris never
fetches `redirect_uri` itself; only the browser navigates to it.

Members are not restricted to a hardcoded list of assistant hostnames. ChatGPT and Gemini display
their callback URLs in their own settings and do not promise a single fixed host or path across
releases; a hardcoded allowlist would break real assistants until a new Iris release shipped.
Because ownership confines consent and grants to the registrant, a member's callback cannot capture
another person's authorization code. The remaining unauthenticated error-redirect behaviour on
`GET /mcp/authorize` is documented under [Limits](#limits).

### 4. Limits, validation and password re-check

- **Clients per person:** at most **10** personal clients per account
  (`MaxOwnConnectorClients = 10`), checked inside the store write transaction with
  `SELECT COUNT(*) FROM ConnectorClient WHERE owner_account_id = ?`. At the limit, registration
  returns `409 conflict` with `details: {"limit": "connector_client_limit"}`. Shared clients
  (`owner_account_id IS NULL`) do not count toward any account's limit. Removing a client frees its
  slot at once.
- **Name and fields:** `name` reuses ADR 045's exact rule in `validateConnectorClient`: 1 to 128
  bytes of valid UTF-8, no control characters, no Unicode direction controls (`Bidi_Control`), and
  no leading or trailing spaces. Validation failures return `400 bad_request` with
  `details: {"field": "name" | "redirect_uri" | "auth_method"}` so the form marks the right input.
- **Current password required on creation:** registering a new personal client requires the
  account's `current_password`. Before ADR 050, someone with brief access to an unlocked browser
  could not mint a 90-day refresh token for their own server without already knowing a shared
  client's secret. With self-service registration, creating a client gives the caller its secret,
  which could be approved immediately in the same browser to obtain a 90-day refresh token that
  survives console logout and the 12-hour session limit. Requiring `current_password` closes that
  escalation on a rare operation (typically done once per assistant):
  - The handler validates `name`, `redirect_uri` and `auth_method` (via `validateConnectorClient`)
    **before** calling `passwordRate` or `verify` (matching `consolePassword`), so form typos never
    consume the shared 5-per-15-minute password attempt budget or Argon2id capacity.
  - The handler then verifies `current_password` outside the store lock using the existing
    `consoleAuth.passwordRate` (5 attempts per 15 minutes per account, 30 per minute hub-wide;
    `429 rate_limited` with `Retry-After`) and `consoleAuth.verify` (`429 Retry-After: 1` when the
    Argon2id pool is busy, `401 unauthorized` on a wrong password without ending the browser
    session, matching `POST /v1/ui/password`).
  - Inside the write transaction, the store rechecks `consoleSnapshot(before)` so a concurrent
    password change, disable or role removal aborts the registration.
  - Because `passwordRate` caps attempts at 5 per 15 minutes per account (and 30 per minute
    hub-wide), it also bounds client creation and `ConsoleAction` writes without a separate rate
    bucket.
- **Removal needs no password:** removing a client revokes its grants and stops access, so it asks
  only for an inline confirmation button (matching **Disconnect** in `Assistants.tsx`), never a
  password.

### 5. Console API, CLI and secret hygiene

The new console routes live under `/v1/ui/`, so `serveConsole` enforces closed-mode rejection,
HTTPS/loopback transport, exact same-origin `Origin`, console session cookie, session-bound
`X-Iris-CSRF`, strict JSON decoding (rejecting unknown fields), and `Cache-Control: no-store`:

- `GET /v1/ui/connector/clients` — lists the signed-in person's own registered clients
  (`owner_account_id = account.ID`), ordered by `created_ms, id`, returning
  `{"clients": [{"client_id", "name", "auth_method", "redirect_uris", "created_ms", "grants"}]}`
  where `grants` counts the client's grants that still hold a live credential (`liveConnectorGrant`).
  Never returns a secret. Works even when `--connectors` or `--connector-self-register` is off.
- `POST /v1/ui/connector/clients` — requires `--connectors` and `--connector-self-register`
  (otherwise `404 not_found`). Accepts
  `{"name", "redirect_uri", "auth_method", "current_password"}`. Generates a 384-bit random secret
  (`connectorSecret()`), stores only its SHA-256 digest, writes a `ConsoleAction` row
  (`connector_client_add`, actor and target both `account.ID`, never a secret or URI), sets
  `Cache-Control: no-store` and `Referrer-Policy: no-referrer`, and returns
  `{"client": ..., "client_secret": "..."}` once. The secret never appears in logs, error messages,
  audit rows or any later response.
- `POST /v1/ui/connector/clients/remove` — accepts `{"id": "cc_..."}` (matching
  `POST /v1/ui/connector/revoke`, keeping IDs out of request paths). Works even when `--connectors`
  or `--connector-self-register` is off. Inside one transaction, verifies
  `id = ? AND owner_account_id = ?` (returning `404 not_found` for unknown IDs, shared clients and
  other accounts' clients alike), persists the connector clock floor, revokes every grant of the
  client (clearing its admission index entries on commit), deletes the `ConnectorClient` row, and
  records `ConsoleAction` (`connector_client_remove`).

The owner CLI and `/v1/connector/clients` keep their existing contract:

- `ConnectorClient` JSON adds optional `"owner_account_id,omitempty"` (additive, 1.x-compatible).
- `iris connector client list` displays `owner=<account_id>` for personal clients and `shared` for
  hub-wide ones.
- `iris connector client remove ID` removes shared or personal clients alike, persisting the
  connector clock floor and revoking the client's grants.

In the console UI (`web/src/`):

- On the Account page, beside **Connected assistants**, a signed-in person sees their registered
  assistants (name isolated with `<bdi>`, callback host, creation date, short ID, live grant count,
  and confirmed **Remove** button using the same safe-focus pattern as `Assistants.tsx`, moving
  focus to **Keep** so a second Enter removes nothing).
- When `session.connector_self_register` is true, the card includes the **Add assistant** form
  (preset selector, editable name, callback URL, auth method for Other, current password).
- After creation, the one-time credentials panel displays the server URL (`connector_mcp_url`),
  `client_id` and `client_secret`, each with a copy button and a notice that the secret is shown
  only once. The secret stays in React component state only — never in `localStorage`,
  `sessionStorage`, the URL or console history — and is cleared when dismissed or on unmount.
- All strings are translated in every locale under `web/src/locales/`.

### 6. End of access, recovery and restore

- **Account disabled (`disabled = true` or `role = 'none'`).** Revokes all grants of the account
  (ADR 045) and blocks every personal client owned by that account at `/mcp/authorize`, consent,
  `/mcp/token`, `/mcp/revoke` and `/mcp`. The client rows stay visible in
  `iris connector client list` so the owner can audit or remove them (`iris connector client remove`).
  If the account is later re-enabled, no prior grant survives; the person must approve again and can
  remove or reuse their clients.
- **Password change, owner recovery and console activation.** Revoke grants as in ADR 045 and keep
  registered clients (shared and personal). Pending consent links expire in 5 minutes and end on
  hub restart.
- **Account deletion.** Iris has no console account deletion today. `owner_account_id` uses
  `REFERENCES ConsoleAccount(id)` without `ON DELETE SET NULL`, so a deleted account's personal
  client can never degrade into a hub-wide shared client. Any future deletion must revoke grants
  and delete the account's personal clients first.
- **Database restore.** Follows ADR 045: `dropRestoredCredentialsSQL` clears all grants, codes,
  refresh tokens, used nonces and rotates the request signing key, while keeping registered clients.
  A personal client cannot access anything without a fresh approval by its signed-in owner.

### 7. Migration and rollback

Schema migration `045` (`044` is [ADR 047](047-retry-clock.md), #677) runs:

```sql
ALTER TABLE ConnectorClient ADD COLUMN owner_account_id TEXT REFERENCES ConsoleAccount(id);
CREATE INDEX IF NOT EXISTS connector_client_owner
 ON ConnectorClient(owner_account_id) WHERE owner_account_id IS NOT NULL;
```

Existing rows keep `owner_account_id = NULL` (shared).

**Rollback:** requires **rollback with a backup restore**, never image-only rollback
([compatibility.md](../compatibility.md)). An older hub does not read `owner_account_id` and would
treat personal clients as hub-wide shared clients that any account could approve.

## Limits

- **Unauthenticated error redirects on `/mcp/authorize`.** `GET /mcp/authorize` validates
  `client_id` and `redirect_uri` without a console session and redirects later OAuth errors (`302`)
  to `redirect_uri` (RFC 6749 §4.1.2.1). Any enabled account allowed to register an arbitrary HTTPS
  callback can therefore build an `/mcp/authorize` link that bounces a browser to that HTTPS URL.
  Console accounts are operator-provisioned (not open self-sign-up), `--connector-self-register` is
  off by default, and every client is tied to its `owner_account_id` and audited.
- **Browser `Origin` on `POST /mcp` is unchanged.** ADR 045 allows omitted `Origin` (server-to-server
  clients) and the fixed origins `<public-url>`, `https://claude.ai`, `https://chatgpt.com` and
  `https://gemini.google.com`. Registering an "Other" callback does not add its origin to that list;
  a browser-based client on another origin that sends a cross-origin `Origin` header is still
  refused.
- **Self-chosen client name (`sender_connector`).** A person chooses their own client's name and
  can name a custom client `"Claude"`. As ADR 045 already notes, `sender_connector` is attribution
  text, not proof of which assistant holds the secret; direction controls are still rejected and
  `<bdi>` isolates the name in the console.
- **Shared password attempt budget.** Verifying `current_password` shares `passwordRate` (5 per
  15 minutes per account) with login and password change. Adding more than five clients in 15
  minutes hits `429` until the window resets.
- **A saved password weakens the re-check.** The form names its fields for password managers. Where
  the browser has the Iris password saved, someone at an unlocked browser may pass the check without
  knowing the password. This was found by reading and not tried in the browsers.
- **A client registered under an old password survives a password change.** The change ends every
  connection but keeps the clients, so that nobody has to set up each assistant again. Someone who
  knew the old password can have registered a client of their own and kept its secret. It can do
  nothing until the person approves it, but approving asks for no password. The person could take it
  for one of theirs, or someone could approve it at their unlocked browser. So the console asks the
  person to remove every assistant that they don't recognise: on the login page after a password
  change, if the hub lets people add assistants, and always above the list on the Account page.
- **Restoring a backup taken before a client was removed.** Restore wipes grants but keeps
  `ConnectorClient` rows from the backup. A client removed after the backup reappears in a restore
  (without grants); a person who removed a client because its secret leaked should check their list
  after a restore.
- **Operator console UI for another person's clients.** In this design, operators inspect and remove
  another person's personal clients via `iris connector client list|remove` or block them by
  disabling the account. An operator panel on the Accounts page can be added separately later.

## Alternatives

- **Restrict members to a hardcoded allowlist of callback hosts.** Rejected because ChatGPT and
  Gemini display their own callback URLs and do not promise permanent hostnames or paths; an
  allowlist would break legitimate assistants until Iris shipped an update. Ownership already stops
  a member's client from capturing another person's approval.
- **Enable self-service automatically with `--connectors`, with an opt-out flag.** Rejected because
  an upgrade would silently grant members a new registration capability (including arbitrary HTTPS
  error-redirect callbacks on `/mcp/authorize`). Opt-in matches `--connector-send` and
  `--connector-people`.
- **Skip the `current_password` re-check on client creation.** Rejected because an unlocked browser
  session could otherwise create a client, copy its secret, approve it and keep a 90-day refresh
  token that survives console logout.
- **Delete personal clients automatically when an account is disabled.** Rejected because a temporary
  disable would force re-entering client IDs and secrets in external assistant settings. Blocking
  all use while disabled gives the same access stop while letting the owner remove rows explicitly.

## Tests it needs

1. **Store isolation (cross-account):** person B cannot view consent (`ConnectorConsentRequest`),
   approve (`ApproveConnectorRequestWithout`), deny (`DenyConnectorRequest`), list
   (`OwnConnectorClients`) or remove (`RemoveOwnConnectorClient`) a client owned by person A.
   Person B's failed consent attempt does not spend person A's signed request nonce, so person A can
   still approve it.
2. **Store invariant on grants:** even if a row is altered directly in SQLite so a grant on a
   personal client names another account, `connectorCode`, `connectorRefresh`, `connectorAccess`,
   `loadConnectorAccess` and `CountCopiedConnectorGrants` all refuse/ignore it.
3. **Shared clients unchanged:** a client with `owner_account_id IS NULL` can still be approved by
   any enabled account, does not appear in `OwnConnectorClients`, cannot be removed through
   `RemoveOwnConnectorClient` (`404 not_found`), and does not count against any person's 10-client
   limit.
4. **Disabled account:** once person A is disabled (or given `role = 'none'`), person A cannot
   register/list/remove clients, and person A's existing personal clients are refused at
   `GET /mcp/authorize` (`400 invalid_client`, no redirect), `/mcp/token` (`401 invalid_client`),
   `/mcp/revoke` (`401 invalid_client`), consent and `/mcp`. Re-enabling requires fresh consent.
5. **Limits and validation:** an 11th personal client for one account fails with `409 conflict`
   (`details.limit = "connector_client_limit"`); removing one allows adding another. Invalid name
   (empty, >128 bytes, control char, bidi control, surrounding space), invalid redirect URI
   (HTTP, userinfo, fragment, blocked port, reserved OAuth query key), and invalid `auth_method`
   fail with `400 bad_request` and the right `details.field`.
6. **Hub auth, CSRF, switch and password re-check:**
   - Requests to `/v1/ui/connector/clients` and `/v1/ui/connector/clients/remove` without a valid
     session cookie, exact `Origin`, or valid `X-Iris-CSRF` token are refused (`401`/`403`).
   - Mixed bearer + console cookie is refused (`403`).
   - `POST /v1/ui/connector/clients` returns `404` when `--connector-self-register` (or
     `--connectors`) is off, while `GET /v1/ui/connector/clients` and
     `POST /v1/ui/connector/clients/remove` still work.
   - Wrong `current_password` returns `401` without ending the browser session; busy Argon2id pool
     returns `429 Retry-After: 1`; exceeding `passwordRate` returns `429` with `Retry-After`;
     changing password concurrently during verification aborts creation via `consoleSnapshot`.
   - Creation response carries `Cache-Control: no-store`, `Referrer-Policy: no-referrer`, and the
     secret appears in that response only — never in `GET /v1/ui/connector/clients`, hub logs, or
     `ConsoleAction`.
7. **Migration, restore-check and owner CLI:** upgrading an existing database preserves existing
   clients with `owner_account_id IS NULL`; `CountCopiedConnectorGrants` succeeds on pre-migration
   schema 39 and 40–43 backups without `owner_account_id` and enforces ownership on migrated
   backups; `iris connector client list` displays shared vs owned clients; `iris connector client
   remove` persists the connector clock floor, removes a personal client and revokes its grants.
8. **Console UI and locales:** Account page tests cover preset selection (ChatGPT, Claude, Gemini,
   Other), one-time secret display and clearing on dismiss/unmount, copy buttons, error states
   (wrong password, rate limit, client limit, field errors, CSRF/session expiry), safe-focus
   confirmation on Remove, hidden creation form when `connector_self_register` is false, and
   complete translations in every file under `web/src/locales/`.

## Rollout

Each slice is its own pull request with 100% coverage and two independent reviews:

1. **Migration, store and owner CLI:** schema migration, `ConnectorClient.OwnerAccountID`, store
   ownership enforcement across every connector query, `AddOwnConnectorClient`,
   `OwnConnectorClients`, `RemoveOwnConnectorClient`, owner CLI display, and store/CLI tests.
2. **Hub HTTP and flags:** `--connector-self-register`, `GET /v1/ui/session` fields,
   `GET /v1/ui/connector/clients`, `POST /v1/ui/connector/clients` (with password re-check),
   `POST /v1/ui/connector/clients/remove`, and hub tests.
3. **Console UI, locales and docs:** Account page UI, all `web/src/locales/*.ts` translations,
   unit and Playwright tests, and updates to `docs/connectors.md`, `docs/api.md`, `docs/deploy.md`
   and `docs/architecture.md`.
