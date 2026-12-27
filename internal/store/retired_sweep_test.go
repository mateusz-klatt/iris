package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func retentionWrite(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestSweepUsesSeparateEndAndEmptyRepositoryClocks(t *testing.T) {
	s, clock, _ := testStore(t)
	ex, registered := ended(t, s, "retention-boundary")
	agent := registered["agent"].(map[string]any)["id"]
	repo := registered["repository_id"].(string)
	end := clock.Now().UnixMilli()
	retentionWrite(t, s, "UPDATE Execution SET last_seen_ms=? WHERE id=?", end-int64(48*time.Hour/time.Millisecond), ex.ExecutionID)
	clock.advance(29 * 24 * time.Hour)
	if got := sweep(t, s); got["agents"] != 0 || got["executions"] != 1 || got["repositories"] != 0 {
		t.Fatal("after 29 days the older execution, but not its mailbox, should go", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND latest_terminal_state='ended' AND latest_terminal_ms=?", agent, end) != 1 {
		t.Fatal("pruning the Execution erased its end evidence")
	}
	clock.advance(24 * time.Hour)
	if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 0 {
		t.Fatal("the mailbox and repository clocks did not start separately", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=?", agent) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms=?", repo, clock.Now().UnixMilli()) != 1 {
		t.Fatal("a dependency-free mailbox survived or the repository clock was not persisted")
	}

	account := createTestConsoleAccount(t, s, "Retention reader", "member")
	giveReadGrant(t, s, account, repo, "ro")
	retentionWrite(t, s, "INSERT INTO ConsoleAction(actor_account_id,action,outcome,created_ms) VALUES(?,'ui_read','ok',?)", account.ID, end)
	clock.advance(29 * 24 * time.Hour)
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 0 {
		t.Fatal("a repository empty for 29 days was collected", got)
	}
	clock.advance(24 * time.Hour)
	principal := readConsolePrincipal(t, s, account)
	before := accountRead(t, s, principal, "ui_events", Request{})["cursor"].(int64)
	changes := s.Changes()
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 1 {
		t.Fatal("a repository empty for 30 days survived", got)
	}
	select {
	case <-changes:
	default:
		t.Fatal("repository removal did not notify readers")
	}
	_, err := s.CallConsole(t.Context(), principal, "ui_events", Request{})
	consoleError(t, err, "unauthorized")
	if rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAccount WHERE id=? AND auth_version=? AND edit_revision=?", account.ID, account.AuthVersion+1, account.EditRevision+1) != 1 || consoleRevision(t, s, account) <= before {
		t.Fatal("repository removal did not advance account revisions")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM ConsoleRepositoryAccess WHERE repository_id=?", repo) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM ConsoleSession WHERE account_id=?", account.ID) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=?", repo) != 0 {
		t.Fatal("repository grants, sessions, or aliases survived")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND created_ms=?", account.ID, end) != 1 {
		t.Fatal("retention removed account-scoped audit history")
	}
	if again := sweep(t, s); again["agents"] != 0 || again["repositories"] != 0 {
		t.Fatal("a repeated sweep repeated cleanup", again)
	}
	_, rediscovered := ended(t, s, "retention-boundary")
	if rediscovered["repository_id"] == repo {
		t.Fatal("a rediscovered checkout acquired the deleted repository id")
	}
}

func TestSweepProtectsActiveRecoveringPendingInflightAndClaimedMailboxes(t *testing.T) {
	s, clock, _ := testStore(t)
	active, _ := ended(t, s, "retention-active")
	recovering, _ := ended(t, s, "retention-recovering")
	pending, po := thirdReadRepository(t, s, "retention-pending")
	inflight, io := thirdReadRepository(t, s, "retention-inflight")
	claimed, co := ended(t, s, "retention-claimed")
	sender, _ := session(t, s, 1)
	call(t, s, "messages", sendTo(sender, "pending", "pending", agentName(po)))
	fetched := firstDelivery(call(t, s, "messages", sendTo(sender, "inflight", "inflight", agentName(io))))["id"]
	call(t, s, "end", pending)
	call(t, s, "end", inflight)
	clock.advance(finishedHorizon + time.Hour)
	now := clock.Now().UnixMilli()
	retentionWrite(t, s, "UPDATE Execution SET state='active',deadline_tick_ms=? WHERE id=?", clock.Tick()+60_000, active.ExecutionID)
	retentionWrite(t, s, "UPDATE Execution SET state='active',recovery_deadline=? WHERE id=?", now+60_000, recovering.ExecutionID)
	retentionWrite(t, s, "UPDATE Delivery SET execution_id=?,attempt=1 WHERE id=?", inflight.ExecutionID, fetched)
	retentionWrite(t, s, `INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,expires_ms)
 VALUES(?,?,'exact','kept','kept','explicit',?,?)`, claimed.ExecutionID, co["repository_id"], s.epoch, now+60_000)
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 0 || got["claims"] != 0 {
		t.Fatal("a live or referenced mailbox was retired", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active' AND recovery_deadline IS NULL", active.ExecutionID) != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active' AND recovery_deadline=?", recovering.ExecutionID, now+60_000) != 1 {
		t.Fatal("an active or recovering execution was pruned")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM DeliveryState WHERE state='pending' AND recipient_agent_id=?", po["agent"].(map[string]any)["id"]) != 1 || rowCount(t, s, "SELECT COUNT(*) FROM DeliveryState WHERE id=? AND state='inflight'", fetched) != 1 {
		t.Fatal("sweep removed or changed pending or inflight mail")
	}
	clock.advance(time.Minute)
	if got := sweep(t, s); got["agents"] != 1 || got["claims"] != 0 {
		t.Fatal("an expired claim continued to block retirement", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NOT NULL", co["agent"].(map[string]any)["id"]) != 1 {
		t.Fatal("retirement did not keep the still-retained claim's attribution")
	}
}

func TestSweepPrunesEventBeforeRetiredAgentBeforeRepository(t *testing.T) {
	s, clock, _ := testStore(t)
	_, registered := ended(t, s, "retention-fk")
	agent := registered["agent"].(map[string]any)["id"]
	repo := registered["repository_id"]
	clock.advance(finishedHorizon + time.Hour)
	retentionWrite(t, s, "INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('changed',?,'retain-agent',?)", agent, clock.Now().UnixMilli())
	if got := sweep(t, s); got["agents"] != 1 || got["executions"] != 1 || got["repositories"] != 0 {
		t.Fatal("the event should keep a tombstone without its Execution", got)
	}
	empty := clock.Now().UnixMilli()
	clock.advance(finishedHorizon)
	// Give the fixture a still-retained event when the repository becomes eligible.
	retentionWrite(t, s, "UPDATE Event SET created_ms=? WHERE object_id='retain-agent'", clock.Now().UnixMilli())
	retentionWrite(t, s, "INSERT INTO Event(kind,object_id,created_ms) VALUES('changed','unrelated-expired',?)", empty)
	if got := sweep(t, s); got["events"] != 2 || got["repositories"] != 0 {
		t.Fatal("the Agent foreign key blocked unrelated event pruning", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms=?", repo, empty) != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms=?", agent, empty) != 1 {
		t.Fatal("the event did not preserve the tombstone and its past-due repository clock")
	}
	clock.advance(eventHorizon + time.Millisecond)
	if got := sweep(t, s); got["events"] != 1 || got["agents"] != 0 || got["repositories"] != 1 {
		t.Fatal("the last event, tombstone and repository did not leave in one sweep", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=?", agent) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("physical deletion left a tombstone or a broken foreign key")
	}
}

func TestSweepKeepsCrossRepositoryReferencesAndOutstandingRetries(t *testing.T) {
	s, clock, _ := testStore(t)
	_, a := ended(t, s, "retention-console-recipient")
	_, b := ended(t, s, "retention-machine-principal")
	_, c := ended(t, s, "retention-invalidated")
	consoleRecipient := a["agent"].(map[string]any)["id"]
	machinePrincipal := b["agent"].(map[string]any)["id"]
	invalidatedRecipient := c["agent"].(map[string]any)["id"]
	account := createTestConsoleAccount(t, s, "Retry owner", "member")
	clock.advance(finishedHorizon + time.Hour)
	worker, home := thirdReadRepository(t, s, "retention-worker")
	workerAgent := home["agent"].(map[string]any)["id"]
	now, cutoff := clock.Now().UnixMilli(), clock.Now().Add(-finishedHorizon).UnixMilli()
	for _, repo := range []string{"claim-target", "wait-target", "execution-target", "touch-target", "console-origin", "console-result"} {
		retentionWrite(t, s, "INSERT INTO Repository(id,root_commit,empty_since_ms) VALUES(?,'',?)", repo, cutoff)
	}
	retentionWrite(t, s, "UPDATE Execution SET repository_id='execution-target' WHERE id=?", worker.ExecutionID)
	retentionWrite(t, s, `INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch)
 VALUES(?,'claim-target','exact','foreign','foreign','explicit',?)`, worker.ExecutionID, s.epoch)
	retentionWrite(t, s, "INSERT INTO Waiter(execution_id,repository_id,path_key,kind,expires_ms) VALUES(?,'wait-target','foreign','exact',?)", worker.ExecutionID, now+60_000)
	retentionWrite(t, s, `INSERT INTO Operation(principal_agent_id,key,request_hash,result_json,created_ms,retry_ms)
 VALUES(?,'touch_files:outstanding',zeroblob(32),'{"ignored":[{"repository_id":"touch-target","path":"node_modules/a"}]}',?,?),
 (?, 'agent-retry',zeroblob(32),'{}',?,?), (?, 'malformed-retry',zeroblob(32),'{',?,?)`, workerAgent, now, retryTime(s), machinePrincipal, now, retryTime(s), workerAgent, now, retryTime(s))
	accepted := acceptedConsoleSend(t, s, account, "console-retry", consoleMessageRequest{
		RepositoryID: home["repository_id"].(string), To: []string{workerAgent.(string)}, Body: "accepted delivery",
	})
	// Isolate retry metadata from the retained delivery's own foreign keys.
	retentionWrite(t, s, `UPDATE ConsoleOperation SET origin_repository_id='console-origin',recipient_ids_json=json_array(?,?),
 result_json=json_set(result_json,'$.deliveries[0].repository_id','console-result') WHERE message_id=?`, workerAgent, consoleRecipient, accepted.MessageID)
	retentionWrite(t, s, `INSERT INTO ConsoleOperation(account_id,key,request_hash,origin_repository_id,recipient_ids_json,created_ms,retry_ms,tombstone)
 VALUES(?,'invalidated-retry',zeroblob(32),'console-origin',json_array(?),?,?,1)`, account.ID, invalidatedRecipient, now, retryTime(s))
	if got := sweep(t, s); got["agents"] != 3 || got["repositories"] != 0 || got["operations"] != 0 {
		t.Fatal("a remaining dependency did not protect its record", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE retired_ms IS NOT NULL AND id IN (?,?)", consoleRecipient, machinePrincipal) != 2 || rowCount(t, s, "SELECT COUNT(*) FROM ConsoleOperation WHERE key='console-retry' AND tombstone=0") != 1 {
		t.Fatal("physical removal invalidated an outstanding retry")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=?", invalidatedRecipient) != 0 {
		t.Fatal("an already invalidated retry kept a tombstone")
	}
	retentionWrite(t, s, "UPDATE Execution SET repository_id=? WHERE id=?", home["repository_id"], worker.ExecutionID)
	retentionWrite(t, s, "DELETE FROM Claim WHERE repository_id='claim-target'")
	retentionWrite(t, s, "DELETE FROM Waiter WHERE repository_id='wait-target'")
	if got := sweep(t, s); got["repositories"] != 3 {
		t.Fatal("the cross-repository execution, claim, and waiter targets stayed after release", got)
	}
	clock.advance(operationHorizon + time.Millisecond)
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 3 || got["operations"] != 5 {
		t.Fatal("expired retries did not release their retained tombstones and repositories", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id IN (?,?)", consoleRecipient, machinePrincipal) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("an expired retry left behind a stale tombstone or foreign key")
	}
}

func TestReturningMailboxBreaksRepositoryEmptinessInterval(t *testing.T) {
	s, clock, _ := testStore(t)
	_, old := ended(t, s, "retention-interrupted")
	repo := old["repository_id"]
	call(t, s, "forget", Request{Agent: agentName(old)})
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms=?", repo, clock.Now().UnixMilli()) != 1 {
		t.Fatal("last-mailbox removal did not persist the start of emptiness")
	}
	clock.advance(29 * 24 * time.Hour)
	_, returned := ended(t, s, "retention-interrupted")
	if returned["repository_id"] != repo || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms IS NULL", repo) != 1 {
		t.Fatal("the returned mailbox did not interrupt the existing repository clock", returned)
	}
	call(t, s, "forget", Request{Agent: agentName(returned)})
	clock.advance(24 * time.Hour)
	if got := sweep(t, s); got["repositories"] != 0 {
		t.Fatal("two separate empty intervals were added together", got)
	}
}

func TestSweepWakesReadersOfRetiredCrossRepositorySender(t *testing.T) {
	s, clock, _ := testStore(t)
	sender, source := thirdReadRepository(t, s, "retention-origin")
	_, target := thirdReadRepository(t, s, "retention-target")
	reader := createTestConsoleAccount(t, s, "Cross repository reader", "member")
	giveReadGrant(t, s, reader, target["repository_id"].(string), "ro")
	hidden := createTestConsoleAccount(t, s, "No visible retirement", "member")
	mail := call(t, s, "messages", sendTo(sender, "retention-visible", "visible to a different repository", agentName(target)))
	call(t, s, "end", sender)
	clock.advance(finishedHorizon)
	principal := readConsolePrincipal(t, s, reader)
	before := accountRead(t, s, principal, "ui_events", Request{})["cursor"].(int64)
	legacyBefore := call(t, s, "ui_events", Request{})["cursor"].(int64)
	hiddenBefore := consoleRevision(t, s, hidden)
	changes := s.Changes()
	if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 0 {
		t.Fatal("mail should keep the original repository and sender tombstone", got)
	}
	select {
	case <-changes:
	default:
		t.Fatal("mail attribution change did not wake the console")
	}
	if cursor := accountRead(t, s, principal, "ui_events", Request{})["cursor"].(int64); cursor <= before || consoleRevision(t, s, hidden) != hiddenBefore {
		t.Fatal("retirement did not advance exactly the visible scoped cursors")
	}
	if cursor := call(t, s, "ui_events", Request{})["cursor"].(int64); cursor != legacyBefore+1 {
		t.Fatal("the legacy console did not receive one cleanup notification", cursor)
	}
	thread := accountRead(t, s, principal, "ui_thread", Request{Key: mail["thread_id"].(string)})
	message := thread["messages"].([]map[string]any)[0]
	if message["sender"] != agentName(source)+" (retired)" || message["repository_id"] != nil {
		t.Fatal("cross-repository attribution or origin visibility changed incorrectly", message)
	}
}

func TestSweepSerializesWithRegistrationAndIncomingMail(t *testing.T) {
	for _, operation := range []string{"sessions", "messages"} {
		for _, sweepFirst := range []bool{false, true} {
			order := "request-first"
			if sweepFirst {
				order = "sweep-first"
			}
			t.Run(operation+"/"+order, func(t *testing.T) {
				s, clock, _ := testStore(t)
				reg := Request{Client: "codex", Host: "retention-host", SessionID: "retiring", Cwd: "/retention/race", Source: "hook"}
				old := call(t, s, "sessions", reg)
				oldAgent := old["agent"].(map[string]any)["id"]
				call(t, s, "end", Request{ExecutionID: old["execution_id"].(string), Generation: number(old["generation"])})
				clock.advance(finishedHorizon)
				sender, _ := session(t, s, 1)
				request := reg
				if operation == "messages" {
					request = sendTo(sender, "competing-mail", "incoming", agentName(old))
				}

				// The sweep takes the writer several times, so each signal fires once, and a sweep
				// that goes first counts as committed when the old mailbox is retired.
				firstReady, secondReady, committed := make(chan struct{}), make(chan struct{}), make(chan struct{})
				readyFirst, readySecond, commit := sync.OnceFunc(func() { close(firstReady) }), sync.OnceFunc(func() { close(secondReady) }), sync.OnceFunc(func() { close(committed) })
				first := withLockObserver(t.Context(), lockObserver{
					beforeLock: func() { readyFirst(); <-secondReady },
					afterUnlock: func(time.Duration, time.Duration) {
						var live int
						err := s.db.QueryRow("SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", oldAgent).Scan(&live)
						if !sweepFirst || err != nil || live == 0 {
							commit()
						}
					},
				})
				second := withLockObserver(t.Context(), lockObserver{
					beforeLock:  func() { readySecond(); <-firstReady; <-committed },
					afterUnlock: func(time.Duration, time.Duration) {},
				})
				sweepCtx, requestCtx := second, first
				if sweepFirst {
					sweepCtx, requestCtx = first, second
				}
				var counts map[string]int64
				var sweepErr error
				done := make(chan struct{})
				go func() { counts, sweepErr = s.Sweep(sweepCtx); commit(); close(done) }()
				out, err := s.Call(requestCtx, operation, request)
				<-done
				if sweepErr != nil || (counts["agents"] == 1) != sweepFirst {
					t.Fatal("sweep disagreed with the writer commit order", counts, sweepErr)
				}
				if operation == "sessions" {
					if err != nil || (out["agent"].(map[string]any)["id"] != oldAgent) != sweepFirst {
						t.Fatal("registration bound the wrong mailbox", out, err)
					}
				} else if sweepFirst {
					var e *Error
					if !errors.As(err, &e) || e.Code != "not_found" {
						t.Fatal("retired mailbox accepted new mail", out, err)
					}
				} else if err != nil || rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE recipient_agent_id=?", oldAgent) != 1 {
					t.Fatal("committed incoming mail did not protect its destination", err)
				}
			})
		}
	}
}

func TestFailedRepositorySweepPublishesNeitherCleanupNorNotification(t *testing.T) {
	s, clock, _ := testStore(t)
	_, registered := ended(t, s, "retention-failure")
	agent := registered["agent"].(map[string]any)["id"]
	clock.advance(finishedHorizon)
	// A second already empty repository reaches its deadline during the same sweep.
	retentionWrite(t, s, "INSERT INTO Repository(id,root_commit,empty_since_ms) VALUES('empty','',?)", clock.Now().Add(-finishedHorizon).UnixMilli())
	// Events, claims and Executions go in transactions of their own, so a first failed sweep
	// commits what is old enough there. The later ones have only the mailboxes and repositories left to do.
	retentionWrite(t, s, "CREATE TRIGGER reject_retention BEFORE DELETE ON Repository BEGIN SELECT RAISE(ABORT,'retention write refused'); END")
	if counts, err := s.Sweep(context.Background()); err == nil || len(counts) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM Event") != 0 || rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", agent) != 1 {
		t.Fatal("a failed mailbox step undid the committed steps or kept its own", counts, err)
	}
	retentionWrite(t, s, "DROP TRIGGER reject_retention")
	before, changes := databaseState(t, s), s.Changes()
	for _, mutation := range []string{"DELETE ON Repository", "INSERT ON Event"} {
		retentionWrite(t, s, "CREATE TRIGGER reject_retention BEFORE "+mutation+" BEGIN SELECT RAISE(ABORT,'retention write refused'); END")
		if counts, err := s.Sweep(context.Background()); err == nil || len(counts) != 0 || databaseState(t, s) != before {
			t.Fatal("a failed sweep exposed partial counts or cleanup", mutation, counts, err)
		}
		select {
		case <-changes:
			t.Fatal("a failed sweep notified streams", mutation)
		default:
		}
		retentionWrite(t, s, "DROP TRIGGER reject_retention")
	}
	if counts := sweep(t, s); counts["agents"] != 1 || counts["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NOT NULL", agent) != 1 {
		t.Fatal("retry did not complete both cleanup phases", counts)
	}
}

func TestRepositoryPolicyChangeAdvancesConsoleRevisionWhileEmptyClockDoesNot(t *testing.T) {
	s, clock, _ := testStore(t)
	_, registered := ended(t, s, "retention-scope-rev")
	repo := registered["repository_id"].(string)
	reader := createTestConsoleAccount(t, s, "Scope reader", "member")
	giveReadGrant(t, s, reader, repo, "ro")

	beforePolicy := consoleRevision(t, s, reader)
	call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
	afterPolicy := consoleRevision(t, s, reader)
	if afterPolicy <= beforePolicy {
		t.Fatalf("auto_claim_scope update did not advance console revision: before=%d after=%d", beforePolicy, afterPolicy)
	}

	retentionWrite(t, s, "UPDATE Repository SET empty_since_ms=? WHERE id=?", clock.Now().UnixMilli(), repo)
	if afterClock := consoleRevision(t, s, reader); afterClock != afterPolicy {
		t.Fatalf("empty_since_ms update unexpectedly advanced console revision: before=%d after=%d", afterPolicy, afterClock)
	}
}

func TestSweepRemovesDelegatedExecutionsAndRetiresTheirMailboxes(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, parentReg := session(t, s, 1)
	delegate, delegateReg := session(t, s, 2)
	repo := parentReg["repository_id"].(string)
	setDelegateClaimScope(t, s, repo, "worktree")

	_, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	call(t, s, "end", parent)
	// Ending the parent leaves the ClaimDelegation row in place; expiring the delegate
	// without SessionEnd keeps the row until Sweep prunes the aged Executions via cascade.
	clock.advance(16 * time.Minute)
	call(t, s, "expire", Request{})
	if rowCount(t, s, "SELECT COUNT(*) FROM ClaimDelegation") != 1 {
		t.Fatal("expected ClaimDelegation row to remain until Execution pruning")
	}

	clock.advance(finishedHorizon + time.Hour)
	if got := sweep(t, s); got["executions"] != 2 || got["agents"] != 1 {
		t.Fatalf("sweep did not prune delegated executions and retire ended parent mailbox: %+v", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM ClaimDelegation") != 0 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=?", parentReg["agent"].(map[string]any)["id"]) != 0 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", delegateReg["agent"].(map[string]any)["id"]) != 1 ||
		rowCount(t, s, "SELECT COUNT(*) FROM pragma_foreign_key_check") != 0 {
		t.Fatal("delegated execution pruning left stale delegation rows, wrong agent state, or FK violations")
	}
}
