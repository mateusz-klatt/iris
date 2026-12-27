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
	for name, writes := range map[string][]string{
		"message":  {message + old + ",'','',0)"},
		"delivery": {message + live + ",'','',0)", delivery + old + ",1 FROM Execution WHERE id=" + live},
		"ack":      {message + live + ",'','',0)", delivery + live + ",1 FROM Execution WHERE id=" + live, "INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms) VALUES('d'," + old + ",1,0)"},
		"claim":    {"INSERT INTO Claim(execution_id,repository_id,kind,path,origin,boot_epoch) SELECT id,repository_id,'exact','f','explicit',1 FROM Execution WHERE id=" + old},
		"child":    {"UPDATE Execution SET parent_id=" + old + " WHERE id=" + live},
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
				ctx := t.Context()
				if listed {
					locks := 0
					ctx = withLockObserver(ctx, lockObserver{
						beforeLock: func() {
							// The first lock is the history's, the second the first Execution's.
							if locks++; locks == 2 {
								refer()
							}
						},
						afterUnlock: func(time.Duration, time.Duration) {},
					})
				} else {
					refer()
				}
				removed, err := s.Sweep(ctx)
				if err != nil || removed["executions"] != 1 {
					t.Fatalf("want only the unnamed Execution removed: %v %v", removed, err)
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
	// The history, three Executions, the mailboxes, one batch of connector credentials.
	want := []int{3, 2, 1, 0, 0, 0}
	if len(left) != len(want) {
		t.Fatalf("Executions left after each transaction: %v, want %v", left, want)
	}
	for i := range want {
		if left[i] != want[i] {
			t.Fatalf("Executions left after each transaction: %v, want %v", left, want)
		}
	}
}

// Whichever statement fails, the sweep reports it, leaves no Execution half removed and no
// mailbox retired without its repository step, and the next sweep finishes the work.
func TestASweepThatFailsAnywhereIsFinishedByTheNext(t *testing.T) {
	for at := 1; ; at++ {
		s, clock, file := testStore(t)
		ended(t, s, "first")
		ended(t, s, "second")
		retentionWrite(t, s, "INSERT INTO Cursor(consumer_id,execution_id,seq) SELECT session_id,id,0 FROM Execution")
		clock.advance(finishedHorizon + time.Millisecond)
		retentionWrite(t, s, "INSERT INTO Repository(id,root_commit,empty_since_ms) VALUES('empty','',?)", clock.Now().Add(-finishedHorizon).UnixMilli())
		f := installFaultDriver(t, s, file)
		f.at = at
		removed, err := s.Sweep(t.Context())
		f.at = 0
		if err == nil {
			if at == 1 || removed["executions"] != 2 || removed["agents"] != 2 || removed["repositories"] != 1 {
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
		live := rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE retired_ms IS NULL")
		empty := rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id='empty'")
		if live != 2*empty {
			t.Fatalf("fault %d split the mailbox step: %d live mailboxes, %d empty repositories", at, live, empty)
		}
		if _, err = s.Sweep(t.Context()); err != nil {
			t.Fatalf("the sweep after fault %d: %v", at, err)
		}
		if rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Execution)+(SELECT COUNT(*) FROM Cursor)+(SELECT COUNT(*) FROM Agent WHERE retired_ms IS NULL)+(SELECT COUNT(*) FROM Repository WHERE id='empty')") != 0 {
			t.Fatalf("the sweep after fault %d left work", at)
		}
	}
}
