# ADR 041: Criteria for Iris 1.0

Status: accepted by the owner on 2026-11-27. [Criterion 3 was changed](#amendment-of-2026-12-12-criterion-3) on 2026-12-12. [Criteria 1 and 5 were changed](#amendment-of-2026-12-15-criteria-1-and-5) on 2026-12-15, and 1.0.0 was released that day. The original was accepted together with live, billable client measurements in batches. The owner confirmed criterion 6's scope the same day: client integrations only, with distribution and service checks tracked separately.

**In short.** Iris stays at 0.x until all six criteria below hold. 1.0.0 is a promise that clients and operators can rely on the hub's contract and its rollback path. These criteria are the minimum evidence for that promise.

## Context

- **v0.1.17** was the current release when this ADR was written, deployed on 2026-11-27.
- **No 1.0 bar was written down before this ADR.** Neither `docs/` nor the ADRs, nor the ADR 039 plan, said what would make a release final.
- **What remains open:**
  - Session succession ([ADR 039](039-session-succession-client-admission.md) stage 1b) is still being implemented, and it defaults off.
  - Host tokens are not bound to their host ([ADR 040](040-host-bound-tokens.md), [#442](https://github.com/mateusz-klatt/iris/issues/442)).
  - An authoritative claim refusal still fails open ([#464](https://github.com/mateusz-klatt/iris/issues/464)).
  - Several client paths in [status.md](../status.md) are marked "not measured".

## Decision

Iris 1.0.0 is tagged only when all of the following hold. (The [amendment of 2026-12-15](#amendment-of-2026-12-15-criteria-1-and-5) waived the soak in criterion 1 and replaced criterion 5; 1.0.0 was tagged under the amended criteria.)

1. **Session succession is on across the fleet and stable.** (Its soak was waived by the [amendment of 2026-12-15](#amendment-of-2026-12-15-criteria-1-and-5).)
   - ADR 039 stage 1b has shipped.
   - The owner has enabled `session_succession` on every fleet host.
   - The fleet has run with it for several days without a regression attributed to succession.
2. **Host tokens are bound to their host.** ADR 040 is implemented, and enforcement is switched on in production. A host token can no longer act for another host's sessions.
3. **Authoritative claim refusals deny the edit.** (Replaced by the [amendment below](#amendment-of-2026-12-12-criterion-3).) #464 is closed. Tool calls carry a per-occurrence identity, and `lost` and verified `key_reused` refusals of a pre-edit claim deny the edit. Every other failure keeps D3 fail-open.
4. **The compatibility and rollback policy is written down.**
   - A document states what 1.x keeps compatible:
     - the MCP tools;
     - the HTTP API and its error codes;
     - the hook outputs per client;
     - `client.json`;
     - the database schema across upgrades.
   - It also states how each release says whether rolling back the image alone is supported or a backup restore is needed.
   - A change that breaks the policy needs a new major version.
5. **One release candidate runs in production unchanged.** (Replaced by the [amendment of 2026-12-15](#amendment-of-2026-12-15-criteria-1-and-5).) A `1.0.0-rc` tag is deployed to the production hub and the fleet's CLIs. The final tag points at the same commit as the candidate. A fix found during the candidate means a new candidate.
6. **Every supported client path is measured, or marked unsupported.** Each row in `status.md` that says "not measured" falls into one of two groups:
   - measured live on Linux, macOS and Windows, with the evidence recorded;
   - marked unsupported on that system, with the reason.

   This covers the wake and hook integration rows of every client that Iris integrates. Distribution checks (Defender, SmartScreen, Gatekeeper) and service start-up are tracked separately and are not part of this criterion.

## Consequences

- **The expected order** (as planned in 2026-11; 1.0.0 shipped on 2026-12-15 under the amended criteria):
  - 0.1.18 ships ADR 039 stage 1b with succession off by default. The owner then enables it.
  - A later 0.x release implements ADR 040 and #464.
  - Then the compatibility document, the release candidate and the final tag.
- **Measurements spend client budget.**
  - The owner approved them in batches.
  - Each batch starts with a usage check and follows the fleet's routing for model and effort.
  - The seats split the work by operating system.
- **A criterion can only be dropped or changed by a new decision recorded here.** Neither a deadline nor a single failing measurement changes it. Marking a path unsupported is allowed, and saying so is preferred to leaving it unmeasured.
- **This ADR sets no date.**

## Amendment of 2026-12-12: criterion 3

**Accepted by the owner on 2026-12-12.** This text replaces criterion 3 above.

**Criterion 3 now reads:**

> **A `lost` error from the pre-edit touch denies the edit.** #464 is closed. For Claude Code and Codex calls that pass the ID checks of [D3, rule 8](../architecture.md#d3-one-hook-path-with-per-client-adapters), that error denies the edit. Every other error of that touch, `key_reused` included, and every other client keep D3 fail-open. Denials at registration (D9) and normal claim decisions still apply. Which clients 1.0 supports is decided under criterion 6.

**What differs.** The earlier text also asked that a verified `key_reused` denies the edit. v0.15.0 denies on `lost` and leaves `key_reused` open.

**Why.**

- `key_reused` means only that the fingerprint stored for this agent and key does not match the incoming request. The hub cannot tell why.
- A genuine retry can get it. If the checkout's recorded remote, or the session's generation, changed between two copies of one edit, the second copy no longer matches. The first may already hold the claim, so a denial would stop a correct edit.
- A really different operation gets it only if it uses the same key. The hook makes the key from the client, the conversation and the call ID. So either the client reuses an ID, or the same agent sends another operation under the hook's key. No reused ID was seen in 9,423 Claude Code calls and 699 Codex calls in local logs, nor in the captures of repeated identical edits. This is an observation, not a promise by either vendor.

**What stays open.**

- If a client starts to reuse IDs, a second, different edit can pass without a claim. The release routine therefore [repeats the captures](../release.md#client-call-ids) for new client versions.
- [#464](https://github.com/mateusz-klatt/iris/issues/464) sketches a digest that could show that two requests with one key differ in tool, paths or rename ends. It could not see a change of content alone. Adding a denial later needs a review against the [compatibility policy](../compatibility.md).

## Amendment of 2026-12-15: criteria 1 and 5

**Decided by the owner on 2026-12-15.** In the owner's words: "zrobmy odrazu 1.0.0... pozniej nawyzej sie zrobi latket 1.0.1" (release 1.0.0 now; if needed, a 1.0.1 patch follows). The owner confirmed it the same day.

**What changes:**
- **Criterion 1:** stage 1b and succession on every fleet host are still required. Only the several days without a regression before the tag are waived.
- **Criterion 5 now reads:** 1.0.0 is tagged directly on a `main` commit that passed main CI and the [recorded local checks](https://github.com/mateusz-klatt/iris/pull/756#issuecomment-7743478848), including race tests of the packages that #717 and #750 changed. There is no `1.0.0-rc` tag, no candidate period in production and no promotion of a candidate.
- **Unchanged:** criteria 2, 3, 4 and 6 stand as written. #697 records them as met, with every fix tracked for 1.0.

**What this means for 1.0.x:**
- 1.0.0 shipped without a production soak before release. A regression found in production ships as a 1.0.x patch release.
- Each 1.x release's notes name its rollback target and procedure ([compatibility](../compatibility.md#rollback-in-release-notes)). For 1.0.0 that is an image-only rollback to v0.16.0, because 1.0.0 has no migration.

**Measurements at release:**
- `iris doctor --live` for Antigravity was not run, because the fleet's model policy excludes the fixed model it uses (#755).
- Live Windows repeats of the client rows that changed after #691 and #700 were not run before release.
- #728 records the macOS repeats on v0.16.0: native tests, and the Claude Code and Codex session and claims after a hub restart.
