package store

import (
	"errors"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestWakeReviewLostRowsAfterHubRestart(t *testing.T) {
	s, clock, file := testStore(t)
	reg := Request{Host: "host", Client: "codex", SessionID: "thread", Cwd: "/repo/w", Worktree: "/repo/w", ClientPID: 24, ClientPIDStartMS: 200, Source: "hook"}
	first := call(t, s, "sessions", reg)
	req := Request{Host: reg.Host, Client: reg.Client, SessionID: reg.SessionID, Source: "shim", PriorGeneration: 1,
		PriorExecutionID: first["execution_id"].(string), ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS}
	s = restart(t, s, file, clock)
	expectError(t, s, "succeed", req, "lost")
	clock.advance(121 * time.Second)
	second := call(t, s, "succeed", req)
	check := Request{Host: reg.Host, Client: reg.Client, SessionID: reg.SessionID, Execution: second["execution_id"].(string), SuccessionProof: true,
		WakeSuccessor: &hubclient.WakeProof{Generation: 2, PriorExecutionID: req.PriorExecutionID, PID: req.ClientPID, StartMS: req.ClientPIDStartMS}}
	out, wakeErr := s.Call(t.Context(), "bind", check)
	if wakeErr != nil || out["match"] != "wake_successor" {
		t.Errorf("wake after recovery expired: %v %v", out, wakeErr)
	}
	s = restart(t, s, file, clock)
	expectError(t, s, "bind", check, "lost")
	req.PriorGeneration, req.PriorExecutionID, req.PriorShimPredecessorID = 2, check.Execution, check.WakeSuccessor.PriorExecutionID
	expectError(t, s, "succeed", req, "lost")
	clock.advance(121 * time.Second)
	third := call(t, s, "succeed", req)
	if third["generation"] != int64(3) || third["hook_ancestor_generation"] != int64(1) {
		t.Fatalf("chain after two hub restarts: %v", third)
	}
}

func TestWakeReviewRetentionKeepsProofUntilChildIsGone(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		s, clock, file := testStore(t)
		first, req := lostHooklessFixture(t, s, clock)
		child := sessionIn(call(t, s, "succeed", req))
		wakeEvidenceSQL(t, s, "UPDATE Execution SET last_seen_ms=1 WHERE id IN (?,?)", first.PriorExecutionID, req.PriorExecutionID)
		if recovering {
			s = restart(t, s, file, clock)
		}
		sweep(t, s)
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id IN (?,?)", first.PriorExecutionID, req.PriorExecutionID); got != 2 {
			t.Errorf("recovering=%t: kept %d of 2 evidence rows", recovering, got)
		}
		child.Source, child.SuccessionProof = "shim", true
		call(t, s, "heartbeat", child)
		call(t, s, "end", child)
		clock.advance(finishedHorizon + time.Second)
		sweep(t, s)
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id IN (?,?,?)", first.PriorExecutionID, req.PriorExecutionID, child.ExecutionID); got != 0 {
			t.Errorf("recovering=%t: retained %d old rows after the chain ended", recovering, got)
		}
	}
}

func TestWakeReviewAncestorEndNamesTheReason(t *testing.T) {
	s, clock, _ := testStore(t)
	_, req := lostHooklessFixture(t, s, clock)
	req.EndedThrough = 1
	_, err := s.Call(t.Context(), "succeed", req)
	var domain *Error
	if !errors.As(err, &domain) || domain.Code != "lost" || domain.Details.(map[string]any)["reason"] != "ended_through" {
		t.Fatalf("ancestor end gave %v (%+v)", err, domain)
	}
}

func TestWakeReviewHealthyAndRecoveringDiagnostics(t *testing.T) {
	s, clock, file := testStore(t)
	_, bind := directWakeFixture(t, s, clock)
	child := call(t, s, "bind", bind)
	agent := child["agent"].(map[string]any)["name"]
	repo := child["repository_id"].(string)
	beat := Request{ExecutionID: bind.Execution, Generation: 2, Source: "shim", SuccessionProof: true}
	check := func(want hubclient.WakeReason) {
		t.Helper()
		for _, query := range []struct {
			op string
			r  Request
		}{
			{"agents", Request{RepositoryID: repo}}, {"agents", Request{All: true}}, {"agents_page", Request{RepositoryID: repo}},
		} {
			for _, row := range call(t, s, query.op, query.r)["agents"].([]map[string]any) {
				if row["name"] == agent {
					got, _ := row["wake"].(string)
					if got != string(want) {
						t.Errorf("%s wake %q, want %q", query.op, got, want)
					}
				}
			}
		}
		doctor, _ := call(t, s, "hooks_seen", Request{Host: bind.Host, ShowWake: true})["wake"].(map[string]hubclient.WakeReason)
		if doctor[agent.(string)] != want {
			t.Errorf("doctor wake %v, want %q", doctor, want)
		}
	}
	check(hubclient.WakeUnknown)
	beat.Wake = hubclient.WakeUnknown
	call(t, s, "heartbeat", beat)
	beat.Wake = hubclient.WakeReady
	call(t, s, "heartbeat", beat)
	check("")
	s = restart(t, s, file, clock)
	check("")
}

func wakeHookRepairFixture(t *testing.T, s *Store, clock *fakeClock) (Request, string) {
	t.Helper()
	_, req := lostHooklessFixture(t, s, clock)
	child := call(t, s, "succeed", req)["execution_id"].(string)
	req.Source, req.SuccessionProof, req.RetryGeneration = "hook", true, 2
	req.Cwd, req.Worktree = "/repo/w", "/repo/w"
	return req, child
}

func TestWakeReviewHookRepairRefusesBeforeRegistering(t *testing.T) {
	for _, mode := range []string{"wrong pair", "missing row", "different checkout", "ancestor end"} {
		t.Run(mode, func(t *testing.T) {
			s, clock, _ := testStore(t)
			req, child := wakeHookRepairFixture(t, s, clock)
			switch mode {
			case "wrong pair":
				req.PriorExecutionID = "ex_fork"
			case "missing row":
				wakeEvidenceSQL(t, s, "DELETE FROM Execution WHERE id=?", req.PriorExecutionID)
			case "different checkout":
				wakeEvidenceSQL(t, s, "UPDATE Execution SET worktree='/different' WHERE id=?", req.PriorExecutionID)
			case "ancestor end":
				req.EndedThrough = 1
			}
			expectError(t, s, "sessions", req, "lost")
			if got := readHookSeenMS(t, s, child); got != 0 {
				t.Fatalf("refusal recorded a hook: %d", got)
			}
		})
	}
}
