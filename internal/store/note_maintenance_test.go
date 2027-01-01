package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func addMaintenanceHistory(t *testing.T, s *Store, owner noteOwner, key string, stamps ...int64) noteHead {
	t.Helper()
	mutation := noteMutation{stream: s.stream, generation: currentNoteGeneration(t, s, owner), name: key}
	var head noteHead
	for _, stamp := range stamps {
		err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
			result, err := tx.saveNote(owner, mutation, noteWindow{observedMS: stamp, limit: 100},
				noteEdit{body: new("body"), author: noteAuthor{kind: "person", id: "a"}})
			head = result.head
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		mutation = noteMutation{stream: s.stream, noteID: head.id, expectedHead: head.sequence}
	}
	return head
}

func compactMaintenanceNote(t *testing.T, s *Store, w noteWindow, countPending bool) bool {
	t.Helper()
	var changed bool
	err := s.transact(t.Context(), "test_maintenance", func(tx *transaction) (err error) {
		changed, err = tx.compactNextNote(w, countPending)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func maintenanceState(t *testing.T, s *Store, id string) (int64, int64, int64, int) {
	t.Helper()
	var head, floor, generation int64
	var revisions int
	err := s.readTransact(t.Context(), func(tx *transaction) error {
		return tx.row(`SELECT n.head_sequence,n.floor_ms,n.count_generation,
 (SELECT count(*) FROM NoteRevision WHERE note_id=n.id) FROM ScopedNote n WHERE id=?`, id).
			Scan(&head, &floor, &generation, &revisions)
	})
	if err != nil {
		t.Fatal(err)
	}
	return head, floor, generation, revisions
}

func TestNoteAgeMaintenanceCompactsOnlyOneDueAccessibleNote(t *testing.T) {
	s, _ := mutationFixture(t)
	repo := noteOwner{id: "r"}
	person := noteOwner{id: "a", preferences: true}
	blocked := addMaintenanceHistory(t, s, noteOwner{id: "r2"}, "isolated", 2, 4)
	draining := addMaintenanceHistory(t, s, noteOwner{id: "b", preferences: true}, "purge", 3, 5)
	first := addMaintenanceHistory(t, s, repo, "older", 10, 20)
	second := addMaintenanceHistory(t, s, person, "newer", 11, 40)
	execAll(t, s,
		`UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id='r2'`,
		`UPDATE AccountNoteScope SET pending='purge' WHERE account_id='b'`,
	)

	w := noteWindow{observedMS: 100, cutoffMS: 20, limit: 100}
	if !compactMaintenanceNote(t, s, w, false) {
		t.Fatal("age cleanup skipped a due accessible note")
	}
	if _, _, _, count := maintenanceState(t, s, second.id); count != 2 {
		t.Fatalf("single pass changed another note, revisions=%d", count)
	}
	if sequence, floor, _, count := maintenanceState(t, s, first.id); sequence != 2 || floor != 20 || count != 1 {
		t.Fatalf("age prune: head=%d floor=%d revisions=%d", sequence, floor, count)
	}
	if !compactMaintenanceNote(t, s, w, false) {
		t.Fatal("age cleanup skipped due preference")
	}
	if sequence, floor, _, count := maintenanceState(t, s, second.id); sequence != 2 || floor != 20 || count != 2 {
		t.Fatalf("age prune: head=%d floor=%d revisions=%d", sequence, floor, count)
	}
	for _, head := range []noteHead{blocked, draining} {
		if _, floor, _, count := maintenanceState(t, s, head.id); floor != 0 || count != 2 {
			t.Fatalf("maintenance touched a closed scope: floor=%d revisions=%d", floor, count)
		}
	}
	if compactMaintenanceNote(t, s, w, false) {
		t.Fatal("no notes were due in an accessible scope")
	}
}

func TestNoteCountMaintenanceWaitsForOutstandingIsolatedScopes(t *testing.T) {
	s, _ := mutationFixture(t)
	project := addMaintenanceHistory(t, s, noteOwner{id: "r"}, "project", 10, 20, 30)
	person := addMaintenanceHistory(t, s, noteOwner{id: "a", preferences: true}, "personal", 10, 20, 30)
	execAll(t, s, `UPDATE NotePolicy SET recent_limit=1,count_generation=1,count_pending=1 WHERE id=1`,
		`UPDATE AccountNoteScope SET isolated=1 WHERE account_id='a'`)
	w := noteWindow{observedMS: 50, limit: 1, countGeneration: 1}

	if !compactMaintenanceNote(t, s, w, true) {
		t.Fatal("count cleanup skipped accessible scope")
	}
	if sequence, floor, generation, count := maintenanceState(t, s, project.id); sequence != 3 || floor != 20 || generation != 1 || count != 2 {
		t.Fatalf("count prune: head=%d floor=%d generation=%d revisions=%d", sequence, floor, generation, count)
	}
	if compactMaintenanceNote(t, s, w, true) {
		t.Fatal("count sweep completed while an isolated scope was outstanding")
	}
	assertPending := func(want bool) {
		t.Helper()
		var pending bool
		if err := s.readTransact(t.Context(), func(tx *transaction) error {
			return tx.row(`SELECT count_pending FROM NotePolicy WHERE id=1`).Scan(&pending)
		}); err != nil || pending != want {
			t.Fatalf("pending=%t want=%t err=%v", pending, want, err)
		}
	}
	assertPending(true)

	execAll(t, s, `UPDATE AccountNoteScope SET isolated=0 WHERE account_id='a'`)
	if !compactMaintenanceNote(t, s, w, true) {
		t.Fatal("cleanup did not resume after scope opened")
	}
	if _, floor, generation, count := maintenanceState(t, s, person.id); floor != 20 || generation != 1 || count != 2 {
		t.Fatalf("count prune after release: floor=%d generation=%d revisions=%d", floor, generation, count)
	}
	assertPending(true)
	if !compactMaintenanceNote(t, s, w, true) {
		t.Fatal("did not durably complete count generation")
	}
	assertPending(false)
}

func TestNoteMaintenancePropagatesReadFailure(t *testing.T) {
	s, _ := mutationFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := s.readTransact(t.Context(), func(tx *transaction) error {
		tx.ctx = ctx
		_, err := tx.nextNoteCompaction(noteWindow{}, true)
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("maintenance read error = %v", err)
	}
}

func drainMaintenanceNote(t *testing.T, s *Store) (bool, error) {
	t.Helper()
	var changed bool
	err := s.transact(t.Context(), "test_drain", func(tx *transaction) (err error) {
		changed, err = tx.drainNextNote()
		return err
	})
	return changed, err
}

func TestNotePurgeMaintenanceResumesAndRotatesOnlyOnCompletion(t *testing.T) {
	s, file := mutationFixture(t)
	repo := noteOwner{id: "r"}
	a := addMaintenanceHistory(t, s, repo, "older", 10, 20)
	b := addMaintenanceHistory(t, s, repo, "newer", 30, 40)
	execAll(t, s,
		`INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 SELECT id,'a',50,'purge' FROM ScopedNote WHERE repository_id='r'`,
		`UPDATE RepositoryNoteScope SET pending='purge',generation='accepted',
 isolated=1,mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id='r'`,
	)
	assertState := func(wantNotes int, wantGeneration, wantPending string) {
		t.Helper()
		var notes, revisions, audit int
		var generation, pending string
		var isolated, read, update, review bool
		err := s.readTransact(t.Context(), func(tx *transaction) error {
			return tx.row(`SELECT generation,pending,isolated,mcp_read,mcp_update,sharing_review,
 (SELECT count(*) FROM ScopedNote WHERE repository_id='r'),
 (SELECT count(*) FROM NoteRevision WHERE note_id IN (?,?)),
 (SELECT count(*) FROM NoteDeletion WHERE note_id IN (?,?) AND actor_id='a' AND deleted_ms=50 AND action='purge')
 FROM RepositoryNoteScope WHERE repository_id='r'`, a.id, b.id, a.id, b.id).
				Scan(&generation, &pending, &isolated, &read, &update, &review, &notes, &revisions, &audit)
		})
		if err != nil {
			t.Fatal(err)
		}
		if notes != wantNotes || revisions != wantNotes*2 || audit != 2 || pending != wantPending ||
			!isolated || read || update || !review {
			t.Fatalf("scope pending=%q notes=%d revisions=%d audit=%d isolated=%t read=%t update=%t review=%t",
				pending, notes, revisions, audit, isolated, read, update, review)
		}
		if wantGeneration == "" {
			if generation == "" || generation == "accepted" {
				t.Fatalf("completed purge kept the old generation: %q", generation)
			}
		} else if generation != wantGeneration {
			t.Fatalf("unfinished purge changed generation: %q", generation)
		}
	}
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("first drain: changed=%t err=%v", changed, err)
	}
	assertState(1, "accepted", "purge")

	s = restart(t, s, file, s.clock)
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("resumed drain: changed=%t err=%v", changed, err)
	}
	assertState(0, "", "")
	if changed, err := drainMaintenanceNote(t, s); changed || err != nil {
		t.Fatalf("completed scope drained again: changed=%t err=%v", changed, err)
	}
}

func TestNoteRetirementMaintenanceLeavesEmptyParentPending(t *testing.T) {
	s, _ := mutationFixture(t)
	person := noteOwner{id: "a", preferences: true}
	head := addMaintenanceHistory(t, s, person, "retiring", 10, 20)
	execAll(t, s, `UPDATE AccountNoteScope SET pending='retire',generation='accepted' WHERE account_id='a'`,
		`INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 SELECT id,'system',30,'retire' FROM ScopedNote WHERE account_id='a'`)
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("retirement drain: changed=%t err=%v", changed, err)
	}
	if changed, err := drainMaintenanceNote(t, s); changed || err != nil {
		t.Fatalf("empty retirement blocked the next pass: changed=%t err=%v", changed, err)
	}
	var pending, generation string
	var parent, note, revisions, audit int
	err := s.readTransact(t.Context(), func(tx *transaction) error {
		return tx.row(`SELECT pending,generation,
 (SELECT count(*) FROM ConsoleAccount WHERE id='a'),
 (SELECT count(*) FROM ScopedNote WHERE account_id='a'),
 (SELECT count(*) FROM NoteRevision WHERE note_id=?),
 (SELECT count(*) FROM NoteDeletion WHERE note_id=? AND action='retire')
 FROM AccountNoteScope WHERE account_id='a'`, head.id, head.id).
			Scan(&pending, &generation, &parent, &note, &revisions, &audit)
	})
	if err != nil || pending != "retire" || generation != "accepted" || parent != 1 || note != 0 || revisions != 0 || audit != 1 {
		t.Fatalf("pending=%q generation=%q parent=%d notes=%d revisions=%d audit=%d err=%v",
			pending, generation, parent, note, revisions, audit, err)
	}
}

func TestNoteRepositoryRetirementCompletesAtomicallyAfterRestart(t *testing.T) {
	s, clock, file := testStore(t)
	repo, _ := lostProject(t, s, clock, "retiring")
	owner := noteOwner{id: repo}
	first := addMaintenanceHistory(t, s, owner, "first", 10, 20)
	last := addMaintenanceHistory(t, s, owner, "last", 30, 40)
	clock.advance(finishedHorizon)
	ended := clock.Now().UnixMilli()
	if got := sweep(t, s); got["repositories"] != 1 {
		t.Fatalf("sweep did not start repository retirement: %v", got)
	}
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("first drain: changed=%t err=%v", changed, err)
	}
	if rowCount(t, s, `SELECT count(*) FROM ScopedNote WHERE id=?`, first.id) != 0 ||
		rowCount(t, s, `SELECT count(*) FROM Repository WHERE id=?`, repo) != 1 {
		t.Fatal("first drain did not keep the parent and remove only the first handoff")
	}

	s = restart(t, s, file, clock)
	execAll(t, s, `CREATE TRIGGER note_test_block_retirement BEFORE DELETE ON Repository
 BEGIN SELECT RAISE(ABORT,'test retirement failure'); END`)
	if changed, err := drainMaintenanceNote(t, s); changed || err == nil {
		t.Fatalf("failed finalization: changed=%t err=%v", changed, err)
	}
	if _, _, _, revisions := maintenanceState(t, s, last.id); revisions != 2 {
		t.Fatalf("failed finalization lost handoff revisions: %d", revisions)
	}
	if rowCount(t, s, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id=? AND pending='retire'`, repo) != 1 {
		t.Fatal("failed finalization changed the pending scope")
	}

	execAll(t, s, `DROP TRIGGER note_test_block_retirement`)
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("retried finalization: changed=%t err=%v", changed, err)
	}
	if rowCount(t, s, `SELECT (SELECT count(*) FROM Repository WHERE id=?1)+
 (SELECT count(*) FROM RepositoryNoteScope WHERE repository_id=?1)+
 (SELECT count(*) FROM ScopedNote WHERE repository_id=?1)+
 (SELECT count(*) FROM NoteRevision WHERE note_id IN (?2,?3))`, repo, first.id, last.id) != 0 {
		t.Fatal("retirement left the repository or its handoffs behind")
	}
	if rowCount(t, s, `SELECT count(*) FROM NoteDeletion WHERE note_id IN (?,?) AND actor_id='system' AND deleted_ms=? AND action='retire'`,
		first.id, last.id, ended) != 2 {
		t.Fatal("the resumed drain changed the retirement audit")
	}
}

func TestNotePurgeCompletionFailureRollsBackFinalDrain(t *testing.T) {
	s, _ := mutationFixture(t)
	repo := noteOwner{id: "r"}
	head := addMaintenanceHistory(t, s, repo, "last", 10)
	execAll(t, s, `UPDATE RepositoryNoteScope SET pending='purge',generation='accepted' WHERE repository_id='r'`,
		`CREATE TRIGGER note_test_block_purge BEFORE UPDATE OF pending ON RepositoryNoteScope
 WHEN OLD.repository_id='r' AND NEW.pending='' BEGIN SELECT RAISE(ABORT,'test completion failure'); END`)
	if changed, err := drainMaintenanceNote(t, s); changed || err == nil {
		t.Fatalf("failed completion: changed=%t err=%v", changed, err)
	}
	if _, _, _, count := maintenanceState(t, s, head.id); count != 1 {
		t.Fatalf("failed completion lost the revision, count=%d", count)
	}
	execAll(t, s, `DROP TRIGGER note_test_block_purge`)
	if changed, err := drainMaintenanceNote(t, s); !changed || err != nil {
		t.Fatalf("retry completion: changed=%t err=%v", changed, err)
	}
}

func maintenancePolicy(t *testing.T, s *Store) notePolicy {
	t.Helper()
	var policy notePolicy
	err := s.readTransact(t.Context(), func(tx *transaction) (err error) {
		policy, err = tx.notePolicy()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func confirmMaintenanceDay(t *testing.T, s *Store, confirmation noteDayConfirmation) (bool, error) {
	t.Helper()
	var changed bool
	err := s.transact(t.Context(), "test_confirm_day", func(tx *transaction) (err error) {
		changed, err = tx.advanceNoteDay(&confirmation)
		return err
	})
	return changed, err
}

func TestNoteDayCommitsCutoffAtomicallyAcrossRestart(t *testing.T) {
	s, clock, file := testStore(t)
	start := maintenancePolicy(t, s)
	if err := s.advanceNotesAutomatically(t.Context()); err != nil || maintenancePolicy(t, s) != start {
		t.Fatalf("same day changed policy: %v", err)
	}

	clock.wall = time.UnixMilli(start.dayMS + noteDayMS)
	execAll(t, s, `CREATE TRIGGER note_test_block_day BEFORE UPDATE OF committed_day_ms ON NotePolicy
 BEGIN SELECT RAISE(ABORT,'test day failure'); END`)
	if err := s.advanceNotesAutomatically(t.Context()); err == nil {
		t.Fatal("expected writer failure")
	}
	if got := maintenancePolicy(t, s); got != start {
		t.Fatalf("failed day transaction changed policy: %+v", got)
	}
	clock.wall = time.UnixMilli(start.dayMS)
	s = restart(t, s, file, clock)
	if got := maintenancePolicy(t, s); got != start {
		t.Fatalf("restart persisted a failed day advance: %+v", got)
	}
	execAll(t, s, `DROP TRIGGER note_test_block_day`)
	clock.wall = time.UnixMilli(start.dayMS + noteDayMS)
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.wall = time.UnixMilli(start.dayMS)
	s = restart(t, s, file, clock)
	got := maintenancePolicy(t, s)
	if got.dayMS != start.dayMS+noteDayMS || got.cutoffMS != start.cutoffMS+noteDayMS {
		t.Fatalf("durable time moved backwards after restart: %+v", got)
	}
}

func TestNoteDayConfirmationMatchesTheLiveStreamAndDates(t *testing.T) {
	s, clock, _ := testStore(t)
	start := maintenancePolicy(t, s)
	// A gap equal to the current retention limit still advances by itself.
	clock.wall = time.UnixMilli(start.dayMS + int64(start.Days)*noteDayMS)
	if changed, err := confirmMaintenanceDay(t, s, noteDayConfirmation{s.stream, start.dayMS, clock.wall.UnixMilli()}); changed {
		t.Fatal("confirmation accepted an unguarded day")
	} else {
		maintenanceDayError(t, err, "conflict", "day_changed")
	}
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatal(err)
	}
	policy := maintenancePolicy(t, s)
	if policy.dayMS != clock.wall.UnixMilli() {
		t.Fatalf("equal gap did not advance: %+v", policy)
	}

	target := policy.dayMS + int64(policy.Days+1)*noteDayMS
	clock.wall = time.UnixMilli(target)
	if err := s.advanceNotesAutomatically(t.Context()); err == nil || maintenancePolicy(t, s) != policy {
		t.Fatalf("large jump changed the durable policy: %v", err)
	}

	confirmation := noteDayConfirmation{s.stream, policy.dayMS, target}
	for _, tc := range []struct {
		wrong        noteDayConfirmation
		code, reason string
	}{
		{noteDayConfirmation{"other", policy.dayMS, target}, "stale_stream", ""},
		{noteDayConfirmation{s.stream, policy.dayMS - noteDayMS, target}, "conflict", "day_changed"},
		{noteDayConfirmation{s.stream, policy.dayMS, target - noteDayMS}, "conflict", "day_changed"},
	} {
		if changed, err := confirmMaintenanceDay(t, s, tc.wrong); changed {
			t.Fatal("stale confirmation changed the policy")
		} else {
			maintenanceDayError(t, err, tc.code, tc.reason)
		}
	}
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=1 WHERE id=1`)
	if changed, err := confirmMaintenanceDay(t, s, confirmation); changed {
		t.Fatal("manual confirmation changed the recovering policy")
	} else {
		maintenanceDayError(t, err, "conflict", "recovery_pending")
	}
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatalf("a recovering policy should pause quietly: %v", err)
	}
	if got := maintenancePolicy(t, s); got.dayMS != policy.dayMS || !got.recoveryPending {
		t.Fatalf("recovery pause was not preserved: %+v", got)
	}
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=0 WHERE id=1`)
	if changed, err := confirmMaintenanceDay(t, s, confirmation); !changed || err != nil {
		t.Fatalf("exact confirmation changed=%t err=%v", changed, err)
	}
	if got := maintenancePolicy(t, s); got.dayMS != target || got.cutoffMS != target-int64(got.Days)*noteDayMS {
		t.Fatalf("confirmation persisted the wrong day or cutoff: %+v", got)
	}
	if changed, err := confirmMaintenanceDay(t, s, confirmation); changed {
		t.Fatal("accepted the same confirmation a second time")
	} else {
		maintenanceDayError(t, err, "conflict", "day_changed")
	}
}

func maintenanceDayError(t *testing.T, err error, code, reason string) {
	t.Helper()
	consoleError(t, err, code)
	var domain *Error
	errors.As(err, &domain)
	details, _ := domain.Details.(map[string]any)
	if got, _ := details["reason"].(string); got != reason {
		t.Fatalf("reason %q, want %q", got, reason)
	}
}

func TestNoteRecoveryDoesNotObserveAnUnverifiedClock(t *testing.T) {
	s, clock, _ := testStore(t)
	start := maintenancePolicy(t, s)
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=1 WHERE id=1`)
	clock.wall = time.UnixMilli(start.dayMS + 5*noteDayMS)
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.wall = time.UnixMilli(start.dayMS)
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=0 WHERE id=1`)
	if err := s.advanceNotesAutomatically(t.Context()); err != nil || maintenancePolicy(t, s) != start {
		t.Fatalf("unverified clock affected recovered policy: %v", err)
	}
}

func TestNoteAuditExpiresInBoundedBatchesOnTheCommittedDay(t *testing.T) {
	s, clock, _ := testStore(t)
	start := maintenancePolicy(t, s)
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=1 WHERE id=1`)
	err := s.transact(t.Context(), "test_audit", func(tx *transaction) error {
		_, err := tx.execQuiet(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<=?)
 INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 SELECT printf('old-%d',i),'a',?,'purge' FROM n
 UNION ALL SELECT 'recent','a',?,'delete'`, noteAuditBatch, start.dayMS-30*noteDayMS, start.dayMS-30*noteDayMS+1)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	verify := func(wantOld int) {
		t.Helper()
		if old := count(t, s, `SELECT count(*) FROM NoteDeletion WHERE action='purge'`); old != wantOld {
			t.Fatalf("expired audit rows left=%d, want %d", old, wantOld)
		}
		if count(t, s, `SELECT count(*) FROM NoteDeletion WHERE note_id='recent'`) != 1 {
			t.Fatal("recent audit row was removed early")
		}
	}
	expire := func() {
		t.Helper()
		if err := s.expireNoteAudit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	clock.wall = time.UnixMilli(start.dayMS + noteDayMS)
	expire()
	verify(noteAuditBatch + 1)
	clock.wall = time.UnixMilli(start.dayMS)
	execAll(t, s, `UPDATE NotePolicy SET recovery_pending=0 WHERE id=1`)
	expire()
	verify(1)
	expire()
	verify(0)
	expire()
	verify(0)

	clock.wall = time.UnixMilli(start.dayMS + noteDayMS)
	expire()
	verify(0)
	if err := s.advanceNotesAutomatically(t.Context()); err != nil {
		t.Fatal(err)
	}
	expire()
	if count(t, s, `SELECT count(*) FROM NoteDeletion`) != 0 {
		t.Fatal("committing the next day did not allow audit expiry")
	}
}

func TestNoteDayDiagnosticReportsNewDaysAndLimitsRepeatedWarnings(t *testing.T) {
	var diagnostic noteDayDiagnostic
	now := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	jump := &noteDayJump{0, 31 * noteDayMS}
	if got := jump.Error(); got != "note day 1970-02-01 follows committed day 1970-01-01 by more than the retention limit; confirmation required" {
		t.Fatalf("clock warning = %q", got)
	}
	if !diagnostic.shouldLog(now, jump) || diagnostic.shouldLog(now.Add(time.Minute), jump) ||
		!diagnostic.shouldLog(now.Add(time.Hour), jump) {
		t.Fatal("an unchanged jump must be logged at most once an hour")
	}
	if !diagnostic.shouldLog(now.Add(time.Hour+time.Minute), &noteDayJump{0, 32 * noteDayMS}) ||
		!diagnostic.shouldLog(now.Add(time.Hour+time.Minute), errors.New("test storage failure")) {
		t.Fatal("a new jump or a storage fault was suppressed")
	}
}

func TestNoteMaintenanceChecksMidnightDuringCleanupBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		synctest.Sleep(time.Until(midnight) - time.Second)
		s, err := Open(filepath.Join(t.TempDir(), "notes.db"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		s.stopCheckpointer()
		start := maintenancePolicy(t, s)
		retentionWrite(t, s, `INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action)
 VALUES('old','a',?,'delete')`, start.dayMS-30*noteDayMS)
		execAll(t, s, `CREATE TRIGGER note_test_block_audit BEFORE DELETE ON NoteDeletion
 BEGIN SELECT RAISE(ABORT,'test audit failure'); END`)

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
		synctest.Wait()
		if got := log.String(); !strings.Contains(got, "note cleanup failed:") || !strings.Contains(got, "test audit failure") {
			t.Fatalf("startup did not report the failed cleanup: %q", got)
		}
		if got := maintenancePolicy(t, s); got != start {
			t.Fatalf("policy moved before midnight: %+v", got)
		}

		synctest.Sleep(time.Second)
		synctest.Wait()
		if got := maintenancePolicy(t, s); got.dayMS != midnight.UnixMilli() || got.cutoffMS != start.cutoffMS+noteDayMS {
			t.Fatalf("cleanup backoff delayed the midnight advance: %+v", got)
		}
		if got := strings.Count(log.String(), "note cleanup failed:"); got != 1 {
			t.Fatalf("midnight restarted cleanup during its backoff: %q", log.String())
		}
	})
}

func TestNoteMaintenanceRunsWhileNotesAreOff(t *testing.T) {
	s, clock, _ := testStore(t)
	prior := maintenancePolicy(t, s)
	clock.wall = time.UnixMilli(prior.dayMS + noteDayMS)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('purging','root')`)
	err := s.transact(t.Context(), "test_pending_drain", func(tx *transaction) error {
		_, err := tx.execQuiet(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<=?)
 INSERT INTO ScopedNote(id,repository_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 SELECT printf('note-%d',i),'purging','handoff',printf('note-%d',i),1,0,0 FROM n`, noteMaintenanceBatch)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, s, `UPDATE RepositoryNoteScope SET pending='purge',generation='accepted' WHERE repository_id='purging'`)
	if s.NotesEnabled() {
		t.Fatal("expected notes disabled")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	var log bytes.Buffer
	go func() {
		defer close(done)
		s.RunNoteMaintenance(ctx, time.Hour, &log)
	}()
	// An hour-long regular interval ensures the second burst uses the drain retry.
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var pending string
		err := s.readTransact(t.Context(), func(tx *transaction) error {
			return tx.row(`SELECT pending FROM RepositoryNoteScope WHERE repository_id='purging'`).Scan(&pending)
		})
		if err != nil {
			t.Fatal(err)
		}
		if pending == "" {
			break
		}
		select {
		case <-timeout.C:
			t.Fatal("startup did not drain pending purge")
		case <-tick.C:
		}
	}
	cancel()
	<-done
	if got := maintenancePolicy(t, s); got.dayMS != prior.dayMS+noteDayMS {
		t.Fatalf("disabled maintenance did not commit the day: %+v", got)
	}
	if log.Len() != 0 {
		t.Fatalf("unexpected maintenance diagnostic: %s", log.String())
	}
}
