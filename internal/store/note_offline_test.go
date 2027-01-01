package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

func stoppedNoteFixture(t *testing.T) (file string, handoff, preference noteHead) {
	t.Helper()
	s, file := mutationFixture(t)
	handoff = addMaintenanceHistory(t, s, noteOwner{id: "r"}, "private-handoff", 10, 20)
	preference = addMaintenanceHistory(t, s, noteOwner{id: "a", preferences: true}, "private-preference", 10, 20)
	execAll(t, s, `UPDATE NotePolicy SET recent_limit=2,count_generation=1,count_pending=1`, `INSERT INTO RestoreMarker VALUES(1,100)`)
	s = restart(t, s, file, s.clock)
	if !s.Restored() {
		t.Fatal("fixture did not start as a restored copy")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return file, handoff, preference
}

func stoppedNoteFixtureDB(t *testing.T, file string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitefile.URI(file)+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func stoppedNoteFixtureExec(t *testing.T, db *sql.DB, stmt string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func stoppedNoteFixtureCount(t *testing.T, db *sql.DB, stmt string, args ...any) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), stmt, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func reconcileStoppedNoteFixture(t *testing.T, file string, limits NoteLimits) {
	t.Helper()
	preview, err := ReconcileStoppedNotes(t.Context(), file, limits, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := ReconcileStoppedNotes(t.Context(), file, limits, preview.Reviewed)
	if err != nil || !result.Applied {
		t.Fatalf("apply = %+v, %v", result, err)
	}
}

func TestStoppedNoteReviewValidatesOptionsBeforeOpeningFiles(t *testing.T) {
	validLimits := NoteLimits{Days: 30, Versions: 100}
	if _, err := ReconcileStoppedNotes(t.Context(), "", NoteLimits{}, ""); err == nil || !strings.Contains(err.Error(), "1–30 days") {
		t.Fatalf("bad note limits = %v", err)
	}
	if _, err := ReconcileStoppedNotes(t.Context(), "", validLimits, strings.Repeat("A", 64)); err == nil || !strings.Contains(err.Error(), "reviewed value") {
		t.Fatalf("bad review digest = %v", err)
	}
	for _, scope := range []StoppedNoteScope{{}, {All: true, Discard: true}, {AccountID: "a", RepositoryID: "r"}} {
		if _, err := ReopenStoppedNotes(t.Context(), "", scope, ""); err == nil || !strings.Contains(err.Error(), "select one") {
			t.Fatalf("bad scope %+v = %v", scope, err)
		}
	}
}

func TestStoppedNoteReconcileInstallsLimitsOnceAndPreservesMissedLimits(t *testing.T) {
	file, _, _ := stoppedNoteFixture(t)
	db := stoppedNoteFixtureDB(t, file)
	if _, err := ReopenStoppedNotes(t.Context(), file, StoppedNoteScope{All: true}, ""); err == nil || !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("reopen before policy review = %v", err)
	}
	limits := NoteLimits{Days: 7, Versions: 1}
	preview, err := ReconcileStoppedNotes(t.Context(), file, limits, "")
	if err != nil || len(preview.Reviewed) != 64 || preview.Applied || preview.Days != 7 || preview.Versions != 1 ||
		!preview.RecoveryPending || len(preview.Scopes) != 4 || preview.PriorLimits == nil || *preview.PriorLimits != (NoteLimits{Days: 30, Versions: 2}) {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if count := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NotePolicy WHERE age_days=30 AND recent_limit=2
 AND count_generation=1 AND count_pending=1 AND recovery_pending=1`); count != 1 {
		t.Fatal("preview changed the copied policy")
	}
	_, err = ReconcileStoppedNotes(t.Context(), file, NoteLimits{Days: 8, Versions: 1}, preview.Reviewed)
	if err == nil || !strings.Contains(err.Error(), "reviewed") {
		t.Fatalf("review digest accepted new limits: %v", err)
	}
	result, err := ReconcileStoppedNotes(t.Context(), file, limits, preview.Reviewed)
	if err != nil || !result.Applied || result.RecoveryPending {
		t.Fatalf("apply = %+v, %v", result, err)
	}
	if count := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NotePolicy WHERE age_days=7 AND recent_limit=1
 AND count_generation=2 AND count_pending=0 AND recovery_pending=0 AND age_cutoff_ms=committed_day_ms-7*86400000`); count != 1 {
		t.Fatal("reviewed policy did not complete the sweep for isolated notes")
	}
	if count := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteCountLimit WHERE
 (recent_limit=2 AND count_generation=1) OR (recent_limit=1 AND count_generation=2)`); count != 2 {
		t.Fatal("reconciliation lost the copied tightening")
	}
	if _, err := ReconcileStoppedNotes(t.Context(), file, limits, preview.Reviewed); err == nil || !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("second reconciliation = %v", err)
	}
}

func TestStoppedNoteReconcileDoesNotDeferTheNextStartupLimit(t *testing.T) {
	file, _, _ := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 100})
	s, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// No maintenance worker has run since the offline reconciliation.
	checkNoteLimits(t, s, NoteLimits{Versions: 90}, NoteLimits{Days: 30, Versions: 90})
	if count(t, s, `SELECT count(*) FROM NoteCountLimit WHERE
 (recent_limit=2 AND count_generation=1) OR (recent_limit=90 AND count_generation=2)`) != 2 {
		t.Fatal("the startup limit lost the tighter obligation on isolated history")
	}
}

func TestStoppedNoteReconcileKeepsSweepForEligibleStaleHistory(t *testing.T) {
	file, _, _ := stoppedNoteFixture(t)
	db := stoppedNoteFixtureDB(t, file)
	stoppedNoteFixtureExec(t, db, `UPDATE RepositoryNoteScope SET isolated=0 WHERE repository_id='r'`)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 100})
	if got := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NotePolicy WHERE count_pending=1 AND count_generation=1 AND recovery_pending=0`); got != 1 {
		t.Fatal("an eligible note lost its pending count compaction")
	}
}

func TestStoppedNoteReopenOnlyEmptyScopesAndBindsReviewedAccess(t *testing.T) {
	file, handoff, preference := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 100})
	db := stoppedNoteFixtureDB(t, file)
	if count := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NotePolicy WHERE recent_limit=100 AND count_generation=1 AND count_pending=0`); count != 1 {
		t.Fatal("a reviewed raise lost the generation or kept an empty sweep open")
	}
	if _, err := ReopenStoppedNotes(t.Context(), file, StoppedNoteScope{RepositoryID: "r"}, ""); err == nil || !strings.Contains(err.Error(), "holds notes") {
		t.Fatalf("reopening a populated scope without discard = %v", err)
	}
	all := StoppedNoteScope{All: true}
	preview, err := ReopenStoppedNotes(t.Context(), file, all, "")
	if err != nil || len(preview.Scopes) != 4 || len(preview.Reviewed) != 64 {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	raw, err := json.Marshal(preview)
	if err != nil || strings.Contains(string(raw), "private-handoff") || strings.Contains(string(raw), "private-preference") {
		t.Fatalf("preview exposed note keys: %s (%v)", raw, err)
	}
	stoppedNoteFixtureExec(t, db, `INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES('a','r2','rw')`)
	if _, err := ReopenStoppedNotes(t.Context(), file, all, preview.Reviewed); err == nil || !strings.Contains(err.Error(), "reviewed") {
		t.Fatalf("access change did not invalidate the review: %v", err)
	}
	preview, err = ReopenStoppedNotes(t.Context(), file, all, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := ReopenStoppedNotes(t.Context(), file, all, preview.Reviewed)
	if err != nil || !result.Applied {
		t.Fatalf("reopen = %+v, %v", result, err)
	}
	if repos := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r2' AND isolated=0
 AND mcp_read=0 AND mcp_update=0 AND sharing_review=1`); repos != 1 {
		t.Fatal("empty repository did not reopen with sharing off")
	}
	if people := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM AccountNoteScope WHERE account_id='b' AND isolated=0`); people != 1 {
		t.Fatal("empty account did not reopen")
	}
	if count := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM ScopedNote WHERE id IN (?,?)`, handoff.id, preference.id); count != 2 {
		t.Fatal("bulk empty reopen discarded populated notes")
	}
	if repos := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r' AND isolated=1`); repos != 1 {
		t.Fatal("bulk empty reopen exposed populated repository")
	}
	if people := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM AccountNoteScope WHERE account_id='a' AND isolated=1`); people != 1 {
		t.Fatal("bulk empty reopen exposed populated account")
	}
}

func TestStoppedNoteDiscardAuditsOneScopeAndRollsBackOnFailedReopen(t *testing.T) {
	file, handoff, preference := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 2})
	db := stoppedNoteFixtureDB(t, file)
	scope := StoppedNoteScope{RepositoryID: "r", Discard: true}
	preview, err := ReopenStoppedNotes(t.Context(), file, scope, "")
	if err != nil || len(preview.Scopes) != 1 || preview.Scopes[0].Decision != "discard_and_reopen" {
		t.Fatalf("discard preview = %+v, %v", preview, err)
	}
	stoppedNoteFixtureExec(t, db, `CREATE TRIGGER test_fail_reopen BEFORE UPDATE OF isolated ON RepositoryNoteScope
 WHEN NEW.isolated=0 BEGIN SELECT RAISE(ABORT,'test reopen failure'); END`)
	if _, err := ReopenStoppedNotes(t.Context(), file, scope, preview.Reviewed); err == nil {
		t.Fatal("failed scope update reported a successful discard")
	}
	if notes := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteRevision WHERE note_id=?`, handoff.id); notes != 2 {
		t.Fatal("a failed reopening lost the note revisions")
	}
	if audit := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteDeletion WHERE note_id=?`, handoff.id); audit != 0 {
		t.Fatal("a failed reopening published a deletion audit")
	}
	stoppedNoteFixtureExec(t, db, `DROP TRIGGER test_fail_reopen`)
	result, err := ReopenStoppedNotes(t.Context(), file, scope, preview.Reviewed)
	if err != nil || !result.Applied {
		t.Fatalf("retry = %+v, %v", result, err)
	}
	if notes := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteRevision WHERE note_id=?`, handoff.id); notes != 0 {
		t.Fatal("named discard left revisions in the reopened scope")
	}
	if audit := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteDeletion WHERE note_id=? AND action='purge' AND actor_id='owner'`, handoff.id); audit != 1 {
		t.Fatal("named discard did not retain the deletion audit")
	}
	if other := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM ScopedNote WHERE id=?`, preference.id); other != 1 {
		t.Fatal("named discard affected another scope")
	}
}

func TestStoppedNoteReopenSkipsPendingScopes(t *testing.T) {
	file, _, _ := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 2})
	db := stoppedNoteFixtureDB(t, file)
	stoppedNoteFixtureExec(t, db, `UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id='r2'`)
	if _, err := ReopenStoppedNotes(t.Context(), file, StoppedNoteScope{RepositoryID: "r2", Discard: true}, ""); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("explicitly reopening a pending scope = %v", err)
	}
	all := StoppedNoteScope{All: true}
	preview, err := ReopenStoppedNotes(t.Context(), file, all, "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := ReopenStoppedNotes(t.Context(), file, all, preview.Reviewed)
	if err != nil || !result.Applied {
		t.Fatalf("bulk apply = %+v, %v", result, err)
	}
	if pending := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r2' AND isolated=1 AND pending='purge'`); pending != 1 {
		t.Fatal("bulk empty reopen changed a pending purge")
	}
	if empty := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM AccountNoteScope WHERE account_id='b' AND isolated=0`); empty != 1 {
		t.Fatal("a pending purge held up a different empty account")
	}
	if _, err := ReopenStoppedNotes(t.Context(), file, StoppedNoteScope{AccountID: "b"}, ""); err == nil || !strings.Contains(err.Error(), "not isolated") {
		t.Fatalf("named reopen of an already open scope = %v", err)
	}
	preview, err = ReopenStoppedNotes(t.Context(), file, all, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReopenStoppedNotes(t.Context(), file, all, preview.Reviewed); err == nil || !strings.Contains(err.Error(), "no isolated notes scope is eligible") {
		t.Fatalf("bulk apply without an eligible scope = %v", err)
	}
}

func TestStoppedNoteApplyFailuresLeaveTheReviewedStateIntact(t *testing.T) {
	for _, command := range []string{"reconcile", "reopen"} {
		t.Run(command, func(t *testing.T) {
			file, handoff, _ := stoppedNoteFixture(t)
			limits := NoteLimits{Days: 7, Versions: 1}
			scope := StoppedNoteScope{All: true}
			if command == "reopen" {
				reconcileStoppedNoteFixture(t, file, limits)
				limits = NoteLimits{}
				scope = StoppedNoteScope{RepositoryID: "r", Discard: true}
			}
			path, err := resolveDatabasePath(file, filepath.Abs, filepath.EvalSymlinks)
			if err != nil {
				t.Fatal(err)
			}
			state := &Store{db: stoppedNoteFixtureDB(t, file)}
			const tables = "NotePolicy NoteCountLimit RepositoryNoteScope AccountNoteScope ScopedNote NoteRevision NoteDeletion"
			before := tableState(t, state, tables)
			fault := &storageFault{}
			db, err := sql.Open(registerFaultDriver(fault), sqlitefile.URI(path)+"?mode=rw")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			var preview StoppedNoteReview
			if err := stoppedNoteTransaction(t.Context(), db, path, false, func(tx *transaction, target stoppedNoteTarget) error {
				var err error
				preview, err = tx.reviewStoppedNotes(target, command, limits, scope, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var report StoppedNoteReview
			apply := func() error {
				return stoppedNoteTransaction(t.Context(), db, path, true, func(tx *transaction, target stoppedNoteTarget) error {
					var err error
					report, err = tx.reviewStoppedNotes(target, command, limits, scope, preview.Reviewed)
					return err
				})
			}
			everyMaintenanceFault(t, fault, apply, func() {
				t.Helper()
				if got := tableState(t, state, tables); got != before {
					t.Fatal("an offline storage failure changed the reviewed policy, scope, note or audit")
				}
			})
			if err := apply(); err != nil || !report.Applied {
				t.Fatalf("retry after removing the fault = %+v, %v", report, err)
			}
			if command == "reopen" {
				if n := stoppedNoteFixtureCount(t, state.db, `SELECT count(*) FROM NoteDeletion WHERE note_id=? AND action='purge'`, handoff.id); n != 1 {
					t.Fatalf("successful retry left %d deletion audits", n)
				}
			} else if n := stoppedNoteFixtureCount(t, state.db, `SELECT count(*) FROM NotePolicy WHERE age_days=7 AND recent_limit=1 AND recovery_pending=0`); n != 1 {
				t.Fatal("successful retry did not record the reviewed policy")
			}
		})
	}
}

func TestStoppedNoteApplyRejectsAnIgnoredPolicyOrScopeUpdate(t *testing.T) {
	file, handoff, _ := stoppedNoteFixture(t)
	db := stoppedNoteFixtureDB(t, file)
	limits := NoteLimits{Days: 7, Versions: 1}
	preview, err := ReconcileStoppedNotes(t.Context(), file, limits, "")
	if err != nil {
		t.Fatal(err)
	}
	stoppedNoteFixtureExec(t, db, `CREATE TRIGGER test_ignore_policy BEFORE UPDATE OF recovery_pending ON NotePolicy BEGIN SELECT RAISE(IGNORE); END`)
	if _, err := ReconcileStoppedNotes(t.Context(), file, limits, preview.Reviewed); err == nil || !strings.Contains(err.Error(), "changed before reconciliation") {
		t.Fatalf("ignored policy update = %v", err)
	}
	if n := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM NoteCountLimit WHERE count_generation>1`); n != 0 {
		t.Fatal("ignored policy update created a tightening")
	}
	stoppedNoteFixtureExec(t, db, `DROP TRIGGER test_ignore_policy`)
	reconcileStoppedNoteFixture(t, file, limits)
	scope := StoppedNoteScope{RepositoryID: "r", Discard: true}
	preview, err = ReopenStoppedNotes(t.Context(), file, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	stoppedNoteFixtureExec(t, db, `CREATE TRIGGER test_ignore_scope BEFORE UPDATE OF isolated ON RepositoryNoteScope BEGIN SELECT RAISE(IGNORE); END`)
	if _, err := ReopenStoppedNotes(t.Context(), file, scope, preview.Reviewed); err == nil || !strings.Contains(err.Error(), "changed before reopening") {
		t.Fatalf("ignored scope update = %v", err)
	}
	if n := stoppedNoteFixtureCount(t, db, `SELECT count(*) FROM ScopedNote WHERE id=?`, handoff.id); n != 1 {
		t.Fatal("ignored scope update lost a handoff")
	}
}
