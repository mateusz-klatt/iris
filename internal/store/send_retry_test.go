package store

import (
	"strings"
	"testing"
	"time"
)

// nextGeneration lets the lease of session n run out and registers the session again.
func nextGeneration(t *testing.T, s *Store, clock *fakeClock, r Request, n int) Request {
	t.Helper()
	call(t, s, "heartbeat", Request{ExecutionID: r.ExecutionID, Generation: r.Generation, Source: "shim"})
	clock.advance(61 * time.Second)
	next, _ := session(t, s, n)
	if next.ExecutionID == r.ExecutionID || next.Generation != r.Generation+1 {
		t.Fatalf("session %d came back as %+v after %+v", n, next, r)
	}
	return next
}

// A session can lose its lease between a send and its retry. The retry then names another
// Execution, and it is still the same send: its answer is the first message, and the recipient
// gets no second one. Other words under the key are still another request.
func TestASendRetriedByALaterGenerationIsNotSentAgain(t *testing.T) {
	s, clock, _ := testStore(t)
	a, _ := session(t, s, 1)
	_, to := session(t, s, 2)
	sent := call(t, s, "messages", sendTo(a, "key", "hello", agentName(to)))
	for range 2 {
		a = nextGeneration(t, s, clock, a, 1)
		retry := call(t, s, "messages", sendTo(a, "key", "hello", agentName(to)))
		if retry["message_id"] != sent["message_id"] {
			t.Fatalf("generation %d got %v for the message %v", a.Generation, retry, sent)
		}
		refusedWith(t, s, "messages", sendTo(a, "key", "goodbye", agentName(to)), "key_reused")
	}
	if n := rowCount(t, s, "SELECT COUNT(*) FROM Message"); n != 1 {
		t.Fatalf("the hub keeps %d messages of one send", n)
	}
}

// Sessions that follow each other in one checkout share its mailbox, and so its retry keys.
// The hub refuses a key that another session used, even for the same words. A key such as "1"
// is easily chosen twice, and the first message as an answer would hide that the second was
// never sent.
func TestASendUnderAnotherSessionsKeyStaysRefused(t *testing.T) {
	s, _, _ := testStore(t)
	a, first := session(t, s, 1)
	_, to := session(t, s, 2)
	call(t, s, "messages", sendTo(a, "1", "hello", agentName(to)))
	call(t, s, "end", a)
	second := call(t, s, "sessions", Request{Client: "codex", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "another", Source: "hook"})
	if agentName(second) != agentName(first) {
		t.Fatalf("the second session writes from %s, the first wrote from %s", agentName(second), agentName(first))
	}
	b := Request{ExecutionID: second["execution_id"].(string), Generation: second["generation"].(int64)}
	refusedWith(t, s, "messages", sendTo(b, "1", "hello", agentName(to)), "key_reused")
}

// Every send of an agent looks up who sent its key first. A hub with much mail must not make that
// slower.
func TestTheLookupOfAFirstSenderSeeksEachTable(t *testing.T) {
	s, _, _ := testStore(t)
	plan := consoleExplainLines(t, s.db, firstSenderSQL, []any{"agent", "key", "session"})
	if len(plan) != 3 || !strings.HasPrefix(plan[0], "SEARCH o ") || !strings.HasPrefix(plan[1], "SEARCH m ") || !strings.HasPrefix(plan[2], "SEARCH x ") {
		t.Errorf("the lookup reads:\n%s", strings.Join(plan, "\n"))
	}
}
