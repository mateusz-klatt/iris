package store

import (
	"context"
	"errors"
	"testing"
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
