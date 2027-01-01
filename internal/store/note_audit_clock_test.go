package store

import (
	"testing"
	"time"
)

func TestNoteAuditSurvivesClockRollback(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	first := d.create("release", "one")
	second := d.create("follow-up", "two")
	account, err := d.s.ConsoleSessionAccount(t.Context(), d.p.SessionDigest)
	if err != nil {
		t.Fatal(err)
	}
	day := maintenancePolicy(t, d.s).dayMS
	d.clock.wall = d.clock.wall.Add(-31 * 24 * time.Hour)
	d.p = consoleTestPrincipal(t, d.s, account)
	d.must("delete", d.change(first))
	preview := d.must("purge/preview", NoteRequest{})
	d.must("purge", NoteRequest{Stream: d.s.stream, CreationGeneration: preview["creation_generation"].(string)})
	if err := d.s.expireNoteAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, d.s, "SELECT count(*) FROM NoteDeletion WHERE note_id IN (?,?) AND deleted_ms=?", first, second, day) != 2 {
		t.Fatal("cleanup lost fresh deletion evidence after a clock rollback")
	}
	// The floor survives a restart. The two entries still age out at 30 days.
	s := restart(t, d.s, d.file, d.clock)
	expire := func(at int64, want int) {
		t.Helper()
		d.clock.wall = time.UnixMilli(at)
		if err := s.advanceNotesAutomatically(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := s.expireNoteAudit(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := count(t, s, "SELECT count(*) FROM NoteDeletion"); got != want {
			t.Fatalf("at %d there are %d audit entries, want %d", at, got, want)
		}
	}
	expire(day+30*noteDayMS-1, 2)
	expire(day+30*noteDayMS, 0)
}

func TestNoteRetirementAuditSurvivesClockRollback(t *testing.T) {
	s, clock, _ := testStore(t)
	_, out := ended(t, s, "rollback")
	repo := out["repository_id"].(string)
	recordHandoffs(t, s, repo, 2)
	clock.wall = clock.wall.Add(-31 * 24 * time.Hour)
	call(t, s, "forget", Request{RepositoryID: repo})
	if err := s.expireNoteAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM NoteDeletion WHERE action='retire' AND actor_id='owner'") != 2 {
		t.Fatal("cleanup lost the retirement audit after a clock rollback")
	}
}

func TestStoppedNoteDiscardUsesTheCommittedDayAfterRollback(t *testing.T) {
	file, handoff, _ := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 2})
	db := stoppedNoteFixtureDB(t, file)
	future := time.Now().UTC().Truncate(24 * time.Hour).Add(31 * 24 * time.Hour).UnixMilli()
	var day int64
	if err := db.QueryRowContext(t.Context(), `UPDATE NotePolicy SET committed_day_ms=max(committed_day_ms,?)
 WHERE id=1 RETURNING committed_day_ms`, future).Scan(&day); err != nil {
		t.Fatal(err)
	}
	scope := StoppedNoteScope{RepositoryID: "r", Discard: true}
	preview, err := ReopenStoppedNotes(t.Context(), file, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReopenStoppedNotes(t.Context(), file, scope, preview.Reviewed); err != nil {
		t.Fatal(err)
	}
	if stoppedNoteFixtureCount(t, db, "SELECT count(*) FROM NoteDeletion WHERE note_id=? AND action='purge' AND deleted_ms=?", handoff.id, day) != 1 {
		t.Fatal("discard predated the committed day")
	}
}
