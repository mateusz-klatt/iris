package restorecheck

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"modernc.org/sqlite/vfs"
)

const (
	firstScopedNotesSchema = 55 // ADR 057
	lastKnownRestoreSchema = 55
)

type noteScope struct{ kind, id string }

type backupRestoreState struct {
	stream                                            string
	marked, scoped                                    bool
	notes, revisions, repositoryScopes, accountScopes int
	countLimits                                       int
	generations                                       map[noteScope]string
}

// backupSnapshot exposes the bytes prepare will copy, without opening the source through
// SQLite or creating a scratch file. Reopening or replacing the source after the read cannot
// change which bytes the metadata check accepted.
type backupSnapshot struct {
	bytes []byte
	info  fs.FileInfo
}

// Open gives the database for every name. An immutable database has no journal and no WAL, so SQLite
// asks for no other file.
func (s backupSnapshot) Open(string) (fs.File, error) {
	return snapshotFile{bytes.NewReader(s.bytes), s.info}, nil
}

type snapshotFile struct {
	*bytes.Reader
	info fs.FileInfo
}

// Stat gives the size of the bytes that were read, whatever has become of the source since.
func (f snapshotFile) Stat() (fs.FileInfo, error) { return snapshotInfo{f.info, f.Size()}, nil }
func (snapshotFile) Close() error                 { return nil }

type snapshotInfo struct {
	fs.FileInfo
	size int64
}

func (i snapshotInfo) Size() int64 { return i.size }

// newSnapshotVFS registers a snapshot with SQLite. Tests can simulate a failure.
var newSnapshotVFS = vfs.New

func inspectRestoreBackup(ctx context.Context, raw []byte, info fs.FileInfo) (backupRestoreState, error) {
	name, fileSystem, err := newSnapshotVFS(backupSnapshot{bytes: raw, info: info})
	if err != nil {
		return backupRestoreState{}, err
	}
	defer func() { _ = fileSystem.Close() }()
	db, _ := sql.Open("sqlite", "file:backup.db?immutable=1&mode=ro&_pragma=query_only(ON)&_pragma=temp_store(2)&vfs="+name)
	defer func() { _ = db.Close() }()
	return readRestoreMetadata(ctx, db)
}

func readRestoreMetadata(ctx context.Context, db *sql.DB) (backupRestoreState, error) {
	var state backupRestoreState
	var version, noteTables, countTriggers int
	var markerTable bool
	if err := db.QueryRowContext(ctx, "PRAGMA main.user_version").Scan(&version); err != nil {
		return state, fmt.Errorf("read backup schema version: %w", err)
	}
	err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND lower(name) IN
 ('scopednote','noterevision','notestream','notepolicy','notecountlimit','repositorynotescope','accountnotescope','notedeletion')),
 (SELECT COUNT(*) FROM sqlite_schema WHERE type='trigger' AND lower(tbl_name)='notepolicy'
 AND lower(name) IN ('note_count_monotone','note_count_tighten')),
 EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='RestoreMarker' COLLATE NOCASE)`).Scan(&noteTables, &countTriggers, &markerTable)
	if err != nil {
		return state, fmt.Errorf("inspect schema: %w", err)
	}
	if version < 1 || version > lastKnownRestoreSchema {
		return state, fmt.Errorf("unrecognized backup schema %d", version)
	}
	state.scoped = version >= firstScopedNotesSchema
	// Without the two triggers a lower version limit leaves no row in NoteCountLimit, and raising the
	// limit again would bring back versions that were already gone.
	if (!state.scoped && noteTables != 0) || (state.scoped && (noteTables != 8 || countTriggers != 2)) {
		return state, errors.New("scoped-note schema metadata does not match the backup version")
	}
	err = db.QueryRowContext(ctx, "SELECT stream_id FROM Meta WHERE id=1").Scan(&state.stream)
	// An old, versioned backup can predate the first startup that seeds Meta.
	if err != nil && (version >= 34 || !errors.Is(err, sql.ErrNoRows)) {
		return state, fmt.Errorf("read the backup stream: %w", err)
	}
	if markerTable {
		var count, valid int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (
 WHERE id=1 AND typeof(id)='integer' AND typeof(made_ms)='integer') FROM RestoreMarker`).Scan(&count, &valid); err != nil {
			return state, fmt.Errorf("read the restore marker: %w", err)
		}
		if count > 1 || valid != count {
			return state, errors.New("invalid restore marker")
		}
		state.marked = valid == 1
	} else if version >= 25 {
		return state, errors.New("missing restore marker table")
	}
	if !state.scoped {
		return state, nil
	}
	if !state.marked {
		return state, fmt.Errorf("this backup can hold notes (schema %d) and has no restore marker. Run `iris admin mark-restored` on the copy first", version)
	}
	var boundStream string
	// An absent or stale notes epoch still permits startup to isolate the scopes.
	var notesEpoch sql.NullInt64
	var policies, invalidLimits int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT stream_id FROM NoteStream WHERE id=1),
 (SELECT boot_epoch FROM FeatureEpoch WHERE feature='notes'),
 (SELECT COUNT(*) FROM NotePolicy WHERE id=1), (SELECT COUNT(*) FROM ScopedNote), (SELECT COUNT(*) FROM NoteRevision),
 (SELECT COUNT(*) FROM RepositoryNoteScope), (SELECT COUNT(*) FROM AccountNoteScope), (SELECT COUNT(*) FROM NoteCountLimit),
 (SELECT COUNT(*) FROM NoteCountLimit l WHERE NOT EXISTS (SELECT 1 FROM NotePolicy p WHERE p.id=1
 AND typeof(l.recent_limit)='integer' AND l.recent_limit BETWEEN 1 AND 99
 AND typeof(l.count_generation)='integer' AND l.count_generation BETWEEN 1 AND p.count_generation))`).Scan(
		&boundStream, &notesEpoch, &policies, &state.notes, &state.revisions, &state.repositoryScopes, &state.accountScopes,
		&state.countLimits, &invalidLimits); err != nil {
		return state, fmt.Errorf("read scoped-note restore metadata: %w", err)
	}
	if boundStream == "" || policies != 1 || state.stream == "" {
		return state, errors.New("incomplete scoped-note restore metadata")
	}
	// The policy's generation never goes back, so no limit can be newer than it.
	if invalidLimits != 0 {
		return state, errors.New("invalid note count limits")
	}
	state.generations, err = readScopeGenerations(ctx, db)
	return state, err
}

func readScopeGenerations(ctx context.Context, db *sql.DB) (map[noteScope]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT 'repository',repository_id,generation FROM RepositoryNoteScope
 UNION ALL SELECT 'account',account_id,generation FROM AccountNoteScope`)
	if err != nil {
		return nil, fmt.Errorf("read note scope generations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	generations := make(map[noteScope]string)
	for rows.Next() {
		var scope noteScope
		var generation string
		if err := rows.Scan(&scope.kind, &scope.id, &generation); err != nil {
			return nil, fmt.Errorf("read a note scope generation: %w", err)
		}
		generations[scope] = generation
	}
	return generations, rows.Err()
}

// checkRestoredNotes runs before the throwaway server can receive requests. An older
// store can consume a marker and rotate Meta without protecting the note scopes.
func checkRestoredNotes(ctx context.Context, path string, expected backupRestoreState) error {
	db, _ := sql.Open("sqlite", sqlitefile.URI(path)+"?mode=ro&_pragma=query_only(ON)")
	defer func() { _ = db.Close() }()
	var pending, bound, unprotected bool
	var notes, revisions, repositoryScopes, accountScopes, countLimits int
	err := db.QueryRowContext(ctx, `SELECT recovery_pending,
 EXISTS(SELECT 1 FROM NoteStream n JOIN Meta m ON n.id=m.id AND n.stream_id=m.stream_id WHERE n.id=1),
 EXISTS(SELECT 1 FROM RepositoryNoteScope WHERE isolated<>1 OR mcp_read<>0 OR mcp_update<>0)
 OR EXISTS(SELECT 1 FROM AccountNoteScope WHERE isolated<>1),
 (SELECT COUNT(*) FROM ScopedNote), (SELECT COUNT(*) FROM NoteRevision), (SELECT COUNT(*) FROM RepositoryNoteScope),
 (SELECT COUNT(*) FROM AccountNoteScope), (SELECT COUNT(*) FROM NoteCountLimit) FROM NotePolicy WHERE id=1`).Scan(
		&pending, &bound, &unprotected, &notes, &revisions, &repositoryScopes, &accountScopes, &countLimits)
	if err != nil {
		return fmt.Errorf("verify notes in the restored copy: %w", err)
	}
	if !pending || !bound || unprotected || notes != expected.notes || revisions != expected.revisions ||
		repositoryScopes != expected.repositoryScopes || accountScopes != expected.accountScopes || countLimits != expected.countLimits {
		return errors.New("the restored copy did not preserve the notes and isolate their scopes")
	}
	generations, err := readScopeGenerations(ctx, db)
	if err != nil {
		return err
	}
	for scope, previous := range expected.generations {
		if current, ok := generations[scope]; !ok || current == previous {
			return errors.New("the restored copy did not renew every scoped-note creation generation")
		}
	}
	return nil
}
