# Sessions lock acquisition audit for #474

This compares the hook code at `27cf56d` (PR #489) with the admission code on `main`
at `0e376bc` (ADR 039 M2d). Both revisions have the same ordering for prompt, edit
and SessionStart. The counts below assume a successful Claude hook in a Git worktree
with an existing sessions directory and a hub that returns attention. Optional
pruning adds one acquisition when there are stale entries.

| Hook | Call site | Mode | Before the next acquisition |
|---|---|---|---|
| UserPromptSubmit, SessionStart | `toldRevision` | `acquireOnly` | Registration request setup, then `preInspect`. A revision lock miss uses `fromReplay` and still tries registration. |
| UserPromptSubmit, SessionStart, PreToolUse Edit | `preInspect` via `inspectEvidenceWithTouch` | OFF `acquireOnly`, ON `fullHold` | `RegisterSession` or `RegisterOutsideSession` RPC. A mandatory lock miss skips registration. In OFF mode a prompt with neither evidence file can skip this acquisition. |
| UserPromptSubmit, SessionStart, PreToolUse Edit | `finalAdmitAndPublish` | OFF `acquireOnly` for `rememberWithSuccession` after lock-free `finalInspectOFF`. ON `fullHold` for `finalInspectAndPublishON`. | Prompt proceeds to attention, with Kimi arming in between when applicable. SessionStart may prune. A registered in-repository Edit sends `Touch` or `TouchFiles` before attention. An outside-bound Edit stops here. |
| SessionStart | `pruneWithSuccession`, only with stale entries | OFF `acquireOnly`, ON `fullHold` | Kimi/Grok session bookkeeping and repository hint lookup precede attention. Prune lists candidates before locking. A prune lock miss leaves attention eligible. |
| UserPromptSubmit, SessionStart, allowed PreToolUse Edit | `attentionNote` via `updateAttention` | `acquireOnly` | Hook output. An attention lock miss skips the told-state write and its note. Edit runs this hold only on supported clients. |

| Measured path | Before | After selecting compatible merges |
|---|---:|---:|
| UserPromptSubmit with existing evidence | 4 | 4 |
| PreToolUse Edit with an allow reply | 3 | 3 |
| SessionStart | 4, or 5 when pruning takes the lock | 4, or 5 when pruning takes the lock |

Other hook paths and conditional sections use the following holds.

| Hook or condition | Call site and mode | Before the next acquisition |
|---|---|---|
| Codex UserPromptSubmit wake consumption | `consumeWake` reads under `acquireOnly` if the wake file exists. A matching prompt takes another `acquireOnly` hold to recheck and consume it. | Directory protection between the two holds. A first miss skips wake consumption, then the hook continues to repository discovery and ordinary prompt handling. |
| SubagentStart, Antigravity PreInvocation, Cursor Stop | `toldRevision`, `preInspect`, final admission/publication and conditional `updateAttention`, with the same modes as above | Registration RPC separates pre-inspection from final admission. Cursor writes attention only for a known pending identity. A root subagent with no parent ID returns its context without an attention write. |
| Pre/PostToolUse shell or code mode | `toldRevision`, `preInspect`, final admission/publication and, on supported post-tool replies with attention, `updateAttention`, with the same modes as above | Git status or scoped snapshot work and the combined reconcile RPC, or separate registration and reconcile RPCs. The separate reconcile runs after final admission. |
| SessionEnd | `preInspect` and final admission/publication, then `forgetEvidence` (OFF `acquireOnly`, ON `fullHold`) and `forgetAttention` (`acquireOnly`) | Registration precedes final admission. `EndExecution` and local Grok bookkeeping precede `forgetEvidence`. If evidence cleanup misses the lock, attention removal still gets its own attempt. |
| Registration hub error or stale-generation retry | `recheckEndedOnHubError` takes `fullHold` only in ON. `preInspect` uses its original mode on either side of the retry RPC. `retainGeneration` uses `acquireOnly` on eligible restore refusals and after certain mandatory lock misses with a retained floor. | Reply validation, retry eligibility or restore-floor handling. The retry needs a fresh mandatory inspection. The optional retention attempt can run after a mandatory inspection fails. |
| Antigravity hook preamble | `antigravityHook` takes `acquireOnly` in `antigravity-helpers` | This is a different lock file. PostInvocation can scan its transcript and then take `Sessions.Lock` (`acquireOnly`) to update consumption. |

The shared `Sessions.Lock` wrapper also serves wake runners outside hook execution. The detached
Antigravity helper has separate acquire-only publish, fail, cleanup and teardown calls in
`antigravity-helpers`. The `fileMemory` methods for direct proof recall, remember and forget use
acquisition-only holds. Hook registration with `fileMemory` uses `preInspect` and final admission
instead of the direct proof recall method.

## Merge decision

The Edit holds straddle two required RPCs. In ON mode the middle hold performs the mandatory
local checks immediately before Touch under [ADR 039](../adr/039-session-succession-client-admission.md).
The OFF middle hold publishes the returned generation before Touch. Attention is decided from the
Touch reply, so moving either operation across Touch would change the ordering.

The prompt and SessionStart revision read and pre-inspection have different timeout effects.
A revision miss logs a skipped session-file operation and still attempts registration. A mandatory
inspection miss can veto registration. ON also uses a full-hold deadline for pre-inspection. After
registration, OFF publication, pruning and attention each have an independent opportunity to
complete after an earlier lock miss. A shared acquisition would skip multiple operations on that
miss. In ON, attention and evidence use separate modes. [ADR 017](../adr/017-wake-codex-by-queue.md)
also requires the wake file reads to hold the lock and directory protection to run outside it.

These boundaries leave no compatible acquisition merge for the measured paths under #474's
failure and RPC constraints. The audited candidate changes documentation only.

## Windows benchmark control

The Go sources at `27cf56d` and `c9f9f7f` are identical. The comparison measures
run-to-run variation and verifies the acquisition map. Both copies used the #489
scratch instrumentation with event counts added to the same mixed Claude workload
with succession OFF. Each compiled test binary used the same 530-file sessions snapshot
and `CGO_ENABLED=0`. The two binaries ran alternately for three pairs, with one
SessionStart and 80 alternating prompt and edit hooks per worker. The reported
p99 is the median of the three per-run p99s, in milliseconds. Acquisition ratios
and timeouts use totals across all three runs. An earlier series was discarded
because it fell within a possible overlap window with a separate stress run.

| Workers | Base acquisitions/hooks | Audit acquisitions/hooks | Timeouts | Wait p99 (ms) | Hold p99 (ms) |
|---:|---:|---:|---:|---:|---:|
| 1 | 852/243 = 3.506 | 852/243 = 3.506 | 0 → 0 | 0.634 → 0.654 | 1.633 → 1.611 |
| 2 | 1584/486 = 3.259 | 1584/486 = 3.259 | 0 → 0 | 5.768 → 5.908 | 7.876 → 7.708 |
| 4 | 3048/972 = 3.136 | 3048/972 = 3.136 | 0 → 0 | 11.154 → 9.549 | 9.356 → 7.396 |
| 8 | 5976/1944 = 3.074 | 5976/1944 = 3.074 | 0 → 0 | 12.528 → 13.563 | 9.863 → 8.941 |

| Workers | UserPromptSubmit acquisitions/hook | PreToolUse Edit acquisitions/hook | SessionStart acquisitions/hook |
|---:|---:|---:|---:|
| 1 | 4.000 → 4.000 | 3.000 → 3.000 | 4.000 → 4.000 |
| 2 | 4.000 → 4.000 | 2.500 → 2.500 | 4.000 → 4.000 |
| 4 | 4.000 → 4.000 | 2.250 → 2.250 | 4.000 → 4.000 |
| 8 | 4.000 → 4.000 | 2.125 → 2.125 | 4.000 → 4.000 |

The Edit workers target the same file. At higher concurrency, some receive a claim
refusal and skip the attention acquisition. At one worker the Edit count is three.
All acquisition ratios match between the builds, and neither build recorded a lock
timeout. The wait and hold p99 differences occurred with identical hook code.

## Validation

Serial native Windows checks at `5047cd7` used `CGO_ENABLED=0`.

| Check | Result |
|---|---|
| `go clean -testcache` | Passed |
| `make test` | Passed on retry, including the GitHub tools. The first run failed at `TestSessionSuccessionDefaultsOffAndParsesIndependently` in `internal/hubclient`. |
| `make cov` | Passed |
| `make cov-check` | 18,309 of 18,309 statements covered |
| `GOOS=linux go vet ./...` | Passed |
| `GOOS=darwin go vet ./...` | Passed |
| Race detector | Skipped. GCC is unavailable on this host. |
