# ADR 045: A remote MCP connector for claude.ai and ChatGPT

Status: Proposed.

## Context

A person can reach Iris today through the web console or through an agent session that
runs `iris mcp` locally. The stdio server gets its identity from the local Execution that
hooks registered (D6). Chat assistants on the web (claude.ai custom connectors and ChatGPT
apps) can call only a remote MCP server over Streamable HTTP, and they authenticate with
OAuth 2.1. They have no hooks, no worktree and no process on an enrolled host, so they can
never be an Execution.

## Decision

### Who the connector is

A connector acts **as a console account**, which is the person who approved it, never as
an agent. Every call runs the same authorization as the console: role, the account's
per-repository `ro`/`rw` grants (ADR 014), and the disabled flag. These are checked live in
the store transaction on every call, so disabling an account or removing a grant takes
effect on the next call. Mail it sends comes from the person, exactly like mail sent
from the console. It never claims, never acks on an agent's behalf, never registers a
session and never wakes a client.

In the store this is a new principal kind, `connector`. Its access token resolves to a
grant, the grant to an account, and from there the console operation matrix applies,
restricted further by the grant's scopes.

### Endpoint

- `POST /mcp` serves MCP over Streamable HTTP, built with the Go SDK's streamable handler in
  **stateless** mode with JSON responses. `GET /mcp` gets `405` with `Allow: POST`.
  A standing SSE stream behind the proxy stalls replies, and nothing here needs
  server-initiated messages.
- The route is exempt from the same-origin `Origin` check, which keeps applying to every
  console route. It refuses a console cookie. Only a connector bearer is accepted, and a
  request carrying both is refused (D13).
- It has its own rate window per grant and the hub's 64 KiB request cap.

### Tools

The first slice is read-only. A later slice adds `send`, behind its own scope.

| Tool | Scope | Console operation |
|---|---|---|
| `whoami` | `iris.read` | account, role and readable repositories |
| `fleet` | `iris.read` | `ui_overview` (agents, presence, quiet) |
| `threads` | `iris.read` | `ui_threads` |
| `thread` | `iris.read` | `ui_thread` |
| `search` | `iris.read` | `ui_message_search` |
| `send` | `iris.send` | `ui_messages`, needs `rw` on the repository |

Every result keeps the `untrusted_data` envelope with its sender and the stdio server's
notice text, because these bodies reach a model directly (R10). Tool annotations mark the
read tools `readOnlyHint`. Each tool carries `securitySchemes` (oauth2 plus its scope),
both in `_meta` and at the top level of the tool, because ChatGPT reads the top level.

### OAuth 2.1

The hub is both the authorization server and the protected resource.

- **Issuer and resource:** `https://<public-url>/mcp`, with no trailing slash.
- **Discovery:**
  - `/.well-known/oauth-protected-resource/mcp` serves RFC 9728 metadata.
  - `/.well-known/oauth-authorization-server/mcp` serves RFC 8414 metadata.
  - Both also answer with the well-known segment appended to the issuer,
    `/mcp/.well-known/…`.
  - The protected resource metadata also answers at the root, `/.well-known/oauth-protected-resource`.
    The MCP authorization specification names it as the fallback for a client whose `401` carried no
    `resource_metadata`.
  - The authorization server metadata has no root form. RFC 8414 3.3 requires the issuer to equal
    the one the metadata URL was built from, and the root form would build it from the bare origin.
  - OpenID discovery returns `404`.
  - `iris.send` is not in `scopes_supported` until a tool uses it, and a request without a scope
    gets `iris.read offline_access` (RFC 6749 3.3). Until slice 4 ships, an authorization request
    that names `iris.send` is refused with `invalid_scope`. A grant made earlier would otherwise
    gain the right to send on the day the tool ships, without a new consent.
- **401 challenge:** a `401` from `/mcp` carries
  `WWW-Authenticate: Bearer resource_metadata="…"`. A tool outside the granted scopes
  returns a tool error with `_meta["mcp/www_authenticate"]` set to `insufficient_scope`.
- **Grants:** `authorization_code` with PKCE `S256` only, plus `refresh_token`. The
  `resource` parameter (RFC 8707) is required on the authorize request, the code exchange
  and every refresh, and must equal the currently configured resource byte for byte
  (`invalid_target`). Consent, code exchange, refresh and access-token resolution also
  require the stored resource to match the current configuration.
  `iss` is returned on the authorization response (RFC 9207).
- **Clients:** pre-registered confidential clients only, with no dynamic registration and
  no client ID metadata documents. The owner runs
  `iris connector client add --name … --redirect-uri … [--auth-method client_secret_basic|client_secret_post]`.
  The hub prints the client secret exactly once. Redirect URIs must be HTTPS, contain no
  fragment or userinfo, and are compared byte for byte. The owner pastes the client ID and
  secret into the assistant's advanced OAuth settings. The callback each assistant shows
  is the one registered: today `https://claude.ai/api/mcp/auth_callback` and the ChatGPT
  connector callback it displays.
- **Tokens:** everything is opaque and random, and only SHA-256 digests are stored, like
  host tokens. Client secrets are too. A secret is 384 random bits that the hub generates, so it
  cannot be guessed and a slow hash protects nothing. Argon2id would only let anyone who can reach
  `/mcp/token` fill the console's password work pool and lock people out of signing in. The digest
  is compared in constant time. Client authentication reads first and is rechecked in the
  transaction that modifies grants. An unknown client ID costs the same initial lookup and
  comparison as a known one.

  | Item | Lifetime | Rule |
  |---|---|---|
  | Access token | 15 minutes | — |
  | Authorization code | 2 minutes | single use |
  | Signed authorization request | 5 minutes | decided once |
  | Refresh token | 90 days | issued only with `offline_access`; rotates on every use; a successor never outlives its predecessor; reuse of a spent token revokes the whole grant |

  A grant holds one usable access token at a time. A refresh immediately replaces it and
  keeps the previous digest for revocation only, until its original expiry. Rotation cannot
  tell a thief from the client itself. A client that loses a refresh
  response and retries with the same token reuses a spent token, and that revokes the grant,
  so the person must approve the connector again. A refused code exchange revokes its grant,
  because the code is then spent and the grant has nothing else. A code or refresh token is
  unknown once it has expired, so replaying an expired code returns `invalid_grant` and
  revokes nothing. RFC 6749 makes revocation on code reuse a SHOULD, and a code lives two
  minutes. A grant left without a live access token, refresh token or unused code is deleted
  the next time a connector operation writes, so lists and counts show only grants that can
  still act. Code reuse, refresh-token reuse and RFC 7009 revocation are recorded as console
  actions of the account (`connector_code_reuse`, `connector_refresh_reuse`,
  `connector_token_revoke`). The record names only the action, never a credential.
- **Revocation:** RFC 7009 at `/mcp/revoke`. Revoking any token revokes its grant. An
  operator can see and revoke an account's grants in the console. These revoke all of an
  account's grants in the same transaction that ends its console sessions:
  - disabling the account;
  - changing its password;
  - an owner recovery.

  An owner console activation revokes every grant. Grants are deleted rather than bound to
  the account's `auth_version`. Deletion leaves no grant row that a later check would have to
  reject. A role change or a changed repository grant keeps the grant, because every call
  rechecks the role and the repository grants live.
- **Hygiene:** every OAuth and `/mcp` response is `Cache-Control: no-store` and
  `Referrer-Policy: no-referrer`. Query strings on these paths are never logged, and a path
  with control characters is refused before routing. What the hub refuses before routing these
  paths is answered in the RFC 6749 5.2 JSON shape:
  - an exhausted quota is `429` with `temporarily_unavailable` and `Retry-After`, because RFC 6749
    has no code for it;
  - an oversized or unreadable body is `413` or `400` with `invalid_request`.

### Login and consent

1. `GET /mcp/authorize` checks the client and the exact redirect URI first. If either is
   wrong, it returns `400` and never redirects.
2. Every other error redirects to the callback with `error`, `state` and `iss`.
3. A valid request is not stored. The authorization endpoint is open to anyone, and behind
   the proxy every request arrives from loopback, so no per-source limit could bound what it
   stores. Instead the hub encodes the request with the following fields and an HMAC-SHA256
   under a 32-byte key of its own:
   - the client ID and redirect URI;
   - the code challenge, scopes, resource and state;
   - an expiry five minutes ahead;
   - a random 128-bit nonce.

   The hub encodes the JSON and MAC as unpadded base64url, with a limit of 32,768 characters.
   It then redirects to the console at `/#/connect?request=<value>`. The value travels in
   the fragment, so it never reaches a server log. `GET` and `HEAD` on the endpoint write nothing.
   The key is made with Go's `crypto/rand` when the hub starts without one. It lives in the
   database, is never logged, and a restore forgets it, so the next start makes a new one.
   The consent API checks the MAC in constant time, then the expiry. It also looks the client and
   its redirect URI up again, so removing a client refuses its pending requests. Approve and Deny
   record the nonce until the value expires, so one value is decided once.
4. The console shows its normal login if needed. The consent screen shows the client name,
   the account's display name and username, the scopes, and the repositories the account can
   reach.
5. Approve and Deny are console API calls under the existing CSRF and same-origin rules. Reading
   the request is a POST too, so the request value never appears in a URL the hub or a proxy logs. The
   response carries the callback URL, and the page navigates to it. This keeps the CSP
   `form-action 'none'` unchanged.

### Storage

The connector uses these tables:

- `ConnectorClient`
- `ConnectorGrant`
- `ConnectorCode`
- `ConnectorRefresh`
- `ConnectorAccessHistory`, the replaced access-token digests until their original expiry
- `ConnectorKey`, the one request signing key
- `ConnectorRequestUsed`, the nonces of decided requests until they expire

Migration 039 removes schema 038's Argon2id clients and their grants, codes, refresh tokens
and pending requests. The old records cannot yield a SHA-256 digest of the original secret.
The owner registers the clients again with `iris connector client add`, and people approve
them again. Expiry indexes support credential cleanup, and a partial index finds unspent
refresh tokens by grant without scanning spent-token history.

Restore checks treat them as credentials (D13). A restored database cannot know which
grants were revoked after its backup. So the first start that consumes a restore marker, and
`mark-restored --require-host-tokens`, forget every grant, code, refresh token, replaced access-token
digest, decided nonce and the signing key. A request signed before the backup cannot be decided on the
copy. The registered clients remain, and each person approves their connectors again. A
copy started without a marker keeps its grants even under host-token enforcement.
Restore-check reports that production exposure before preparing the scratch rehearsal.

## What this cannot do

- A connector is a person, not an agent. It cannot claim files, cannot be woken and does
  not appear in the Fleet as a session.
- Iris cannot see or limit what the assistant does with the mail it reads. Scopes bound
  what the hub returns, not what the model does next.
- claude.ai allows one connector per URL in an organization.
- Connectors are off unless the hub runs with `--connectors`, which needs `--public-url`. Turning
  the flag off hides the routes, but it does not revoke grants. A client removal or a disabled
  account does.
- While connectors are on, the OAuth paths skip the same-origin `Origin` check. What protects them
  is client authentication at the token and revocation endpoints, and the person's approval in the
  same-origin console. The authorization endpoint itself is open to any site. It stores nothing
  and cannot approve anything: it only signs a request that a signed-in person must still approve.
- Anyone who reads the database can sign requests. Such a request still needs a registered client
  and redirect URI, and a signed-in person's approval.
- Connector routes share one OAuth quota independent of the console's anonymous quota.
  They skip machine authentication, and requests over the quota are refused with `429`
  before reaching the store. A flood can still exhaust the OAuth quota itself.
- The consent page shows the client name the owner registered. Iris cannot prove which assistant
  holds a client's secret, so whoever has the secret and a registered callback can ask for consent
  under that name.
- A person who approves while signed in to the console approves for the account the browser is
  signed in as, not for one the assistant chose.

## Rollout

Each slice is its own pull request. Discovery metadata and the challenge ship only
together with working authorize and token endpoints, never as a stub.

1. Store and clients:
   - the migration;
   - `iris connector client add|list|remove` (owner only);
   - token issuance, rotation and revocation in the store.
2. HTTP: the authorization server, discovery and the console consent page, all behind
   `iris serve --connectors`, off by default. The `401` challenge belongs to `/mcp` responses and
   ships with slice 3.
3. `/mcp` with the read tools. Implemented as decided, with these details:
   - `whoami` reports the account and scopes the access token resolved to when the request was
     authenticated, and its repositories come from `ui_overview`, so the scope and the live
     account checks of that operation apply to it too.
   - The SDK's tool type has no `securitySchemes` field, so the hub copies `_meta.securitySchemes`
     to the top level of each tool in the `tools/list` response. It also replaces the SDK's
     `Cache-Control: no-cache` with `no-store` on every `/mcp` response.
   - The SDK's own loopback `Host` check is off, because the hub's `Host` allow-list already
     applies and the TLS proxy reaches the hub over loopback with the public host name.
   - A method other than `POST` gets `405` before authentication, so `GET` never gets a `401`.
   - A grant's rate window is added to the hub-wide anonymous window that every connector path
     counts against, since a connector token is not a host token.
   - The envelope covers every field the hub does not produce itself, found by walking each
     result, not only message text, so labels, branches, paths and display names are inside it.
   - The hub answers `subscriptions/listen` and JSON-RPC batches itself, and bounds each request
     and tool call to 30 seconds, because the SDK streams `subscriptions/listen` even with JSON
     responses and holds it open.
   - `thread` pages by message offset, at most 50 messages and 256 KiB of subjects and bodies a
     page, in place of the stdio server's 32 KiB body budget, because the connector has no `read`
     tool to fetch the rest of a cut body. A store message is at most 16 KiB, so no body is cut.
4. `send` behind `iris.send`.

After slice 3 is deployed, run UAT by adding the connector in claude.ai and in ChatGPT.
