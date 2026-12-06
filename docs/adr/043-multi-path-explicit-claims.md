# ADR 043: Multi-path all-or-nothing explicit claims

Status: accepted, 2026-12-06. Amends D10 and extends [ADR 033](033-claims-in-the-file-repository.md).

## Context

`POST /v1/claims` and `POST /v1/claims/files` take one `kind` and one `path` per request, and each call runs in its own transaction. An agent planning work across several files had to issue separate `claim` tool calls:

- an earlier call could be granted while a later call conflicted, leaving partial reservations to clean up;
- two concurrent sessions needing the same set of files could deadlock by each winning a subset;
- each call returned its own fence and token without shared atomicity or single-key idempotency.

Pre-edit touches (`POST /v1/claims/touch` and `POST /v1/claims/touch/files`) already decide every path in one all-or-nothing transaction (D10).

## Decision

1. **Dedicated batch route (`POST /v1/claims/batch`).** Add `POST /v1/claims/batch` (store operation `claim_batch`) rather than overloading `POST /v1/claims` or `POST /v1/claims/files`. Single-path explicit claim routes keep their exact request and response shapes and retry digests (`requestV0113`), while an older hub answers `404 not_found` (`unknown API route`) to the new route.
2. **Capability advertisement (`batch_claims`), opted replies only.** The un-opted capability list `["shell_scope", "file_claims"]` is frozen at its v0.1.15 bytes: session, bind, combined shell and heartbeat answers to a client that does not send `"succession_proof":true` are unchanged, and their golden-byte tests are not edited. Only the opted list names the new capability: `["shell_scope", "file_claims", "batch_claims", "succession_proof"]`. Within each kind of answer the list stays the same across session, bind, combined shell and heartbeat, so wake targets stay stable (ADR 039).
3. **One all-or-nothing transaction.** `explicitBatch` evaluates every requested path (`claims` for the Execution's own repository, and `groups` for nested checkouts placed as on `POST /v1/claims/touch/files` and `POST /v1/claims/files` per ADR 033). `repo_wide` and `ttl_s` apply to the entire call, and explicit claims are never downgraded. A group with an empty `prefix` takes its claims' paths as already relative to that checkout and does not check that they lie in it, as `claim_files` does for a group with a prefix; it does not widen what the Execution may claim. A group names its paths in `claims`; `paths`, used by the touch routes, is refused with `bad_request`.
   - Any validation failure, `ambiguous` checkout, or `claim_limit` overflow grants nothing.
   - Any conflict with an unrelated Execution refuses the whole call with `409 conflict`, lists every conflict across all requested paths in `details.conflicts` (using the `touch/files` conflict shape), persists a waiter for each conflicting path key (a waiter key holds no repository, so the same relative path in a superproject and a submodule shares one waiter), and grants zero claims.
   - When all paths succeed, every granted or upgraded claim returns its `repository_id`, `kind`, `path`, `fence`, `token`, and `expires_at` in `claims`. `POST /v1/claims/release` is unchanged and accepts each fence and token.
4. **Bounded batch size and shared Execution limit.** Each batch call accepts at least 1 and at most `maxBatchClaims = 100` entries (counted across `claims` and all `groups` before deduplication; `400 bad_request` otherwise). The 500-live-claims-per-Execution limit (`claim_limit`) applies atomically to the net new slots of the whole call (`413 too_large` with `details.limit: "claim_limit"`, granting nothing).
5. **Single-key idempotency.** One `key` covers the entire batch call. Checkout aliases already established on the host normalize identically to `touch/files` and `claim_files`, ignoring display-only branch changes. Replaying a granted batch returns the cached answer only while every saved fence remains live in the current boot epoch, returning `409 lost` otherwise.
6. **MCP `claim` tool compatibility.** The MCP `claim` tool accepts either the existing `kind` + `path` arguments (sent unchanged to `/v1/claims` or `/v1/claims/files`) or a `claims` array of `{kind, path}` items (sent to `/v1/claims/batch` after grouping submodule paths via `gitinfo.Place`). Passing both forms or an empty `claims` list fails locally with `bad_request`. `session_succession` is off by default, so most MCP bindings are un-opted and never see `batch_claims`. The tool therefore refuses without a call only when its opted binding names `succession_proof` but not `batch_claims`, which is an older hub. An un-opted binding cannot tell an older hub from a current one, so it calls `/v1/claims/batch`, and an older or rolled-back hub's `404 not_found` (`unknown API route`) is refused the same way. Either way the refusal is a plain `unsupported`, never a claim made path by path.

## Limits

- `POST /v1/claims/batch` is bounded to 100 entries per call; larger plans require splitting into smaller batches or using a `prefix` claim.
- An older hub cannot accept multi-path explicit claims; mixed-version MCP clients refuse batch `claim` calls against older hubs rather than emulating them non-atomically.
- An un-opted MCP binding learns that its hub is older only from the `404` of one batch call, not from the registration answer, because the un-opted capability list is frozen.
