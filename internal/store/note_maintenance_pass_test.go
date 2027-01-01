package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// everyMaintenanceFault fails each storage step of one pass in turn, from its look at a snapshot to the
// commit of its writer. everyStorageFault would stop at the end of that look.
func everyMaintenanceFault(t *testing.T, fault *storageFault, pass func() error, check func()) {
	t.Helper()
	fault.trace, fault.onBegin = nil, func() { fault.discover = true }
	err := pass()
	steps := slices.Clone(fault.trace)
	fault.discover, fault.onBegin = false, nil
	if !errors.Is(err, errStorageFault) {
		t.Fatalf("discovery returned %v after %d steps", err, len(steps))
	}
	check()
	for i, step := range steps {
		fault.at, fault.count = i+1, 0
		err := pass()
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("storage step %d of %d (%s) returned %v", i+1, len(steps), step, err)
		}
		check()
	}
}

// A storage failure at any step of a pass comes back and changes nothing. The next pass does the work, and
// the one after it finds nothing to do and leaves the writer alone.
func TestNoteMaintenanceCatchesUpAfterAStorageFailure(t *testing.T) {
	sweepNotes := func(s *Store, ctx context.Context) error { _, err := s.sweepNotes(ctx); return err }
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Store, *fakeClock, notePolicy)
		pass  func(*Store, context.Context) error
		done  string
	}{
		{"an old version", func(t *testing.T, s *Store, _ *fakeClock, p notePolicy) {
			addMaintenanceHistory(t, s, noteOwner{id: "r"}, "old", p.cutoffMS-2, p.cutoffMS-1, p.dayMS)
		}, sweepNotes, `SELECT (SELECT count(*)=2 AND min(sequence)=2 AND max(sequence)=3 FROM NoteRevision)
 AND (SELECT floor_ms FROM ScopedNote)=(SELECT age_cutoff_ms FROM NotePolicy)`},
		{"versions above a lower limit", func(t *testing.T, s *Store, _ *fakeClock, p notePolicy) {
			addMaintenanceHistory(t, s, noteOwner{id: "a", preferences: true}, "busy", p.dayMS-3, p.dayMS-2, p.dayMS-1)
			execAll(t, s, `UPDATE NotePolicy SET recent_limit=1,count_generation=1,count_pending=1`)
		}, sweepNotes, `SELECT (SELECT count(*)=2 AND min(sequence)=2 AND max(sequence)=3 FROM NoteRevision)
 AND (SELECT count_pending FROM NotePolicy)=0`},
		{"a lower limit that no note exceeds", func(t *testing.T, s *Store, _ *fakeClock, _ notePolicy) {
			execAll(t, s, `UPDATE NotePolicy SET recent_limit=1,count_generation=1,count_pending=1`)
		}, sweepNotes, `SELECT count_pending=0 FROM NotePolicy`},
		{"a purge", func(t *testing.T, s *Store, _ *fakeClock, p notePolicy) {
			addMaintenanceHistory(t, s, noteOwner{id: "r"}, "purged", p.dayMS-1, p.dayMS)
			execAll(t, s, `INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 SELECT id,'a',last_recorded_ms,'purge' FROM ScopedNote`,
				`UPDATE RepositoryNoteScope SET pending='purge',generation='accepted' WHERE repository_id='r'`)
		}, sweepNotes, `SELECT (SELECT count(*) FROM ScopedNote)+(SELECT count(*) FROM NoteRevision)=0
 AND (SELECT count(*) FROM NoteDeletion)=1
 AND (SELECT pending='' AND generation<>'accepted' FROM RepositoryNoteScope WHERE repository_id='r')`},
		{"an old audit entry", func(t *testing.T, s *Store, _ *fakeClock, p notePolicy) {
			retentionWrite(t, s, `INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action) VALUES('gone','a',?,'delete')`,
				p.dayMS-30*noteDayMS)
		}, (*Store).expireNoteAudit, `SELECT count(*)=0 FROM NoteDeletion`},
		{"a new day", func(_ *testing.T, _ *Store, clock *fakeClock, p notePolicy) {
			clock.wall = time.UnixMilli(p.dayMS + noteDayMS)
		}, (*Store).advanceNotesAutomatically, `SELECT committed_day_ms/86400000=20834 AND age_cutoff_ms/86400000=20804 FROM NotePolicy`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, file := testStore(t)
			execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
				`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`)
			tc.setup(t, s, clock, maintenancePolicy(t, s))
			const tables = "NotePolicy NoteCountLimit RepositoryNoteScope AccountNoteScope ScopedNote NoteRevision NoteDeletion"
			before := tableState(t, s, tables)
			fault := installFaultDriver(t, s, file)
			pass := func() error { return tc.pass(s, t.Context()) }

			everyMaintenanceFault(t, fault, pass, func() {
				t.Helper()
				if tableState(t, s, tables) != before {
					t.Fatal("a failed pass left something behind")
				}
			})
			if err := pass(); err != nil || rowCount(t, s, tc.done) != 1 {
				t.Fatalf("the next pass did not do the work: %v\n%s", err, tableState(t, s, tables))
			}
			after := tableState(t, s, tables)
			fault.trace = nil
			if err := pass(); err != nil || tableState(t, s, tables) != after || slices.Contains(fault.trace, "BEGIN IMMEDIATE") {
				t.Fatalf("an idle pass wrote something: %v, %v", err, fault.trace)
			}
		})
	}
}

// The day can end between the look at the audit and the deletion. Until the next day is recorded no entry
// is old enough for certain, so it stays.
func TestAnAuditEntryStaysWhenTheDayEndsBeforeItsDeletion(t *testing.T) {
	s, clock, _ := testStore(t)
	start := maintenancePolicy(t, s)
	retentionWrite(t, s, `INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action) VALUES('gone','a',?,'delete')`,
		start.dayMS-30*noteDayMS)
	writers := 0
	ctx := withLockObserver(t.Context(), lockObserver{
		beforeLock: func() {
			writers++
			clock.wall = time.UnixMilli(start.dayMS + noteDayMS)
		},
		afterUnlock: func(time.Duration, time.Duration) {},
	})
	if err := s.expireNoteAudit(ctx); err != nil || writers != 1 || rowCount(t, s, "SELECT count(*) FROM NoteDeletion") != 1 {
		t.Fatalf("after midnight the entry did not stay: %v, %d writers", err, writers)
	}
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.expireNoteAudit(t.Context()); err != nil || rowCount(t, s, "SELECT count(*) FROM NoteDeletion") != 0 {
		t.Fatalf("the new day did not remove the entry: %v", err)
	}
}

// A clock far ahead would end the history of every note at once. The hub keeps the day it has, says so once
// an hour until an operator confirms the new one, and goes on with the rest of its work.
func TestNoteMaintenanceDoesNotBelieveADayFarAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(filepath.Join(t.TempDir(), "notes.db"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		s.stopCheckpointer()
		execAll(t, s, `UPDATE NotePolicy SET committed_day_ms=committed_day_ms-31*86400000,age_cutoff_ms=age_cutoff_ms-31*86400000`,
			`INSERT INTO Repository(id,root_commit) VALUES('purging','root')`,
			`UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id='purging'`)
		start := maintenancePolicy(t, s)

		var log syncLog
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.RunNoteMaintenance(ctx, time.Minute, &log)
		}()
		defer func() {
			cancel()
			<-done
		}()
		const warning = "iris: note day maintenance: note day 2000-01-01 follows committed day 1999-12-01 by more than the retention limit; confirmation required\n"
		synctest.Sleep(59 * time.Minute)
		if got := log.String(); got != warning {
			t.Fatalf("the first hour logged %q", got)
		}
		if got := maintenancePolicy(t, s); got != start {
			t.Fatalf("the policy took the day over: %+v", got)
		}
		if rowCount(t, s, "SELECT count(*) FROM RepositoryNoteScope WHERE pending='purge'") != 0 {
			t.Fatal("the day held up a purge")
		}
		synctest.Sleep(2 * time.Minute)
		if got := log.String(); got != warning+warning {
			t.Fatalf("the second hour logged %q", got)
		}

		today := start.dayMS + 31*noteDayMS
		if changed, err := confirmMaintenanceDay(t, s, noteDayConfirmation{s.stream, start.dayMS, today}); !changed || err != nil {
			t.Fatalf("confirmation changed=%t err=%v", changed, err)
		}
		synctest.Sleep(2 * time.Hour)
		if got := maintenancePolicy(t, s); got.dayMS != today || log.String() != warning+warning {
			t.Fatalf("after the confirmation: %+v, %q", got, log.String())
		}
	})
}
