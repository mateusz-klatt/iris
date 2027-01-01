package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lostProject registers the only session of a repository, with its subagents, and lets it get lost after
// an hour. The loss is then the repository's last sign of life.
func lostProject(t *testing.T, s *Store, clock *fakeClock, name string, subagents ...string) (repo, agent string) {
	t.Helper()
	_, out := thirdReadRepository(t, s, name)
	for _, sub := range subagents {
		call(t, s, "sessions", Request{Client: "codex", Host: "read-host", SessionID: sub, ParentSessionID: name, Cwd: "/read/" + name, Worktree: "/read/" + name, RemoteURL: "https://example.invalid/" + name + ".git", RootCommit: name, Source: "hook"})
	}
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
		"handoffs not shared":  {"UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0 WHERE repository_id=$repo", "UPDATE RepositoryNoteScope SET mcp_read=1,mcp_update=1"},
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

// Every sign of life counts for 30 days and not a moment longer. The rows go only when they are older than
// that, so here the repository waits for one more sweep.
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
	clock.advance(time.Millisecond)
	if got := sweep(t, s); got["claims"] != 1 || got["waits"] != 1 || got["executions"] != 1 || got["repositories"] != 1 {
		t.Fatal("want the claim, the wait, the session and the repository gone", got)
	}
}

// A contact is a setting only as long as its mailbox. When that retires, nobody has set the repository up
// any more, and it goes with the mailbox. A contact whose session was lost keeps both.
func TestAContactCountsAsLongAsItsMailbox(t *testing.T) {
	s, clock, _ := testStore(t)
	r, ended := thirdReadRepository(t, s, "ended")
	call(t, s, "end", r)
	lost, agent := lostProject(t, s, clock, "lost")
	retentionWrite(t, s, "UPDATE Repository SET contact_agent_id=(SELECT id FROM Agent WHERE repository_id=Repository.id)")
	clock.advance(finishedHorizon)
	if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", ended["repository_id"]) != 0 {
		t.Fatal("want the ended contact and its repository gone", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND contact_agent_id=?", lost, agent) != 1 {
		t.Fatal("the lost contact or its repository went")
	}
}

// A retired mailbox still says when its repository was last used. So a repository that was emptied before,
// for example by an older hub, is silent as long as one is stored. Without any it goes by its date.
func TestAnEmptiedRepositoryIsSilentWhileAMailboxIsStored(t *testing.T) {
	s, clock, _ := testStore(t)
	silent, _ := lostProject(t, s, clock, "silent")
	dated, agent := lostProject(t, s, clock, "dated")
	clock.advance(finishedHorizon)
	yesterday := clock.Now().Add(-24 * time.Hour).UnixMilli()
	retentionWrite(t, s, "UPDATE Agent SET retired_ms=?", yesterday)
	retentionWrite(t, s, "UPDATE Repository SET empty_since_ms=?", yesterday)
	retentionWrite(t, s, "DELETE FROM Execution WHERE agent_id=?", agent)
	retentionWrite(t, s, "DELETE FROM Agent WHERE id=?", agent)
	stored := func(repo string) int {
		return rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", repo)
	}
	if got := sweep(t, s); got["agents"] != 0 || stored(silent) != 0 || stored(dated) != 1 {
		t.Fatal("want only the silent repository gone", got)
	}
	clock.advance(finishedHorizon - 24*time.Hour - time.Millisecond)
	if got := sweep(t, s); rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND empty_since_ms=?", dated, yesterday) != 1 {
		t.Fatal("the other one went before its date or got a new one", got)
	}
	clock.advance(time.Millisecond)
	if got := sweep(t, s); stored(dated) != 0 {
		t.Fatal("the other one stayed after its date", got)
	}
}

// A session goes one sweep after its subagents. A silent repository waits for it, and then it goes too.
func TestASilentRepositoryWaitsForItsLastSession(t *testing.T) {
	s, clock, _ := testStore(t)
	repo, _ := lostProject(t, s, clock, "gone", "helper")
	clock.advance(finishedHorizon + time.Millisecond)
	if got := sweep(t, s); got["agents"] != 2 || got["executions"] != 1 || got["repositories"] != 0 {
		t.Fatal("want both mailboxes retired and only the subagent's session gone", got)
	}
	if got := sweep(t, s); got["executions"] != 1 || got["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", repo) != 0 {
		t.Fatal("want the session and the repository gone", got)
	}
}

// Whoever sets a silent repository up before it goes keeps it, also when its mailboxes have retired by
// then: with access for an account, which then stays signed in, or with a setting. The repository is empty
// like any other then, and its 30 days started when the mailboxes retired.
func TestASilentRepositoryThatIsSetUpInTimeStays(t *testing.T) {
	for _, when := range []struct {
		name     string
		subagent []string
		lock     int  // the transaction of the first sweep that has to wait for it, or 0
		fails    bool // the sweep ends at that transaction
	}{
		{"before its sessions go", nil, 3, false},
		{"before the deletion", nil, 4, false},
		{"after a deletion that had to wait", []string{"helper"}, 0, false},
		{"after a sweep that failed", nil, 4, true},
	} {
		for what, change := range map[string]func(s *Store, repo string, reader ConsoleAccount) error{
			"access": func(s *Store, repo string, reader ConsoleAccount) error {
				_, err := s.ReplaceConsoleAccess(t.Context(), reader.ID, reader.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: repo, Mode: "ro"}})
				return err
			},
			"a conflict action": func(s *Store, repo string, _ ConsoleAccount) error {
				return s.SetRepositoryPolicy(t.Context(), repo, "folded", "warn")
			},
			"a claim scope": func(s *Store, repo string, _ ConsoleAccount) error {
				setUp(t, s, repo)
				return nil
			},
		} {
			t.Run(what+" "+when.name, func(t *testing.T) {
				s, clock, _ := testStore(t)
				reader := createTestConsoleAccount(t, s, "Reader", "member")
				repo, _ := lostProject(t, s, clock, "gone", when.subagent...)
				clock.advance(finishedHorizon + time.Millisecond)
				// What the repository and the account look like, or nothing once the repository is gone.
				state := func() (now string) {
					_ = s.db.QueryRow(`SELECT json_array(r.auto_claim_scope,r.conflict_action,a.auth_version,(SELECT COUNT(*) FROM ConsoleSession WHERE account_id=a.id),
 (SELECT COUNT(*) FROM ConsoleRepositoryAccess WHERE repository_id=r.id))
 FROM Repository r, ConsoleAccount a WHERE r.id=?`, repo).Scan(&now)
					return now
				}
				var made string
				set := func() {
					if err := change(s, repo, reader); err != nil {
						t.Fatal(err)
					}
					// A change of its access signs an account out, so it signs in after that.
					account, err := s.GetConsoleAccount(t.Context(), reader.ID)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = s.IssueConsoleSession(t.Context(), account, make([]byte, 32)); err != nil {
						t.Fatal(err)
					}
					made = state()
				}
				locks := 0
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				observed := withLockObserver(ctx, lockObserver{
					beforeLock: func() {
						if locks++; locks != when.lock {
							return
						}
						if when.fails {
							cancel()
						} else {
							set()
						}
					},
					afterUnlock: func(time.Duration, time.Duration) {},
				})
				if _, err := s.Sweep(observed); (err != nil) != when.fails {
					t.Fatal("the first sweep:", err)
				}
				if made == "" {
					set()
					sweep(t, s)
				}
				if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE retired_ms IS NULL") != 0 || state() != made {
					t.Fatalf("after the sweep %q, set up as %q", state(), made)
				}
				clock.advance(finishedHorizon - time.Millisecond)
				if sweep(t, s); state() != made {
					t.Fatalf("within its 30 days %q, set up as %q", state(), made)
				}
				clock.advance(time.Millisecond)
				if sweep(t, s); state() != "" {
					t.Fatalf("after its 30 days %q", state())
				}
			})
		}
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
