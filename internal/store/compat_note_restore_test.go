//go:build compat

package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/compattest"
)

// An older hub can consume RestoreMarker without isolating notes. The next
// note-aware startup must detect the stale binding and isolate both scopes once.
func TestCompatNoteRestoreAfterV200ConsumesMarker(t *testing.T) {
	bin := compattest.BuildHistorical(t, compattest.RepoRoot(t), compattest.Ref{
		Name: "v2.0.0", Commit: "0c94d0cc209809c5a6ec14a4e5eb709574a16d6e",
	})
	s, _, source := testStore(t)
	account := createTestConsoleAccount(t, s, "Member", "member")
	_, registration := session(t, s, 1)
	retentionWrite(t, s, `INSERT INTO ScopedNote(id,repository_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES('nt_1',?,'handoff','upgrade',2,20,7)`, registration["repository_id"])
	retentionWrite(t, s, `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('nt_1',2,20,20,'preserved','person',?)`, account.ID)
	retentionWrite(t, s, "UPDATE AccountNoteScope SET pending='purge' WHERE account_id=?", account.ID)
	original := s.stream
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Read the stopped copy directly so observing v2.0.0's result cannot
	// itself run recovery.
	type scopes struct {
		binding, repoGeneration, accountGeneration                  string
		repoIsolated, accountIsolated, read, update, review, paused bool
	}
	snapshot := func(file string) scopes {
		t.Helper()
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		var got scopes
		if err := db.QueryRow(`SELECT n.stream_id,r.generation,a.generation,r.isolated,a.isolated,r.mcp_read,r.mcp_update,r.sharing_review,p.recovery_pending
 FROM NoteStream n,NotePolicy p,RepositoryNoteScope r,AccountNoteScope a,ScopedNote h,NoteRevision v
 WHERE n.id=1 AND r.repository_id=? AND a.account_id=? AND a.pending='purge' AND h.repository_id=r.repository_id
 AND h.id='nt_1' AND h.floor_ms=7 AND v.note_id=h.id AND v.sequence=2 AND v.body='preserved'`, registration["repository_id"], account.ID).Scan(
			&got.binding, &got.repoGeneration, &got.accountGeneration,
			&got.repoIsolated, &got.accountIsolated, &got.read, &got.update, &got.review, &got.paused); err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := snapshot(source)
	if before.binding != original || before.repoGeneration == "" || before.accountGeneration == "" ||
		before.repoIsolated || before.accountIsolated || before.review || before.paused || !before.read || !before.update {
		t.Fatalf("unexpected scope state in source: %+v", before)
	}

	// Even without a marker an intervening old binary can have moved
	// executions between projects. Require a fresh sharing review on return.
	unmarked := t.TempDir()
	plain := filepath.Join(unmarked, "iris.db")
	copyFile(t, source, plain)
	compattest.StartHubAt(t, bin, unmarked).Stop()
	if stream, restored, _ := streamOf(t, plain); stream != original || restored {
		t.Fatal("an intervening startup must preserve the stream without a marker")
	}
	if got := snapshot(plain); got.binding != original || got.repoIsolated || got.accountIsolated || got.paused ||
		!got.review || got.read || got.update || got.repoGeneration == before.repoGeneration || got.accountGeneration == before.accountGeneration {
		t.Fatalf("older boot must rotate generations and block sharing without isolation: before %+v, after %+v", before, got)
	}

	dir := t.TempDir()
	file := filepath.Join(dir, "iris.db")
	copyFile(t, source, file)
	mark(t, file)

	compattest.StartHubAt(t, bin, dir).Stop()
	old := readFileState(t, file)
	if old.markers != 0 || old.stream == original || old.stream == "" {
		t.Fatalf("v2.0.0 did not consume the marker and rotate stream %q: %+v", original, old)
	}
	if got := snapshot(file); got != before {
		t.Fatalf("v2.0.0 changed notes: before %+v, after %+v", before, got)
	}

	startCurrent := func() scopes {
		t.Helper()
		if stream, _, left := streamOf(t, file); stream != old.stream || left != 0 {
			t.Fatalf("current hub changed restored stream %q to %q or left %d markers", old.stream, stream, left)
		}
		return snapshot(file)
	}
	after := startCurrent()
	if after.binding != old.stream || !after.repoIsolated || !after.accountIsolated || !after.paused || !after.review || after.read || after.update ||
		after.repoGeneration == "" || after.repoGeneration == before.repoGeneration ||
		after.accountGeneration == "" || after.accountGeneration == before.accountGeneration {
		t.Fatalf("expected isolation and fresh generations on stream %q: before %+v, after %+v", old.stream, before, after)
	}
	if again := startCurrent(); again != after {
		t.Fatalf("ordinary restart changed isolated scopes: before %+v, after %+v", after, again)
	}
}
