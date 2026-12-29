package store

import (
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func lostHooklessFixture(t *testing.T, s *Store, clock *fakeClock) (Request, Request) {
	t.Helper()
	first, wake := directWakeFixture(t, s, clock)
	clock.advance(time.Minute)
	call(t, s, "expire", Request{})
	next := first
	next.PriorGeneration = 2
	next.PriorExecutionID = wake.Execution
	next.PriorShimPredecessorID = first.PriorExecutionID
	return first, next
}

func TestChainedSuccessionAndWakeUseTheSameHookAncestor(t *testing.T) {
	s, clock, _ := testStore(t)
	first, req := lostHooklessFixture(t, s, clock)
	child := call(t, s, "succeed", req)
	execution := child["execution_id"].(string)
	if child["hook_ancestor_generation"] != int64(1) || child["generation"] != int64(3) ||
		child["prior_execution_id"] != req.PriorExecutionID || child["hook_seen"] != false ||
		len(child["claims"].([]map[string]any)) != 0 {
		t.Fatalf("second succession: %+v", child)
	}

	before := databaseState(t, s)
	if replay := call(t, s, "succeed", req); replay["execution_id"] != execution || replay["hook_ancestor_generation"] != int64(1) {
		t.Fatalf("second succession replay changed the proof: %+v", replay)
	}
	if databaseState(t, s) != before {
		t.Fatal("second succession replay modified session state")
	}

	wake := Request{Host: req.Host, Client: req.Client, SessionID: req.SessionID, Execution: execution, SuccessionProof: true,
		WakeSuccessor: &hubclient.WakeProof{Generation: 3, PriorExecutionID: req.PriorExecutionID, PID: req.ClientPID, StartMS: req.ClientPIDStartMS}}
	if reply := call(t, s, "bind", wake); reply["match"] != "wake_successor" || reply["hook_seen"] != false {
		t.Fatalf("proof for the third generation did not reach the hook ancestor: %+v", reply)
	}
	wake.WakeSuccessor.EndedThrough = 1
	expectError(t, s, "bind", wake, "lost")
	wake.WakeSuccessor.EndedThrough = 0

	// These changes invalidate the earlier hop for both replays and wake.
	wakeEvidenceSQL(t, s, "UPDATE Execution SET state='ended' WHERE id=?", first.PriorExecutionID)
	refuseSuccession(t, s, req, 3)
	expectError(t, s, "bind", wake, "lost")
}

func TestSecondSuccessionRefusesMissingOrConflictingProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *Store, *Request)
	}{
		{"older shim has no lineage", func(_ *testing.T, _ *Store, r *Request) { r.PriorShimPredecessorID = "" }},
		{"different PID", func(_ *testing.T, _ *Store, r *Request) { r.ClientPID++ }},
		{"same PID reused", func(_ *testing.T, _ *Store, r *Request) { r.ClientPIDStartMS++ }},
		{"no process", func(_ *testing.T, _ *Store, r *Request) { r.ClientPID, r.ClientPIDStartMS = 0, 0 }},
		{"conflicting local lineage", func(_ *testing.T, _ *Store, r *Request) { r.PriorShimPredecessorID = "ex_fork" }},
		{"ancestor under end floor", func(_ *testing.T, _ *Store, r *Request) { r.EndedThrough = 1 }},
		{"lost child under end floor", func(_ *testing.T, _ *Store, r *Request) { r.EndedThrough = 2 }},
		{"missing root", func(t *testing.T, s *Store, r *Request) {
			wakeEvidenceSQL(t, s, "DELETE FROM Execution WHERE id=?", r.PriorShimPredecessorID)
		}},
		{"damaged shim provenance", func(t *testing.T, s *Store, r *Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET creation_source='mcp',creation_proof='absent' WHERE id=?", r.PriorExecutionID)
		}},
		{"ended predecessor", func(t *testing.T, s *Store, r *Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET state='ended' WHERE id=?", r.PriorExecutionID)
		}},
		{"replaced mailbox", func(t *testing.T, s *Store, r *Request) {
			_, other := session(t, s, 9)
			wakeEvidenceSQL(t, s, "UPDATE Execution SET agent_id=? WHERE id=?", other["agent"].(map[string]any)["id"], r.PriorShimPredecessorID)
		}},
		{"changed project", func(t *testing.T, s *Store, r *Request) {
			other := call(t, s, "sessions_outside", Request{Host: "host", Client: "claude", SessionID: "outside", Cwd: "/outside", Source: "hook"})
			wakeEvidenceSQL(t, s, "UPDATE Execution SET repository_id=? WHERE id=?", other["repository_id"], r.PriorShimPredecessorID)
		}},
		{"changed process at root", func(t *testing.T, s *Store, r *Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET client_pid_start_ms=201 WHERE id=?", r.PriorShimPredecessorID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			_, req := lostHooklessFixture(t, s, clock)
			tc.change(t, s, &req)
			refuseSuccession(t, s, req, 2)
		})
	}
}

func TestSecondSuccessionReplayRefusesAChangedChild(t *testing.T) {
	s, clock, _ := testStore(t)
	_, req := lostHooklessFixture(t, s, clock)
	child := call(t, s, "succeed", req)
	wakeEvidenceSQL(t, s, "UPDATE Execution SET worktree='/different' WHERE id=?", child["execution_id"])
	refuseSuccession(t, s, req, 3)
}
