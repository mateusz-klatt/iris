package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func singleHookReq(client, host, session, worktree string, pid, startMS int64, supersede bool) Request {
	return Request{
		Client:           client,
		Host:             host,
		SessionID:        session,
		Cwd:              worktree,
		Worktree:         worktree,
		RemoteURL:        "https://example.com/team/project.git",
		RootCommit:       "root-adr036",
		Branch:           "main",
		Source:           "hook",
		ClientPID:        pid,
		ClientPIDStartMS: startMS,
		SingleSession:    true,
		SupersedeProcess: supersede,
	}
}

func TestSingleSessionProcessSupersessionMailClaimsRecoveryAndStallCredit(t *testing.T) {
	t.Run("active predecessor ends, mail requeues once, claims revoke, waiter wakes, changed emitted", func(t *testing.T) {
		s, _, _ := testStore(t)
		sender, _ := register(t, s, "sender", "/repo/sender", "https://example.com/team/project.git", "root-adr036")
		waiter, _ := register(t, s, "waiter", "/repo/waiter", "https://example.com/team/project.git", "root-adr036")

		oldReq := singleHookReq("kimi", "host", "sess-old", "/repo/w", 4100, 91000, true)
		oldOut := call(t, s, "sessions", oldReq)
		oldEx := oldOut["execution_id"].(string)
		oldAgent := oldOut["agent"].(map[string]any)["id"].(string)
		oldName := oldOut["agent"].(map[string]any)["name"].(string)
		oldActor := Request{ExecutionID: oldEx, Generation: 1}

		// Hold an explicit claim with a waiter, a claim delegation, and an unacknowledged inflight delivery.
		call(t, s, "policy", Request{RepositoryID: oldOut["repository_id"].(string), ClaimAutoScope: "worktree"})
		call(t, s, "claim", claimRequest(oldActor, "c1", "src/main.go", "exact"))
		call(t, s, "touch", touchRequest(waiter, "w1", "src/main.go"))
		call(t, s, "delegate_invite", Request{ExecutionID: sender.ExecutionID, Generation: sender.Generation, DelegateExecutionID: oldEx})

		mail := sender
		mail.Key, mail.To, mail.Body = "m1", []string{oldName}, "survives clear"
		call(t, s, "messages", mail)
		fetched := call(t, s, "inbox", oldActor)["deliveries"].([]map[string]any)
		if len(fetched) != 1 {
			t.Fatalf("expected 1 fetched delivery, got %v", fetched)
		}
		deliveryID := fetched[0]["id"].(string)

		beforeChanged := newestEvent(t, s, "changed")
		beforeInboxEvents := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", deliveryID)

		// Eligible SessionStart for sess-new supersedes sess-old and reuses its Agent mailbox.
		newReq := singleHookReq("kimi", "host", "sess-new", "/repo/w", 4100, 91000, true)
		newOut := call(t, s, "sessions", newReq)
		newEx := newOut["execution_id"].(string)
		if newEx == oldEx || newOut["generation"] != int64(1) {
			t.Fatalf("unexpected successor: %+v", newOut)
		}
		if newOut["agent"].(map[string]any)["id"] != oldAgent || newOut["agent"].(map[string]any)["name"] != oldName {
			t.Fatalf("successor changed Agent: got %v, want %s (%s)", newOut["agent"], oldAgent, oldName)
		}
		if newOut["unread"] != 1 {
			t.Fatalf("expected unread=1 on reused mailbox, got %v", newOut["unread"])
		}

		// Predecessor is ended, delegation deleted, claim revoked, waiter woken, delivery requeued once.
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", oldEx); got != 1 {
			t.Fatalf("predecessor not ended: %d", got)
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM ClaimDelegation WHERE delegate_execution_id=?", oldEx); got != 0 {
			t.Fatalf("delegation remained for ended predecessor: %d", got)
		}
		if claims := call(t, s, "claims", Request{RepositoryID: newOut["repository_id"].(string)})["claims"].([]map[string]any); len(claims) != 0 {
			t.Fatalf("claims were not revoked across /clear: %v", claims)
		}
		if att := attentionOf(t, s, waiter); att["available"] != 1 {
			t.Fatalf("waiter was not woken for released claim: %v", att)
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE id=? AND execution_id IS NULL AND attention=1", deliveryID); got != 1 {
			t.Fatalf("delivery not requeued with attention: %d", got)
		}
		if afterInboxEvents := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", deliveryID); afterInboxEvents != beforeInboxEvents+1 {
			t.Fatalf("inbox_changed count=%d, want %d", afterInboxEvents, beforeInboxEvents+1)
		}
		if newestEvent(t, s, "changed") <= beforeChanged {
			t.Fatal("changed event not emitted")
		}

		// Requeued mail is immediately readable by S_new on the same durable mailbox, and Rung 3 binds S_new unambiguously.
		newActor := Request{ExecutionID: newEx, Generation: 1}
		requeued := call(t, s, "inbox", newActor)["deliveries"].([]map[string]any)
		if len(requeued) != 1 || requeued[0]["id"] != deliveryID {
			t.Fatalf("successor did not receive requeued delivery: %v", requeued)
		}
		bound := call(t, s, "bind", Request{Client: "kimi", Host: "host", ClientPID: 4100, ClientPIDStartMS: 91000})
		if bound["execution_id"] != newEx {
			t.Fatalf("Rung 3 bound %v, want %s", bound["execution_id"], newEx)
		}
	})

	t.Run("recovering predecessor after restart is superseded cleanly", func(t *testing.T) {
		s, clock, file := testStore(t)
		oldReq := singleHookReq("antigravity", "host", "conv-old", "/repo/w", 4200, 92000, true)
		oldOut := call(t, s, "sessions", oldReq)
		oldEx := oldOut["execution_id"].(string)
		oldAgent := oldOut["agent"].(map[string]any)["id"].(string)

		s = restart(t, s, file, clock)
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active' AND recovery_deadline IS NOT NULL", oldEx); got != 1 {
			t.Fatalf("expected recovering predecessor, got %d", got)
		}

		newReq := singleHookReq("antigravity", "host", "conv-new", "/repo/w", 4200, 92000, true)
		newOut := call(t, s, "sessions", newReq)
		if newOut["agent"].(map[string]any)["id"] != oldAgent {
			t.Fatalf("recovering supersession changed Agent: %v vs %s", newOut["agent"], oldAgent)
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended' AND recovery_deadline IS NULL", oldEx); got != 1 {
			t.Fatalf("recovering predecessor not ended cleanly: %d", got)
		}
	})

	t.Run("stall-credited predecessor is superseded while active; lost predecessor is never ended again", func(t *testing.T) {
		s, clock, _ := testStore(t)
		oldReq := singleHookReq("kimi", "host", "stall-old", "/repo/w", 4300, 93000, true)
		oldOut := call(t, s, "sessions", oldReq)
		oldEx := oldOut["execution_id"].(string)
		oldAgent := oldOut["agent"].(map[string]any)["id"].(string)

		// Switch old to 60 s heartbeat lease, arm stream sweep, then stall 65 s (> 60 s lease, within +20 s stall credit).
		call(t, s, "heartbeat", Request{ExecutionID: oldEx, Generation: 1, Source: "shim"})
		s.SetStreamSweep(true)
		clock.advance(65 * time.Second)

		newReq := singleHookReq("kimi", "host", "stall-new", "/repo/w", 4300, 93000, true)
		newOut := call(t, s, "sessions", newReq)
		if newOut["agent"].(map[string]any)["id"] != oldAgent {
			t.Fatalf("stall-credited supersession changed Agent: %v vs %s", newOut["agent"], oldAgent)
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", oldEx); got != 1 {
			t.Fatalf("stall-credited predecessor should be ended, got %d", got)
		}

		// Now advance past the 15-minute hook lease so stall-new becomes lost, then start stall-third:
		// stall-new must remain 'lost' (never transitioned to 'ended' again), while prior/slot reuses the idle mailbox.
		s.SetStreamSweep(false)
		clock.advance(20 * time.Minute)
		thirdReq := singleHookReq("kimi", "host", "stall-third", "/repo/w", 4300, 93000, true)
		thirdOut := call(t, s, "sessions", thirdReq)
		if thirdOut["agent"].(map[string]any)["id"] != oldAgent {
			t.Fatalf("slot reuse after loss changed Agent: %v vs %s", thirdOut["agent"], oldAgent)
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='lost'", newOut["execution_id"]); got != 1 {
			t.Fatalf("lost predecessor was altered: %d", got)
		}
	})
}

func TestProcessSupersessionEndsDescendantClosureAndPreservesUnrelatedTrees(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := register(t, s, "sender", "/repo/sender", "https://example.com/team/project.git", "root-adr036")

	// Root on slot 2 (occupy slot 1 with an unrelated process first) so we also prove successor never inherits a child's Agent.
	slot1Req := singleHookReq("kimi", "host", "other-proc-root", "/repo/w", 5001, 10001, true)
	slot1Out := call(t, s, "sessions", slot1Req)
	slot1ChildReq := slot1Req
	slot1ChildReq.SessionID, slot1ChildReq.ParentSessionID, slot1ChildReq.SupersedeProcess = "other-proc-child", "other-proc-root", false
	slot1ChildOut := call(t, s, "sessions", slot1ChildReq)
	slot1ChildActor := Request{ExecutionID: slot1ChildOut["execution_id"].(string), Generation: 1}
	call(t, s, "claim", claimRequest(slot1ChildActor, "unrel-c", "unrelated.go", "exact"))

	rootReq := singleHookReq("kimi", "host", "clear-root", "/repo/w", 5002, 10002, true)
	rootOut := call(t, s, "sessions", rootReq)
	rootEx := rootOut["execution_id"].(string)
	rootAgentID := rootOut["agent"].(map[string]any)["id"].(string)
	rootAgentName := rootOut["agent"].(map[string]any)["name"].(string)
	if rootAgentID == slot1Out["agent"].(map[string]any)["id"] {
		t.Fatal("expected root on slot 2")
	}

	// Direct active child, nested active grandchild, and active grandchild under an already-ended intermediate child.
	child1Req := rootReq
	child1Req.SessionID, child1Req.ParentSessionID, child1Req.SupersedeProcess = "child-1", "clear-root", false
	child1Out := call(t, s, "sessions", child1Req)
	child1Ex := child1Out["execution_id"].(string)
	child1AgentID := child1Out["agent"].(map[string]any)["id"].(string)
	child1AgentName := child1Out["agent"].(map[string]any)["name"].(string)

	grandReq := rootReq
	grandReq.SessionID, grandReq.ParentSessionID, grandReq.SupersedeProcess = "grand-1", "child-1", false
	grandOut := call(t, s, "sessions", grandReq)
	grandEx := grandOut["execution_id"].(string)

	midEndedReq := rootReq
	midEndedReq.SessionID, midEndedReq.ParentSessionID, midEndedReq.SupersedeProcess = "mid-ended", "clear-root", false
	midEndedOut := call(t, s, "sessions", midEndedReq)
	leafUnderEndedReq := rootReq
	leafUnderEndedReq.SessionID, leafUnderEndedReq.ParentSessionID, leafUnderEndedReq.SupersedeProcess = "leaf-under-ended", "mid-ended", false
	leafUnderEndedOut := call(t, s, "sessions", leafUnderEndedReq)
	leafUnderEndedEx := leafUnderEndedOut["execution_id"].(string)
	// End only mid-ended via the one-Execution route so leaf-under-ended stays active beneath an ended parent.
	call(t, s, "end", Request{ExecutionID: midEndedOut["execution_id"].(string), Generation: 1})

	// Give root and child-1 their own claims and inflight deliveries.
	call(t, s, "claim", claimRequest(Request{ExecutionID: rootEx, Generation: 1}, "rc", "root.go", "exact"))
	call(t, s, "claim", claimRequest(Request{ExecutionID: child1Ex, Generation: 1}, "cc", "child.go", "exact"))
	call(t, s, "claim", claimRequest(Request{ExecutionID: grandEx, Generation: 1}, "gc", "grand.go", "exact"))
	call(t, s, "claim", claimRequest(Request{ExecutionID: leafUnderEndedEx, Generation: 1}, "lc", "leaf.go", "exact"))

	mRoot := sender
	mRoot.Key, mRoot.To, mRoot.Body = "mr", []string{rootAgentName}, "for root"
	call(t, s, "messages", mRoot)
	rootDeliv := call(t, s, "inbox", Request{ExecutionID: rootEx, Generation: 1})["deliveries"].([]map[string]any)[0]["id"].(string)

	mChild := sender
	mChild.Key, mChild.To, mChild.Body = "mc", []string{child1AgentName}, "for child"
	call(t, s, "messages", mChild)
	childDeliv := call(t, s, "inbox", Request{ExecutionID: child1Ex, Generation: 1})["deliveries"].([]map[string]any)[0]["id"].(string)

	// Supersede process 5002.
	succReq := singleHookReq("kimi", "host", "clear-succ", "/repo/w", 5002, 10002, true)
	succOut := call(t, s, "sessions", succReq)
	succEx := succOut["execution_id"].(string)

	if succOut["agent"].(map[string]any)["id"] != rootAgentID || succOut["agent"].(map[string]any)["id"] == child1AgentID {
		t.Fatalf("successor chose wrong Agent: got %v, want root %s (child was %s)", succOut["agent"], rootAgentID, child1AgentID)
	}
	for _, ex := range []string{rootEx, child1Ex, grandEx, leafUnderEndedEx} {
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", ex); got != 1 {
			t.Fatalf("closure member %s not ended", ex)
		}
	}
	// Unrelated root and its child stay active with their claim intact.
	for _, ex := range []string{slot1Out["execution_id"].(string), slot1ChildOut["execution_id"].(string)} {
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", ex); got != 1 {
			t.Fatalf("unrelated execution %s ceased to be active", ex)
		}
	}
	claims := call(t, s, "claims", Request{RepositoryID: succOut["repository_id"].(string)})["claims"].([]map[string]any)
	if len(claims) != 1 || claims[0]["path"] != "unrelated.go" {
		t.Fatalf("expected only unrelated.go claim remaining, got %v", claims)
	}
	// Root and child deliveries each requeued to their own durable recipient mailbox, never transferred from child to successor.
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE id=? AND recipient_agent_id=? AND execution_id IS NULL AND attention=1", rootDeliv, rootAgentID); got != 1 {
		t.Fatalf("root delivery not requeued to root Agent: %d", got)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Delivery WHERE id=? AND recipient_agent_id=? AND execution_id IS NULL AND attention=1", childDeliv, child1AgentID); got != 1 {
		t.Fatalf("child delivery did not stay on child Agent: %d", got)
	}
	// Rung 3 on process 5002 finds only succEx (no single_session=1 child left active to make bind ambiguous).
	bound := call(t, s, "bind", Request{Client: "kimi", Host: "host", ClientPID: 5002, ClientPIDStartMS: 10002})
	if bound["execution_id"] != succEx {
		t.Fatalf("Rung 3 bound %v, want %s", bound["execution_id"], succEx)
	}
}

func TestSlotStabilityAndBoundaryIsolationAcrossClear(t *testing.T) {
	s, _, _ := testStore(t)

	// Terminal 1 holds slot 1; Terminal 2 holds slot 2 and runs /clear three times -> stays on slot 2 every time.
	t1 := call(t, s, "sessions", singleHookReq("kimi", "host", "t1-s1", "/repo/w", 6001, 20001, true))
	t2 := call(t, s, "sessions", singleHookReq("kimi", "host", "t2-s1", "/repo/w", 6002, 20002, true))
	slot1Agent := t1["agent"].(map[string]any)["name"].(string)
	slot2Agent := t2["agent"].(map[string]any)["name"].(string)
	if slot1Agent == slot2Agent {
		t.Fatalf("expected distinct slots, got %s", slot1Agent)
	}
	for i := 2; i <= 4; i++ {
		next := call(t, s, "sessions", singleHookReq("kimi", "host", fmt.Sprintf("t2-s%d", i), "/repo/w", 6002, 20002, true))
		if got := next["agent"].(map[string]any)["name"].(string); got != slot2Agent {
			t.Fatalf("clear #%d moved slot 2 to %s (want %s)", i, got, slot2Agent)
		}
	}
	// Terminal 1 also stays on slot 1 across /clear while slot 2 is active.
	t1Next := call(t, s, "sessions", singleHookReq("kimi", "host", "t1-s2", "/repo/w", 6001, 20001, true))
	if got := t1Next["agent"].(map[string]any)["name"].(string); got != slot1Agent {
		t.Fatalf("slot 1 moved to %s (want %s)", got, slot1Agent)
	}

	// Worktree change on the same process ends old Execution but does NOT reuse its Agent.
	wtChange := call(t, s, "sessions", singleHookReq("kimi", "host", "t2-wt2", "/repo/w2", 6002, 20002, true))
	if wtChange["agent"].(map[string]any)["name"] == slot2Agent {
		t.Fatalf("Agent reused across worktree change: %v", wtChange["agent"])
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE host_id='host' AND client='kimi' AND session_id='t2-s4' AND state='ended'"); got != 1 {
		t.Fatalf("old worktree Execution did not end on supersession: %d", got)
	}

	// Repository change ends old Execution without reusing Agent.
	repoChangeReq := singleHookReq("kimi", "host", "t2-other-repo", "/repo/other", 6002, 20002, true)
	repoChangeReq.RemoteURL, repoChangeReq.RootCommit = "https://example.com/team/other.git", "other-root"
	repoChange := call(t, s, "sessions", repoChangeReq)
	if repoChange["repository_id"] == wtChange["repository_id"] || repoChange["agent"].(map[string]any)["id"] == wtChange["agent"].(map[string]any)["id"] {
		t.Fatalf("Agent or repository reused across repository boundary: %v", repoChange)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", wtChange["execution_id"]); got != 1 {
		t.Fatal("old repository Execution did not end")
	}

	// Checkout -> outside:<host> movement ends checkout Execution and allocates in outside:<host>;
	// outside /clear within the same directory reuses the outside Agent; outside -> checkout does not reuse it.
	out1 := call(t, s, "sessions_outside", Request{
		Client: "kimi", Host: "host", SessionID: "t2-out-1", Cwd: "/tmp/scratch",
		Source: "hook", ClientPID: 6002, ClientPIDStartMS: 20002, SingleSession: true, SupersedeProcess: true,
	})
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", repoChange["execution_id"]); got != 1 {
		t.Fatal("checkout Execution did not end when moving outside git")
	}
	if out1["agent"].(map[string]any)["id"] == repoChange["agent"].(map[string]any)["id"] {
		t.Fatal("checkout Agent reused outside git")
	}
	out2 := call(t, s, "sessions_outside", Request{
		Client: "kimi", Host: "host", SessionID: "t2-out-2", Cwd: "/tmp/scratch",
		Source: "hook", ClientPID: 6002, ClientPIDStartMS: 20002, SingleSession: true, SupersedeProcess: true,
	})
	if out2["agent"].(map[string]any)["id"] != out1["agent"].(map[string]any)["id"] {
		t.Fatalf("outside same-directory /clear changed Agent: %v vs %v", out2["agent"], out1["agent"])
	}
	backToGit := call(t, s, "sessions", singleHookReq("kimi", "host", "t2-back-git", "/tmp/scratch", 6002, 20002, true))
	if backToGit["agent"].(map[string]any)["id"] == out2["agent"].(map[string]any)["id"] {
		t.Fatal("outside Agent reused when entering git checkout at same path")
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", out2["execution_id"]); got != 1 {
		t.Fatal("outside Execution did not end when moving into git checkout")
	}

	// Retired predecessor Agent is never reused: successor allocates a fresh slot.
	if _, err := s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE id=?", backToGit["agent"].(map[string]any)["id"]); err != nil {
		t.Fatal(err)
	}
	afterRetire := call(t, s, "sessions", singleHookReq("kimi", "host", "t2-after-retire", "/tmp/scratch", 6002, 20002, true))
	if afterRetire["agent"].(map[string]any)["id"] == backToGit["agent"].(map[string]any)["id"] {
		t.Fatal("reused a retired predecessor Agent")
	}
}

func TestSupersessionEligibilityRefusalsAndSameSessionRenewalPrecedence(t *testing.T) {
	s, _, _ := testStore(t)
	base := singleHookReq("kimi", "host", "orig", "/repo/w", 7001, 30001, true)
	orig := call(t, s, "sessions", base)
	origEx := orig["execution_id"].(string)

	// Duplicate / hedged SessionStart for the same session_id renews orig and supersedes nothing.
	dup := call(t, s, "sessions", base)
	if dup["execution_id"] != origEx || dup["generation"] != int64(1) {
		t.Fatalf("duplicate start did not renew existing Execution: %v", dup)
	}

	// None of these ineligible requests may end orig:
	cases := []struct {
		name string
		op   string
		req  Request
		err  string
	}{
		{
			name: "supersede_process false",
			op:   "sessions",
			req:  singleHookReq("kimi", "host", "no-flag", "/repo/w", 7001, 30001, false),
		},
		{
			name: "shell reconcile ignores supersede_process",
			op:   "reconcile",
			req:  full(singleHookReq("kimi", "host", "shell-attempt", "/repo/w", 7001, 30001, true), "before", map[string]string{}),
		},
		{
			name: "scoped shell reconcile ignores supersede_process",
			op:   "reconcile_scoped",
			req:  reduced(singleHookReq("kimi", "host", "scoped-attempt", "/repo/w", 7001, 30001, true), "before", map[string]string{}, "sub"),
		},
		{
			name: "non-hook source mcp refused by Choice A and leaves orig active",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "mcp-attempt", "/repo/w", 7001, 30001, true)
				r.Source = "mcp"
				return r
			}(),
			err: "lost",
		},
		{
			name: "subagent parent_session_id",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "sub-child", "/repo/w", 7001, 30001, true)
				r.ParentSessionID = "orig"
				return r
			}(),
		},
		{
			name: "positive generation cannot revive unknown session or supersede",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "pos-gen", "/repo/w", 7001, 30001, true)
				r.Generation = 1
				return r
			}(),
			err: "lost",
		},
		{
			name: "positive retry_generation floor retry cannot supersede",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "floor-retry", "/repo/w", 7001, 30001, true)
				r.RetryGeneration = 1
				return r
			}(),
			err: "lost",
		},
		{
			name: "single_session false (e.g. Cursor IDE or Claude)",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "multi-ide", "/repo/w", 7001, 30001, true)
				r.SingleSession = false
				return r
			}(),
		},
		{
			name: "missing client_pid",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "no-pid", "/repo/w", 0, 30001, true)
				return r
			}(),
		},
		{
			name: "missing client_pid_start_ms",
			op:   "sessions",
			req: func() Request {
				r := singleHookReq("kimi", "host", "no-start", "/repo/w", 7001, 0, true)
				return r
			}(),
		},
		{
			name: "reused PID with different start time",
			op:   "sessions",
			req:  singleHookReq("kimi", "host", "reused-pid", "/repo/w", 7001, 30002, true),
		},
		{
			name: "different PID",
			op:   "sessions",
			req:  singleHookReq("kimi", "host", "other-pid", "/repo/w", 7002, 30001, true),
		},
		{
			name: "different host",
			op:   "sessions",
			req:  singleHookReq("kimi", "other-host", "other-host-sess", "/repo/w", 7001, 30001, true),
		},
		{
			name: "different client",
			op:   "sessions",
			req:  singleHookReq("antigravity", "host", "other-client-sess", "/repo/w", 7001, 30001, true),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err != "" {
				expectError(t, s, tc.op, tc.req, tc.err)
			} else {
				call(t, s, tc.op, tc.req)
			}
			if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", origEx); got != 1 {
				t.Fatalf("%s unexpectedly ended orig (%s)", tc.name, origEx)
			}
		})
	}
}

func TestMonotonicSameProcessGuardTerminalNonHookSourcesAndClearOrders(t *testing.T) {
	for _, endFirst := range []bool{true, false} {
		name := "supersede_before_end"
		if endFirst {
			name = "end_before_supersede"
		}
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			sender, _ := register(t, s, "sender", "/repo/sender", "https://example.com/team/project.git", "root-adr036")

			oldReq := singleHookReq("kimi", "host", "A", "/repo/w", 8001, 40001, true)
			oldOut := call(t, s, "sessions", oldReq)
			oldEx := oldOut["execution_id"].(string)
			oldAgent := oldOut["agent"].(map[string]any)["id"].(string)
			oldName := oldOut["agent"].(map[string]any)["name"].(string)

			childReq := oldReq
			childReq.SessionID, childReq.ParentSessionID, childReq.SupersedeProcess = "A-child", "A", false
			childOut := call(t, s, "sessions", childReq)
			childEx := childOut["execution_id"].(string)
			childName := childOut["agent"].(map[string]any)["name"].(string)

			call(t, s, "claim", claimRequest(Request{ExecutionID: oldEx, Generation: 1}, "ca", "a.go", "exact"))
			call(t, s, "claim", claimRequest(Request{ExecutionID: childEx, Generation: 1}, "cc", "c.go", "exact"))

			ma := sender
			ma.Key, ma.To, ma.Body = "ma", []string{oldName}, "mail A"
			call(t, s, "messages", ma)
			delivA := call(t, s, "inbox", Request{ExecutionID: oldEx, Generation: 1})["deliveries"].([]map[string]any)[0]["id"].(string)

			mc := sender
			mc.Key, mc.To, mc.Body = "mc", []string{childName}, "mail C"
			call(t, s, "messages", mc)
			delivC := call(t, s, "inbox", Request{ExecutionID: childEx, Generation: 1})["deliveries"].([]map[string]any)[0]["id"].(string)

			baseInboxA := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", delivA)
			baseInboxC := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", delivC)

			newReq := singleHookReq("kimi", "host", "B", "/repo/w", 8001, 40001, true)
			endReq := Request{Client: "kimi", Host: "host", SessionID: "A", Generation: 1}

			var newOut, endOut map[string]any
			if endFirst {
				endOut = call(t, s, "sessions_end", endReq)
				newOut = call(t, s, "sessions", newReq)
			} else {
				newOut = call(t, s, "sessions", newReq)
				beforeReplay := databaseState(t, s)
				endOut = call(t, s, "sessions_end", endReq)
				if databaseState(t, s) != beforeReplay {
					t.Fatal("late sessions_end replay after supersession mutated database state")
				}
			}

			if endOut["ended"] != true || endOut["execution_id"] != oldEx || endOut["generation"] != int64(1) {
				t.Fatalf("unexpected sessions_end reply: %+v", endOut)
			}
			newEx := newOut["execution_id"].(string)
			if newOut["agent"].(map[string]any)["id"] != oldAgent {
				t.Fatalf("B did not keep A's Agent in %s: %v vs %s", name, newOut["agent"], oldAgent)
			}
			for _, ex := range []string{oldEx, childEx} {
				if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='ended'", ex); got != 1 {
					t.Fatalf("%s: %s not ended", name, ex)
				}
			}
			if got := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", delivA); got != baseInboxA+1 {
				t.Fatalf("%s: delivery A requeued %d times, want 1", name, got-baseInboxA)
			}
			if got := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='inbox_changed' AND object_id=?", delivC); got != baseInboxC+1 {
				t.Fatalf("%s: delivery C requeued %d times, want 1", name, got-baseInboxC)
			}
			if bound := call(t, s, "bind", Request{Client: "kimi", Host: "host", ClientPID: 8001, ClientPIDStartMS: 40001}); bound["execution_id"] != newEx {
				t.Fatalf("%s: Rung 3 bound %v, want %s", name, bound["execution_id"], newEx)
			}

			// Verification #6: Reverse and stale registrations of A on process 8001 are refused in every form.
			beforeStale := databaseState(t, s)
			for _, stale := range []Request{
				func() Request { r := oldReq; r.Generation = 1; return r }(),
				func() Request { r := oldReq; r.SupersedeProcess = false; r.RetryGeneration = 1; return r }(),
				func() Request { r := oldReq; r.SupersedeProcess = true; return r }(),
				func() Request { r := oldReq; r.SupersedeProcess = false; return r }(),
			} {
				out, err := s.Call(t.Context(), "sessions", stale)
				if out != nil {
					t.Fatalf("stale A registration succeeded: %+v", out)
				}
				assertRegistrationLost(t, err, 1)
			}
			for _, staleOut := range []Request{
				{Client: "kimi", Host: "host", SessionID: "A", Cwd: "/tmp", Source: "hook", ClientPID: 8001, ClientPIDStartMS: 40001, SingleSession: true, SupersedeProcess: true},
				{Client: "kimi", Host: "host", SessionID: "A", Cwd: "/tmp", Source: "hook", ClientPID: 8001, ClientPIDStartMS: 40001, SingleSession: true},
			} {
				out, err := s.Call(t.Context(), "sessions_outside", staleOut)
				if out != nil {
					t.Fatalf("stale outside A registration succeeded: %+v", out)
				}
				assertRegistrationLost(t, err, 1)
			}

			// Verification #7: Generation-zero non-hook registrations (mcp, shim, watch, legacy empty) on both routes get #408 lost and change nothing.
			for _, src := range []string{"mcp", "shim", "watch", ""} {
				for _, retryGen := range []int64{0, 1} {
					rGit := Request{Client: "kimi", Host: "host", SessionID: "A", Cwd: "/repo/w", Worktree: "/repo/w", Source: src, RetryGeneration: retryGen}
					out, err := s.Call(t.Context(), "sessions", rGit)
					if out != nil {
						t.Fatalf("non-hook %q retry=%d succeeded: %+v", src, retryGen, out)
					}
					assertRegistrationLost(t, err, 1)

					rOut := Request{Client: "kimi", Host: "host", SessionID: "A", Cwd: "/repo/w", Source: src, RetryGeneration: retryGen}
					out, err = s.Call(t.Context(), "sessions_outside", rOut)
					if out != nil {
						t.Fatalf("non-hook outside %q retry=%d succeeded: %+v", src, retryGen, out)
					}
					assertRegistrationLost(t, err, 1)
				}
				expectError(t, s, "sessions", Request{Client: "kimi", Host: "host", SessionID: "A", Cwd: "/repo/w", Source: src, RetryGeneration: -1}, "bad_request")
			}
			if databaseState(t, s) != beforeStale {
				t.Fatal("refused stale or non-hook registrations mutated database state")
			}

			// Resuming A in a fresh OS process (e.g. agy --conversation) is unaffected by the same-process guard.
			resumedNewProc := singleHookReq("kimi", "host", "A", "/repo/w", 8099, 40999, true)
			resumedOut := call(t, s, "sessions", resumedNewProc)
			if resumedOut["generation"] != int64(2) {
				t.Fatalf("fresh-process resume of A got %+v, want generation 2", resumedOut)
			}
		})
	}

	t.Run("lost parent re-registers on same process while its own subagent is still active", func(t *testing.T) {
		s, clock, _ := testStore(t)
		parentReq := singleHookReq("kimi", "host", "P-root", "/repo/w", 8100, 41000, true)
		parentOut := call(t, s, "sessions", parentReq)
		childReq := parentReq
		childReq.SessionID, childReq.ParentSessionID, childReq.SupersedeProcess = "P-sub", "P-root", false
		call(t, s, "sessions", childReq)

		// Shorten parent to 60 s heartbeat lease and advance 2 minutes so P-root is lost while P-sub (15 m hook lease) stays active.
		call(t, s, "heartbeat", Request{ExecutionID: parentOut["execution_id"].(string), Generation: 1, Source: "shim"})
		clock.advance(2 * time.Minute)
		call(t, s, "expire", Request{})

		// P-sub has parent_id IS NOT NULL, so it must NOT trigger the monotonic guard against P-root's own re-registration.
		reReg := parentReq
		reReg.SupersedeProcess = false
		again := call(t, s, "sessions", reReg)
		if again["generation"] != int64(2) {
			t.Fatalf("parent re-registration blocked by its own active subagent: %+v", again)
		}
	})

	t.Run("concurrent duplicate and superseding starts on one process leave one active root", func(t *testing.T) {
		s, _, _ := testStore(t)
		call(t, s, "sessions", singleHookReq("kimi", "host", "S0", "/repo/w", 8200, 42000, true))

		var wg sync.WaitGroup
		for _, id := range []string{"S1", "S1", "S2", "S2", "S3", "S3"} {
			wg.Add(1)
			go func(sess string) {
				defer wg.Done()
				_, _ = s.Call(context.Background(), "sessions", singleHookReq("kimi", "host", sess, "/repo/w", 8200, 42000, true))
			}(id)
		}
		wg.Wait()

		if active := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE host_id='host' AND client='kimi' AND client_pid=8200 AND state='active'"); active != 1 {
			t.Fatalf("concurrent starts left %d active Executions on one single-session process, want 1", active)
		}
		bound := call(t, s, "bind", Request{Client: "kimi", Host: "host", ClientPID: 8200, ClientPIDStartMS: 42000})
		if bound["execution_id"] == "" {
			t.Fatalf("Rung 3 failed after concurrent starts: %+v", bound)
		}
	})
}

func TestAtomicSessionsEndMatrixCheckoutAndOutside(t *testing.T) {
	t.Run("validation errors change nothing", func(t *testing.T) {
		s, _, _ := testStore(t)
		before := databaseState(t, s)
		for _, bad := range []Request{
			{Host: "host", SessionID: "s"},
			{Client: "kimi", SessionID: "s"},
			{Client: "kimi", Host: "host"},
			{Client: "kimi", Host: "host", SessionID: "s", Generation: -1},
		} {
			expectError(t, s, "sessions_end", bad, "bad_request")
		}
		if databaseState(t, s) != before {
			t.Fatal("invalid sessions_end mutated database")
		}
	})

	for _, outside := range []bool{false, true} {
		mode := "checkout"
		if outside {
			mode = "outside"
		}
		t.Run(mode, func(t *testing.T) {
			s, clock, file := testStore(t)
			regSession := func(sess string) map[string]any {
				t.Helper()
				if outside {
					return call(t, s, "sessions_outside", Request{Client: "kimi", Host: "host", SessionID: sess, Cwd: "/tmp/out", Source: "hook"})
				}
				return call(t, s, "sessions", singleHookReq("kimi", "host", sess, "/repo/w", 9001, 50001, false))
			}

			// 1. Never registered -> ended:false, zero allocation.
			beforeNever := databaseState(t, s)
			for _, g := range []int64{0, 1, 3} {
				got := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "never", Generation: g})
				if got["ended"] != false || len(got) != 1 {
					t.Fatalf("never-registered gen=%d: %+v", g, got)
				}
			}
			if databaseState(t, s) != beforeNever {
				t.Fatal("never-registered sessions_end allocated state or events")
			}

			// 2. Proofless first-generation end (and non-root vs root closure) + idempotent replay.
			g1 := regSession("proofless-g1")
			g1ID := g1["execution_id"].(string)
			if !outside {
				// Attach two subagents: end sub-1 individually via non-root sessions_end, leaving root and sub-2 active,
				// then end root via proofless sessions_end and verify sub-2 ends with it.
				sub1 := singleHookReq("kimi", "host", "sub-1", "/repo/w", 9001, 50001, false)
				sub1.ParentSessionID = "proofless-g1"
				sub1Out := call(t, s, "sessions", sub1)
				sub2 := sub1
				sub2.SessionID = "sub-2"
				sub2Out := call(t, s, "sessions", sub2)

				subEnd := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "sub-1", Generation: 0})
				if subEnd["ended"] != true || subEnd["execution_id"] != sub1Out["execution_id"] || subEnd["generation"] != int64(1) {
					t.Fatalf("non-root sessions_end: %+v", subEnd)
				}
				if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", g1ID) != 1 ||
					rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", sub2Out["execution_id"]) != 1 {
					t.Fatal("non-root sessions_end ended parent or sibling")
				}
			}
			endedG1 := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 0})
			if endedG1["ended"] != true || endedG1["execution_id"] != g1ID || endedG1["generation"] != int64(1) {
				t.Fatalf("proofless G1 end: %+v", endedG1)
			}
			if !outside && rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE session_id='sub-2' AND state='ended'") != 1 {
				t.Fatal("top-level root sessions_end did not end active sub-2")
			}
			snapAfterG1End := databaseState(t, s)
			for _, g := range []int64{0, 1} {
				replay := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: g})
				if replay["ended"] != true || replay["execution_id"] != g1ID || replay["generation"] != int64(1) {
					t.Fatalf("G1 replay gen=%d: %+v", g, replay)
				}
			}
			missHigher := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 2})
			if missHigher["ended"] != false {
				t.Fatalf("unmatched positive replay returned %+v", missHigher)
			}
			if databaseState(t, s) != snapAfterG1End {
				t.Fatal("ended replay or unmatched positive end mutated database or emitted events")
			}

			// 3. Advance proofless-g1 to generation 2: wrong positive proof -> lost; zero proof -> lost; exact G2 -> ended:true;
			// then with BOTH ended G1 and ended G2 retained, zero proof replays G1 (never G2!) and G2 replays G2.
			g2 := regSession("proofless-g1")
			g2ID := g2["execution_id"].(string)
			if g2["generation"] != int64(2) {
				t.Fatalf("expected generation 2, got %+v", g2)
			}
			snapActiveG2 := databaseState(t, s)
			expectError(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 1}, "lost")
			expectError(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 3}, "lost")
			expectError(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 0}, "lost")
			if databaseState(t, s) != snapActiveG2 {
				t.Fatal("refused sessions_end on active G2 mutated database")
			}

			endedG2 := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 2})
			if endedG2["ended"] != true || endedG2["execution_id"] != g2ID || endedG2["generation"] != int64(2) {
				t.Fatalf("exact G2 end: %+v", endedG2)
			}
			snapBothEnded := databaseState(t, s)
			zeroReplay := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 0})
			if zeroReplay["ended"] != true || zeroReplay["execution_id"] != g1ID || zeroReplay["generation"] != int64(1) {
				t.Fatalf("zero replay with ended G1+G2 returned %+v, want G1 (%s)", zeroReplay, g1ID)
			}
			exactG2Replay := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "proofless-g1", Generation: 2})
			if exactG2Replay["ended"] != true || exactG2Replay["execution_id"] != g2ID || exactG2Replay["generation"] != int64(2) {
				t.Fatalf("exact G2 replay returned %+v", exactG2Replay)
			}
			if databaseState(t, s) != snapBothEnded {
				t.Fatal("G1/G2 replay mutated database")
			}

			// 4. Lost G1 followed by ended G2 (no retained ended G1): already-lost G1 answers ended:false,
			// and after G2 ends, zero-proof replay STILL answers ended:false (never substituting ended G2!).
			lost1 := regSession("lost-then-g2")
			clock.advance(16 * time.Minute)
			call(t, s, "expire", Request{})
			snapLost1 := databaseState(t, s)
			if got := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "lost-then-g2", Generation: 0}); got["ended"] != false {
				t.Fatalf("lost G1 zero-proof end: %+v", got)
			}
			if got := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "lost-then-g2", Generation: 1}); got["ended"] != false {
				t.Fatalf("lost G1 positive end: %+v", got)
			}
			if databaseState(t, s) != snapLost1 || lost1["generation"] != int64(1) {
				t.Fatal("sessions_end over lost G1 mutated database")
			}
			onlyEndedG2 := regSession("lost-then-g2")
			call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "lost-then-g2", Generation: 2})
			snapOnlyEndedG2 := databaseState(t, s)
			if got := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "lost-then-g2", Generation: 0}); got["ended"] != false {
				t.Fatalf("zero-proof replay substituted ended G2 when G1 was lost: %+v (%v)", got, onlyEndedG2)
			}
			if databaseState(t, s) != snapOnlyEndedG2 {
				t.Fatal("zero-proof miss over ended G2 mutated database")
			}

			// 5. Recovering Execution after hub restart: zero proof -> 409 lost; exact proof -> ended:true.
			rec := regSession("recovering-sess")
			recID := rec["execution_id"].(string)
			s = restart(t, s, file, clock)
			expectError(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "recovering-sess", Generation: 0}, "lost")
			if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active' AND recovery_deadline IS NOT NULL", recID) != 1 {
				t.Fatal("zero-proof refusal altered recovering Execution")
			}
			recEnded := call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "recovering-sess", Generation: 1})
			if recEnded["ended"] != true || recEnded["execution_id"] != recID || recEnded["generation"] != int64(1) {
				t.Fatalf("exact-proof end of recovering Execution: %+v", recEnded)
			}
		})
	}
}

func TestMemberHostTokenScopeProtectsSupersessionAndSessionsEnd(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := t.Context()

	// Create two repositories: repoAllowed (rw for member) and repoSecret (no grant for member).
	allowedOut := call(t, s, "sessions", singleHookReq("kimi", "host", "init-allowed", "/repo/allowed", 101, 201, false))
	repoAllowed := allowedOut["repository_id"].(string)
	call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "init-allowed", Generation: 1})

	secretReq := singleHookReq("kimi", "host", "secret-active", "/repo/secret", 999, 7777, false)
	secretReq.RemoteURL, secretReq.RootCommit = "https://example.com/team/secret.git", "secret-root"
	secretActive := call(t, s, "sessions", secretReq)
	secretRepo := secretActive["repository_id"].(string)

	secretEndedReq := secretReq
	secretEndedReq.SessionID, secretEndedReq.ClientPID = "secret-ended", 998
	call(t, s, "sessions", secretEndedReq)
	call(t, s, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "secret-ended", Generation: 1})

	member := newSessionAccount(t, s, "member1", "member")
	grantNamed(t, s, member, repoAllowed, "rw")
	memberPrincipal := personalToken(t, s, member, "ht_member_host", "host")

	// 1. Member token on the same host cannot supersede operator's active session in secretRepo by spoofing (999, 7777).
	spoofClear := singleHookReq("kimi", "host", "member-spoof", "/repo/allowed", 999, 7777, true)
	if _, err := s.CallAuthorized(ctx, memberPrincipal, "sessions", spoofClear); !isCode(err, "forbidden") {
		t.Fatalf("expected forbidden when superseding unwritable repository, got %v", err)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", secretActive["execution_id"]) != 1 {
		t.Fatal("failed member supersession ended operator Execution in secretRepo")
	}

	// 2. Member token cannot end or replay-probe active or ended Executions in secretRepo via sessions_end.
	if _, err := s.CallAuthorized(ctx, memberPrincipal, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "secret-active", Generation: 1}); !isCode(err, "forbidden") {
		t.Fatalf("expected forbidden ending secret-active, got %v", err)
	}
	if _, err := s.CallAuthorized(ctx, memberPrincipal, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "secret-ended", Generation: 1}); !isCode(err, "forbidden") {
		t.Fatalf("expected forbidden replaying secret-ended, got %v", err)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE repository_id=? AND id=? AND state='active'", secretRepo, secretActive["execution_id"]) != 1 {
		t.Fatal("secret-active state changed")
	}

	// 3. Member token CAN supersede and call sessions_end in its writable repository and outside:<host>.
	m1Req := singleHookReq("kimi", "host", "m1", "/repo/allowed", 333, 4444, true)
	m1, err := s.CallAuthorized(ctx, memberPrincipal, "sessions", m1Req)
	if err != nil {
		t.Fatal(err)
	}
	m2Req := singleHookReq("kimi", "host", "m2", "/repo/allowed", 333, 4444, true)
	m2, err := s.CallAuthorized(ctx, memberPrincipal, "sessions", m2Req)
	if err != nil || m2["agent"].(map[string]any)["id"] != m1["agent"].(map[string]any)["id"] {
		t.Fatalf("member supersession failed: %+v, %v", m2, err)
	}
	endedM2, err := s.CallAuthorized(ctx, memberPrincipal, "sessions_end", Request{Client: "kimi", Host: "host", SessionID: "m2", Generation: 0})
	if err != nil || endedM2["ended"] != true {
		t.Fatalf("member sessions_end failed: %+v, %v", endedM2, err)
	}
}

func TestAntigravitySubagentsKeepMainActiveAndBindUnique(t *testing.T) {
	s, _, file := testStore(t)
	mainOut := call(t, s, "sessions", singleHookReq("antigravity", "host", "conv-main", "/repo/w", 5500, 88000, true))
	mainID := mainOut["execution_id"].(string)

	// Subagent and nested subagent share the parent agy process with parent_session_id set,
	// single_session true (preserving exact child bind), and supersede_process false.
	sub1Req := singleHookReq("antigravity", "host", "conv-sub-1", "/repo/w", 5500, 88000, false)
	sub1Req.ParentSessionID = "conv-main"
	sub1Out := call(t, s, "sessions", sub1Req)
	sub1ID := sub1Out["execution_id"].(string)

	sub2Req := singleHookReq("antigravity", "host", "conv-sub-2", "/repo/w", 5500, 88000, false)
	sub2Req.ParentSessionID = "conv-main"
	sub2Out := call(t, s, "sessions", sub2Req)
	sub2ID := sub2Out["execution_id"].(string)

	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", mainID) != 1 {
		t.Fatal("subagents ended the main conversation")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id IN (?,?) AND state='active' AND parent_id=?", sub1ID, sub2ID, mainID) != 2 {
		t.Fatal("subagents were not linked as active children of the main conversation")
	}

	// Process bind without session_id uniquely resolves to the main conversation (never ambiguous).
	bound := call(t, s, "bind", Request{Client: "antigravity", Host: "host", Cwd: "/repo/w", ClientPID: 5500, ClientPIDStartMS: 88000})
	if bound["execution_id"] != mainID {
		t.Fatalf("bind returned %v, want main %s", bound["execution_id"], mainID)
	}

	// Exact session+process bind still resolves linked Antigravity children.
	for _, want := range []struct {
		session string
		id      string
	}{{"conv-sub-1", sub1ID}, {"conv-sub-2", sub2ID}} {
		got := call(t, s, "bind", Request{
			Client: "antigravity", Host: "host", Cwd: "/repo/w", SessionID: want.session,
			ClientPID: 5500, ClientPIDStartMS: 88000,
		})
		if got["execution_id"] != want.id {
			t.Fatalf("exact bind for %s returned %v, want %s", want.session, got["execution_id"], want.id)
		}
	}

	// A newer linked Antigravity child must not make checkProcessSuperseded reject root reattach.
	reattach := singleHookReq("antigravity", "host", "conv-main", "/repo/w", 5500, 88000, false)
	reattach.Source = "shim"
	reattach.Generation = 1
	reattach.ProcessBound = true
	gotMain := call(t, s, "sessions", reattach)
	if gotMain["execution_id"] != mainID || gotMain["generation"] != int64(1) {
		t.Fatalf("root shim reattach failed with active subagents: %v", gotMain)
	}

	// A real new top-level conversation still replaces main and ends both child subagents.
	nextOut := call(t, s, "sessions", singleHookReq("antigravity", "host", "conv-next", "/repo/w", 5500, 88000, true))
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id IN (?,?,?) AND state='ended'", mainID, sub1ID, sub2ID) != 3 {
		t.Fatal("real new conversation did not end main and child subagents")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='active'", nextOut["execution_id"]) != 1 {
		t.Fatal("real new conversation is not active")
	}

	// Retrying the superseded main conversation returns lost with details.reason=superseded_process.
	retryMain := singleHookReq("antigravity", "host", "conv-main", "/repo/w", 5500, 88000, false)
	retryMain.RetryGeneration = 1
	_, err := s.Call(context.Background(), "sessions", retryMain)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "lost" {
		t.Fatalf("expected lost refusal, got %v", err)
	}
	details, _ := refusal.Details.(map[string]any)
	if details["reason"] != "superseded_process" || details["highest_generation"] != int64(1) {
		t.Fatalf("unexpected refusal details: %#v", refusal.Details)
	}

	exactChild := sub1Req
	exactChild.Generation = 1
	retryChild := sub2Req
	retryChild.RetryGeneration = 1
	beforeChildren := databaseState(t, s)
	for _, tc := range []struct {
		name, op string
		req      Request
	}{
		{"remembered generation", "sessions", exactChild},
		{"retry without a live generation", "sessions", retryChild},
		{"full snapshot", "reconcile", full(exactChild, "before", map[string]string{})},
		{"reduced snapshot", "reconcile_scoped", reduced(retryChild, "before", map[string]string{}, "sub")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Call(context.Background(), tc.op, tc.req)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "lost" {
				t.Fatalf("expected lost refusal, got %v", err)
			}
			details, _ := refusal.Details.(map[string]any)
			if details["reason"] != "superseded_process" || details["highest_generation"] != int64(1) {
				t.Fatalf("unexpected refusal details: %#v", refusal.Details)
			}
		})
	}

	unknownChild := sub1Req
	unknownChild.SessionID = "conv-unknown"
	wrongParent := sub1Req
	wrongParent.ParentSessionID = "conv-unrelated"
	wrongCheckout := sub1Req
	wrongCheckout.Cwd, wrongCheckout.Worktree = "/repo/other", "/repo/other"
	wrongRepository := sub1Req
	wrongRepository.RootCommit = "different-root"
	wrongRepository.RemoteURL = "https://example.com/team/other.git"
	wrongProcess := sub1Req
	wrongProcess.ClientPIDStartMS++
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"unknown child of the ended root", unknownChild},
		{"known child naming a different root", wrongParent},
		{"known child from another checkout", wrongCheckout},
		{"known child from a different repository at the same path", wrongRepository},
		{"known child with a different process start", wrongProcess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectError(t, s, "sessions", tc.req, "bad_request")
		})
	}
	if databaseState(t, s) != beforeChildren {
		t.Fatal("refused child admission changed the database")
	}

	t.Run("child history read failure", func(t *testing.T) {
		fault := installFaultDriver(t, s, file)
		_, err := s.Call(t.Context(), "sessions", exactChild)
		assertRegistrationLost(t, err, 1)
		var at int
		for i, query := range fault.trace {
			if strings.Contains(query, "SELECT child.repository_id") {
				at = i + 1
				break
			}
		}
		if at == 0 {
			t.Fatal("registration did not check retained child history")
		}
		before := databaseState(t, s)
		fault.count, fault.at = 0, at
		out, err := s.Call(t.Context(), "sessions", exactChild)
		fault.at = 0
		if !errors.Is(err, errStorageFault) || out != nil || databaseState(t, s) != before {
			t.Fatalf("failed child history read exposed state or authority: %v, %v", out, err)
		}
	})
}

func TestAntigravitySubagentWithExpiredParentKeepsOrdinaryRefusal(t *testing.T) {
	s, clock, _ := testStore(t)
	root := singleHookReq("antigravity", "host", "conv-main", "/repo/w", 5500, 88000, true)
	rootID := call(t, s, "sessions", root)["execution_id"].(string)
	child := root
	child.SessionID, child.ParentSessionID, child.SupersedeProcess = "conv-child", root.SessionID, false
	childID := call(t, s, "sessions", child)["execution_id"].(string)

	clock.advance(16 * time.Minute)
	call(t, s, "expire", Request{})
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id IN (?,?) AND state='lost'", rootID, childID) != 2 {
		t.Fatal("expected ordinary expiry of both conversations")
	}
	next := root
	next.SessionID = "conv-next"
	call(t, s, "sessions", next)

	before := databaseState(t, s)
	child.RetryGeneration = 1
	expectError(t, s, "sessions", child, "bad_request")
	if databaseState(t, s) != before {
		t.Fatal("refused admission after ordinary expiry changed the database")
	}
}
