package restorecheck

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This represents the columns the restore preflight reads, independently of the
// store migration. In particular no setting, note or credential enables notes.
const backupWithNotes = `
PRAGMA user_version=55;
CREATE TABLE NoteStream(id INTEGER PRIMARY KEY, stream_id TEXT NOT NULL);
INSERT INTO NoteStream SELECT id,stream_id FROM Meta WHERE id=1;
CREATE TABLE NotePolicy(id INTEGER PRIMARY KEY);
INSERT INTO NotePolicy VALUES(1);
CREATE TABLE ScopedNote(id TEXT PRIMARY KEY, name TEXT);
CREATE TABLE NoteRevision(note_id TEXT, sequence INTEGER, body TEXT);
CREATE TABLE RepositoryNoteScope(repository_id TEXT PRIMARY KEY);
CREATE TABLE AccountNoteScope(account_id TEXT PRIMARY KEY);
CREATE TABLE NoteDeletion(note_id TEXT);
`

func TestRestoreCheckRefusesAmbiguousMetadataBeforeCreatingScratch(t *testing.T) {
	for _, tc := range []struct {
		name, sql, want string
	}{
		{"empty notes schema without a marker", backupWithNotes, "scoped-note schema requires a restore marker"},
		{"notes schema with wrong version", backupWithNotes + "PRAGMA user_version=54", "scoped-note schema metadata does not match"},
		{"notes schema below expected shape", "PRAGMA user_version=55", "scoped-note schema metadata does not match"},
		{"unknown schema", "PRAGMA user_version=56", "unrecognized backup schema"},
		{"current hub without a stream", "DELETE FROM Meta", "read the backup stream"},
		{"missing marker table", "DROP TABLE RestoreMarker", "missing restore marker table"},
		{"unreadable marker", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER); INSERT INTO RestoreMarker VALUES(1)`, "read the restore marker"},
		{"malformed marker", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER, made_ms TEXT); INSERT INTO RestoreMarker VALUES(1,'invalid')`, "invalid restore marker"},
		{"malformed marker id", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id TEXT, made_ms INTEGER); INSERT INTO RestoreMarker VALUES('1',1)`, "invalid restore marker"},
		{"several markers", `DROP TABLE RestoreMarker; CREATE TABLE RestoreMarker(id INTEGER, made_ms INTEGER); INSERT INTO RestoreMarker VALUES(1,1),(2,2)`, "invalid restore marker"},
		{"missing notes stream binding", backupWithNotes + "DELETE FROM NoteStream; INSERT INTO RestoreMarker VALUES(1,1)", "read scoped-note restore metadata"},
		{"empty notes stream binding", backupWithNotes + `UPDATE NoteStream SET stream_id=''; INSERT INTO RestoreMarker VALUES(1,1)`, "incomplete scoped-note restore metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := backup(t, false)
			execBackup(t, source, tc.sql)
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

func TestMarkedNotesBackupCopiesExactlyWhatPreflightRead(t *testing.T) {
	source := backup(t, false)
	execBackup(t, source, backupWithNotes+`
INSERT INTO ScopedNote VALUES('fixture','private-key');
INSERT INTO NoteRevision VALUES('fixture',1,'private checkpoint');
`)
	markBackup(t, source)
	before, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	copy, err := prepare(t.Context(), source, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if state := copy.restore; !state.marked || !state.scoped || state.notes != 1 || state.stream == "" {
		t.Fatalf("unexpected restore preflight state: %+v", state)
	}
	if copied, err := os.ReadFile(copy.path); err != nil || !bytes.Equal(copied, before) {
		t.Fatalf("scratch differs from the accepted backup: %v", err)
	}
	if err := copy.verifySource(source); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreCheckVerifiesScopesAndNoteCountAfterStartup(t *testing.T) {
	source := backup(t, false)
	execBackup(t, source, backupWithNotes+`
ALTER TABLE NotePolicy ADD COLUMN recovery_pending INTEGER DEFAULT 1;
ALTER TABLE RepositoryNoteScope ADD COLUMN isolated INTEGER DEFAULT 1;
ALTER TABLE RepositoryNoteScope ADD COLUMN mcp_read INTEGER DEFAULT 0;
ALTER TABLE RepositoryNoteScope ADD COLUMN mcp_update INTEGER DEFAULT 0;
ALTER TABLE AccountNoteScope ADD COLUMN isolated INTEGER DEFAULT 1;
INSERT INTO RepositoryNoteScope (repository_id) VALUES('repo');
INSERT INTO AccountNoteScope (account_id) VALUES('account');
INSERT INTO ScopedNote VALUES('note','private-key');
`)
	expected := backupRestoreState{notes: 1, repositoryScopes: 1, accountScopes: 1}
	if err := checkRestoredNotes(t.Context(), source, expected); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"UPDATE NotePolicy SET recovery_pending=0",
		"UPDATE NoteStream SET stream_id='old'",
		"UPDATE RepositoryNoteScope SET mcp_read=1",
		"UPDATE AccountNoteScope SET isolated=0",
		"DELETE FROM AccountNoteScope",
		"DELETE FROM ScopedNote",
	} {
		t.Run(query, func(t *testing.T) {
			copy := filepath.Join(t.TempDir(), "scratch.db")
			if err := os.WriteFile(copy, snapshot, 0o600); err != nil {
				t.Fatal(err)
			}
			execBackup(t, copy, query)
			if err := checkRestoredNotes(t.Context(), copy, expected); err == nil || !strings.Contains(err.Error(), "did not preserve the notes and isolate") {
				t.Fatalf("expected isolation failure after %q, got %v", query, err)
			}
		})
	}
}
