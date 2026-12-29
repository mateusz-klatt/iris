package store

import (
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func directWakeFixture(t *testing.T, s *Store, clock *fakeClock) (Request, Request) {
	t.Helper()
	root := Request{Host: "host", Client: "codex", SessionID: "thread", Cwd: "/repo/w", Worktree: "/repo/w", ClientPID: 24, ClientPIDStartMS: 200}
	succeed, _ := successionFixture(t, s, clock, root)
	out := call(t, s, "succeed", succeed)
	return succeed, Request{Host: root.Host, Client: root.Client, SessionID: root.SessionID,
		Execution: out["execution_id"].(string), SuccessionProof: true,
		WakeSuccessor: &hubclient.WakeProof{Generation: 2, PriorExecutionID: succeed.PriorExecutionID, PID: root.ClientPID, StartMS: root.ClientPIDStartMS}}
}

func TestDirectSuccessorWakeProof(t *testing.T) {
	s, clock, _ := testStore(t)
	succeed, r := directWakeFixture(t, s, clock)
	before := databaseState(t, s)
	if out := call(t, s, "bind", r); out["match"] != "wake_successor" || out["hook_seen"] != false ||
		out["prior_execution_id"] != succeed.PriorExecutionID || out["execution_id"] != r.Execution {
		t.Fatalf("hub did not confirm the exact wake proof: %+v", out)
	}
	if databaseState(t, s) != before {
		t.Fatal("proof modified session state")
	}
	legacy := r
	legacy.WakeSuccessor, legacy.SuccessionProof = nil, false
	expectError(t, s, "bind", legacy, "lost")

	// The child inherits no claims and can claim for itself using the normal route.
	child := Request{ExecutionID: r.Execution, Generation: 2}
	if got := call(t, s, "claims", child)["claims"].([]map[string]any); len(got) != 0 {
		t.Fatalf("child inherited claims: %+v", got)
	}
	call(t, s, "claim", claimRequest(child, "child-claim", "new.txt", "exact"))
	if got := readHookSeenMS(t, s, r.Execution); got != 0 {
		t.Fatalf("a wake proof or explicit claim reported a hook: %d", got)
	}
	call(t, s, "end", child)
	expectError(t, s, "bind", r, "lost")
}

func TestDirectSuccessorWakeRefusesDifferentRequestProof(t *testing.T) {
	s, clock, _ := testStore(t)
	_, r := directWakeFixture(t, s, clock)
	for _, tc := range []struct {
		name, code string
		change     func(*Request)
	}{
		{"missing process", "bad_request", func(r *Request) { r.WakeSuccessor.PID = 0 }},
		{"different PID", "lost", func(r *Request) { r.WakeSuccessor.PID++ }},
		{"same PID reused", "lost", func(r *Request) { r.WakeSuccessor.StartMS++ }},
		{"different host", "lost", func(r *Request) { r.Host = "other" }},
		{"different client", "bad_request", func(r *Request) { r.Client = "claude" }},
		{"different thread", "lost", func(r *Request) { r.SessionID = "other" }},
		{"different generation", "lost", func(r *Request) { r.WakeSuccessor.Generation++ }},
		{"forked record", "lost", func(r *Request) { r.WakeSuccessor.PriorExecutionID = "ex_other" }},
		{"end floor", "lost", func(r *Request) { r.WakeSuccessor.EndedThrough = 1 }},
		{"opt-out", "bad_request", func(r *Request) { r.SuccessionProof = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, proof := r, *r.WakeSuccessor
			request.WakeSuccessor = &proof
			tc.change(&request)
			expectError(t, s, "bind", request, tc.code)
		})
	}
}

func TestDirectSuccessorWakeRefusesDamagedHubEvidence(t *testing.T) {
	for name, damage := range map[string]func(*testing.T, *Store, Request, Request){
		"ended ancestor": func(t *testing.T, s *Store, prev, _ Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET state='ended' WHERE id=?", prev.PriorExecutionID)
		},
		"missing ancestor": func(t *testing.T, s *Store, prev, _ Request) {
			wakeEvidenceSQL(t, s, "DELETE FROM Execution WHERE id=?", prev.PriorExecutionID)
		},
		"ancestor with no hook": func(t *testing.T, s *Store, prev, _ Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET hook_seen_ms=0 WHERE id=?", prev.PriorExecutionID)
		},
		"wrong checkout": func(t *testing.T, s *Store, prev, _ Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET worktree='/different' WHERE id=?", prev.PriorExecutionID)
		},
		"wrong ancestor process": func(t *testing.T, s *Store, prev, _ Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET client_pid_start_ms=201 WHERE id=?", prev.PriorExecutionID)
		},
		"wrong mailbox": func(t *testing.T, s *Store, prev, _ Request) {
			_, other := session(t, s, 9)
			wakeEvidenceSQL(t, s, "UPDATE Execution SET agent_id=? WHERE id=?", other["agent"].(map[string]any)["id"], prev.PriorExecutionID)
		},
		"retired mailbox": func(t *testing.T, s *Store, _, r Request) {
			wakeEvidenceSQL(t, s, "UPDATE Agent SET retired_ms=1 WHERE id=(SELECT agent_id FROM Execution WHERE id=?)", r.Execution)
		},
		"ordinary registration": func(t *testing.T, s *Store, _, r Request) {
			wakeEvidenceSQL(t, s, "UPDATE Execution SET creation_source='mcp',creation_proof='absent' WHERE id=?", r.Execution)
		},
		"newer recorded end": func(t *testing.T, s *Store, _, r Request) {
			wakeEvidenceSQL(t, s, `INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session)
 SELECT 'ex_ended',agent_id,repository_id,host_id,client,session_id,3,worktree,branch,boot_epoch,0,'ended',client_pid,client_pid_start_ms,single_session FROM Execution WHERE id=?`, r.Execution)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			prev, r := directWakeFixture(t, s, clock)
			damage(t, s, prev, r)
			expectError(t, s, "bind", r, "lost")
		})
	}
}

func wakeEvidenceSQL(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMemberWakeProofRequiresWriteAccessToTheExactMailbox(t *testing.T) {
	h := newMemberHub(t)
	reg := projectCheckout(memberHost, "beta")
	reg.Client = "codex"
	succeed, _ := successionFixture(t, h.s, h.clock, reg)
	child := call(t, h.s, "succeed", succeed)
	req := Request{Host: reg.Host, Client: reg.Client, SessionID: reg.SessionID, Execution: child["execution_id"].(string), SuccessionProof: true,
		WakeSuccessor: &hubclient.WakeProof{Generation: 2, PriorExecutionID: succeed.PriorExecutionID, PID: reg.ClientPID, StartMS: reg.ClientPIDStartMS}}
	h.refuses(t, "bind", req)
	h.grant(t, "beta", "rw")
	if got := machineTestCall(t, h.s, h.home, "bind", req); got["match"] != "wake_successor" {
		t.Fatalf("member with write access could not check the wake proof: %+v", got)
	}
}
