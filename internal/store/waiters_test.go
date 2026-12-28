package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// woken counts the release wakes addressed to one session.
func woken(t *testing.T, s *Store, r Request) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Event WHERE kind='claim_available' AND execution_id=?", r.ExecutionID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waiting(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Waiter").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func touchAt(r Request, call string, paths ...string) Request {
	r.ToolCallID = call
	r.Paths = paths
	return r
}

func releaseAll(r Request) Request {
	r.All = true
	return r
}

// However a claim ends, no agent gets an event unless it waited for the path. One for each of them was
// most of the hub's work in a repository with hundreds of mailboxes (#974). The console sees the claims
// themselves, so it hears of every end at once.
func TestAClaimEndsWithoutAnEventForAnyAgent(t *testing.T) {
	for name, end := range map[string]func(*Store, *fakeClock, Request, int64) error{
		"its session releases it": func(s *Store, _ *fakeClock, holder Request, _ int64) error {
			_, err := s.Call(t.Context(), "release", releaseAll(holder))
			return err
		},
		"a person revokes it": func(s *Store, _ *fakeClock, _ Request, fence int64) error {
			_, err := s.Call(t.Context(), "ui_revoke", Request{Fence: fence})
			return err
		},
		"it expires": func(s *Store, clock *fakeClock, _ Request, _ int64) error {
			clock.advance(2 * time.Second)
			_, err := s.Call(t.Context(), "expire", Request{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			holder, joined := session(t, s, 1)
			session(t, s, 2)
			reader := createTestConsoleAccount(t, s, "Reader", "member")
			giveReadGrant(t, s, reader, joined["repository_id"].(string), "ro")
			held := holder
			held.Key, held.Path, held.Kind, held.TTLS = "held", "a.go", "exact", 1
			fence := call(t, s, "claim", held)["fence"].(int64)

			numbers := func() [2]int {
				return [2]int{rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE agent_id IS NOT NULL"), rowCount(t, s, "SELECT SUM(event_seq) FROM Agent")}
			}
			before, revision, changes := numbers(), consoleRevision(t, s, reader), s.Changes()
			if err := end(s, clock, holder, fence); err != nil {
				t.Fatal(err)
			}
			if live := rowCount(t, s, "SELECT COUNT(*) FROM Claim WHERE revoked_ms IS NULL"); live != 0 {
				t.Fatal("the claim still holds the path")
			}
			if after := numbers(); after != before {
				t.Fatalf("agents got an event for a claim that nobody waited for: %v, before %v", after, before)
			}
			if consoleRevision(t, s, reader) <= revision {
				t.Fatal("the console still shows the claim")
			}
			select {
			case <-changes:
			default:
				t.Fatal("no open stream was told that something changed")
			}
		})
	}
}

// An older hub wrote each release to every agent, and those rows stay for a week after the upgrade. A
// client that was away reads them in their place, before its mail, and needs no reset.
func TestAReleaseThatAnOlderHubWroteIsReadInItsPlace(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 1)
	behind, joined := session(t, s, 2)
	behind.After = call(t, s, "events", behind)["high_water"].(int64)
	for range 3 {
		execAll(t, s, "UPDATE Agent SET event_seq=event_seq+1",
			"INSERT INTO Event(kind,agent_id,object_id,created_ms,agent_seq) SELECT 'claim_released',id,'1',0,event_seq FROM Agent")
	}
	call(t, s, "messages", sendTo(sender, "after", "x", agentName(joined)))

	out := call(t, s, "events", behind)
	var got []string
	for i, event := range out["events"].([]map[string]any) {
		if event["cursor"] != behind.After+int64(i)+1 {
			t.Fatalf("event %d has the number %v, the client stood at %d", i, event["cursor"], behind.After)
		}
		got = append(got, event["kind"].(string))
	}
	if want := []string{"claim_released", "claim_released", "claim_released", "inbox_changed"}; !slices.Equal(got, want) || out["reset"] != nil || out["high_water"] != behind.After+4 {
		t.Fatalf("the client read %v, reset %v, high water %v after %d", got, out["reset"], out["high_water"], behind.After)
	}
}

func TestARefusedSessionIsWokenOnceWhenThePathIsFree(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	bystander, _ := session(t, s, 3)
	call(t, s, "touch", touchAt(holder, "h1", "a.go"))
	call(t, s, "touch", touchAt(holder, "h2", "b.go"))
	if out := call(t, s, "touch", touchAt(waiter, "w1", "a.go")); out["action"] != "deny" {
		t.Fatal(out)
	}
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, waiter) != 1 || woken(t, s, bystander) != 0 || waiting(t, s) != 0 {
		t.Fatalf("waiter %d bystander %d left %d", woken(t, s, waiter), woken(t, s, bystander), waiting(t, s))
	}
	// Cleared once notified: a later release of the same path does not wake it again.
	call(t, s, "touch", touchAt(holder, "h3", "a.go"))
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, waiter) != 1 {
		t.Fatal("woken twice")
	}
}

func TestAWaiterStillBlockedByAnotherHolderKeepsWaiting(t *testing.T) {
	s, _, _ := testStore(t)
	first, _ := session(t, s, 1)
	second, _ := session(t, s, 2)
	waiter, _ := session(t, s, 3)
	// Two holders inside the prefix the waiter was refused.
	call(t, s, "touch", touchAt(first, "f1", "src/a.go"))
	call(t, s, "touch", touchAt(second, "s1", "src/b.go"))
	expectError(t, s, "claim", claimRequest(waiter, "w", "src", "prefix"), "conflict")
	call(t, s, "release", releaseAll(first))
	if woken(t, s, waiter) != 0 {
		t.Fatal("woken while another session still held the path")
	}
	call(t, s, "release", releaseAll(second))
	if woken(t, s, waiter) != 1 {
		t.Fatal("not woken when the last holder released")
	}
}

func TestAPrefixOverlapWakesTheWaiter(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	// The holder's prefix covers the file the waiter was refused.
	call(t, s, "claim", claimRequest(holder, "p", "src", "prefix"))
	call(t, s, "touch", touchAt(waiter, "w1", "src/deep/a.go"))
	// And the waiter's refused prefix covers a file another session holds.
	other, _ := session(t, s, 3)
	call(t, s, "touch", touchAt(other, "o1", "lib/x.go"))
	_, err := s.Call(context.Background(), "claim", claimRequest(waiter, "lib", "lib", "prefix"))
	var refused *Error
	if !errors.As(err, &refused) || refused.Code != "conflict" {
		t.Fatalf("a claim over a held path was not refused: %v", err)
	}
	if waiting(t, s) != 2 {
		t.Fatalf("the refused claim kept no waiter: %d", waiting(t, s))
	}
	call(t, s, "release", releaseAll(holder))
	call(t, s, "release", releaseAll(other))
	if woken(t, s, waiter) != 2 {
		t.Fatalf("prefix overlaps woke %d times, want 2", woken(t, s, waiter))
	}
}

func TestAnExpiredWaiterIsNotWoken(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	// An explicit claim with no expiry bounds the wait at an hour.
	call(t, s, "claim", claimRequest(holder, "p", "a.go", "exact"))
	call(t, s, "touch", touchAt(waiter, "w1", "a.go"))
	// Both sessions stay alive past the hour; only the wait runs out.
	for elapsed := time.Duration(0); elapsed <= waitLimit; elapsed += 30 * time.Second {
		clock.advance(30 * time.Second)
		call(t, s, "heartbeat", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Source: "shim"})
		call(t, s, "heartbeat", Request{ExecutionID: waiter.ExecutionID, Generation: waiter.Generation, Source: "shim"})
	}
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, waiter) != 0 || waiting(t, s) != 0 {
		t.Fatal("an expired wait woke the session")
	}
}

func TestAWaitOutlastsTheBlockingClaimAndEndsOnTakingThePath(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	// An auto claim lasts ten minutes. The wait must outlast it to hear about its expiry.
	call(t, s, "touch", touchAt(holder, "h1", "a.go"))
	call(t, s, "touch", touchAt(waiter, "w1", "a.go"))
	var until int64
	if err := s.db.QueryRow("SELECT expires_ms FROM Waiter").Scan(&until); err != nil || until != clock.Now().Add(waitLimit).UnixMilli() {
		t.Fatal(until, err)
	}
	// Taking the path some other way clears the wait without a wake.
	call(t, s, "release", releaseAll(holder))
	call(t, s, "touch", touchAt(holder, "h2", "b.go"))
	call(t, s, "touch", touchAt(waiter, "w2", "b.go"))
	call(t, s, "release", releaseAll(holder))
	n := woken(t, s, waiter)
	call(t, s, "touch", touchAt(holder, "h3", "c.go"))
	call(t, s, "touch", touchAt(waiter, "w3", "c.go"))
	call(t, s, "touch", touchAt(waiter, "w4", "d.go"))
	if waiting(t, s) != 1 {
		t.Fatal(waiting(t, s))
	}
	call(t, s, "release", releaseAll(holder))
	call(t, s, "claim", claimRequest(waiter, "c", "c.go", "exact"))
	if woken(t, s, waiter) != n+1 || waiting(t, s) != 0 {
		t.Fatalf("woken %d, want %d; left %d", woken(t, s, waiter), n+1, waiting(t, s))
	}
}

func TestOperatorRevokeAndExpiryWakeTheWaiter(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	claim := call(t, s, "claim", claimRequest(holder, "p", "a.go", "exact"))
	call(t, s, "touch", touchAt(waiter, "w1", "a.go"))
	call(t, s, "ui_revoke", Request{Fence: number(claim["fence"]), Key: "ui"})
	if woken(t, s, waiter) != 1 {
		t.Fatal("an operator revoke did not wake the waiter")
	}
	call(t, s, "touch", touchAt(holder, "h1", "b.go"))
	call(t, s, "touch", touchAt(waiter, "w2", "b.go"))
	clock.advance(11 * time.Minute)
	call(t, s, "heartbeat", Request{ExecutionID: waiter.ExecutionID, Generation: waiter.Generation, Source: "shim"})
	if woken(t, s, waiter) != 2 || waiting(t, s) != 0 {
		t.Fatalf("the blocking claim's expiry woke %d and left %d waiting", woken(t, s, waiter), waiting(t, s))
	}
}

func TestAnEndedWaiterAndAFamilyHolderDoNotWake(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	waiter, _ := session(t, s, 2)
	call(t, s, "claim", claimRequest(holder, "p", "a.go", "exact"))
	call(t, s, "touch", touchAt(waiter, "w1", "a.go"))
	call(t, s, "end", waiter)
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, waiter) != 0 {
		t.Fatal("an ended session was woken")
	}
	// A claim held by the waiter's own subagent does not keep the waiter blocked.
	parent := call(t, s, "sessions", Request{Client: "claude", Host: "host", SessionID: "parent", Cwd: "/repo/w9", Worktree: "/repo/w9", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"})
	child := call(t, s, "sessions", Request{Client: "claude", Host: "host", SessionID: "child", ParentSessionID: "parent", Cwd: "/repo/w9", Worktree: "/repo/w9", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"})
	p := Request{ExecutionID: parent["execution_id"].(string), Generation: parent["generation"].(int64)}
	c := Request{ExecutionID: child["execution_id"].(string), Generation: child["generation"].(int64)}
	call(t, s, "claim", claimRequest(holder, "q", "z.go", "exact"))
	call(t, s, "touch", touchAt(p, "p1", "z.go"))
	call(t, s, "claim", claimRequest(c, "c", "y.go", "exact"))
	// The parent waits on z.go only, and its child's y.go is no obstacle to anything.
	call(t, s, "claim", claimRequest(holder, "r", "y2.go", "exact"))
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, p) != 1 {
		t.Fatal("the parent was not woken")
	}
}
