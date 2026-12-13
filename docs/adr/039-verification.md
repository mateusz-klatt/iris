# ADR 039 verification index

Test names beginning with `TestCompat` use the `compat` build tag. The Windows replacement tests require native Windows. The rows follow the [deterministic cases in ADR 039](039-session-succession-client-admission.md#deterministic-verification).

## Dropped replies after hub commit

- **Hook.** `TestEditAfterLostShimSuccessionReply` checks four edits against a live competing claim across the child's original lease. `TestLostShimReplyAdmission` checks the retry's session, lineage, generation and end floors, damaged evidence and an optional write failure.
- **M2e/M2f, binding.** `TestM2eRow2DroppedReplyReplaysSameChild`, `TestM2eRefreshAndRenew`, and `TestM2fExactReplayAfterTwoLostReplies` cover reuse of the predecessor after a transport failure. The M2f test drops two committed replies and checks discovery and replay by a surviving Claude shim and a fresh Codex root. It verifies the published pair, one child, one creation event and a decreasing remaining lease.
- **M2a, store.** `TestSucceedReplaysShimAndHookWinnersWithoutSideEffects` checks lease, claim, event, and generation-change state across replay.

## Competing writers

- **M2a, store.** `TestSucceedAndHookOrShimRacesHaveOneChildID` checks child identity with concurrent transactions.
- **M2e, hook and binding.** `TestAdvanceShimEvidenceAdmitsMatchingChild`, `TestM2eHookSeenLineageAdmitsAsHookWinner`, `TestM2eCompetingHookWinsTheRealCAS` and `TestM2eRootAndLookupContendForTheRealCAS` cover a matching publication, a concurrent hook publication, and a conflicting ID or origin.

## Generation file ahead of the predecessor

- **M2c, hook.** `TestUnixOptionalEvidenceWriteFailuresAndReducedRepairCarry` and `TestWindowsOptionalEvidenceWriteFailuresON` exercise optional evidence failures after registration.
- **M2e, binding and hook.** `TestPrepareSuccessionFloorsAndPublishedSuccessor`, `TestM2eLateFloorSurvivesTheRealCAS`, `TestAdvanceShimEvidenceKeepsPredecessor` and `TestAdvanceShimEvidenceAdmitsMatchingChild` cover the higher floor during preparation, recheck and replacement. They cover keeping a floor after the file changes, preserving the predecessor on veto and admitting an already-published child.

## Pruning before the swap

- **M2b, hook.** `TestEndRetirementLifecycleEnablePublishDisableExpireCleanReenable`, `TestEndRetirementAbsentPermutationsAndCleanupFailures` and `TestOFFImmunityAndIndependentInspectAndForgetAndPrune` check evidence lifecycle and the OFF content gate.
- **M2e, binding and hook.** `TestM2ePrunedProofVetoesTheRealCAS`, `TestM2eRow1GenerationFileOmissionStillAdmits`, `TestCandidateAdmissionRequiresNativeLiveShimLineage`, `TestM2eD9KeepsAHealthyExecution` and `TestV0115HookRunnerUnlocksHooklessSuccessionChildOnStage1bHub` cover a pruned exact record, a surviving exact record, legacy admission and admission after a real hook.

## Interrupted publication

- **M2c, hook.** `TestSuccessionON_AdmissionPublicationConflictAndDamage`, `TestSuccessionAdmissionEdgeCasesAndMemoryBehaviors` and `TestCompatM2c_OFF_V0115_SessionEndErrorKeepsProof` cover publication order, generation and ID conflicts, and a refused end.
- **M2e, hook and binding.** `TestAdvanceShimEvidenceRejectsBeforeLock`, `TestAdvanceShimEvidenceKeepsPredecessor`, `TestAdvanceShimEvidenceAdmitsWhenGenerationFileStays`, `TestAdvanceShimEvidenceWindowsHeldExecutionVetoesWithoutSleep`, `TestAdvanceShimEvidenceWindowsHeldGenerationStillAdmits` and `TestFreshRung2RecoversPublishedShimChild` cover protected preparation, both replacement failures, and use of the surviving exact record.

## Windows sessions lock deadline

- **M2b, hook.** `TestLockDeadlineChecksEveryStepAndCapsSleep`, `TestReadRegularBoundedBytesDeadlineStopsAtEachCheck`, `TestAcquireOnlyNonSuccessionAndOFFWritersCompletePast50ms` and `TestReplaceSessionFileDeadlineWindowsCheckpoints` exercise fake-clock acquisition and holds, the rechecks between Windows file operations, and the two-session contention case with the actual destination held open.
- **M2c/M2e, hook.** `TestFreshRegistrationLockContentionWatchdogAndSettleON`, `TestAdvanceShimEvidenceDeadlineDuringRead` and `TestAdvanceShimEvidenceWindowsHeldExecutionVetoesWithoutSleep` check fail-open registration and a vetoed shim publication.

## End marker changes after HTTP

- **M2c, hook.** `TestSessionStartChecksEndMarkerAgainBeforeUsingItsReply`, `TestPreToolEditFileGroupsSeparationAndSessionEnd`, `TestCombinedToSplitFallbackAndLocalVetoStopsRewriteAndRetry` and `TestUnixShellEndedChecksAndScopedVetos` cover late end and damage through the hook's reply and dependent-operation paths.
- **M2d/M2e, binding and hook.** `TestResolverDiscardsHeartbeatWhenEvidenceChangesInFlight`, `TestAdoptionRechecksEvidenceBeforeHandover`, `TestM2eVetoKeepsObservedFloors` and `TestAdvanceShimEvidenceHonorsEndedFloor` cover the publication veto and the lower-floor control.

## Exact record and expired end marker

- **M2b, hook.** `TestEndRetirementLifecycleEnablePublishDisableExpireCleanReenable`, `TestEndRetirementAbsentPermutationsAndCleanupFailures` and `TestOFFExpiredEndCleanupUnderLockAndKeepsFloorOnError` cover sweeps, on-demand cleanup, partial removal and OFF-to-ON operation.
- **M2c, hook.** `TestPreToolEditFileGroupsSeparationAndSessionEnd`, `TestUnixOptionalEvidenceWriteFailuresAndReducedRepairCarry` and `TestWindowsOptionalEvidenceWriteFailuresON` cover exact end, required marker failure, preserved proof and the doctor observation.

## Damaged exact record before dispatch

- **M2c, hook.** `TestSuccessionON_AdmissionPublicationConflictAndDamage`, `TestSuccessionAdmissionEdgeCasesAndMemoryBehaviors` and `TestCombinedToSplitFallbackAndLocalVetoStopsRewriteAndRetry` check local evidence on registration, retry and combined-to-split fallback.
- **M2d, binding, wake and doctor.** `TestResolverSkipsDispatchUntilDamagedEvidenceIsRepaired`, `TestRung3ResolverIgnoresDamagedExactProofOnlyWhileOff`, `TestKimiWakeD3AdmitsOnlyItsExactProof`, `TestKimiWakeD3RetriesLegacyDamageAndLockContention` and `TestDoctorNamesDamagedKimiWakeProofAndRecovery` check the ON damage veto and the OFF and legacy recovery paths.
- **M2f, hook.** `TestM2fRegistrationRechecksExactEvidenceBeforeDispatch` and `TestM2fShellStatusRechecksExactEvidence` inject corruption during discovery, after the first refusal and during full and reduced git status. They check D3 output, a path-specific observation, suppressed RPCs and the control with a generation file alone.

## Intervening checkout or shell work

- **M2c, hook.** `TestPreToolEditFileGroupsSeparationAndSessionEnd`, `TestCombinedToSplitFallbackAndLocalVetoStopsRewriteAndRetry`, `TestUnixOptionalEvidenceWriteFailuresAndReducedRepairCarry` and `TestUnixShellEndedChecksAndScopedVetos` check the fresh admission before dependent RPCs and the carried floors and retry count.
- **M2c, hook and doctor.** `TestFreshRegistrationLockContentionWatchdogAndSettleON` and `TestDoctorRow2SilentAndSessionEvidenceWriteFailedNonSilent` check D3 allow and the protection grade when a mandatory check cannot finish.
- **M2f, hook.** `TestM2fShellStatusRechecksExactEvidence` checks that damage during split full and reduced git status permits the preceding registration and vetoes the dependent reconcile and evidence writes.

## Optional hook write failure

- **M2c, hook and doctor.** `TestSuccessionON_AdmissionPublicationConflictAndDamage`, `TestSuccessionAdmissionEdgeCasesAndMemoryBehaviors`, `TestUnixOptionalEvidenceWriteFailuresAndReducedRepairCarry`, `TestWindowsOptionalEvidenceWriteFailuresON` and `TestDoctorRow2SilentAndSessionEvidenceWriteFailedNonSilent` cover claim decisions, exact-pair conflicts, and write-failure versus mandatory-check diagnostics.

## Eligibility and boot recovery

- **M2d, binding.** `TestFreshRung2RecoversPublishedShimChild`, `TestFreshRung2ShimRecoveryVetoSkipsHeartbeat`, `TestRetainedGenerationRejectsALiveBindFromOlderBackup`, `TestOptedCodexExecRecoversAcrossRestart` and `TestOptedFallbackRenewsAfterAdoptionRefusesCandidate` cover exact recovery, restored history and D6.
- **M2e, binding and store.** `TestSuccessionEligible`, `TestM2eExcludedCallersDoNotSucceed`, `TestM2eExplicitHandleDoesNotSucceed`, `TestM2eDoesNotSucceedExistingRecovery`, `TestSucceedCreatesOneHookUnseenGenerationAndReusesMail`, `TestSucceedRefusesIneligibleCreateAndReplay` and `TestSucceedReplayIsolatesSweepStallCreditAndRefusesExpiredChild` cover excluded callers, terminal history and the single-hop bound.

## Rung 3 process check and legacy hook state

- **M2d, binding, store and hook compatibility.** `TestRung3ResolverRestartRecoveryWire`, `TestRung3ResolverRestartRejectsChangedProcessTuple`, `TestRung3ResolverRestartRequiresLocalProcessTuple`, `TestProcessBoundHeartbeatRecoveryOptIn`, `TestCompatM2dONResolverRestartBeforeTick` and `TestCompatM2dONWakeRestartBeforeHeartbeat` check tuple-checked reattachment after an opted heartbeat refusal.
- **M2d, binding and hook compatibility.** `TestFreshRung2RecordedRecoveryChecksReplies`, `TestOptedRefreshValidatesRecoveredLegacyPair`, `TestCompatM2dOFFCursorRefreshAndTickAcrossRestart`, `TestCompatM2dOFFWakeAcrossRestart` and `TestCompatM2dOffParityOnV0115Hub` cover the legacy hook-state check, older registration compatibility and the un-opted heartbeat trace across restart.

## Codex wake and primary whoami

- **M2d/M2f, binding.** `TestOptedCodexRootRequiresPublishedShimChildLineage`, `TestOptedCodexRootRenewsHookBindingAcrossRestart`, `TestRenewPrimaryRefusesReplacementBeforeOrDuringHeartbeat` and `TestRenewPrimaryRejectsConflictingHeartbeatPair` cover wake gating, hook registration on the admitted child, and stale renewals. The hookless child stays ineligible for wake while its primary renewal sends exactly one opted shim heartbeat.
- **M2d/M2e, MCP.** `TestWhoamiProvesItsBindingToTheHub`, `TestWhoamiHonorsAnEndRecordedAfterBinding`, `TestWhoamiDiscardsRenewalAfterBindingReplacement` and `TestLookupOnlyCodexOperationsExplainLossWithoutRenewing` cover primary and lookup-only requests.

## Versions, M1 cell and OFF parity

- **M2a/M2f, store and hub.** `TestHistoricalHubUpgradeAndChoiceAControl`, `TestChoiceAUpgradedHistoryOverNonHookGenerationPlusOne`, `TestStage1bCompatibilityGuardsAndHookUnlock`, `TestHTTPStage1bClassifiedRepliesAndCompatibilityGuards` and `TestHTTPSucceedStage1aRouteRefusedWithoutMutation` cover the Choice A boundary, the exact route, legacy bind refusal and the heartbeat source and opt-in combinations for live and recovering hookless children. The store tests also verify that non-hook registration stays refused after the predecessor is pruned.
- **M2b, hubclient and CLI.** `TestSessionSuccessionDefaultsOffAndParsesIndependently`, `TestSessionSuccessionBoundedReloadRejectsStallsAndSpecialFiles` and `TestSetupPreservesOwnerDisableDuringPromptAndUntouchedToggle` cover the configuration gate and stale updates.
- **M2c/M2d, hook compatibility and hub.** `TestCompatM2c_OFF_M1_RejectsThreeKeyCombinedAndAllowsSplit`, `TestCompatM2dV0115DecodesLiveStage1bReplies`, `TestCompatM2dOffParityOnV0115Hub`, `TestCompatM2dOFFCursorRefreshAndTickAcrossRestart`, `TestCompatM2dOFFWakeAcrossRestart`, `TestHTTPHeartbeatExactV0115GoldenBytes` and `TestHTTPUnoptedRoutesExactV0115GoldenBytes` cover strict M1 validation, the historical decoder and byte-level OFF parity.
- **M2e, binding, hook compatibility and MCP.** `TestM2eReplayRefusals`, `TestCompatM2eHistoricalHubsStayLost`, `TestM2eFreshHooklessRegistrationDoesNotSucceed` and `TestOffLostAnswerMatchesV0115Bytes` cover the live historical exact-route boundary, the D6 control and the D9 loss response.
- **M2f, hub and hook compatibility.** `TestCompatM2fHubWireVersions` checks historical route and reply shapes. `TestCompatM2fM1ScopedReplyRejected` checks strict OFF validation on the live reduced shell route. `TestCompatM2fLiveMatrix` covers each live hub with the actual v0.1.15 binary, M2 OFF, M2 ON and M2 switched OFF mid-process. `TestCompatM2fV0115FullHookTraceReplay` compares the pinned binary's hook trace and captured fixtures with the M2 OFF trace.
- **M2f, restore check and store.** `TestCompatM2fPre029BackupRollback`, `TestARestoredHubPassesEveryCheck`, `TestRefusesRevertedADR037DatabaseWithoutWritesAndUpgrades028` and `TestRefusesRevertedADR037WALUncleanShutdownPreservesBytes` cover the pre-029 backup and the byte-preserving startup refusal.

## OFF parity release gate

OFF == v0.1.15 except listed, released or reviewed non-succession changes. The full replay
controls the hooks' client ancestry and checks 162 invocations and 92 hub requests per binary.
The captured fixtures account for 144 invocations and 77 hub requests.
It compares complete stdout and stderr, using exact expectations for the listed changes.
The M2-attributed differences list must be empty. The Grok cross-load test exercises foreign
ancestry separately.

Issue #608 adds three captured question-tool events. The replay checks the exact legacy
unknown-tool warning for Claude Code's `AskUserQuestion` and Codex's `request_user_input_async`.
The current hook emits no warning. Both versions allow all three events without hub requests.

### Released OFF parity exceptions

| First release | Change | Verification |
|---|---|---|
| v0.1.16 (`62564a0`, #444) | Claim retry keys are namespaced by verified client and conversation. | `TestCompatM2fV0115FullHookTraceReplay` checks the exact key change. |
| v0.1.16 (`4b0332d`, #446) | Built-in recognition removes unknown-tool warnings for 18 named Antigravity and Kimi captures. | `TestCompatM2fV0115FullHookTraceReplay` checks the warning text and its removal for each capture. |
| v0.1.16 (`ebb1433`, #450) | With no matching session marker, a foreign hook under a recognized Grok ancestor returns Grok's allow output without calling the hub. | `TestCompatM2fReleasedGrokCrossLoad` compares v0.1.15, v0.1.16 and M2 OFF under a controlled Grok parent. |
| v0.1.17 (`94c76c2`, #458) | Built-in recognition removes unknown-tool warnings for eight named Grok captures. | `TestCompatM2fV0115FullHookTraceReplay` checks the warning text and its removal for each capture. |

### Intended 0.1.18 non-succession changes

| PR | Source commit | Surface and exact replay expectation |
|---|---|---|
| #482 | `06a10237393cbb4e81a0dd0e63cdeb21a5ba9ef2` | Peer list in SessionStart context, also used by SubagentStart. The hook lists active peers other than the agent named on the handle line and counts inactive agents. In the 17 replay cases, every peer is active and the list fits. The test removes exactly the handle agent's row from the legacy output, preserves the other rows in order and expects `Peers: none active.` when the list is empty. It compares the resulting full stdout and checks stderr, exit status and hub traffic. |
| #480 | `af447808a617aa4b25241d3ac785c4c6e2aba1d1` | Claim group `branch` on `POST /v1/claims/touch/files`. For the second request in each of the 11 named edit events, the only byte change to the expected body is the addition of `"branch":"main"` to the group. Both requests must receive HTTP 200 from the pinned v0.1.15 hub. |
| #487 | `495503134b05e705d59d8cd4c0a883b1f268b6a0` (merge on main) | In `session_lifecycle/start_after_end`, the SessionStart automatic claim line ends with `(auto) until <claim expiry>` in v0.1.15 and `(auto). The claim expires at <claim expiry> and may end sooner if the holder stops renewing.` in OFF. The test normalizes only the timestamp, using the claim expiries recorded by the live hub in each replay. |
| #518 | `5b0fad376030088154001f65ab6d142941b7b7ec` (classification commit, pending merge) | `captured_fixtures/antigravity/pre_tool_use_schedule.json` and `captured_fixtures/antigravity/post_tool_use_schedule.json` each emit exactly `iris: unknown tool schedule` followed by a newline on v0.1.15 and empty stderr in OFF. Both versions make zero hub requests for these captures and match in stdout and exit status. |
