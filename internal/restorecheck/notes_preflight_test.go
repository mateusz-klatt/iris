package restorecheck

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
	"modernc.org/sqlite/vfs"
)

func populatedNoteBackup(t *testing.T) string {
	t.Helper()
	path := backup(t, false)
	execBackup(t, path, `INSERT INTO Repository(id,root_commit,empty_since_ms)
 VALUES('rp_fixture_active','',NULL),('rp_fixture_withdrawn','',NULL),('rp_fixture_expired','',1);
INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,created_ms)
 VALUES('ca_fixture','fixture','fixture','unused','member',0,1);
UPDATE RepositoryNoteScope SET generation='backed-up-generation' WHERE repository_id='rp_fixture_active';
UPDATE NotePolicy SET recent_limit=2,count_generation=1;
UPDATE NotePolicy SET recent_limit=100;
INSERT INTO ScopedNote(id,repository_id,account_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES('note_fixture_active','rp_fixture_active',NULL,'handoff','private-project-stage',1,1,1),
 ('note_fixture_withdrawn','rp_fixture_withdrawn',NULL,'handoff','private-withdrawn',2,2,1),
 ('note_fixture_pref',NULL,'ca_fixture','preference','private-user-pref',1,1,1);
INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('note_fixture_active',1,1,1,'private project body','person','ca_fixture'),
 ('note_fixture_withdrawn',1,1,1,'private past body','person','ca_fixture'),
 ('note_fixture_withdrawn',2,2,2,NULL,'person','ca_fixture'),
 ('note_fixture_pref',1,1,1,'private preference body','person','ca_fixture');`)
	return path
}

func TestRestoreCheckRefusesAmbiguousMetadataBeforeCreatingScratch(t *testing.T) {
	for _, tc := range []struct {
		name, sql, want string
	}{
		{"empty notes schema without a marker", "", "Run `iris admin mark-restored`"},
		{"notes schema with wrong version", "PRAGMA user_version=54", "scoped-note schema metadata does not match"},
		{"notes schema below expected shape", "DROP TABLE NoteRevision", "scoped-note schema metadata does not match"},
		{"notes schema without the count limits", "DROP TABLE NoteCountLimit", "scoped-note schema metadata does not match"},
		{"notes schema without the lowest generation", "DROP TRIGGER note_count_monotone", "scoped-note schema metadata does not match"},
		{"notes schema that records no lower limit", "DROP TRIGGER note_count_tighten", "scoped-note schema metadata does not match"},
		{"notes schema with the trigger on another table", `DROP TRIGGER note_count_tighten;
CREATE TRIGGER note_count_tighten AFTER UPDATE ON RepositoryNoteScope BEGIN SELECT 1; END`, "scoped-note schema metadata does not match"},
		{"older schema with the count limits only", toPreNotes + "CREATE TABLE NoteCountLimit(recent_limit INTEGER PRIMARY KEY,count_generation INTEGER)", "scoped-note schema metadata does not match"},
		{"unknown schema", "PRAGMA user_version=56", "unrecognized backup schema"},
		{"unreadable schema", "PRAGMA writable_schema=ON; UPDATE sqlite_schema SET sql='broken' WHERE name='Meta'", "inspect schema"},
		{"current hub without a stream", "DELETE FROM Meta", "read the backup stream"},
		{"missing marker table", "DROP TABLE RestoreMarker", "missing restore marker table"},
		{"unreadable marker", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER); INSERT INTO RestoreMarker VALUES(1)`, "read the restore marker"},
		{"malformed marker", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER, made_ms TEXT); INSERT INTO RestoreMarker VALUES(1,'invalid')`, "invalid restore marker"},
		{"malformed marker id", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id TEXT, made_ms INTEGER); INSERT INTO RestoreMarker VALUES('1',1)`, "invalid restore marker"},
		{"several markers", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER, made_ms INTEGER); INSERT INTO RestoreMarker VALUES(1,1),(2,2)`, "invalid restore marker"},
		{"missing notes stream binding", "DELETE FROM NoteStream; INSERT INTO RestoreMarker VALUES(1,1)", "read scoped-note restore metadata"},
		{"missing feature epoch table", "DROP TABLE FeatureEpoch; INSERT INTO RestoreMarker VALUES(1,1)", "read scoped-note restore metadata"},
		{"unreadable notes epoch", "UPDATE FeatureEpoch SET boot_epoch='invalid' WHERE feature='notes'; INSERT INTO RestoreMarker VALUES(1,1)", "read scoped-note restore metadata"},
		{"missing notes policy", "DELETE FROM NotePolicy; INSERT INTO RestoreMarker VALUES(1,1)", "incomplete scoped-note restore metadata"},
		{"unreadable count limits", "DROP TABLE NoteCountLimit; CREATE TABLE NoteCountLimit(id INTEGER); INSERT INTO RestoreMarker VALUES(1,1)", "read scoped-note restore metadata"},
		{"count limit newer than the policy", "INSERT INTO NoteCountLimit VALUES(2,1); INSERT INTO RestoreMarker VALUES(1,1)", "invalid note count limits"},
		{"count limit that limits nothing", `DROP TABLE NoteCountLimit; CREATE TABLE NoteCountLimit(recent_limit INTEGER,count_generation INTEGER);
UPDATE NotePolicy SET count_generation=1; INSERT INTO NoteCountLimit VALUES(NULL,1); INSERT INTO RestoreMarker VALUES(1,1)`, "invalid note count limits"},
		{"count limit with a fraction", `DROP TABLE NoteCountLimit; CREATE TABLE NoteCountLimit(recent_limit,count_generation);
UPDATE NotePolicy SET count_generation=2; INSERT INTO NoteCountLimit VALUES(1.5,1); INSERT INTO RestoreMarker VALUES(1,1)`, "invalid note count limits"},
		{"count limit whose generation has a fraction", `DROP TABLE NoteCountLimit; CREATE TABLE NoteCountLimit(recent_limit,count_generation);
UPDATE NotePolicy SET count_generation=2; INSERT INTO NoteCountLimit VALUES(1,1.5); INSERT INTO RestoreMarker VALUES(1,1)`, "invalid note count limits"},
		{"unreadable scope generation", `DROP TABLE AccountNoteScope; CREATE TABLE AccountNoteScope(account_id TEXT); INSERT INTO RestoreMarker VALUES(1,1)`, "read note scope generations"},
		{"null scope generation", `DROP TABLE AccountNoteScope; CREATE TABLE AccountNoteScope(account_id TEXT,generation TEXT); INSERT INTO AccountNoteScope VALUES('account',NULL); INSERT INTO RestoreMarker VALUES(1,1)`, "read a note scope generation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := unmarkedBackup(t, false)
			if tc.sql != "" {
				execBackup(t, source, tc.sql)
			}
			before, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(t.TempDir(), "scratch")
			var out bytes.Buffer
			err = Run(t.Context(), source, scratch, Options{RequireHostTokens: true}, &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("restore-check returned %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(scratch); !errors.Is(err, fs.ErrNotExist) || out.Len() != 0 {
				t.Fatalf("preflight touched scratch or started rehearsal: %v, %q", err, out.String())
			}
			if after, err := os.ReadFile(source); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("preflight changed the backup: %v", err)
			}
		})
	}
}

func TestRestoreCheckStopsBeforeScratchWhenSQLiteCannotReadTheBackup(t *testing.T) {
	real, failed := newSnapshotVFS, errors.New("no memory for the snapshot")
	newSnapshotVFS = func(fs.FS) (string, *vfs.FS, error) { return "", nil, failed }
	t.Cleanup(func() { newSnapshotVFS = real })
	scratch := filepath.Join(t.TempDir(), "scratch")
	var out bytes.Buffer
	if err := Run(t.Context(), backup(t, false), scratch, Options{}, &out); !errors.Is(err, failed) {
		t.Fatalf("restore-check returned %v, want %v", err, failed)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, fs.ErrNotExist) || out.Len() != 0 {
		t.Fatalf("scratch exists or a rehearsal started: %v, %q", err, out.String())
	}
}

// The source can become shorter or longer right after it was read. The preflight judges the bytes that go
// into the copy.
func TestThePreflightReadsTheBytesWhateverTheSourceIsNow(t *testing.T) {
	raw, err := os.ReadFile(populatedNoteBackup(t))
	if err != nil {
		t.Fatal(err)
	}
	emptied := filepath.Join(t.TempDir(), "backup.db")
	if err := os.WriteFile(emptied, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(emptied)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := inspectRestoreBackup(t.Context(), raw, info); err != nil || state.notes != 3 || !state.marked {
		t.Fatalf("the preflight read %+v, %v", state, err)
	}
}

// Something in the copy can undo what the hub's startup does. Then the notes would be open after a real
// restore, and the check says so.
func TestRestoreCheckFailsWhenStartupLeavesNotesOpen(t *testing.T) {
	source := populatedNoteBackup(t)
	execBackup(t, source, `CREATE TRIGGER reopen_fixture AFTER UPDATE OF isolated ON AccountNoteScope WHEN NEW.isolated=1
 BEGIN UPDATE AccountNoteScope SET isolated=0 WHERE account_id=NEW.account_id; END`)
	var out bytes.Buffer
	err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
	if err == nil || !strings.Contains(err.Error(), "did not preserve the notes and isolate their scopes") || strings.Contains(out.String(), "preserves the note records") {
		t.Fatalf("open notes passed: %v\n%s", err, &out)
	}
}

func TestRestoreCheckReportsTheRetentionSweepError(t *testing.T) {
	source := populatedNoteBackup(t)
	execBackup(t, source, `CREATE TRIGGER reject_fixture_sweep BEFORE DELETE ON Repository
 WHEN OLD.id='rp_fixture_expired' BEGIN SELECT RAISE(ABORT,'scratch sweep failure'); END;`)
	var out bytes.Buffer
	err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
	if err == nil || !strings.Contains(out.String(), "the first retention sweep on the copy failed") || !strings.Contains(out.String(), "scratch sweep failure") {
		t.Fatalf("expected the actual retention error: %v\n%s", err, &out)
	}
}

func TestMarkedNotesBackupCopiesExactlyWhatPreflightRead(t *testing.T) {
	source := populatedNoteBackup(t)
	before, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	copy, err := prepare(t.Context(), source, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if state := copy.restore; !state.marked || !state.scoped || state.notes != 3 || state.repositoryScopes != 3 || state.accountScopes != 1 || state.countLimits != 1 || state.stream == "" {
		t.Fatalf("unexpected restore preflight state: %+v", state)
	}
	if copied, err := os.ReadFile(copy.path); err != nil || !bytes.Equal(copied, before) {
		t.Fatalf("scratch differs from the accepted backup: %v", err)
	}
	if err := copy.verifySource(source); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreCheckReportsOnlyAggregateNotesAndRehearsesRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enforced bool
		setup    string
	}{
		{"compatibility destination with missing notes epoch", false, "DELETE FROM FeatureEpoch WHERE feature='notes'"},
		{"enforced destination after old hub consumed a marker", true, `UPDATE NoteStream SET stream_id='readable-prior-stream';
UPDATE FeatureEpoch SET boot_epoch=boot_epoch-1 WHERE feature='notes'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := populatedNoteBackup(t)
			execBackup(t, source, tc.setup)
			before, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{RequireHostTokens: tc.enforced}, &out); err != nil {
				t.Fatalf("%v\n%s", err, &out)
			}
			for _, want := range []string{
				"3 scoped note record(s), 3 repository note scope(s), and 1 account note scope(s)",
				"ok   the restored copy preserves the note records and isolates their scopes",
				"retire 0 Agents and remove 1 repositories",
			} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("no %q in rehearsal:\n%s", want, &out)
				}
			}
			if strings.Contains(out.String(), "private") {
				t.Fatalf("rehearsal exposed a note name or body:\n%s", &out)
			}
			if after, err := os.ReadFile(source); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("the rehearsal changed the source: %v", err)
			}
		})
	}
}

func TestRestoreCheckVerifiesScopesAndNoteCountAfterStartup(t *testing.T) {
	copy, err := prepare(t.Context(), populatedNoteBackup(t), filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(copy.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkRestoredNotes(t.Context(), copy.path, copy.restore); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(copy.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"UPDATE NotePolicy SET recovery_pending=0", "did not preserve the notes and isolate"},
		{"UPDATE NoteStream SET stream_id='old'", "did not preserve the notes and isolate"},
		{"UPDATE RepositoryNoteScope SET isolated=0, sharing_review=0, mcp_read=1", "did not preserve the notes and isolate"},
		{"UPDATE AccountNoteScope SET isolated=0", "did not preserve the notes and isolate"},
		{"DELETE FROM RepositoryNoteScope WHERE repository_id='rp_fixture_expired'", "did not preserve the notes and isolate"},
		{"DELETE FROM ScopedNote", "did not preserve the notes and isolate"},
		{"DELETE FROM NoteRevision", "did not preserve the notes and isolate"},
		{"DELETE FROM NoteCountLimit", "did not preserve the notes and isolate"},
		{"DROP TABLE NoteCountLimit", "verify notes in the restored copy"},
		{"ALTER TABLE AccountNoteScope RENAME COLUMN generation TO unavailable", "read note scope generations"},
		{"UPDATE RepositoryNoteScope SET generation='backed-up-generation' WHERE repository_id='rp_fixture_active'", "did not renew every scoped-note creation generation"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			broken := filepath.Join(t.TempDir(), "scratch.db")
			if err := os.WriteFile(broken, snapshot, 0o600); err != nil {
				t.Fatal(err)
			}
			execBackup(t, broken, tc.query)
			if err := checkRestoredNotes(t.Context(), broken, copy.restore); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected isolation failure after %q, got %v", tc.query, err)
			}
		})
	}
}
