package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestNoteAuditSurvivesClockRollback(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	first := d.create("release", "one")
	d.clock.advance(15 * time.Minute)
	second := d.create("follow-up", "two")
	account, err := d.s.ConsoleSessionAccount(t.Context(), d.p.SessionDigest)
	if err != nil {
		t.Fatal(err)
	}
	observed := d.clock.Now().UnixMilli()
	d.clock.wall = d.clock.wall.Add(-31 * 24 * time.Hour)
	d.p = consoleTestPrincipal(t, d.s, account)
	d.must("delete", d.change(first))
	preview := d.must("purge/preview", NoteRequest{})
	d.must("purge", NoteRequest{Stream: d.s.stream, CreationGeneration: preview["creation_generation"].(string)})
	if err := d.s.expireNoteAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, d.s, "SELECT count(*) FROM NoteDeletion WHERE note_id IN (?,?)", first, second) != 2 {
		t.Fatal("cleanup lost fresh deletion evidence after a clock rollback")
	}
	// The observation itself is lost at restart. The timestamps must survive.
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
	expire(observed+30*noteDayMS-1, 2)
	expire(observed+30*noteDayMS, 0)
}

func TestNoteRetirementAuditSurvivesClockRollback(t *testing.T) {
	s, clock, _ := testStore(t)
	_, out := ended(t, s, "rollback")
	repo := out["repository_id"].(string)
	recordHandoffs(t, s, repo, 2)
	observed := s.noteNow(maintenancePolicy(t, s).dayMS)
	clock.wall = clock.wall.Add(-31 * 24 * time.Hour)
	call(t, s, "forget", Request{RepositoryID: repo})
	if err := s.expireNoteAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM NoteDeletion WHERE action='retire' AND actor_id='owner' AND deleted_ms=?", observed) != 2 {
		t.Fatal("cleanup lost the retirement audit after a clock rollback")
	}
}

func TestNoteAuditIgnoresUnconfirmedDay(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	id := d.create("release", "one")
	day := maintenancePolicy(t, d.s).dayMS
	wall := d.clock.wall
	d.clock.wall = wall.Add(31 * 24 * time.Hour)
	d.s.noteNow(day)
	d.clock.wall = wall
	d.must("delete", d.change(id))
	if count(t, d.s, "SELECT count(*) FROM NoteDeletion WHERE note_id=? AND deleted_ms=?", id, wall.UnixMilli()) != 1 {
		t.Fatal("deletion used the unconfirmed day after a clock correction")
	}
	d.refused("list", NoteRequest{}, "temporarily_unavailable")
}

func TestNoteAuditSurvivesDayConfirmation(t *testing.T) {
	s, clock, _ := testStore(t)
	_, out := ended(t, s, "downtime")
	repo := out["repository_id"].(string)
	recordHandoffs(t, s, repo, 1)
	day := maintenancePolicy(t, s).dayMS
	clock.wall = clock.wall.Add(31 * 24 * time.Hour)
	// A genuine long downtime must not age out a deletion made while the
	// owner was still reviewing the day.
	call(t, s, "forget", Request{RepositoryID: repo})
	if changed, err := confirmMaintenanceDay(t, s, noteDayConfirmation{s.stream, day, day + 31*noteDayMS}); !changed || err != nil {
		t.Fatalf("day confirmation changed=%t err=%v", changed, err)
	}
	if err := s.expireNoteAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, s, "SELECT count(*) FROM NoteDeletion WHERE action='retire' AND deleted_ms=?", clock.Now().UnixMilli()) != 1 {
		t.Fatal("confirmation expired or backdated the fresh retirement")
	}
}

func TestMissingNotePolicyStopsUnauditedDeletion(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	id := d.create("release", "one")
	del := d.change(id)
	preview := d.must("purge/preview", NoteRequest{})
	purge := NoteRequest{Stream: d.s.stream, CreationGeneration: preview["creation_generation"].(string)}
	call(t, d.s, "end", d.office["alpha"])
	execAll(t, d.s, "DELETE FROM NotePolicy")
	for action, request := range map[string]NoteRequest{"delete": del, "purge": purge} {
		if _, err := d.do(action, request); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s without policy: %v", action, err)
		}
	}
	repo := d.repos["alpha"]
	if _, err := d.s.Call(t.Context(), "forget", Request{RepositoryID: repo}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("forget without policy: %v", err)
	}
	if count(t, d.s, "SELECT count(*) FROM ScopedNote WHERE id=?", id) != 1 ||
		count(t, d.s, "SELECT count(*) FROM Execution WHERE id=?", d.office["alpha"].ExecutionID) != 1 ||
		count(t, d.s, "SELECT count(*) FROM RepositoryNoteScope WHERE repository_id=? AND pending=''", repo) != 1 ||
		count(t, d.s, "SELECT count(*) FROM NoteDeletion") != 0 {
		t.Fatal("missing audit clock allowed a partial deletion")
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
