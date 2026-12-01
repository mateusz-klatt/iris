package store

import (
	"errors"
	"testing"
	"time"
)

// A different session uses the idle mailbox after the predecessor is lost. Its end starts
// mailbox retention, while the predecessor's outgoing message preserves its proof row.
func retiredSuccessionFixture(t *testing.T, s *Store, clock *fakeClock, client string) (Request, Request, map[string]any, int64) {
	t.Helper()
	reg := Request{Client: client, Host: "host", SessionID: "old", Cwd: "/repo/w1", Worktree: "/repo/w1",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook", ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true}
	old := call(t, s, "sessions", reg)
	oldExecution := Request{ExecutionID: old["execution_id"].(string), Generation: 1}
	other := reg
	other.SessionID, other.ClientPID = "idle", 43
	call(t, s, "sessions", other) // Slot 2 will stay available for ordinary mailbox reuse.
	_, recipient := session(t, s, 2)
	mail := oldExecution
	mail.Key, mail.Body = "outgoing", "preserve the predecessor"
	mail.To = []string{recipient["agent"].(map[string]any)["name"].(string)}
	call(t, s, "messages", mail)
	clock.advance(16 * time.Minute)
	call(t, s, "expire", Request{})
	other.SessionID, other.ClientPID = "finished", 44
	terminal := call(t, s, "sessions", other)
	if terminal["agent"].(map[string]any)["id"] != old["agent"].(map[string]any)["id"] {
		t.Fatalf("the terminal session did not use the historical mailbox: %+v", terminal)
	}
	call(t, s, "end", Request{ExecutionID: terminal["execution_id"].(string), Generation: 1})
	ended := clock.Now().UnixMilli()
	clock.advance(31 * 24 * time.Hour)
	if removed := sweep(t, s); removed["agents"] != 1 {
		t.Fatalf("the historical mailbox did not retire: %+v", removed)
	}
	proof := Request{Client: reg.Client, Host: reg.Host, SessionID: reg.SessionID, Source: "shim",
		PriorGeneration: 1, PriorExecutionID: oldExecution.ExecutionID, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS}
	return reg, proof, old, ended
}

func checkReplacementMailbox(t *testing.T, s *Store, old, replacement map[string]any, end int64, slot int) {
	t.Helper()
	oldAgent, newAgent := old["agent"].(map[string]any), replacement["agent"].(map[string]any)
	if newAgent["id"] == oldAgent["id"] || newAgent["name"] == oldAgent["name"] || replacement["repository_id"] != old["repository_id"] ||
		replacement["generation"] != int64(2) || replacement["unread"] != 0 {
		t.Fatalf("replacement did not isolate the mailbox and preserve generation: old=%+v new=%+v", old, replacement)
	}
	if rowCount(t, s, `SELECT COUNT(*) FROM Agent WHERE id=? AND name=? AND repository_id=? AND slot=1
 AND retired_ms IS NOT NULL AND latest_terminal_state='ended' AND latest_terminal_ms=?`, oldAgent["id"], oldAgent["name"], old["repository_id"], end) != 1 {
		t.Fatal("replacement changed the tombstone's identity or terminal record")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND slot=? AND retired_ms IS NULL AND latest_terminal_ms IS NULL", newAgent["id"], slot) != 1 {
		t.Fatalf("replacement did not get free slot %d", slot)
	}
	for _, peer := range replacement["peers"].([]map[string]any) {
		if peer["id"] == oldAgent["id"] {
			t.Fatalf("retired mailbox remains a peer: %+v", peer)
		}
	}
	expectError(t, s, "inbox", Request{ExecutionID: old["execution_id"].(string), Generation: 1}, "lost")
}

func TestRegistrationReplacesRetiredMailboxInItsFreeSlot(t *testing.T) {
	s, clock, _ := testStore(t)
	reg, _, old, ended := retiredSuccessionFixture(t, s, clock, "codex")
	stale := reg
	stale.Source = "mcp"
	_, err := s.Call(t.Context(), "sessions", stale)
	assertRegistrationLost(t, err, 1)
	reg.RetryGeneration, reg.EndedThrough = 1, 1
	newSession := call(t, s, "sessions", reg)
	checkReplacementMailbox(t, s, old, newSession, ended, 1)
	if again := call(t, s, "sessions", reg); again["execution_id"] != newSession["execution_id"] {
		t.Fatalf("registration replay allocated a second replacement: %+v", again)
	}
}

func TestRetiredMailboxKeepsProcessAdmissionHistory(t *testing.T) {
	s, clock, file := testStore(t)
	reg, proof, old, ended := retiredSuccessionFixture(t, s, clock, "cursor")
	process := Request{Client: reg.Client, Host: reg.Host, ClientPID: reg.ClientPID,
		ClientPIDStartMS: reg.ClientPIDStartMS, SuccessionProof: true}
	handle := process
	handle.Execution = proof.PriorExecutionID
	fallback := reg
	fallback.SessionID, fallback.Source, fallback.SingleSession = "mcp-42-100", "mcp", false
	fallback.SuccessionProof = true
	before := databaseState(t, s)
	out, err := s.Call(t.Context(), "sessions", fallback)
	assertRegistrationLost(t, err, 0) // The synthetic session has process history but no generation of its own.
	expectError(t, s, "bind", handle, "lost")
	expectError(t, s, "bind", process, "unbound")
	if out != nil || databaseState(t, s) != before {
		t.Fatalf("refused process fallback or bind changed the database or returned authority: %+v", out)
	}

	replacement := call(t, s, "sessions", reg)
	checkReplacementMailbox(t, s, old, replacement, ended, 1)
	identity := Request{ExecutionID: replacement["execution_id"].(string), Generation: 2}
	s = restart(t, s, file, clock)
	heartbeat := identity
	heartbeat.Source, heartbeat.SuccessionProof, heartbeat.ProcessBound = "shim", true, true
	assertProcessBoundDecision(t, s, "heartbeat", heartbeat, identity, false)
	reg.Source, reg.Generation, reg.SuccessionProof, reg.ProcessBound = "shim", 2, true, true
	assertProcessBoundDecision(t, s, "sessions", reg, identity, true)
	expectError(t, s, "bind", handle, "lost")
	bound := call(t, s, "bind", process)
	if bound["execution_id"] != identity.ExecutionID || bound["generation"] != identity.Generation ||
		bound["agent"].(map[string]any)["id"] != replacement["agent"].(map[string]any)["id"] {
		t.Fatalf("process lookup did not bind the replacement: %+v", bound)
	}
}

func TestSuccessionCreatesAndReplaysRetiredPredecessorReplacement(t *testing.T) {
	s, clock, _ := testStore(t)
	reg, proof, old, ended := retiredSuccessionFixture(t, s, clock, "codex")
	newSlotOne := reg
	newSlotOne.SessionID, newSlotOne.ClientPID = "new", 45
	call(t, s, "sessions", newSlotOne)
	// Slot 1 is occupied by a live Agent and slot 2 by an idle Agent. The replacement
	// requires an insert, and a storage error must leave the old proof retryable.
	fault := `CREATE TRIGGER fail_replacement BEFORE INSERT ON Agent BEGIN SELECT RAISE(ABORT,'could not insert replacement'); END`
	if _, err := s.db.Exec(fault); err != nil {
		t.Fatal(err)
	}
	before := databaseState(t, s)
	if out, err := s.Call(t.Context(), "succeed", proof); err == nil || out != nil {
		t.Fatalf("failed creation returned authority: %+v, %v", out, err)
	}
	if databaseState(t, s) != before {
		t.Fatal("failed replacement partially committed")
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_replacement"); err != nil {
		t.Fatal(err)
	}
	child := call(t, s, "succeed", proof)
	checkReplacementMailbox(t, s, old, child, ended, 3)
	if child["creation_proof"] != "shim_succession" || len(child["claims"].([]map[string]any)) != 0 ||
		rowCount(t, s, `SELECT COUNT(*) FROM Execution WHERE id=? AND hook_seen_ms=0 AND prior_execution_id=?`, child["execution_id"], proof.PriorExecutionID) != 1 {
		t.Fatalf("replacement did not preserve exact proof with zero claims and hook visibility: %+v", child)
	}
	clock.advance(time.Second)
	before = databaseState(t, s)
	replayed := call(t, s, "succeed", proof)
	if replayed["execution_id"] != child["execution_id"] || replayed["agent"].(map[string]any)["id"] != child["agent"].(map[string]any)["id"] ||
		replayed["lease_ms"] != int64(59000) || databaseState(t, s) != before {
		t.Fatalf("replay did not return the same live replacement without mutation: %+v", replayed)
	}
	// The hookless replacement child enforces succession_proof on bind/heartbeat and keeps
	// its fresh mailbox when a hook later attaches to the live generation.
	childID := child["execution_id"].(string)
	childAgentID := child["agent"].(map[string]any)["id"].(string)
	expectError(t, s, "bind", Request{Client: reg.Client, Host: reg.Host, Execution: childID}, "lost")
	expectError(t, s, "heartbeat", Request{ExecutionID: childID, Generation: 2, Source: "shim"}, "lost")
	for _, bindReq := range []Request{
		{Client: reg.Client, Host: reg.Host, Execution: childID, SuccessionProof: true},
		{Client: reg.Client, Host: reg.Host, SessionID: reg.SessionID, SuccessionProof: true},
		{Client: reg.Client, Host: reg.Host, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS, SuccessionProof: true},
	} {
		bound := call(t, s, "bind", bindReq)
		if bound["execution_id"] != childID || bound["agent"].(map[string]any)["id"] != childAgentID || bound["hook_seen"] != false || bound["creation_proof"] != "shim_succession" {
			t.Fatalf("opted bind did not resolve hookless replacement: %+v", bound)
		}
	}
	renewed := call(t, s, "heartbeat", Request{ExecutionID: childID, Generation: 2, Source: "shim", SuccessionProof: true})
	if renewed["execution_id"] != childID || renewed["agent"].(map[string]any)["id"] != childAgentID {
		t.Fatalf("opted shim heartbeat did not renew replacement: %+v", renewed)
	}
	reg.SuccessionProof = true
	hookAttached := call(t, s, "sessions", reg)
	if hookAttached["execution_id"] != childID || hookAttached["agent"].(map[string]any)["id"] != childAgentID || hookAttached["generation"] != int64(2) || hookAttached["hook_seen"] != true {
		t.Fatalf("hook attach did not keep the replacement mailbox: %+v", hookAttached)
	}
}

func TestRetiredMailboxProcessScopedChoiceAAndSupersession(t *testing.T) {
	t.Run("single-session routes refuse synthetic and distinct non-hook registrations", func(t *testing.T) {
		s, clock, _ := testStore(t)
		reg, _, _, _ := retiredSuccessionFixture(t, s, clock, "cursor")
		before := databaseState(t, s)
		for _, sid := range []string{"mcp-42-100", "distinct-non-hook"} {
			for _, source := range []string{"mcp", "shim", "watch", ""} {
				for _, spec := range []struct {
					op  string
					req Request
				}{
					{"sessions", Request{Client: reg.Client, Host: reg.Host, SessionID: sid, Cwd: reg.Cwd, Worktree: reg.Worktree, Source: source, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS, SingleSession: true}},
					{"sessions_outside", Request{Client: reg.Client, Host: reg.Host, SessionID: sid, Cwd: reg.Cwd, Source: source, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS, SingleSession: true}},
					{"reconcile", full(Request{Client: reg.Client, Host: reg.Host, SessionID: sid, Cwd: reg.Cwd, Worktree: reg.Worktree, Source: source, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS, SingleSession: true}, "before", map[string]string{})},
					{"reconcile_scoped", reduced(Request{Client: reg.Client, Host: reg.Host, SessionID: sid, Cwd: reg.Cwd, Worktree: reg.Worktree, Source: source, ClientPID: reg.ClientPID, ClientPIDStartMS: reg.ClientPIDStartMS, SingleSession: true}, "before", map[string]string{}, "sub")},
				} {
					out, err := s.Call(t.Context(), spec.op, spec.req)
					if out != nil {
						t.Fatalf("%s(%s,%q) bypassed Choice A against retired history: %+v", spec.op, sid, source, out)
					}
					assertRegistrationLost(t, err, 0)
				}
			}
		}
		if databaseState(t, s) != before {
			t.Fatal("refused process-scoped registrations against retired history mutated DB")
		}
	})

	t.Run("claude non-single refuses synthetic fallback but allows distinct native alias", func(t *testing.T) {
		s, clock, _ := testStore(t)
		reg := Request{Client: "claude", Host: "host", SessionID: "claude-orig", Cwd: "/repo/w1", Worktree: "/repo/w1",
			RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook", ClientPID: 77, ClientPIDStartMS: 7700}
		old := call(t, s, "sessions", reg)
		_, peer := session(t, s, 2)
		mail := Request{ExecutionID: old["execution_id"].(string), Generation: 1, Key: "claude-mail", Body: "retain", To: []string{agentName(peer)}}
		call(t, s, "messages", mail)
		call(t, s, "end", Request{ExecutionID: old["execution_id"].(string), Generation: 1})
		clock.advance(31 * 24 * time.Hour)
		if removed := sweep(t, s); removed["agents"] != 1 {
			t.Fatalf("claude mailbox did not retire: %+v", removed)
		}
		before := databaseState(t, s)
		synth := reg
		synth.SessionID, synth.Source = "mcp-77-7700", "mcp"
		if out, err := s.Call(t.Context(), "sessions", synth); out != nil {
			t.Fatalf("claude synthetic fallback bypassed retired process history: %+v", out)
		} else {
			assertRegistrationLost(t, err, 0)
		}
		if databaseState(t, s) != before {
			t.Fatal("refused claude synthetic fallback mutated DB")
		}
		alias := reg
		alias.SessionID, alias.Source = "claude-continue-alias", "mcp"
		fresh := call(t, s, "sessions", alias)
		if fresh["agent"].(map[string]any)["id"] == old["agent"].(map[string]any)["id"] || fresh["generation"] != int64(1) {
			t.Fatalf("claude distinct native alias revived tombstone or misnumbered generation: %+v", fresh)
		}
	})

	t.Run("newer retired hook session on same process still supersedes older predecessor", func(t *testing.T) {
		s, clock, _ := testStore(t)
		reg, proof, _, _ := retiredSuccessionFixture(t, s, clock, "cursor")
		_, peer := session(t, s, 3)
		newer := reg
		newer.SessionID = "newer-on-same-pid"
		sup := call(t, s, "sessions", newer)
		call(t, s, "messages", Request{ExecutionID: sup["execution_id"].(string), Generation: 1, Key: "sup-mail", Body: "retain superseder", To: []string{agentName(peer)}})
		call(t, s, "end", Request{ExecutionID: sup["execution_id"].(string), Generation: 1})
		clock.advance(31 * 24 * time.Hour)
		if removed := sweep(t, s); removed["agents"] != 1 {
			t.Fatalf("superseding mailbox did not retire: %+v", removed)
		}
		_, err := s.Call(t.Context(), "succeed", proof)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "lost" || refusal.Message != "a newer hook session superseded this client process session" {
			t.Fatalf("expected supersession refusal against retired superseder, got %v", err)
		}
	})
}

func TestSuccessionRefusesHookWinnerInAnotherMailboxOfRetiredPredecessor(t *testing.T) {
	s, clock, _ := testStore(t)
	reg, proof, old, ended := retiredSuccessionFixture(t, s, clock, "codex")
	newSlotOne := reg
	newSlotOne.SessionID, newSlotOne.ClientPID = "new", 45
	call(t, s, "sessions", newSlotOne)
	child := call(t, s, "sessions", reg)
	checkReplacementMailbox(t, s, old, child, ended, 3)
	refuseSuccession(t, s, proof, 2)
	_, err := s.Call(t.Context(), "succeed", proof)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Message != "child Execution changed mailbox or repository" {
		t.Fatalf("the mismatch was not refused at the mailbox check: %v", err)
	}
}
