package store

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// lostProject registers the only session of a repository and lets it get lost after an hour. The loss
// is then the repository's last sign of life.
func lostProject(t *testing.T, s *Store, clock *fakeClock, name string) (repo, agent string) {
	t.Helper()
	_, out := thirdReadRepository(t, s, name)
	clock.advance(time.Hour)
	call(t, s, "expire", Request{})
	return out["repository_id"].(string), out["agent"].(map[string]any)["id"].(string)
}

// setUp changes a setting of a repository, so that it is never silent and only the other rules decide.
func setUp(t *testing.T, s *Store, repo any) {
	t.Helper()
	call(t, s, "policy", Request{RepositoryID: repo.(string), ClaimAutoScope: "worktree"})
}

// A repository that nobody has set up, that holds no mail and where nobody works any more goes 30 days
// after its last sign of life, with its mailboxes. How the last session went makes no difference.
func TestASilentRepositoryGoesThirtyDaysAfterItsLastSignOfLife(t *testing.T) {
	for name, live := range map[string]func(t *testing.T, s *Store, clock *fakeClock) (repo string){
		"its session was lost": func(t *testing.T, s *Store, clock *fakeClock) string {
			repo, _ := lostProject(t, s, clock, "gone")
			return repo
		},
		"its session ended": func(t *testing.T, s *Store, clock *fakeClock) string {
			r, out := thirdReadRepository(t, s, "gone")
			clock.advance(time.Second)
			call(t, s, "end", r)
			return out["repository_id"].(string)
		},
		"it holds a host's sessions outside git": func(t *testing.T, s *Store, clock *fakeClock) string {
			out := call(t, s, "sessions_outside", Request{Client: "codex", Host: "home", SessionID: "gone", Cwd: "/home/tmp", Source: "hook"})
			clock.advance(time.Hour)
			call(t, s, "expire", Request{})
			return out["repository_id"].(string)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			repo := live(t, s, clock)
			clock.advance(finishedHorizon - time.Millisecond)
			if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 0 {
				t.Fatal("the repository went before its time", got)
			}
			clock.advance(time.Millisecond)
			if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 1 {
				t.Fatal("want the mailbox and the repository gone in one sweep", got)
			}
			if rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Agent)+(SELECT COUNT(*) FROM Execution)+(SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=?1)+(SELECT COUNT(*) FROM Repository WHERE id=?1)+(SELECT COUNT(*) FROM pragma_foreign_key_check)", repo) != 0 {
				t.Fatal("the sweep left something of the repository")
			}
		})
	}
}

// Hubs before migration 033 stored no end, and a session's row goes 30 days after it was last seen. So a
// mailbox with neither has been silent for longer than that.
func TestAMailboxWithoutAnyDateIsSilent(t *testing.T) {
	s, clock, _ := testStore(t)
	lostProject(t, s, clock, "undated")
	retentionWrite(t, s, "DELETE FROM Execution")
	retentionWrite(t, s, "UPDATE Agent SET latest_terminal_state=NULL,latest_terminal_ms=NULL")
	if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 1 {
		t.Fatal("want the mailbox and its repository gone", got)
	}
}

// Each of these alone keeps a repository with its mailbox, and once it is gone the next sweep takes both.
func TestWhatKeepsASilentRepository(t *testing.T) {
	const message = "INSERT INTO Message(id,sender_execution_id,repository_id,subject,body,created_ms) VALUES('m',"
	for name, tc := range map[string]struct{ keep, undo string }{
		"a contact":            {"UPDATE Repository SET contact_agent_id=$agent WHERE id=$repo", "UPDATE Repository SET contact_agent_id=NULL"},
		"a conflict action":    {"UPDATE Repository SET conflict_action='warn' WHERE id=$repo", "UPDATE Repository SET conflict_action='deny'"},
		"a case policy":        {"UPDATE Repository SET case_policy='sensitive' WHERE id=$repo", "UPDATE Repository SET case_policy='folded'"},
		"an auto claim scope":  {"UPDATE Repository SET auto_claim_scope='worktree' WHERE id=$repo", "UPDATE Repository SET auto_claim_scope='repository'"},
		"a member with access": {"INSERT INTO ConsoleRepositoryAccess SELECT id,$repo,'ro' FROM ConsoleAccount", "DELETE FROM ConsoleRepositoryAccess"},
		"a person's mailbox":   {"INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('p','p',$repo,'operator','human','',1)", "DELETE FROM Agent WHERE id='p'"},

		"mail in it":                               {message + "$live,$repo,'','',0)", "DELETE FROM Message"},
		"mail that its mailbox sent":               {message + "$old,NULL,'','',0)", "DELETE FROM Message"},
		"mail sent there by a mailbox of another":  {"UPDATE Execution SET repository_id=$repo WHERE id=$other; " + message + "$other,NULL,'','',0)", "DELETE FROM Message"},
		"mail that its mailbox got, long accepted": {message + "$live,NULL,'','',0); INSERT INTO Delivery(id,message_id,recipient_agent_id,acked) VALUES('d','m',$agent,1)", "DELETE FROM Delivery; DELETE FROM Message"},

		"a live session of its mailbox in another":  {"UPDATE Execution SET agent_id=$agent WHERE id=$live", "UPDATE Execution SET agent_id=$own WHERE id=$live"},
		"a live session there of another's mailbox": {"UPDATE Execution SET repository_id=$repo WHERE id=$live", "UPDATE Execution SET repository_id=$home WHERE id=$live"},
		"a session seen since":                      {"UPDATE Execution SET last_seen_ms=$since WHERE id=$old", "UPDATE Execution SET last_seen_ms=0 WHERE id=$old"},
		"a session lost since":                      {"UPDATE Agent SET latest_terminal_ms=$since WHERE id=$agent", "UPDATE Agent SET latest_terminal_ms=0 WHERE id=$agent"},
		"a claim from another":                      {"INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch) VALUES($live,$repo,'exact','f','f','explicit',1)", "DELETE FROM Claim"},
		"a claim that ended since":                  {"INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,revoked_ms) VALUES($live,$repo,'exact','f','f','explicit',1,$since)", "DELETE FROM Claim"},
		"a wait that ended since":                   {"INSERT INTO Waiter(execution_id,repository_id,path_key,kind,expires_ms) VALUES($live,$repo,'f','exact',$since)", "DELETE FROM Waiter"},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			createTestConsoleAccount(t, s, "Reader", "member")
			// The other one is as old, and only its session's row matters here.
			lostProject(t, s, clock, "other")
			repo, agent := lostProject(t, s, clock, "gone")
			clock.advance(finishedHorizon)
			live, home := thirdReadRepository(t, s, "home")
			sessionOf := func(name string) (id string) {
				if err := s.db.QueryRow("SELECT id FROM Execution WHERE session_id=?", name).Scan(&id); err != nil {
					t.Fatal(err)
				}
				return id
			}
			quoted := func(id string) string { return "'" + id + "'" }
			fill := strings.NewReplacer("$repo", quoted(repo), "$agent", quoted(agent), "$old", quoted(sessionOf("gone")), "$other", quoted(sessionOf("other")),
				"$live", quoted(live.ExecutionID), "$home", quoted(home["repository_id"].(string)), "$own", quoted(home["agent"].(map[string]any)["id"].(string)),
				"$since", strconv.FormatInt(clock.Now().Add(-finishedHorizon).UnixMilli()+1, 10))
			untouched := func() int {
				return rowCount(t, s, "SELECT COUNT(*) FROM Repository r JOIN Agent a ON a.repository_id=r.id WHERE r.id=? AND r.empty_since_ms IS NULL AND a.id=? AND a.retired_ms IS NULL", repo, agent)
			}
			retentionWrite(t, s, fill.Replace(tc.keep))
			if got := sweep(t, s); untouched() != 1 {
				t.Fatal("the sweep took the repository or its mailbox", got)
			}
			retentionWrite(t, s, fill.Replace(tc.undo))
			// The Executions that the mail named go with this sweep, and their repository with it.
			if got := sweep(t, s); rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Repository WHERE id=?)+(SELECT COUNT(*) FROM Agent WHERE id=?)", repo, agent) != 0 {
				t.Fatal("the repository stayed when nothing kept it", got)
			}
			if rowCount(t, s, "SELECT COUNT(*) FROM Execution x JOIN Agent a ON a.id=x.agent_id WHERE x.id=? AND a.retired_ms IS NULL", live.ExecutionID) != 1 {
				t.Fatal("the live session of another repository lost its mailbox")
			}
		})
	}
}

// Every sign of life counts for 30 days and not a moment longer. The session's row goes only when it is
// older than that, so here the repository waits for one more sweep.
func TestSignsOfLifeCountForThirtyDays(t *testing.T) {
	s, clock, _ := testStore(t)
	repo, _ := lostProject(t, s, clock, "gone")
	last := clock.Now().UnixMilli()
	clock.advance(finishedHorizon)
	live, _ := thirdReadRepository(t, s, "home")
	retentionWrite(t, s, "UPDATE Execution SET last_seen_ms=? WHERE repository_id=?", last, repo)
	retentionWrite(t, s, "INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,revoked_ms) VALUES(?,?,'exact','f','f','explicit',1,?)", live.ExecutionID, repo, last)
	retentionWrite(t, s, "INSERT INTO Waiter(execution_id,repository_id,path_key,kind,expires_ms) VALUES(?,?,'f','exact',?)", live.ExecutionID, repo, last)
	if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 0 {
		t.Fatal("want only the mailbox retired", got)
	}
	retentionWrite(t, s, "DELETE FROM Waiter")
	clock.advance(time.Millisecond)
	if got := sweep(t, s); got["claims"] != 1 || got["executions"] != 1 || got["repositories"] != 1 {
		t.Fatal("want the claim, the session and the repository gone", got)
	}
}

// A repository that was empty before keeps its own date, also when a retired mailbox is still stored. It
// has been empty since then, and not since its last sign of life.
func TestARepositoryThatWasEmptyBeforeKeepsItsDate(t *testing.T) {
	s, clock, _ := testStore(t)
	repo, agent := lostProject(t, s, clock, "emptied")
	clock.advance(finishedHorizon)
	yesterday := clock.Now().Add(-24 * time.Hour).UnixMilli()
	retentionWrite(t, s, "UPDATE Agent SET retired_ms=? WHERE id=?", yesterday, agent)
	retentionWrite(t, s, "UPDATE Repository SET empty_since_ms=? WHERE id=?", yesterday, repo)
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 0 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms=?", repo, yesterday) != 1 {
		t.Fatal("the repository lost its date", got)
	}
}

// A lost mailbox stays while the repository lives, because its client can come back (D8). They all go
// together once the last one has been silent for long enough.
func TestALostMailboxStaysWhileItsRepositoryLives(t *testing.T) {
	s, clock, _ := testStore(t)
	session(t, s, 1)
	clock.advance(time.Hour)
	call(t, s, "expire", Request{})
	clock.advance(finishedHorizon - 24*time.Hour)
	session(t, s, 2)
	clock.advance(48 * time.Hour)
	call(t, s, "expire", Request{})
	if got := sweep(t, s); got["agents"] != 0 || got["repositories"] != 0 {
		t.Fatal("a mailbox went before its repository", got)
	}
	clock.advance(finishedHorizon)
	if got := sweep(t, s); got["agents"] != 2 || got["repositories"] != 1 {
		t.Fatal("want both mailboxes gone with the repository", got)
	}
}

// Whenever a lost session comes back during the sweep, it gets a mailbox in a repository that stays. Before
// the mailboxes retire it is its own, later a new one, and at the end the repository is new, too.
func TestASessionThatReturnsDuringTheSweepKeepsItsRepository(t *testing.T) {
	for at, want := range []struct{ mailbox, repository bool }{{true, true}, {true, true}, {false, true}, {false, true}, {false, false}} {
		s, clock, _ := testStore(t)
		repo, agent := lostProject(t, s, clock, "returns")
		clock.advance(finishedHorizon)
		locks := 0
		var back map[string]any
		ctx := withLockObserver(t.Context(), lockObserver{
			beforeLock: func() {
				if locks++; locks == at+1 {
					_, back = thirdReadRepository(t, s, "returns")
				}
			},
			afterUnlock: func(time.Duration, time.Duration) {},
		})
		// Without a silent repository the sweep takes the writer once less, because the session's row stays.
		if _, err := s.Sweep(ctx); err != nil || back == nil {
			t.Fatalf("before transaction %d: %v, back: %v", at+1, err, back)
		}
		if kept := back["agent"].(map[string]any)["id"] == agent; kept != want.mailbox {
			t.Errorf("before transaction %d: the session has its old mailbox: %v, want %v", at+1, kept, want.mailbox)
		}
		if kept := back["repository_id"] == repo; kept != want.repository {
			t.Errorf("before transaction %d: the session is in its old repository: %v, want %v", at+1, kept, want.repository)
		}
		if rowCount(t, s, "SELECT COUNT(*) FROM Repository r JOIN Agent a ON a.repository_id=r.id JOIN Execution x ON x.agent_id=a.id WHERE r.id=? AND r.empty_since_ms IS NULL AND a.retired_ms IS NULL AND x.state='active'", back["repository_id"]) != 1 {
			t.Errorf("before transaction %d: the repository of the live session does not stay", at+1)
		}
	}
}
