package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// A stream sleeps until its mark changes. So for every change, the mark has to change exactly when the
// stream's next read of events has another result: an event, a reset, or a refusal.
func TestStreamMarkChangesWithTheNextRead(t *testing.T) {
	const host = "h_0123456789abcdef"
	type fixture struct {
		s             *Store
		clock         *fakeClock
		reader, other Request
		mailbox       string // the reader's
		member        ConsoleAccount
		repo          string
	}
	access := func(t *testing.T, f fixture, role string, disabled bool, grants ...ConsoleGrant) {
		t.Helper()
		if _, err := f.s.ReplaceConsoleAccess(t.Context(), f.member.ID, f.member.EditRevision, role, disabled, grants); err != nil {
			t.Fatal(err)
		}
	}
	mail := func(t *testing.T, f fixture, key, to string) {
		t.Helper()
		r := f.other
		r.Key, r.To, r.Body = key, []string{to}, "text"
		call(t, f.s, "messages", r)
	}
	prune := func(t *testing.T, f fixture) {
		t.Helper()
		if err := f.s.PruneEvents(t.Context(), 1<<40); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*testing.T, fixture)
		wakes  bool
	}{
		{"nothing", func(*testing.T, fixture) {}, false},
		{"its own heartbeat", func(t *testing.T, f fixture) {
			f.reader.Source = "watch"
			call(t, f.s, "heartbeat", f.reader)
		}, false},
		{"its own claim", func(t *testing.T, f fixture) {
			call(t, f.s, "claim", claimRequest(f.reader, "own", "own.go", "exact"))
		}, false},
		{"the heartbeat of another session", func(t *testing.T, f fixture) {
			f.other.Source = "watch"
			call(t, f.s, "heartbeat", f.other)
		}, false},
		{"a claim of another session", func(t *testing.T, f fixture) {
			call(t, f.s, "claim", claimRequest(f.other, "other", "other.go", "exact"))
		}, false},
		{"mail to somebody else", func(t *testing.T, f fixture) {
			_, third := session(t, f.s, 3)
			mail(t, f, "third", third["agent"].(map[string]any)["name"].(string))
		}, false},
		{"mail to it", func(t *testing.T, f fixture) { mail(t, f, "new", f.mailbox) }, true},
		{"a path that it waits for", func(t *testing.T, f fixture) {
			held := call(t, f.s, "claim", claimRequest(f.other, "held", "wanted.go", "exact"))
			expectError(t, f.s, "claim", claimRequest(f.reader, "wanted", "wanted.go", "exact"), "conflict")
			release := f.other
			release.Fence = number(held["fence"])
			call(t, f.s, "release", release)
		}, true},
		{"an event that it has read is deleted", prune, false},
		{"an event is deleted before it reads it", func(t *testing.T, f fixture) {
			mail(t, f, "new", f.mailbox)
			prune(t, f)
		}, true},
		{"the end of its session", func(t *testing.T, f fixture) { call(t, f.s, "end", f.reader) }, true},
		{"the end of its lease", func(_ *testing.T, f fixture) { f.clock.advance(24 * time.Hour) }, true},
		{"a new generation of its session", func(t *testing.T, f fixture) {
			if _, err := f.s.db.Exec("UPDATE Execution SET generation=generation+1 WHERE id=?", f.reader.ExecutionID); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"its session is forgotten", func(t *testing.T, f fixture) {
			call(t, f.s, "end", f.reader)
			call(t, f.s, "forget", Request{Agent: f.mailbox})
		}, true},
		{"its session gets another mailbox", func(t *testing.T, f fixture) {
			if _, err := f.s.db.Exec(`UPDATE Agent SET event_seq=(SELECT MAX(event_seq) FROM Agent);
 UPDATE Execution SET agent_id=(SELECT agent_id FROM Execution WHERE id=?) WHERE id=?`, f.other.ExecutionID, f.reader.ExecutionID); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"its project is merged into another one", func(t *testing.T, f fixture) {
			access(t, f, "operator", false) // a merge asks for the members' grants to be removed first
			into := call(t, f.s, "sessions", Request{Client: "codex", Host: "host", SessionID: "elsewhere", Cwd: "/src/other", Worktree: "/src/other",
				RemoteURL: "https://example.com/team/other.git", RootCommit: "other"})
			call(t, f.s, "merge", mergeRequest(f.repo, into["repository_id"].(string), false))
		}, false},
		{"its token is revoked", func(t *testing.T, f fixture) {
			if _, err := f.s.RevokeToken(t.Context(), "laptop"); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"the token's owner is disabled", func(t *testing.T, f fixture) {
			access(t, f, "member", true, ConsoleGrant{RepositoryID: f.repo, Mode: "rw"})
		}, true},
		{"the token's owner may only read", func(t *testing.T, f fixture) {
			access(t, f, "member", false, ConsoleGrant{RepositoryID: f.repo, Mode: "ro"})
		}, true},
		{"the token's owner becomes an operator", func(t *testing.T, f fixture) { access(t, f, "operator", false) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			other, registered := session(t, s, 1)
			f := fixture{s: s, clock: clock, other: other, repo: registered["repository_id"].(string), member: newSessionAccount(t, s, "reader", "member")}
			var err error
			if f.member, err = s.ReplaceConsoleAccess(t.Context(), f.member.ID, f.member.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: f.repo, Mode: "rw"}}); err != nil {
				t.Fatal(err)
			}
			principal := machineTestPrincipal(t, s, "laptop", host)
			if _, err = s.db.Exec("UPDATE HostToken SET owner_account_id=?,label='Laptop' WHERE name='laptop'", f.member.ID); err != nil {
				t.Fatal(err)
			}
			own := machineTestCall(t, s, principal, "sessions", Request{Client: "codex", Host: host, SessionID: "reader", Cwd: "/src/team", Worktree: "/src/team",
				RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"})
			f.reader, f.mailbox = sessionIn(own), own["agent"].(map[string]any)["name"].(string)
			mail(t, f, "earlier", f.mailbox)

			position := number(machineTestCall(t, s, principal, "events", f.reader)["high_water"])
			mark := func() string {
				t.Helper()
				marks, err := s.StreamMarks(t.Context(), []StreamRead{
					{Principal{Kind: OwnerPrincipal}, f.other.ExecutionID, f.other.Generation},
					{principal, f.reader.ExecutionID, f.reader.Generation},
				})
				if err != nil {
					t.Fatal(err)
				}
				return marks[1]
			}
			read := func() (result string, refused bool) {
				r := f.reader
				r.After = position
				out, err := s.CallAuthorized(t.Context(), principal, "events", r)
				if err != nil {
					return err.Error(), true
				}
				return fmt.Sprint(out["stream"], out["reset"], out["events"]), false
			}
			markBefore := mark()
			readBefore, _ := read()
			tc.change(t, f)
			markAfter := mark()
			readAfter, refused := read()
			if got := readBefore != readAfter; got != tc.wakes {
				t.Errorf("the next read gives %q after %q, want a difference: %v", readAfter, readBefore, tc.wakes)
			}
			if got := markBefore != markAfter; got != tc.wakes {
				t.Errorf("the mark is %q after %q, want a difference: %v", markAfter, markBefore, tc.wakes)
			}
			if empty := markAfter == ""; empty != refused {
				t.Errorf("the mark is %q, and the next read gives %q", markAfter, readAfter)
			}
		})
	}
}

// One look covers streams with different tokens. The host that limits one token must not limit the next.
func TestStreamMarksKeepTokensApart(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)
	owner := StreamRead{Principal{Kind: OwnerPrincipal}, a.ExecutionID, a.Generation}
	otherHost := StreamRead{machineTestPrincipal(t, s, "laptop", "laptop"), a.ExecutionID, a.Generation}
	alone, err := s.StreamMarks(t.Context(), []StreamRead{owner})
	if err != nil {
		t.Fatal(err)
	}
	both, err := s.StreamMarks(t.Context(), []StreamRead{otherHost, owner})
	if err != nil || both[0] != "" || both[1] != alone[0] {
		t.Errorf("a token of another host and the owner's give %q, %v, want a refusal and %q", both, err, alone[0])
	}
}

// The hub wakes every stream when it gets an error, so no failure may look like an unchanged mark.
func TestStreamMarksReportEachStorageFailure(t *testing.T) {
	s, _, file := testStore(t)
	a, _ := session(t, s, 1)
	reads := []StreamRead{{machineTestPrincipal(t, s, "laptop", "host"), a.ExecutionID, a.Generation}}
	fault := installFaultDriver(t, s, file)
	attempt := func(at int) (int, error) {
		fault.mu.Lock()
		fault.at, fault.count = at, 0
		fault.mu.Unlock()
		_, err := s.StreamMarks(t.Context(), reads)
		fault.mu.Lock()
		defer fault.mu.Unlock()
		return fault.count, err
	}
	steps, err := attempt(0)
	if err != nil || steps < 6 {
		t.Fatalf("%d steps, %v", steps, err)
	}
	for at := 1; at <= steps; at++ {
		if _, err := attempt(at); !errors.Is(err, errStorageFault) {
			t.Errorf("failure at step %d of %d gave %v", at, steps, err)
		}
	}
}
