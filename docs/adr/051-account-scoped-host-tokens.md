# ADR 051: Account-scoped host tokens and self-service computer enrollment

Status: Accepted on 2026-12-19 by the architect (WSL, Gemini Carbon High), for issue #795. Extends
[ADR 040](040-host-bound-tokens.md). All three parts of the [rollout](#rollout) are built.

## Context

In [ADR 040](040-host-bound-tokens.md), host tokens are bound to a single logical `host_id` so one
host cannot act for another host's sessions or mailboxes. However, a host token has no console
account owner and no repository scope: any valid host token can list agents across every repository
on the hub, register sessions in any repository, take claims there, and send cross-repository mail
to any agent. Only the hub's owner can mint host tokens with `iris token add --host-id ID NAME` and
deliver the secret out of band.

Because a console member's `ro`/`rw` repository grants (ADR 014) do not apply to host tokens,
letting a member mint an ordinary host token from the console would let someone with access to one
repository reach every repository on the hub.

This ADR designs **Option 1** from #795: host tokens owned by a console account and confined to
that account's live repository grants on every machine route, enrolled from the console's Account
page with short-lived single-use enrollment codes.

## Decision

### 1. Ownership and schema

`HostToken` gains two nullable columns, and a new table `HostEnrollment` tracks pending enrollment
codes:

```sql
ALTER TABLE HostToken ADD COLUMN owner_account_id TEXT REFERENCES ConsoleAccount(id);
ALTER TABLE HostToken ADD COLUMN label TEXT;
CREATE INDEX IF NOT EXISTS host_token_owner
 ON HostToken(owner_account_id) WHERE owner_account_id IS NOT NULL;

CREATE TABLE HostEnrollment (
 id TEXT NOT NULL UNIQUE,
 digest BLOB NOT NULL PRIMARY KEY CHECK(length(digest)=32),
 owner_account_id TEXT NOT NULL REFERENCES ConsoleAccount(id),
 host_id TEXT NOT NULL,
 token_name TEXT NOT NULL,
 label TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 expires_ms INTEGER NOT NULL,
 used_ms INTEGER
);
CREATE INDEX host_enrollment_owner ON HostEnrollment(owner_account_id);
CREATE INDEX host_enrollment_expiry ON HostEnrollment(expires_ms);
```

- **Unowned tokens (`owner_account_id IS NULL`).** Existing host tokens and any token created by
  `iris token add --host-id ID NAME` (owner CLI) belong to nobody and keep their ADR 040
  fleet-wide repository reach unchanged.
- **Account-scoped tokens (`owner_account_id = ca_...`).** Always carry a non-null `host_id`
  (enforced even on hubs in compatibility mode; never unbound) and enforce both ADR 040 host
  binding and the owning account's live role and repository grants on every machine transaction.
- **Non-downgrading foreign keys.** `owner_account_id REFERENCES ConsoleAccount(id)` uses SQLite's
  default restrict/no-action behaviour (never `ON DELETE SET NULL`), so deleting an account can
  never silently turn a member's scoped host token into an unowned fleet-wide token.

### 2. Hub-wide switch

Self-service computer enrollment is off by default, matching ADR 045/046/050:

- `iris serve --host-self-register` turns it on. The codes need active console authentication. Without
  it the hub starts all the same and says in its log that it adds no computers: the first account is
  made on a running hub, and a closed console never stops coordination.
- `GET /v1/ui/session` adds `"host_self_register": bool` (and `"hub_url": string` when configured
  via `--public-url`, else derived by the console from its origin) so the Account page knows
  whether to offer **Add computer** and which `--hub` URL to display in the `iris setup` command.
- Turning `--host-self-register` off hides the creation form and refuses new enrollment requests
  (`404 not_found`). Existing personal host tokens keep working, and a person can still list and
  revoke their own computers and pending enrollments on the Account page.
- Without the switch `POST /v1/enroll` answers like any unknown path, also to a code from before it
  was turned off. So a hub that doesn't use this has no new route.

### 3. Host IDs and token names

A person never chooses a `host_id` or `HostToken.name`. On the Account page they enter only a
friendly computer `label` (1 to 64 bytes of valid UTF-8, no control characters, no Unicode
direction controls `Bidi_Control`, no leading or trailing spaces; isolated with `<bdi>` in the
console).

- The hub assigns a random `host_id` of the form `h_<16 lowercase hex>` (18 bytes, always valid
  under `config.ValidHostID`, never colliding with OS hostnames or reserved `operator`/`unknown`).
- The hub assigns a random `HostToken.name` of the form `ht_<16 lowercase hex>` (always matching
  `tokenName`, never reusing a revoked name or colliding across accounts).
- Two accounts can both label a machine `"MacBook"` without a `UNIQUE(name)` collision or leaking
  what labels another account uses.

### 4. Repository authorization matrix (every machine route)

In `activeTokenBinding` (`internal/store/machine_authorization.go`), whenever `owner_account_id IS
NOT NULL`, the store joins `ConsoleAccount a ON a.id = HostToken.owner_account_id` and requires
`a.disabled = 0 AND a.role IN ('operator', 'member')`. Otherwise authentication fails immediately
with `401 unauthorized` (`invalid or revoked bearer token`), and `TokenActive` returns `false` so
live `/v1/watch` WebSockets close.

When `owner_account_id` is an enabled **`operator`**, the token keeps full repository access and
may create repositories (matching the operator's console role), while remaining strictly bound to
its assigned `host_id`.

When `owner_account_id` is an enabled **`member`**, every machine operation rechecks the member's
live `ConsoleRepositoryAccess` grants inside the operation's store transaction:

| Machine operations | Requirement for a member-owned host token |
|---|---|
| `sessions`, `succeed`, `bind`, `heartbeat`, `end`, `touch`, `touch_files`, `claim`, `claim_files`, `claim_batch`, `release`, `delegate_*`, `reconcile`, `reconcile_scoped`, `check`, `agent_presence`, `events`, `validate`, `monitor_cursor`, `watch`, `wake-ticket` | **`rw`** on the Execution's / checkout's repository, or the host's own `outside:<boundHost>` context. For multi-repository / ADR 033 operations (`touch_files`, `claim_files`, `claim_batch`, `delegate_*`), **`rw`** is verified for every target checkout's / claim's repository before any write. |
| `sessions_outside` | Allowed for the token's own `outside:<boundHost>` context only. |
| `messages` (send) | **`rw`** on the sending Execution's repository (or own `outside:<boundHost>`) **and `rw`** on every recipient's repository (`agent`, `human`, `human:<repo>`, `repo:<id\|name>`). Any recipient in an inaccessible or `ro`-only repository is refused as `not_found`, never revealing whether it exists. If `reply_to` is supplied, the replied-to message's repository must grant **`ro` or `rw`** (or be own `outside:<boundHost>`); otherwise refused as `not_found`, never leaking whether a hidden message ID exists. |
| `agents` (including `all=true` and `iris doctor`'s `GET /v1/agents`), `agents_page` (`GET /v1/agents/page`, #820), `claims` | **`ro` or `rw`** on each listed or requested repository, plus own `outside:<boundHost>` — never exposing any other host's `outside:<other>` context. A direct request for an ungranted `repository_id` returns `404 not_found`. |
| `inbox`, `inbox_receipt`, `ack`, `receipts`, `read_body`, `read_message_body`, `history`, `thread` | Visible only for messages and threads whose repository currently grants **`ro` or `rw`** to the account (plus own `outside:<boundHost>`), so revoking a repository grant immediately hides cross-repository history from that repository too. `receipts` leaves out a recipient in any other repository, as the console does. |
| `status` | Keeps ADR 040's non-owner projection (version, stream id, boot epoch; no counts or database size). |
| `token-scope`, `hooks_seen`, `ui_doctor_put` | Bound to `t.boundHost` as in ADR 040. |
| Owner routes (`forget`, `merge`, `merge_outside`, `contact`, `unalias`, `policy`, `/v1/tokens`, `/v1/connector/clients`) | Refused (`403 forbidden`), for operator-owned host tokens too. |

An operation that has no row here is refused for a member's token (`403 forbidden`). So a route that
is added later stays closed to members until this table and the store get a rule for it. A test goes
through every machine route and fails for one without a rule.

#### Repository lookup and new repositories (anti-squatting)

When a member-owned host token resolves a checkout (`sessions`, `check`, `touch_files`,
`claim_files`, `claim_batch`, `claim` with explicit checkout):

1. First resolve against all existing repositories on the hub (by remote URL, root commit and
   worktree alias), **before** any write — including before `canonicalWorktree`, `ensureWorktreeKey`
   and `observeBranch` (`internal/store/sessions.go:534-545`, `internal/store/claims.go:548`).
   That is not enough for two kinds of call, so the store asks a second time. A refusal there undoes
   the whole call:
   - **Several checkouts in one call.** The first can change where the second one leads. So the store
     asks about each repository that it has chosen, before it uses its claims.
   - **A repeated call.** The checkout can lead elsewhere by then. So the saved answer is repeated only
     if the token may write to every repository that it names.
2. If it matches an existing repository `R`:
   - If the member holds `rw` on `R`, proceed normally (including worktree/branch observation and
     alias learning).
   - Otherwise refuse with `403 forbidden` (`"this host token cannot access this repository"`),
     without naming `R` and with **zero** database writes (no `RepositoryAlias`, no `WorktreeAlias`,
     no `WorktreeIdentity`, no `Claim.branch` update).
     Hooks fail open per D3 and record the refusal so `iris doctor` explains why edits there are
     not claimed.
3. **If no existing repository matches:** a **member's** host token **cannot create new
   repositories** by default and receives the same `403 forbidden`. Why? If a member could
   auto-create repositories and receive `rw` on them, a member could pre-register a remote URL
   (for example `https://github.com/owner/future-private.git`) before an operator ever opened it
   and gain `rw` access when an operator's agent later joined by remote URL. New repositories are
   registered by an operator (or an unowned host token, or a future operator `iris repo add`
   command), and an operator grants `rw` to members in the console.
4. **Active sessions and ADR 049 `lostPlace` in `register`:** under ADR 032 and ADR 049, a hook
   from another checkout `C` (such as a submodule) does not move an active Execution `e` or a
   returning `lostPlace` Execution `place` out of its home repository `A`. For a member-owned host
   token, `register` enforces `rw` on the Execution's target repository (`e.Repo` when active,
   `place.Repo` when `lostPlace` matches, or resolved `R` otherwise) so `lostPlace` never
   resurrects an Execution into a repository whose `rw` grant was revoked, while an active or
   returning session in `rw` repository `A` is not failed `403` when its shell stands in an
   ungranted or `ro` submodule `C`. `canonicalWorktree` and `observeBranch` run only when `r`'s
   checkout itself resolves to a repository where the member holds `rw`, so `C` experiences zero
   database writes.
5. **What the hub learns from a member's checkout.** A checkout in an `rw` repository can have a
   remote or a root commit that the hub doesn't know for that repository. The hub learns neither from
   a member's token, only where the checkout lies on its own host. The remote and the root also place
   the checkouts of other hosts. A member could otherwise name those of a project that nobody has
   opened yet, and its first session on another computer would join the member's repository.

### 5. Delivery: short-lived single-use enrollment code (`iris setup --enroll`)

Rather than copying a lasting bearer token through clipboards and shell history, enrollment uses a
short-lived single-use code:

1. **Create enrollment (`POST /v1/ui/hosts/enroll`).** Under `/v1/ui/` (exact `Origin`, console
   session cookie, session-bound `X-Iris-CSRF`, strict JSON decode). Requires
   `--host-self-register` (else `404 not_found`).
   - Validates `label` **before** `passwordRate` and Argon2id (returning `400 bad_request` with
     `details: {"field": "label"}` so form typos do not burn the password budget).
   - Verifies `current_password` outside the store lock via `consoleAuth.passwordRate` and
     `consoleAuth.verify` (matching `POST /v1/ui/password` and ADR 050), then rechecks
     `consoleSnapshot(before)` inside the write transaction.
   - Enforces a cap of **10** combined active personal host tokens and unexpired unused enrollments
     per account (`MaxOwnHostTokens = 10`, returning `409 conflict` with
     `details: {"limit": "host_token_limit"}`).
   - Generates a unique `id` (`he_<random>`) and a 256-bit random code (stored only as its SHA-256
     digest in `HostEnrollment`), assigns `host_id` (`h_...`) and `token_name` (`ht_...`), sets
     expiry 5 minutes ahead on the hub's persisted nondecreasing floor (reusing ADR 045's
     `connectorNow` / `ConnectorRequestExpiry` monotonic floor — persisted on creation, redemption
     and cleanup — so while the hub runs, a wall-clock rollback revives no expired code; if the hub
     crashes and the clock is set back before the next start, a code can work for up to five minutes
     again, see ADR 045, "Clock rollback"), records
     `ConsoleAction` (`host_enroll_create`, never logging the code), and returns
     `{"enrollment_id", "code", "host_id", "label", "expires_ms", "hub_url"}` once with
     `Cache-Control: no-store` and `Referrer-Policy: no-referrer`.
2. **Redeem enrollment (`POST /v1/enroll`).** Unauthenticated machine route (refuses console
   cookies, dedicated rate bucket separate from authenticated machine traffic, `Cache-Control:
   no-store`, `Referrer-Policy: no-referrer`). Accepts `{"code": "..."}`.
   - Anyone can send a code, so a wrong one is refused by a read that doesn't wait for the writer.
   - Inside one write transaction, persists the monotonic clock floor, hashes `code`, finds an
     unspent (`used_ms IS NULL`), unexpired row in `HostEnrollment` (compared against the monotonic
     clock), rechecks that `owner_account_id` is still enabled (`disabled = 0` and
     `role IN ('operator', 'member')`), marks `used_ms = now`, mints a 256-bit random host token
     (storing only its SHA-256 digest in `HostToken` with `host_id`, `owner_account_id`, `label`),
     records `ConsoleAction` (`host_enroll_complete`), and returns `{"host_id", "token"}` once. Any
     unknown, expired, spent, or disabled-account code returns `401 unauthorized` with
     `details: {"reason": "enrollment_code"}`. A hub without this route answers `401` too, and the
     computer must tell the two apart.
3. **CLI (`iris setup --hub <url> --enroll`).** Prompts for the enrollment code on stdin (never as
   a command-line flag, keeping even the short-lived code out of `ps` and shell history), calls
   `POST /v1/enroll` under D1's transport contract (HTTPS or literal loopback `127.0.0.1` / `::1`,
   refusing userinfo and redirects without quoting `Location`, with redacted error output), writes
   `hub.token` (`0600`, atomic temp+rename) and `client.json` (`hub_url` and `host_id`), runs client
   integration and `iris doctor`.
   - The code works once. So before setup sends it, it checks that the token file can be replaced and
     that `client.json` is still the file that the person confirmed.
   - It writes `client.json` first. The other way round, a client that starts in between would send the
     new token to the hub that the old settings name.
   - **The order doesn't protect a computer that moves from one hub to another.** There is one token
     file for both. A running `iris mcp` or `iris watch` keeps the old address until it restarts but
     reads the token each time, so it sends the new token to the old hub. Setup therefore asks the
     person to stop every client first. And between the two writes, or if the token can't be saved, the
     old token goes to the new hub. Only a token that is tied to its hub would end both.
   - It installs no service, also for a loopback address: the hub that made the code already runs, and
     the address can be the end of a tunnel.
   - It refuses if the hub's service on this computer reads its owner token from the same file. The new
     token would replace that one for good.
4. **Manage computers on the Account page.**
   - `GET /v1/ui/hosts` lists the signed-in person's active personal host tokens (`name`, `label`,
     `host_id`, `created_ms`, `last_used_ms`, `requests`) and unexpired pending enrollments. Works
     even when `--host-self-register` is off.
   - `POST /v1/ui/hosts/revoke` accepts `{"name": "ht_..."}` or `{"enrollment_id": "..."}` (no
     password required; inline confirmation with safe focus on **Keep**). Revokes the token (or
     deletes the pending enrollment), drops active Executions and live claims for that host,
     signals live `/v1/watch` WebSockets to close, and records `ConsoleAction` (`host_revoke`).
     Unknown IDs, unowned tokens and other people's tokens all return `404 not_found`.
5. **Owner CLI (`iris token list|revoke`).** `GET /v1/tokens` adds optional `owner_account_id` and
   `label` (`omitempty`, 1.x-compatible). The owner can see and revoke any personal host token.

### 6. End of access, demotion, grant changes and restore

All revocation effects commit in the same store transaction as the account change:

- **Account disabled (`disabled = true` or `role = 'none'`).** Revokes all personal `HostToken`
  rows of the account (`revoked_ms = now`), deletes all pending `HostEnrollment` rows, marks active
  Executions on those bound hosts `lost` (revoking their live claims and waking waiters), revokes
  any outstanding wake tickets (`POST /v1/wake-tickets`) for those Executions and wakes stream
  subscribers so idle direct-bearer and wake-ticket `/v1/watch` WebSockets close immediately.
  Re-enabling the account never revives revoked tokens.
- **Account demoted (`operator` -> `member`).** Applies the same immediate revocation of all
  personal `HostToken` rows and pending `HostEnrollment` rows, drops their active Executions and
  claims, and revokes their wake tickets / closes their `/v1/watch` WebSockets so no token issued
  while operator outlives demotion.
- **Account promoted (`member` -> `operator`).** The computers stay, and from then on they reach every
  repository, like the operator. The console has to say so where the role is changed.
- **Member repository grant removed or downgraded (`rw` -> `ro`) on repository `R`.** In the same
  transaction, marks any active Executions of the member's personal host tokens in `R` as `lost`
  **and** revokes every live `Claim` with `Claim.repository_id = R` held by any Execution on those
  bound hosts — including ADR 033 cross-repository/submodule claims held by an Execution registered
  in another repository `A` — waking eligible waiters, and revokes wake tickets / closes active
  `/v1/watch` WebSockets for those lost Executions. The token remains valid for the member's
  other `rw` repositories, while access and claims in `R` stop immediately. A session there that
  waited for a path in `R` waits no more, or it would be told of a path that it can't claim.
- **Password change and console activation.** Delete pending `HostEnrollment` rows
  of the affected account(s). Existing enrolled `HostToken` rows stay active so routine password
  rotation does not force re-enrolling every workstation; the Account page lists every computer
  with `last_used_ms` and one-click Revoke.
- **Owner recovery (`iris admin console reset`).** Revokes the account's computers too, as for a
  disabled account. A recovery is for a password that was lost or taken, and it makes the account an
  operator. A computer that somebody else added with that password would then reach the whole hub.
- **Database restore.** `mark-restored --require-host-tokens` already revokes every `HostToken`
  (unowned and personal alike). Any marked restore (`iris admin backup` / `mark-restored`, with or
  without `--require-host-tokens`) unconditionally clears `HostEnrollment` so a backup cannot replay
  an unspent enrollment code. On a marked restore **without** `--require-host-tokens`, personal
  `HostToken` rows follow ADR 040 (they remain unless revoked or enforced), and `restore-check`
  reports live personal tokens that would survive startup. Retention sweeps expired `HostEnrollment`
  rows alongside expired connector credentials using the same monotonic floor.

### 7. Migration, compatibility and rollback

- Uses the next free migration after ADR 047 (#677) and ADR 050 (#794).
- Existing `HostToken` rows keep `owner_account_id = NULL` and `label = NULL`.
- Once enrolled, an installed Iris 1.0.x client works unchanged with an account-scoped host token
  on all `/v1/*` routes (`iris setup --enroll` needs the updated CLI).
- **Rollback:** requires **rollback with a backup restore**, never image-only rollback
  ([compatibility.md](../compatibility.md)). An older hub ignores `HostToken.owner_account_id` and
  would silently grant every member's personal host token fleet-wide access to every repository.

## Limits

- **Members cannot create new repositories automatically.** Until an operator registers a new
  repository (or creates one explicitly) and grants `rw`, a member's agent working in a brand-new
  checkout fails open with `403 forbidden` and takes no claims.
- **Password rotation keeps enrolled host tokens.** Someone who compromised a console password and
  already completed enrollment keeps that host token until the person revokes it on the Account
  page (where every computer and its `last_used_ms` are visible).
- **`iris setup --enroll` requires an updated CLI.** Older 1.0.x `iris` binaries do not have
  `--enroll` (though they can still run with an enrolled `hub.token` and `host_id`).
- **Doctor reports remain visible to operators.** `PUT /v1/ui/doctor` from a member's host is
  visible to console operators, as today.
- **Pre-existing repository identity leaks on refusal.** A `403 forbidden` on both "existing
  inaccessible repository" and "new repository refused for member" returns the same fixed error
  text so a member cannot probe whether a remote URL exists on the hub.
- **Mail from a repository that the member can't read is never seen.** An agent there can still write
  to the member's agent. The sender sees the message as pending until the member gets `ro` on that
  repository.
- **A member's computer can tell when such mail arrives.** Its stream gets an `inbox_read` frame, which
  says nothing about the mail and wakes nobody.
- **A sender can lose a receipt.** An agent of a member can ask what became of its mail only while the
  member can read the recipient's repository. That ends with the access. It also ends when the
  recipient's MCP server hands its mail to a session in a repository that the member can't read
  ([ADR 005](005-receipts.md)). The recipient is then missing from the answer, which doesn't say so.
- **A claim can show a name that the member can't write to.** A session can hold claims in a second
  repository (ADR 033). Whoever may read that one sees the holder's name, but can send mail to it only
  with `rw` on the holder's own repository.
- **A member can confuse the hub about their own computer.** A request that names one directory and the
  remote of another repository, in which the member may write, adds that directory of that host to the
  repository. A later request from the directory can then be ambiguous. Other computers are not
  concerned.
- **All enrollment codes share one rate-limit bucket (`--address-rate`).** Behind a reverse proxy on
  loopback, `RemoteAddr` is the proxy and forwarded address headers are untrusted, so `POST /v1/enroll`
  cannot safely partition quotas per client IP. Anyone who can reach the hub can spend that minute's
  enrollment quota (leaving machine, console and OAuth quotas untouched); a code lives five minutes,
  and refused attempts are logged once per minute with a suppressed count.

## Alternatives

- **Option 2 from #795 (member requests, operator approves a fleet-wide host token).** Much smaller
  code change, no per-route repository checks, but the resulting token still reaches every
  repository on the hub — unsafe for multi-user hubs where members have per-repository grants. Can
  still be chosen by the architect/owner only if every enrolled computer belongs to trusted
  operators; otherwise Option 1 is required.
- **Allow members to auto-create repositories and auto-grant themselves `rw`.** Rejected by default
  because of remote-URL pre-registration squatting against repositories an operator opens later.
- **Show the lasting host token once in the browser instead of a 5-minute enrollment code.**
  Simpler CLI, but encourages pasting a lasting bearer token through clipboards and shell history.
  An enrollment code expires in 5 minutes, is single-use, and never puts a lasting bearer in argv.
- **Revoke all personal host tokens on password change.** Stronger after a password compromise, at
  the cost of breaking every enrolled computer on routine password rotation. Worth revisiting if
  the fleet prefers stricter rotation hygiene.

## Tests it needs

1. **Member isolation across every machine route:** a member with `rw` on repo A and `ro` on repo B
   (and no grant on repo C):
   - can register, edit/claim, reconcile, guard, send and watch in repo A and own `outside:<host>`;
   - cannot register, claim, reconcile, guard or send in repo B (`ro`) or repo C (no grant), and
     learns no alias onto B or C;
   - cannot send cross-repository mail to agents or `human`/`repo:` in repo B or repo C (`not_found`);
   - sees only repo A, repo B and own `outside:<host>` in `GET /v1/agents?all=true` and `claims`;
   - cannot create a new repository D (`403 forbidden`, identical error to repo C);
   - keeps an active or `lostPlace`-returning session in repo A alive when a hook fires from an
     ungranted or `ro` submodule C (with zero DB writes on C), while refusing `lostPlace`
     resurrection into a repository whose `rw` grant was removed;
   - keeps ADR 040's host-binding isolation (cannot act for another host's Execution in repo A).
2. **End of access and demotion:**
   - disabling the account revokes its personal host tokens, cancels pending enrollments, loses its
     active Executions, releases its live claims, revokes its wake tickets, and closes both
     direct-bearer and wake-ticket `/v1/watch` streams immediately;
   - demoting `operator` -> `member` immediately revokes its personal host tokens and drops active
     Executions/claims;
   - removing or downgrading (`rw` -> `ro`) a member's grant on repo A immediately drops active
     Executions/claims in repo A and hides repo A from `history`/`thread`, while keeping access to
     other `rw` repositories.
3. **Enrollment lifecycle and security:**
   - `POST /v1/ui/hosts/enroll` enforces `--host-self-register`, `Origin`, `X-Iris-CSRF`, label
     validation before `passwordRate`/Argon2id, `current_password`, `consoleSnapshot`, and the
     10-computer cap (`409 conflict`);
   - `POST /v1/enroll` redeems a code once (replay fails `401`), refuses expired codes and codes
     whose owner was disabled before redemption, refuses console cookies, and returns `token` once
     with `Cache-Control: no-store` and `Referrer-Policy: no-referrer`;
   - person B cannot list or revoke person A's computers or enrollments (`404 not_found`), nor
     revoke unowned owner-CLI tokens.
4. **Compatibility (`make compat`):** an enrolled v1.0.x `iris` client works normally with an
   account-scoped host token in an `rw` repository and fails open cleanly on hooks in an ungranted
   repository. Existing unowned tokens keep full ADR 040 behaviour across upgrade.
5. **CLI and console UI:** `iris setup --hub ... --enroll` reads code from stdin, writes `0600`
   `hub.token` and `client.json` with assigned `host_id`; Account page tests and all locales under
   `web/src/locales/` cover add/enroll/copy/list/revoke and error states.

## Rollout

Each slice is its own pull request with 100% coverage and two independent reviews:

1. **Migration, store scoping and revocation:** schema migration, `activeTokenBinding` owner check,
   per-route repository authorization across machine routes, `replaceConsoleAccess` revocation +
   claim release, `HostEnrollment` store lifecycle, and owner CLI display.
2. **Hub HTTP and CLI enrollment:** `--host-self-register`, `GET /v1/ui/session`,
   `/v1/ui/hosts*`, `POST /v1/enroll`, `iris setup --enroll`, and `make compat` with v1.0.x clients.
3. **Console UI, locales and docs:** Account page **My computers** UI, a sentence about existing
   computers where a member is made an operator, all `web/src/locales/*.ts`, unit and Playwright
   tests, and updates to `docs/join-hub.md` and `docs/architecture.md`. The texts of
   `iris setup --enroll` name the Account page, so this slice belongs in the same release as slice 2.
