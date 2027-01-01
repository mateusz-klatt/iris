package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The version limit goes from 100 to 2, to 1 and back to 100 around a restore, and no sweep may touch
// what was restored. What once lay behind a limit must not answer again when the scope opens. That
// holds whether the one who opens it cleans the notes first, or only ends the isolation.
func TestNoteLimitsReachARestoredScope(t *testing.T) {
	for _, clean := range []bool{true, false} {
		t.Run(fmt.Sprintf("clean=%t", clean), func(t *testing.T) {
			s, c, file := testStore(t)
			account := newSessionAccount(t, s, "person", "operator")
			person := func() context.Context { return WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account)) }
			record := func(repository, task string, versions int) (note NoteRequest, recorded []string) {
				t.Helper()
				ctx := person()
				note = NoteRequest{RepositoryID: repository}
				create := note
				create.CreationGeneration = callNote(t, s, ctx, "handoffs/list", note)["creation_generation"].(string)
				create.Stream, create.Task, create.Text = s.stream, task, "version 1"
				out := callNote(t, s, ctx, "handoffs/record", create)
				note.NoteID = out["note_id"].(string)
				for v := 2; ; v++ {
					recorded = append(recorded, out["recorded_at"].(string))
					c.advance(time.Second)
					if v > versions {
						return note, recorded
					}
					update := note
					update.Stream, update.ExpectedHead, update.Text = s.stream, int64(v-1), fmt.Sprintf("version %d", v)
					out = callNote(t, s, ctx, "handoffs/record", update)
				}
			}
			sweep := func() {
				t.Helper()
				if _, err := s.sweepNotes(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			behind := func() int {
				return count(t, s, "SELECT count(*) FROM ScopedNote n,NotePolicy p WHERE n.repository_id='new' AND n.count_generation<p.count_generation")
			}
			restored := func() (row string) {
				t.Helper()
				if err := s.db.QueryRow(`SELECT format('%d versions from %d, generation %d',count(*),n.floor_ms,n.count_generation)
 FROM ScopedNote n JOIN NoteRevision v ON v.note_id=n.id WHERE n.repository_id='old'`).Scan(&row); err != nil {
					t.Fatal(err)
				}
				return row
			}

			execAll(t, s, "INSERT INTO Repository(id,root_commit) VALUES('old','first')")
			checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
			note, recorded := record("old", "task", 4)
			checkNoteLimits(t, s, NoteLimits{Versions: 2}, NoteLimits{30, 2})

			// The copy was made before any sweep for the limit of 2. Only the review ends the freeze.
			execAll(t, s, "INSERT INTO RestoreMarker VALUES(1,100)")
			s = restart(t, s, file, c)
			checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 2})
			if _, err := s.Notes(person(), "handoffs/read", note); noteRefusal(t, err, "scope_closed")["reason"] != "isolated" {
				t.Fatal("a restored scope is open")
			}
			execAll(t, s, "UPDATE NotePolicy SET recovery_pending=0", "INSERT INTO Repository(id,root_commit) VALUES('new','second')")
			before := restored()
			sweep()

			// A project that came later keeps the next sweep busy for more than one turn. The hub stops in
			// between, and the higher limit has to wait for the rest.
			for i := range noteMaintenanceBatch + 1 {
				record("new", fmt.Sprintf("task-%d", i), 3)
			}
			checkNoteLimits(t, s, NoteLimits{Versions: 1}, NoteLimits{30, 1})
			sweep()
			s = restart(t, s, file, c)
			if n := behind(); n != 1 {
				t.Fatalf("the sweep stopped with %d notes to go, want 1", n)
			}
			checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 1})
			sweep()
			checkNoteLimits(t, s, NoteLimits{Versions: 100}, NoteLimits{30, 100})
			if n := count(t, s, "SELECT count(*) FROM NoteRevision"); behind() != 0 || n != 4+2*(noteMaintenanceBatch+1) {
				t.Fatalf("the sweep left %d notes and %d versions", behind(), n)
			}
			if after := restored(); after != before {
				t.Fatalf("a sweep changed what was restored from %q to %q", before, after)
			}

			if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
				if clean {
					head, err := tx.scopedNoteHead(noteOwner{id: "old"}, note.NoteID, "")
					if err != nil {
						return err
					}
					w, err := tx.noteWindow()
					if err != nil {
						return err
					}
					h, err := tx.noteHistory(head, w)
					if err != nil {
						return err
					}
					if err = tx.compactNote(h); err != nil {
						return err
					}
				}
				_, err := tx.execQuiet("UPDATE RepositoryNoteScope SET isolated=0 WHERE repository_id='old'")
				return err
			}); err != nil {
				t.Fatal(err)
			}

			// With a limit of 1 the newest version stayed, and what applied when the one before was recorded.
			for _, at := range recorded[:2] {
				for _, r := range []NoteRequest{{ValidAt: at}, {RecordedAt: at}, {ValidAt: at, RecordedAt: at}} {
					r.RepositoryID, r.NoteID = note.RepositoryID, note.NoteID
					e := refuseNote(t, s, person(), "handoffs/read", r, "history_expired")
					if details := e.Details.(map[string]any); details["earliest"] != recorded[2] {
						t.Fatalf("history before %v answers again, want none before %s", details["earliest"], recorded[2])
					}
				}
			}
			for want, r := range map[string]NoteRequest{"version 3": {ValidAt: recorded[2]}, "version 4": {}} {
				r.RepositoryID, r.NoteID = note.RepositoryID, note.NoteID
				if text := callNote(t, s, person(), "handoffs/read", r)["untrusted_data"].(map[string]any)["text"]; text != want {
					t.Fatalf("read %q at %q, want %q", text, r.ValidAt, want)
				}
			}
		})
	}
}
