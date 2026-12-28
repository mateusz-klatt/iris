package store

import (
	"errors"
	"testing"
	"time"
)

// The sweep lists the removable Executions before it takes the writer for each of them. What
// comes to name one in between keeps it, just like a reference that was there before.
func TestTheSweepKeepsAnExecutionThatSomethingNames(t *testing.T) {
	const old = "(SELECT id FROM Execution WHERE session_id='old')"
	const live = "(SELECT id FROM Execution WHERE session_id='1')"
	const message = "INSERT INTO Message(id,sender_execution_id,subject,body,created_ms) VALUES('m',"
	const delivery = "INSERT INTO Delivery(id,message_id,recipient_agent_id,execution_id,attempt) SELECT 'd','m',agent_id,"
	const loseOld = "UPDATE Execution SET state='lost' WHERE session_id='old'"
	const succeedOld = "UPDATE Execution SET (prior_execution_id,repository_id)=(SELECT id,repository_id FROM Execution WHERE session_id='old') WHERE session_id='1'"
	for name, writes := range map[string][]string{
		"message":  {message + old + ",'','',0)"},
		"delivery": {message + live + ",'','',0)", delivery + old + ",1 FROM Execution WHERE id=" + live},
		"ack":      {message + live + ",'','',0)", delivery + live + ",1 FROM Execution WHERE id=" + live, "INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms) VALUES('d'," + old + ",1,0)"},
		"claim":    {"INSERT INTO Claim(execution_id,repository_id,kind,path,origin,boot_epoch) SELECT id,repository_id,'exact','f','explicit',1 FROM Execution WHERE id=" + old},
		"child":    {"UPDATE Execution SET parent_id=" + old + " WHERE id=" + live},
		"heir":     {loseOld, succeedOld},
	} {
		for _, listed := range []bool{false, true} {
			when := "/before the list"
			if listed {
				when = "/after the list"
			}
			t.Run(name+when, func(t *testing.T) {
				s, clock, _ := testStore(t)
				ended(t, s, "old")
				ended(t, s, "other")
				retentionWrite(t, s, "INSERT INTO Cursor(consumer_id,execution_id,seq) SELECT session_id,id,0 FROM Execution")
				clock.advance(finishedHorizon + time.Millisecond)
				session(t, s, 1)
				refer := func() {
					for _, write := range writes {
						retentionWrite(t, s, write)
					}
				}
				locks, want := 0, 5
				if listed {
					want = 6
				} else {
					refer()
				}
				ctx := withLockObserver(t.Context(), lockObserver{
					beforeLock: func() {
						// The history and the mailboxes come first, then the first Execution.
						if locks++; listed && locks == 3 {
							refer()
						}
					},
					afterUnlock: func(time.Duration, time.Duration) {},
				})
				removed, err := s.Sweep(ctx)
				if err != nil || removed["executions"] != 1 {
					t.Fatalf("want only the unnamed Execution removed: %v %v", removed, err)
				}
				// One that was named before the list takes no transaction of its own.
				if locks != want {
					t.Fatalf("the sweep took the writer %d times, want %d", locks, want)
				}
				if rowCount(t, s, "SELECT COUNT(*) FROM Execution x JOIN Cursor c ON c.execution_id=x.id WHERE x.session_id='old'") != 1 {
					t.Fatal("the named Execution lost its row or its cursor")
				}
				if rowCount(t, s, "SELECT COUNT(*) FROM Cursor WHERE consumer_id='other'") != 0 {
					t.Fatal("the removed Execution left its cursor")
				}
			})
		}
	}
}

// A live session names the one before it whatever became of that one. The hub accepts only a lost one in
// the same repository as proof, so any other goes. Otherwise it would keep an empty repository too.
func TestTheSweepTakesAPredecessorThatProvesNothing(t *testing.T) {
	for name, write := range map[string]string{
		"it ended":                    "UPDATE Execution SET (prior_execution_id,repository_id)=(SELECT id,repository_id FROM Execution WHERE session_id='old') WHERE session_id='1'",
		"it is in another repository": "UPDATE Execution SET state=CASE session_id WHEN 'old' THEN 'lost' ELSE state END, prior_execution_id=CASE session_id WHEN '1' THEN (SELECT id FROM Execution WHERE session_id='old') END",
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			ended(t, s, "old")
			clock.advance(finishedHorizon + time.Millisecond)
			session(t, s, 1)
			retentionWrite(t, s, write)
			if removed := sweep(t, s); removed["executions"] != 1 {
				t.Fatal("the sweep kept an Execution that proves nothing", removed)
			}
		})
	}
}

// The writer is free between two Executions, so a backlog cannot keep sessions waiting.
func TestTheSweepRemovesEachExecutionInItsOwnTransaction(t *testing.T) {
	s, clock, _ := testStore(t)
	for _, name := range []string{"a", "b", "c"} {
		ended(t, s, name)
	}
	clock.advance(finishedHorizon + time.Millisecond)
	var left []int
	ctx := withLockObserver(t.Context(), lockObserver{afterUnlock: func(time.Duration, time.Duration) {
		left = append(left, rowCount(t, s, "SELECT COUNT(*) FROM Execution"))
	}})
	if removed, err := s.Sweep(ctx); err != nil || removed["executions"] != 3 {
		t.Fatal(removed, err)
	}
	// The history, the mailboxes, three Executions, the repositories, one batch of connector credentials.
	want := []int{3, 3, 2, 1, 0, 0, 0}
	if len(left) != len(want) {
		t.Fatalf("Executions left after each transaction: %v, want %v", left, want)
	}
	for i := range want {
		if left[i] != want[i] {
			t.Fatalf("Executions left after each transaction: %v, want %v", left, want)
		}
	}
}

// Whenever an ended session asks to register again during a sweep, it is refused or gets a new
// mailbox. The one the sweep retires is never taken over.
func TestARegistrationBetweenSweepStepsNeverRevivesTheOldMailbox(t *testing.T) {
	for at, refused := range []bool{true, true, true, false, false} {
		s, clock, _ := testStore(t)
		_, old := ended(t, s, "again")
		agent := old["agent"].(map[string]any)["id"]
		clock.advance(finishedHorizon + time.Millisecond)
		locks := 0
		var out map[string]any
		var registerErr error
		ctx := withLockObserver(t.Context(), lockObserver{
			beforeLock: func() {
				if locks++; locks == at+1 {
					out, registerErr = s.Call(t.Context(), "sessions", Request{Client: "codex", Host: "probe", SessionID: "again", Cwd: "/again", RemoteURL: "https://again.example/r.git"})
				}
			},
			afterUnlock: func(time.Duration, time.Duration) {},
		})
		if removed, err := s.Sweep(ctx); err != nil || removed["agents"] != 1 || locks != 5 {
			t.Fatalf("before transaction %d: %v %v, %d transactions", at+1, removed, err, locks)
		}
		var refusal *Error
		if refused {
			if !errors.As(registerErr, &refusal) || refusal.Code != "lost" {
				t.Fatalf("before transaction %d the ended session was not refused: %v %v", at+1, out, registerErr)
			}
		} else if registerErr != nil || out["agent"].(map[string]any)["id"] == agent {
			t.Fatalf("before transaction %d the session took over the old mailbox: %v %v", at+1, out, registerErr)
		}
		if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", agent) != 0 {
			t.Fatalf("before transaction %d the registration kept the old mailbox", at+1)
		}
	}
}

// A session that is a moment too young when the mailboxes retire keeps its Execution too, however
// long the sweep then waits. Otherwise the mailbox would stay with nothing to refuse the session.
func TestTheSweepKeepsTheExecutionOfAMailboxItDidNotRetire(t *testing.T) {
	s, clock, _ := testStore(t)
	ended(t, s, "old")
	clock.advance(time.Hour)
	ended(t, s, "young")
	clock.advance(finishedHorizon - time.Second)
	locks := 0
	ctx := withLockObserver(t.Context(), lockObserver{
		beforeLock: func() { locks++ },
		afterUnlock: func(time.Duration, time.Duration) {
			// The wait after the retirement, which is the second transaction, takes the young one
			// past 30 days before the Executions are listed.
			if locks == 2 {
				clock.advance(time.Minute)
			}
		},
	})
	if removed, err := s.Sweep(ctx); err != nil || removed["agents"] != 1 || removed["executions"] != 1 {
		t.Fatal("want only the old session's mailbox and Execution gone", removed, err)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution x JOIN Agent a ON a.id=x.agent_id WHERE x.session_id='young' AND a.retired_ms IS NULL") != 1 {
		t.Fatal("the young session lost its Execution before its mailbox")
	}
	if removed := sweep(t, s); removed["agents"] != 1 || removed["executions"] != 1 {
		t.Fatal("the next sweep did not take the young session", removed)
	}
}

// restlessClock moves on a minute with every reading.
type restlessClock struct{ *fakeClock }

func (c restlessClock) Now() time.Time {
	now := c.wall
	c.advance(time.Minute)
	return now
}

// Events come of age while the sweep runs. Each one it deletes must be behind its agent's mark, or
// a monitor would miss it without a reset.
func TestTheSweepMarksEveryEventItDeletes(t *testing.T) {
	s, clock, _ := testStore(t)
	ended(t, s, "marks")
	retentionWrite(t, s, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i<19)
 INSERT INTO Event(kind,agent_id,object_id,created_ms,agent_seq) SELECT 'claim_changed',a.id,'aging',?+i*30000,1000+i FROM n,Agent a`, clock.Now().Add(-eventHorizon-time.Minute).UnixMilli())
	s.clock = restlessClock{clock}
	sweep(t, s)
	left := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE object_id='aging'")
	if left == 0 || left == 20 {
		t.Fatal("want some of the events aged and some not, left:", left)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent a WHERE pruned_through+1=(SELECT MIN(agent_seq) FROM Event WHERE agent_id=a.id AND object_id='aging')") != 1 {
		t.Fatal("the mark does not stand right before the first event left")
	}
}

// The sweep lists the events before it takes the writer, and checks them again once it has it. So a
// monitor that moves in between misses nothing: an event it goes back to stays, and one it has just
// passed goes with the next sweep.
func TestTheSweepRemovesOnlyListedEventsThatNoMonitorNeeds(t *testing.T) {
	for name, cursor := range map[string]struct{ listed, held int }{
		"a monitor goes back": {1001, 1000},
		"a monitor goes on":   {1000, 1001},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			session(t, s, 1)
			retentionWrite(t, s, "DELETE FROM Event")
			retentionWrite(t, s, `WITH n(i) AS (VALUES(1000),(1001))
 INSERT INTO Event(kind,agent_id,object_id,created_ms,agent_seq) SELECT 'claim_changed',agent_id,'passed',?,i FROM n,Execution`, clock.Now().Add(-2*eventSettled).UnixMilli())
			retentionWrite(t, s, "INSERT INTO Cursor(consumer_id,execution_id,seq) SELECT 'monitor',id,? FROM Execution", cursor.listed)
			locks := 0
			ctx := withLockObserver(t.Context(), lockObserver{
				beforeLock: func() {
					if locks++; locks == 1 {
						retentionWrite(t, s, "UPDATE Cursor SET seq=?", cursor.held)
					}
				},
				afterUnlock: func(time.Duration, time.Duration) {},
			})
			if removed, err := s.Sweep(ctx); err != nil || removed["events"] != 1 {
				t.Fatal("want one of the two events removed:", removed, err)
			}
			if rowCount(t, s, "SELECT COUNT(*) FROM Event e JOIN Agent a ON a.id=e.agent_id WHERE e.agent_seq=1001 AND a.pruned_through=1000") != 1 {
				t.Fatal("want the later event kept, and the mark right before it")
			}
		})
	}
}

// SQLite allows NULL in a TEXT primary key. Such a row is left alone and stops nothing.
func TestTheSweepPassesOverAnExecutionWithoutAnID(t *testing.T) {
	s, clock, _ := testStore(t)
	ended(t, s, "none")
	ended(t, s, "valid")
	retentionWrite(t, s, "DELETE FROM Event")
	retentionWrite(t, s, "UPDATE Execution SET id=NULL WHERE session_id='none'")
	clock.advance(finishedHorizon + time.Millisecond)
	if removed := sweep(t, s); removed["executions"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE session_id='none'") != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Execution") != 1 {
		t.Fatal("want only the valid Execution removed", removed)
	}
}

// A repository counts as empty from the moment the sweep has the writer, not from when it began
// to wait for it.
func TestARepositoryIsNotEmptyBeforeTheSweepSeesIt(t *testing.T) {
	s, clock, _ := testStore(t)
	_, slow := ended(t, s, "slow")
	setUp(t, s, slow["repository_id"])
	clock.advance(finishedHorizon + time.Millisecond)
	ctx := withLockObserver(t.Context(), lockObserver{
		beforeLock:  func() { clock.advance(time.Minute) },
		afterUnlock: func(time.Duration, time.Duration) {},
	})
	start := clock.Now()
	if removed, err := s.Sweep(ctx); err != nil || removed["agents"] != 1 {
		t.Fatal(removed, err)
	}
	// The second transaction retires the mailbox.
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE empty_since_ms=?", start.Add(2*time.Minute).UnixMilli()) != 1 {
		t.Fatal("the repository's empty time is not when its last mailbox retired")
	}
}

// Whichever statement fails, the sweep reports it, leaves no step half done and no
// Execution removed before its mailbox retired, and the next sweep finishes the work.
func TestASweepThatFailsAnywhereIsFinishedByTheNext(t *testing.T) {
	for at := 1; ; at++ {
		s, clock, file := testStore(t)
		_, first := ended(t, s, "first")
		setUp(t, s, first["repository_id"])
		_, silent := ended(t, s, "silent")
		retentionWrite(t, s, "INSERT INTO Cursor(consumer_id,execution_id,seq) SELECT session_id,id,0 FROM Execution")
		clock.advance(finishedHorizon + time.Millisecond)
		retentionWrite(t, s, "INSERT INTO Repository(id,root_commit,empty_since_ms) VALUES('empty','',?)", clock.Now().Add(-finishedHorizon).UnixMilli())
		retentionWrite(t, s, "INSERT INTO Event(kind,agent_id,object_id,created_ms,agent_seq) SELECT 'claim_changed',id,'o',0,1000 FROM Agent")
		f := installFaultDriver(t, s, file)
		f.at = at
		removed, err := s.Sweep(t.Context())
		f.at = 0
		if err == nil {
			if at == 1 || removed["executions"] != 2 || removed["agents"] != 2 || removed["repositories"] != 2 {
				t.Fatalf("the sweep without a fault, after %d with one: %v", at-1, removed)
			}
			return
		}
		if !errors.Is(err, errStorageFault) || removed != nil {
			t.Fatalf("fault %d: %v %v", at, removed, err)
		}
		if rowCount(t, s, "SELECT COUNT(*) FROM Execution") != rowCount(t, s, "SELECT COUNT(*) FROM Cursor") {
			t.Fatalf("fault %d left an Execution half removed", at)
		}
		if n := rowCount(t, s, "SELECT COUNT(*) FROM Agent a WHERE (a.pruned_through=1000)=EXISTS(SELECT 1 FROM Event WHERE agent_id=a.id)"); n != 0 {
			t.Fatalf("fault %d split an event's removal from its mark for %d mailboxes", at, n)
		}
		live := rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE retired_ms IS NULL")
		undated := rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE empty_since_ms IS NULL")
		if live != undated || live == 1 {
			t.Fatalf("fault %d split the retirement: %d live mailboxes, %d repositories not dated empty", at, live, undated)
		}
		if live != 0 && (rowCount(t, s, "SELECT COUNT(*) FROM Execution") != 2 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id='empty'") != 1) {
			t.Fatalf("fault %d let a later step run before the mailboxes retired", at)
		}
		if _, err = s.Sweep(t.Context()); err != nil {
			t.Fatalf("the sweep after fault %d: %v", at, err)
		}
		if rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Execution)+(SELECT COUNT(*) FROM Cursor)+(SELECT COUNT(*) FROM Agent WHERE retired_ms IS NULL)+(SELECT COUNT(*) FROM Repository WHERE id IN ('empty',?))", silent["repository_id"]) != 0 {
			t.Fatalf("the sweep after fault %d left work", at)
		}
	}
}
