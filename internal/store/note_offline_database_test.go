package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

func closeNoteRecoveryStore(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func readNoteRecoveryFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStoppedNotesReadsWALAndRollsBackOrCommits(t *testing.T) {
	s, _, path := testStore(t)
	stream, epoch := s.stream, s.epoch
	closeNoteRecoveryStore(t, s)
	db, err := sql.Open("sqlite", sqlitefile.URI(path)+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	for _, query := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0", "UPDATE NotePolicy SET recovery_pending=1"} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	checkTarget := func(target stoppedNoteTarget) {
		t.Helper()
		if target != (stoppedNoteTarget{path: canonical, stream: stream, bootEpoch: epoch}) {
			t.Fatalf("unexpected target: %+v", target)
		}
	}
	mainBefore := readNoteRecoveryFile(t, path)
	walBefore := readNoteRecoveryFile(t, path+"-wal")
	if len(walBefore) == 0 {
		t.Fatal("fixture did not leave committed WAL frames")
	}
	if err := withStoppedNotes(t.Context(), path, false, func(tx *transaction, target stoppedNoteTarget) error {
		checkTarget(target)
		policy, err := tx.notePolicy()
		if err != nil || !policy.recoveryPending {
			t.Fatalf("preview missed the WAL policy: %+v, %v", policy, err)
		}
		if _, err := tx.execQuiet("UPDATE NotePolicy SET recovery_pending=0"); err == nil {
			t.Fatal("preview can write")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mainBefore, readNoteRecoveryFile(t, path)) || !bytes.Equal(walBefore, readNoteRecoveryFile(t, path+"-wal")) {
		t.Fatal("preview changed the database or WAL")
	}

	failure := errors.New("reject proposed recovery")
	if err := withStoppedNotes(t.Context(), path, true, func(tx *transaction, target stoppedNoteTarget) error {
		checkTarget(target)
		policy, err := tx.notePolicy()
		if err != nil || !policy.recoveryPending {
			t.Fatalf("writer missed the WAL policy: %+v, %v", policy, err)
		}
		if _, err := tx.execQuiet("UPDATE NotePolicy SET recovery_pending=0"); err != nil {
			return err
		}
		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("got %v, want the callback error", err)
	}
	var pending bool
	if err := db.QueryRow("SELECT recovery_pending FROM NotePolicy").Scan(&pending); err != nil || !pending {
		t.Fatalf("failed apply did not roll back: recovery_pending=%t, %v", pending, err)
	}
	if err := withStoppedNotes(t.Context(), path, true, func(tx *transaction, target stoppedNoteTarget) error {
		checkTarget(target)
		_, err := tx.execQuiet("UPDATE NotePolicy SET recovery_pending=0")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT recovery_pending FROM NotePolicy").Scan(&pending); err != nil || pending {
		t.Fatalf("successful apply did not commit: recovery_pending=%t, %v", pending, err)
	}
	if err := withStoppedNotes(t.Context(), path, false, func(_ *transaction, target stoppedNoteTarget) error {
		checkTarget(target)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoppedNotesRefusesRunningHubAndNonFile(t *testing.T) {
	_, _, path := testStore(t)
	notCalled := func(*transaction, stoppedNoteTarget) error {
		t.Fatal("invalid target reached the callback")
		return nil
	}
	for _, tc := range []struct{ path, reason string }{
		{path, "running"},
		{filepath.Dir(path), "regular database file"},
	} {
		err := withStoppedNotes(t.Context(), tc.path, false, notCalled)
		if err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("target %q: got %v, want %q", tc.path, err, tc.reason)
		}
	}
	missing := path + ".missing"
	if err := withStoppedNotes(t.Context(), missing, false, notCalled); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing path: %v", err)
	}
	if _, err := os.Stat(missing + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path left a lock file: %v", err)
	}
}

func TestStoppedNotesRefusesUnsafeStateWithoutChangingFile(t *testing.T) {
	for _, tc := range []struct{ name, mutation, reason string }{
		{"marker", "INSERT INTO RestoreMarker VALUES(1,100)", "marker"},
		{"missing marker table", "DROP TABLE RestoreMarker", "marker"},
		{"older schema", "PRAGMA user_version=54", "requires schema 55"},
		{"draft ladder", "DROP TRIGGER note_count_tighten", "durable count ladder"},
		{"future count generation", "INSERT INTO NoteCountLimit VALUES(1,1)", "invalid entries in the durable count ladder"},
		{"text count limit", "DROP TABLE NoteCountLimit; CREATE TABLE NoteCountLimit(recent_limit,count_generation); INSERT INTO NoteCountLimit VALUES('2',1); UPDATE NotePolicy SET count_generation=1", "invalid entries in the durable count ladder"},
		{"stale stream", "UPDATE NoteStream SET stream_id='stale'", "note stream"},
		{"older boot", "UPDATE FeatureEpoch SET boot_epoch=boot_epoch-1 WHERE feature='notes'", "boot epoch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, path := testStore(t)
			if _, err := s.db.Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			closeNoteRecoveryStore(t, s)
			before := readNoteRecoveryFile(t, path)
			for _, apply := range []bool{false, true} {
				err := withStoppedNotes(t.Context(), path, apply, func(*transaction, stoppedNoteTarget) error {
					t.Fatal("unsafe target reached the callback")
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("apply=%t: got %v, want %q", apply, err, tc.reason)
				}
				if !bytes.Equal(before, readNoteRecoveryFile(t, path)) {
					t.Fatalf("apply=%t: rejected target changed", apply)
				}
				for _, suffix := range []string{"-wal", "-shm", "-journal"} {
					if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("apply=%t: rejected target left %s: %v", apply, suffix, err)
					}
				}
			}
		})
	}
}

func TestStoppedNotesRefusesAmbiguousSidecars(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, reason string
		directory            bool
	}{
		{"journal", "-journal", "nonempty rollback journal", false},
		{"journal directory", "-journal", "not a regular file", true},
		{"WAL directory", "-wal", "not a regular file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, path := testStore(t)
			closeNoteRecoveryStore(t, s)
			var err error
			if tc.directory {
				err = os.Mkdir(path+tc.suffix, 0700)
			} else {
				err = os.WriteFile(path+tc.suffix, []byte("ambiguous journal"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := readNoteRecoveryFile(t, path)
			err = withStoppedNotes(t.Context(), path, true, func(*transaction, stoppedNoteTarget) error {
				t.Fatal("ambiguous database reached the callback")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.reason) || !bytes.Equal(before, readNoteRecoveryFile(t, path)) {
				t.Fatalf("path %q: got %v, want an unchanged file and %q", path, err, tc.reason)
			}
		})
	}
}
