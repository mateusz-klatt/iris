package store

import (
	"strings"
	"testing"
)

func rejectNoteSQL(t *testing.T, s *Store, want, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: got %v, want %q", query, err, want)
	}
}

const insertScopedNote = `INSERT INTO ScopedNote(id,repository_id,account_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES(?,?,?,?,?,1,10,0)`

func TestNoteScopeOwnsItsKeysAndRevisions(t *testing.T) {
	s, _, _ := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root'),('other','root')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','member','member','unused',1)`)
	key := strings.Repeat("a0_-", 15) + ".key"
	retentionWrite(t, s, insertScopedNote, "task", "r", nil, "handoff", key)
	retentionWrite(t, s, insertScopedNote, "second", "other", nil, "handoff", key)
	retentionWrite(t, s, insertScopedNote, "pref", nil, "a", "preference", key)
	rejectNoteSQL(t, s, "UNIQUE constraint", insertScopedNote, "dup", "r", nil, "handoff", key)
	rejectNoteSQL(t, s, "UNIQUE constraint", insertScopedNote, "dup", nil, "a", "preference", key)
	for _, name := range []string{"", key + "x", "A", "a/b", "note\x00tail", "é"} {
		rejectNoteSQL(t, s, "CHECK constraint", insertScopedNote, "bad", "r", nil, "handoff", name)
	}
	rejectNoteSQL(t, s, "CHECK constraint", insertScopedNote, "bad", "r", "a", "handoff", "both")
	rejectNoteSQL(t, s, "CHECK constraint", insertScopedNote, "bad", nil, nil, "preference", "neither")
	rejectNoteSQL(t, s, "CHECK constraint", insertScopedNote, "bad", "r", nil, "preference", "private")
	rejectNoteSQL(t, s, "CHECK constraint", insertScopedNote, "bad", nil, "a", "handoff", "project")
	rejectNoteSQL(t, s, "identity is immutable", `UPDATE ScopedNote SET name='renamed' WHERE id='task'`)

	execAll(t, s, `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('task',1,10,10,'project','person','a'),('pref',1,10,10,'private','person','a')`)
	rejectNoteSQL(t, s, "FOREIGN KEY constraint", `DELETE FROM Repository WHERE id='r'`)
	rejectNoteSQL(t, s, "FOREIGN KEY constraint", `DELETE FROM AccountNoteScope WHERE account_id='a'`)
	const preference = `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id,agent_id,execution_id,client)
 VALUES('pref',2,11,11,?,'person','a',NULL,NULL,NULL)`
	rejectNoteSQL(t, s, "invalid preference revision", preference, strings.Repeat("é", 513))
	rejectNoteSQL(t, s, "invalid preference revision",
		strings.Replace(preference, "'person','a',NULL,NULL,NULL", "'agent','ref','ag_1','ex_1','codex'", 1), "machine")
	rejectNoteSQL(t, s, "CHECK constraint", strings.Replace(preference, "'person','a',NULL", "'person','a','ag_1'", 1), "mixed")
	execAll(t, s, `DELETE FROM ScopedNote WHERE id='task'`)
	if count(t, s, `SELECT count(*) FROM NoteRevision WHERE note_id='task'`) != 0 ||
		count(t, s, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r'`) != 1 ||
		count(t, s, `SELECT count(*) FROM NoteRevision WHERE note_id='pref' AND body='private'`) != 1 ||
		count(t, s, `SELECT count(*) FROM ScopedNote WHERE id='second' AND name=?`, key) != 1 {
		t.Fatal("deleting a task must remove only its history and keep the empty scope")
	}
	execAll(t, s, `DELETE FROM Repository WHERE id='r'`)
	if count(t, s, `SELECT count(*) FROM RepositoryNoteScope WHERE repository_id='r'`) != 0 {
		t.Fatal("retired repository kept its settings")
	}
}

func TestNoteRevisionConstraints(t *testing.T) {
	s, _, _ := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`)
	eventCount := count(t, s, `SELECT count(*) FROM Event`)
	mailCount := count(t, s, `SELECT count(*) FROM Message`)
	retentionWrite(t, s, insertScopedNote, "task", "r", nil, "handoff", "task")
	const revision = `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,valid_until_ms,body,source_commit,author_kind,author_id)
 VALUES('task',?,10,?,?,?,?,'person','a')`
	full := strings.Repeat("é", 2048)
	shortID := strings.Repeat("af", 20)
	retentionWrite(t, s, revision, 1, 10, nil, full, shortID)
	rejectNoteSQL(t, s, "revision is immutable", revision, 1, 10, nil, "duplicate", nil)
	rejectNoteSQL(t, s, "revision is immutable", strings.Replace(revision, "INSERT", "INSERT OR REPLACE", 1), 1, 10, nil, "replacement", nil)
	rejectNoteSQL(t, s, "history cannot move backwards", `UPDATE ScopedNote SET floor_ms=-1`)
	rejectNoteSQL(t, s, "history cannot move backwards", `UPDATE ScopedNote SET last_recorded_ms=9`)
	rejectNoteSQL(t, s, "revision is immutable", `UPDATE NoteRevision SET body='replacement'`)
	rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 10, nil, full+"x", nil)
	rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 10, nil, "", nil)
	for _, source := range []string{shortID[:39], strings.ToUpper(shortID), shortID + "\x00tail", strings.Repeat("g", 64)} {
		rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 10, nil, "edit", source)
	}
	rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 11, nil, "future", nil)
	rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 5, 5, "empty", nil)
	rejectNoteSQL(t, s, "CHECK constraint", revision, 2, 5, 11, nil, nil)
	retentionWrite(t, s, revision, 2, 5, 10, "correction", strings.Repeat("a1", 32))
	retentionWrite(t, s, revision, 3, 10, nil, nil, nil)
	if count(t, s, `SELECT count(*) FROM NoteRevision WHERE sequence=1 AND body=? AND source_commit=?`, full, shortID) != 1 ||
		count(t, s, `SELECT count(*) FROM NoteRevision WHERE sequence=3 AND body IS NULL`) != 1 {
		t.Fatal("a withdrawal must preserve the original revision and have no body")
	}
	if count(t, s, `SELECT count(*) FROM Event`) != eventCount || count(t, s, `SELECT count(*) FROM Message`) != mailCount {
		t.Fatal("note revisions created events or mail")
	}
}
