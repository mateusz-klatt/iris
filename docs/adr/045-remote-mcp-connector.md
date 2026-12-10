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

- The configured public origin's `POST /mcp` is the canonical resource URL
  ([RFC 9728 §3.3](https://www.rfc-editor.org/rfc/rfc9728.html#section-3.3)). It uses the Go
  SDK v1.9 Streamable HTTP handler in stateless mode with JSON responses. Other methods get
  `405` with `Allow: POST`. The hub validates one JSON-RPC request or notification before
  dispatch. It refuses batches, duplicate or incorrectly cased envelope keys, trailing data and
  `subscriptions/listen`. The server does not advertise tool list change notifications.
- A request may omit `Origin`. A supplied value must be the configured public origin,
  `https://claude.ai` or `https://chatgpt.com`. This check rejects requests from other browser
  origins. A non-browser client can omit or forge the header, so access still requires a valid
  bearer. The endpoint refuses console cookies.
- The hub skips machine authentication. It checks token shape and a memory index of committed
  access-token digests before taking an authentication slot. Missing, malformed, expired or
  unknown bearers and bearers for another resource consume OAuth quota without a database read.
  Startup indexes tokens for enabled operators and members. Disabling an account or removing
  its console role revokes its grants and removes them from the index. The index identifies the
  grant's rate window before authentication. An exhausted window costs no slot or SQLite read.
  Requests for one grant
  take turns, so one grant queues for at most one of two read-only lookups with a one-second
  deadline. claude.ai and ChatGPT send tool calls in parallel, so a request waits for its
  grant's turn and then for a lookup within one budget of 200 ms, or until its context ends.
  When the budget runs out it receives `429`.
  SQLite rechecks every admitted request. Each grant admits at most two concurrent tool calls.
  Four hub-wide response slots each cover dispatch and writing a buffered response. One grant
  can occupy at most three. The write
  deadline is the earlier of the request deadline and the 30-second tool budget plus one second
  for the transport. The request body cap is 64 KiB,
  the tool deadline is 30 seconds, the encoded tool text cap is 1,984 KiB, and the whole response
  cap is 4 MiB.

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

Every tool result puts user, host and agent text in `untrusted_data`, including repository,
agent and client names and the approving account's display text. A thread title or search hit
carries the source message's sender attribution. Generated IDs stay outside the envelope for
addressing. The result leads with the stdio server's notice (R10). Tool annotations mark the
read tools `readOnlyHint`. Each tool carries `securitySchemes` (oauth2 plus its scope),
both in `_meta` and at the top level of the tool, because ChatGPT reads the top level.

### OAuth 2.1

The hub is both the authorization server and the protected resource.

- **Issuer and resource:** `https://<public-url>/mcp`, with no trailing slash.
  The public URL is limited to 1024 bytes at startup, including after origin normalization.
  The store enforces the same budget plus `/mcp` when it signs a consent request.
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
  returns a tool error with an `insufficient_scope` challenge in `_meta["mcp/www_authenticate"]`.
  It includes an `error_description`, `resource_metadata` and the required scope.
- **Grants:** `authorization_code` with PKCE `S256` only, plus `refresh_token`. The
  `resource` parameter (RFC 8707) is required on the authorize request, the code exchange
  and every refresh, and must equal the currently configured resource byte for byte
  (`invalid_target`). Consent, code exchange, refresh and access-token resolution also
  require the stored resource to match the current configuration.
  `iss` is returned on the authorization response (RFC 9207).
- **Clients:** pre-registered confidential clients only, with no dynamic registration and
  no client ID metadata documents. The owner runs
  `iris connector client add --name … --redirect-uri … [--auth-method client_secret_basic|client_secret_post]`.
  The hub prints the client secret exactly once. Redirect URIs must be HTTPS and contain no
  fragment, userinfo, or query keys reserved for OAuth responses (`state`, `iss`, `code`, `error`,
  `error_description`, `error_uri`). The check decodes percent escapes in query keys. The hub
  compares approved URIs byte for byte. The owner pastes the client ID and
  secret into the assistant's advanced OAuth settings. The callback each assistant shows
  is the one registered: today `https://claude.ai/api/mcp/auth_callback` and the ChatGPT
  connector callback it displays.
- **Tokens:** everything is opaque and random, and only SHA-256 digests are stored, like
  host tokens. Client secrets are too. A secret is 384 random bits that the hub generates, so it
  cannot be guessed and a slow hash protects nothing. Argon2id would only let anyone who can reach
  `/mcp/token` fill the console's password work pool and lock people out of signing in. The digest
  is compared in constant time. Client authentication reads first and is rechecked in the
  transaction that modifies grants. An unknown client ID costs the same initial lookup and
  comparison as a known one. Each authenticated client can have two requests using or waiting for
  the writer. Unknown, expired and foreign tokens sent to revocation finish in the read transaction.

  | Item | Lifetime | Rule |
  |---|---|---|
  | Access token | 15 minutes | — |
  | Authorization code | 2 minutes | single use |
  | Signed authorization request | 5 minutes | decided once |
  | Refresh token | 90 days | issued only with `offline_access`. A successor never outlives its predecessor. Reuse of a spent token revokes the whole grant. |

  A grant holds one usable access token at a time. A refresh immediately replaces it and
  keeps the previous digest for revocation only, until its original expiry. The first refresh is
  available immediately. Further rotations for the same grant are at least five minutes apart,
  a third of the access lifetime, so a client that refreshes ahead of expiry is not refused.
  An early rotation gets `429 temporarily_unavailable` with `Retry-After`. RFC 6749 5.2 has no
  code for it, but the refused refresh token stays unspent and the access token stays valid, so
  the grant survives. The codes 5.2 does define would each tell the client the grant or request
  is bad. The interval bounds a grant's history to 25,920 spent refresh tokens over a 90-day
  chain and three superseded access digests.
  Reuse detection runs before the interval check. Rotation cannot
  tell a thief from the client itself. A client that loses a refresh
  response and retries with the same token reuses a spent token, and that revokes the grant,
  so the person must approve the connector again. A refused code exchange revokes its grant,
  because the code is then spent and the grant has nothing else. A code or refresh token is
  unknown once it has expired, so replaying an expired code returns `invalid_grant` and
  revokes nothing. RFC 6749 makes revocation on code reuse a SHOULD, and a code lives two
  minutes. Another client's authorization code or refresh token gets the same `invalid_grant`
  response as an unknown one. Lists and counts select grants that still have a live credential.
  Retention runs at startup and hourly, pruning up to 256 expired rows per connector table and
  up to 256 grants whose credentials are gone. A grant rotating at the floor adds 12 access
  digests an hour, so one sweep keeps pace with 21 such grants. Expired rows the sweep has not
  reached yet are never accepted, because every lookup compares expiry. Code reuse, refresh-token reuse and RFC 7009 revocation are recorded as console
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
  reject. A change between operator and member or a change to repository access keeps the
  grant, because every call rechecks the role and the repository grants live.
- **Hygiene:** every OAuth and `/mcp` response is `Cache-Control: no-store` and
  `Referrer-Policy: no-referrer`. After the Host check, the hub logs a fixed method and route label and
  HTTP status or `panic`. It logs at most one HTTP error response per minute across connector
  routes, and that line carries `suppressed=N`, the error responses left out since the previous
  one. The access line excludes request paths, query strings, headers and bodies. A path with control
  characters is refused before routing. The hub uses the RFC 6749 5.2 JSON shape for refusals
  before routing.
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
   record the nonce until the value expires, so one value is decided once. Retention advances a
   persisted expiry floor in the same transaction that prunes expired nonces. Consent checks
   expiry against both the wall clock and that floor, including after a restart.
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
- `ConnectorRequestExpiry`, the nondecreasing consent expiry floor

Migration 039 removes schema 038's Argon2id clients and their grants, codes, refresh tokens
and pending requests. The old records cannot yield a SHA-256 digest of the original secret.
The owner registers the clients again with `iris connector client add`, and people approve
them again. Expiry indexes support credential cleanup, and a partial index finds unspent
refresh tokens by grant without scanning spent-token history.

Migration 040 rotates the signing key because earlier hubs may have pruned nonces without
recording a floor. It preserves registered clients and issued grants.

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
- OAuth routes and unauthenticated MCP requests share a quota independent of the console's
  anonymous quota. A flood can exhaust OAuth discovery, consent initiation, exchange or
  refresh capacity. Holders of live tokens for multiple grants can still occupy both MCP lookup slots.
- The connector write deadline covers the hub's connection to its proxy or client. A proxy
  can keep buffering a response after the hub has finished writing it.
- A large backward clock correction can temporarily refuse newly signed consent requests.
  Their five-minute expiry must fall after the persisted floor.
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
3. `/mcp` with the read tools.
   - `whoami` projects the live account, its grant scopes and up to 100 readable repositories
     in the operation's own snapshot. `fleet` selects up to 100 repositories, agents and
     live claims each, and 32 recent mail entries. The MCP projection omits message sequence
     and claim fence counters. The connector roster is selected before
     presence and mail counts are loaded.
   - `threads` loads up to 32 participants and 32 authors per row. Members get chronological
     matches and cursors, because FTS5's BM25 uses statistics from the entire index.
     When a list is cut, `whoami` and `fleet` mark the result and `threads` marks the affected
     row with `truncated: true`.
   - `thread` selects a page in SQL before fetching bodies or recipients. A page contains up to
     50 messages and 256 KiB of subjects and bodies. The store caps each body at 16 KiB and each
     subject at 1 KiB, so pages keep bodies whole.
   - The hub copies the SDK tool's `_meta.securitySchemes` to the top level of the
     `tools/list` response and enforces `Cache-Control: no-store`. The hub's public Host
     check applies when the TLS proxy forwards from loopback.
4. `send` behind `iris.send`.

After slice 3 is deployed, run UAT by adding the connector in claude.ai and in ChatGPT.
