package store

import (
	"slices"
	"testing"
	"time"
)

// The checkouts a session's shell can stand in. placeA is where each test's session starts.
var (
	placeA         = Request{Cwd: "/work/a", Worktree: "/work/a", WorktreeID: "1:1", CommonDir: "/work/a/.git", RemoteURL: "https://example.com/team/a.git", RootCommit: "root-a", Branch: "main"}
	placeSubmodule = Request{Cwd: "/work/a/sub", Worktree: "/work/a/sub", WorktreeID: "1:2", CommonDir: "/work/a/.git/modules/sub", RemoteURL: "https://example.com/team/sub.git", RootCommit: "root-sub", Branch: "sub-main"}
	placeB         = Request{Cwd: "/work/b", Worktree: "/work/b", WorktreeID: "1:3", CommonDir: "/work/b/.git", RemoteURL: "https://example.com/team/b.git", RootCommit: "root-b", Branch: "b-main"}
	placeLinked    = Request{Cwd: "/work/a-linked", Worktree: "/work/a-linked", WorktreeID: "1:4", CommonDir: "/work/a/.git", RemoteURL: "https://example.com/team/a.git", RootCommit: "root-a", Branch: "topic"}
	placeOutside   = Request{Cwd: "/tmp"}
	placeOutsideA  = Request{Cwd: "/work/a"}
)

const placeStart = int64(5_000_000)

// hookAt is a Claude Code hook of one session and one client process, seen at a place.
func hookAt(place Request) Request {
	place.Client, place.Host, place.SessionID, place.Source = "claude", "host", "moving", "hook"
	place.ClientPID, place.ClientPIDStartMS = 500, placeStart
	return place
}

func placed(t *testing.T, s *Store, r Request) execution {
	t.Helper()
	op := "sessions"
	if outsideShape(r) {
		op = "sessions_outside"
	}
	return storedExecution(t, s, call(t, s, op, r)["execution_id"].(string))
}

func storedExecution(t *testing.T, s *Store, ex string) execution {
	t.Helper()
	e, err := scanExecution(s.db.QueryRow(executionSelect+"WHERE e.id=?", ex))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func lose(clock *fakeClock) { clock.advance(16 * time.Minute) }

// assertReturned says that next is a new Execution in the place of lost.
func assertReturned(t *testing.T, lost, next execution) {
	t.Helper()
	if next.ID == lost.ID || next.Generation <= lost.Generation {
		t.Fatalf("no new Execution: lost %+v, next %+v", lost, next)
	}
	if next.Repo != lost.Repo || next.Worktree != lost.Worktree || next.WorktreeKey != lost.WorktreeKey || next.Branch != lost.Branch || next.AgentID != lost.AgentID {
		t.Fatalf("the session lost its place:\nlost %+v\nnext %+v", lost, next)
	}
}

// assertMoved says that next stands in place, in another repository than lost.
func assertMoved(t *testing.T, lost, next execution, place Request) {
	t.Helper()
	if next.Repo == lost.Repo || next.Worktree != place.Worktree || next.Branch != place.Branch || next.AgentID == lost.AgentID {
		t.Fatalf("the session is not at %s:\nlost %+v\nnext %+v", place.Worktree, lost, next)
	}
}

func TestALostSessionReturnsToItsPlace(t *testing.T) {
	for name, place := range map[string]Request{
		"submodule": placeSubmodule, "another repository": placeB, "another worktree": placeLinked,
		"outside git": placeOutside, "outside git in the old folder": placeOutsideA,
	} {
		for _, loss := range []string{"lease", "recovery"} {
			t.Run(name+"/"+loss, func(t *testing.T) {
				s, clock, file := testStore(t)
				lost := placed(t, s, hookAt(placeA))
				if lost.WorktreeKey == "" {
					t.Fatal("the first Execution has no worktree key")
				}
				sender, _ := session(t, s, 1)
				sender.Key, sender.To, sender.Body = "waiting", []string{lost.Name}, "read me"
				call(t, s, "messages", sender)
				aliases := aliasesOf(t, s, lost.Repo)
				if loss == "lease" {
					lose(clock)
				} else {
					s = restart(t, s, file, clock)
					clock.advance(121 * time.Second)
				}
				repositories := count(t, s, "SELECT COUNT(*) FROM Repository")

				next := placed(t, s, hookAt(place))
				assertReturned(t, lost, next)
				if got := aliasesOf(t, s, lost.Repo); !slices.Equal(got, aliases) {
					t.Fatalf("the repository learned aliases: %v, had %v", got, aliases)
				}
				if got := count(t, s, "SELECT COUNT(*) FROM Repository"); got != repositories {
					t.Fatalf("a repository was created: %d, had %d", got, repositories)
				}
				inbox := call(t, s, "inbox", Request{ExecutionID: next.ID, Generation: next.Generation})
				if mail := inbox["deliveries"].([]map[string]any); len(mail) != 1 {
					t.Fatalf("the waiting mail did not arrive: %v", inbox)
				}
			})
		}
	}
}

func TestOnlyTheSameProcessReturnsALostSession(t *testing.T) {
	for _, tc := range []struct {
		name             string
		lostPID, lostAt  int64
		pid, at          int64
		client           string
		single, returned bool
	}{
		{"two seconds later", 500, placeStart, 500, placeStart + 2000, "claude", false, true},
		{"two seconds earlier", 500, placeStart, 500, placeStart - 2000, "claude", false, true},
		{"more than two seconds later", 500, placeStart, 500, placeStart + 2001, "claude", false, false},
		{"more than two seconds earlier", 500, placeStart, 500, placeStart - 2001, "claude", false, false},
		{"another process id", 500, placeStart, 501, placeStart, "claude", false, false},
		{"no process id", 0, placeStart, 0, placeStart, "claude", false, false},
		{"the lost start time is unknown", 500, 0, 500, 1, "claude", false, false},
		{"the new start time is unknown", 500, 1, 500, 0, "claude", false, false},
		{"a single-session Codex", 500, placeStart, 500, placeStart, "codex", true, true},
		{"a shared Codex process", 500, placeStart, 500, placeStart, "codex", false, false},
		{"Cursor", 500, placeStart, 500, placeStart, "cursor", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			from, to := hookAt(placeA), hookAt(placeB)
			from.Client, from.SingleSession, from.ClientPID, from.ClientPIDStartMS = tc.client, tc.single, tc.lostPID, tc.lostAt
			to.Client, to.SingleSession, to.ClientPID, to.ClientPIDStartMS = tc.client, tc.single, tc.pid, tc.at
			lost := placed(t, s, from)
			lose(clock)
			next := placed(t, s, to)
			if !tc.returned {
				assertMoved(t, lost, next, placeB)
				return
			}
			assertReturned(t, lost, next)
			if next.PIDStart != tc.at {
				t.Fatalf("the Execution keeps an old start time: %d, want %d", next.PIDStart, tc.at)
			}
		})
	}
}

func TestAnEndedSessionMovesToItsNewFolder(t *testing.T) {
	t.Run("hook-seen execution ended", func(t *testing.T) {
		s, _, _ := testStore(t)
		ended := placed(t, s, hookAt(placeA))
		call(t, s, "end", Request{ExecutionID: ended.ID, Generation: ended.Generation})
		assertMoved(t, ended, placed(t, s, hookAt(placeB)), placeB)
	})
	t.Run("hookless succession child ended", func(t *testing.T) {
		s, clock, _ := testStore(t)
		parent, child := succeeded(t, s, clock)
		call(t, s, "end", Request{ExecutionID: child.ID, Generation: child.Generation})
		assertMoved(t, parent, placed(t, s, hookAt(placeB)), placeB)
	})
}

func TestALostSessionFromOutsideGitJoinsACheckout(t *testing.T) {
	s, clock, _ := testStore(t)
	lost := placed(t, s, hookAt(placeOutside))
	lose(clock)
	next := placed(t, s, hookAt(placeA))
	assertMoved(t, lost, next, placeA)
	if next.Outside {
		t.Fatal("the session is still outside git")
	}
}

func TestALostSubAgentSessionMoves(t *testing.T) {
	s, clock, _ := testStore(t)
	parent := hookAt(placeA)
	parent.SessionID = "parent"
	placed(t, s, parent)
	child := hookAt(placeA)
	child.ParentSessionID = "parent"
	lost := placed(t, s, child)
	lose(clock)
	assertMoved(t, lost, placed(t, s, hookAt(placeB)), placeB)
}

func TestAnExecutionFromTheMCPProcessKeepsItsPlaceOnceAHookHasSeenIt(t *testing.T) {
	s, clock, _ := testStore(t)
	fromMCP := hookAt(placeB)
	fromMCP.Source = "mcp"
	first := placed(t, s, fromMCP)
	attached := placed(t, s, hookAt(placeA))
	if attached.ID != first.ID {
		t.Fatalf("the hook did not attach: %+v", attached)
	}
	lose(clock)
	assertReturned(t, attached, placed(t, s, hookAt(placeA)))
}

func TestAnExecutionThatNoHookHasSeenGivesNoPlace(t *testing.T) {
	s, clock, _ := testStore(t)
	fromMCP := hookAt(placeB)
	fromMCP.Source = "mcp"
	lost := placed(t, s, fromMCP)
	lose(clock)
	assertMoved(t, lost, placed(t, s, hookAt(placeA)), placeA)
}

func TestALostSessionFollowsItsMergedRepository(t *testing.T) {
	s, clock, _ := testStore(t)
	lost := placed(t, s, hookAt(placeA))
	lose(clock)
	call(t, s, "expire", Request{})
	other := placeB
	other.Client, other.Host, other.SessionID, other.Source = "codex", "host", "other", "hook"
	into := placed(t, s, other)
	call(t, s, "end", Request{ExecutionID: into.ID, Generation: into.Generation})
	call(t, s, "merge", mergeRequest(lost.Repo, into.Repo, false))

	next := placed(t, s, hookAt(placeSubmodule))
	if next.Repo != into.Repo || next.Worktree != placeA.Worktree || next.WorktreeKey != lost.WorktreeKey || next.AgentID != lost.AgentID {
		t.Fatalf("the session did not follow the merge into %s: %+v", into.Repo, next)
	}
}

func TestALostSessionGetsAnotherMailboxInItsPlace(t *testing.T) {
	for _, reason := range []string{"retired", "occupied"} {
		t.Run(reason, func(t *testing.T) {
			s, clock, _ := testStore(t)
			lost := placed(t, s, hookAt(placeA))
			lose(clock)
			call(t, s, "expire", Request{})
			if reason == "retired" {
				if _, err := s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE id=?", lost.AgentID); err != nil {
					t.Fatal(err)
				}
			} else {
				newcomer := hookAt(placeA)
				newcomer.SessionID, newcomer.ClientPID = "newcomer", 900
				if got := placed(t, s, newcomer); got.AgentID != lost.AgentID {
					t.Fatalf("the newcomer did not take the idle mailbox: %+v", got)
				}
			}
			next := placed(t, s, hookAt(placeB))
			if next.Repo != lost.Repo || next.Worktree != lost.Worktree || next.WorktreeKey != lost.WorktreeKey || next.AgentID == lost.AgentID {
				t.Fatalf("want another mailbox in the same place:\nlost %+v\nnext %+v", lost, next)
			}
		})
	}
}

func TestTheSameCheckoutRegistersAsBefore(t *testing.T) {
	t.Run("cloned again at the same path", func(t *testing.T) {
		s, clock, _ := testStore(t)
		lost := placed(t, s, hookAt(placeA))
		setScope(t, s, lost.Repo, "worktree")
		lose(clock)
		cloned := placeA
		cloned.WorktreeID, cloned.Branch = "1:9", "fresh"
		next := placed(t, s, hookAt(cloned))
		if next.Repo != lost.Repo || next.AgentID != lost.AgentID || next.Branch != "fresh" || next.WorktreeKey == "" || next.WorktreeKey == lost.WorktreeKey {
			t.Fatalf("the new clone was not registered:\nlost %+v\nnext %+v", lost, next)
		}
		shell := Request{
			ExecutionID: next.ID, Generation: next.Generation,
			Worktree: cloned.Worktree, WorktreeID: cloned.WorktreeID, Branch: cloned.Branch,
		}
		shell.Kind, shell.Status = "before", map[string]string{}
		call(t, s, "reconcile", shell)
		shell.Kind, shell.Status = "after", map[string]string{"changed.go": " M"}
		call(t, s, "reconcile", shell)
		claims := call(t, s, "claims", Request{RepositoryID: next.Repo})["claims"].([]map[string]any)
		if len(claims) != 1 || claims[0]["path"] != "changed.go" {
			t.Fatalf("later shell change in the new clone was not claimed: %+v", claims)
		}
	})
	t.Run("another history at the same path", func(t *testing.T) {
		s, clock, _ := testStore(t)
		lost := placed(t, s, hookAt(placeA))
		lose(clock)
		replaced := placeA
		replaced.WorktreeID, replaced.RemoteURL, replaced.RootCommit = "1:9", "https://example.com/team/new.git", "root-new"
		next := placed(t, s, hookAt(replaced))
		if next.Repo == lost.Repo || next.Worktree != placeA.Worktree {
			t.Fatalf("the new history was not resolved:\nlost %+v\nnext %+v", lost, next)
		}
	})
	t.Run("the same directory at another path", func(t *testing.T) {
		s, clock, _ := testStore(t)
		lost := placed(t, s, hookAt(placeA))
		lose(clock)
		renamed := placeB
		renamed.WorktreeID = placeA.WorktreeID
		next := placed(t, s, hookAt(renamed))
		assertMoved(t, lost, next, placeB)
		if next.WorktreeKey != lost.WorktreeKey {
			t.Fatalf("one directory has two keys: %q and %q", lost.WorktreeKey, next.WorktreeKey)
		}
	})
}

// succeeded loses the session's hook-registered Execution and replaces it by a hookless child.
func succeeded(t *testing.T, s *Store, clock *fakeClock) (parent, child execution) {
	t.Helper()
	request, previous := successionFixture(t, s, clock, hookAt(placeA))
	parent = storedExecution(t, s, previous["execution_id"].(string))
	child = storedExecution(t, s, call(t, s, "succeed", request)["execution_id"].(string))
	if parent.WorktreeKey == "" || child.WorktreeKey != "" {
		t.Fatalf("succession keys: parent %q, child %q", parent.WorktreeKey, child.WorktreeKey)
	}
	return parent, child
}

func TestAHooklessSuccessionChildReturnsWithTheEarlierKey(t *testing.T) {
	t.Run("no hook saw the child", func(t *testing.T) {
		s, clock, _ := testStore(t)
		parent, _ := succeeded(t, s, clock)
		lose(clock)
		assertReturned(t, parent, placed(t, s, hookAt(placeB)))
	})
	t.Run("a hook elsewhere saw the child", func(t *testing.T) {
		s, clock, _ := testStore(t)
		parent, child := succeeded(t, s, clock)
		if seen := placed(t, s, hookAt(placeB)); seen.ID != child.ID || seen.WorktreeKey != "" || seen.HookSeenMS == 0 {
			t.Fatalf("the hook did not attach to the child without a key: %+v", seen)
		}
		lose(clock)
		assertReturned(t, parent, placed(t, s, hookAt(placeB)))
	})
	t.Run("a hook in its checkout saw the child", func(t *testing.T) {
		s, clock, _ := testStore(t)
		_, child := succeeded(t, s, clock)
		cloned := placeA
		cloned.WorktreeID = "1:9"
		seen := placed(t, s, hookAt(cloned))
		if seen.ID != child.ID || seen.WorktreeKey == "" {
			t.Fatalf("the child did not get its checkout's key: %+v", seen)
		}
		lose(clock)
		assertReturned(t, seen, placed(t, s, hookAt(placeB)))
	})
}

func TestAMissingKeyIsNotTakenFromAnotherWorktree(t *testing.T) {
	t.Run("another worktree", func(t *testing.T) {
		s, clock, _ := testStore(t)
		ended := placed(t, s, hookAt(placeB))
		call(t, s, "end", Request{ExecutionID: ended.ID, Generation: ended.Generation})
		unkeyed := placeA
		unkeyed.WorktreeID = ""
		lost := placed(t, s, hookAt(unkeyed))
		if ended.WorktreeKey == "" || lost.WorktreeKey != "" {
			t.Fatalf("keys: %q at B, %q at A", ended.WorktreeKey, lost.WorktreeKey)
		}
		lose(clock)
		assertReturned(t, lost, placed(t, s, hookAt(placeSubmodule)))
	})
	t.Run("another repository at the same path", func(t *testing.T) {
		s, clock, _ := testStore(t)
		ended := placed(t, s, hookAt(placeA))
		call(t, s, "end", Request{ExecutionID: ended.ID, Generation: ended.Generation})
		replaced := placeA
		replaced.WorktreeID, replaced.RemoteURL, replaced.RootCommit = "", "https://example.com/team/new.git", "root-new"
		lost := placed(t, s, hookAt(replaced))
		if ended.WorktreeKey == "" || lost.Repo == ended.Repo || lost.WorktreeKey != "" {
			t.Fatalf("keys: ended %+v, lost %+v", ended, lost)
		}
		lose(clock)
		assertReturned(t, lost, placed(t, s, hookAt(placeSubmodule)))
	})
}

// A limit that ADR 049 accepts: the Execution doesn't record which process chose its place.
func TestAResumeElsewhereBeforeTheLossReturnsToTheOldPlace(t *testing.T) {
	s, clock, _ := testStore(t)
	first := placed(t, s, hookAt(placeA))
	resumed := hookAt(placeB)
	resumed.ClientPID, resumed.ClientPIDStartMS = 777, placeStart+60_000
	attached := placed(t, s, resumed)
	if attached.ID != first.ID || attached.PID != 777 {
		t.Fatalf("the resumed process did not attach: %+v", attached)
	}
	lose(clock)
	assertReturned(t, attached, placed(t, s, resumed))
}
