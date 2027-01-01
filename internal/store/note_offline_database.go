package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

type stoppedNoteTarget struct {
	path, stream string
	bootEpoch    int64
}

// withStoppedNotes takes the same path lock as the hub and mark-restored. It
// opens SQLite directly so no startup, migration or marker consumption runs.
func withStoppedNotes(ctx context.Context, filename string, apply bool, fn func(*transaction, stoppedNoteTarget) error) error {
	return withStoppedNotesDriver(ctx, filename, apply, "sqlite", fn)
}

func withStoppedNotesDriver(ctx context.Context, filename string, apply bool, driverName string, fn func(*transaction, stoppedNoteTarget) error) error {
	path, err := stoppedNoteDatabasePath(filename, filepath.Abs, filepath.EvalSymlinks)
	if err != nil {
		return err
	}
	lock, err := lockDatabase(path + ".lock")
	if err != nil {
		return fmt.Errorf("cannot rule out a running hub: %w", err)
	}
	defer unlockDatabase(lock)

	journal, err := startupSidecar(path + "-journal")
	if err != nil {
		return err
	}
	if journal != nil && journal.Size() != 0 {
		return errors.New("cannot establish the committed note state with a nonempty rollback journal")
	}
	wal, err := startupSidecar(path + "-wal")
	if err != nil {
		return err
	}
	// Validate an apply target before opening a writable connection, then
	// validate again in its writer before the caller rechecks the review.
	inspect := fn
	if apply {
		inspect = func(*transaction, stoppedNoteTarget) error { return nil }
	}
	if err := withReadOnlySQLiteSnapshot(path, driverName, wal != nil, newReadOnlyVFS, func(db *sql.DB) error {
		return stoppedNoteTransaction(ctx, db, path, false, inspect)
	}); err != nil || !apply {
		return err
	}
	db, err := openSQLite(driverName, sqlitefile.URI(path)+"?mode=rw", 1,
		"PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL", "PRAGMA temp_store=MEMORY")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return stoppedNoteTransaction(ctx, db, path, true, fn)
}

// Match the hub's canonical lock path for an existing database while checking
// that lexical normalization did not switch targets. In particular, cleaning
// a path that crosses a directory symlink before ".." can name another file.
func stoppedNoteDatabasePath(filename string, absolute, evalLinks func(string) (string, error)) (string, error) {
	original, err := os.Stat(filename)
	if err != nil {
		return "", err
	}
	if !original.Mode().IsRegular() {
		return "", errors.New("note recovery requires an existing regular database file")
	}
	abs, err := absolute(filename)
	if err != nil {
		return "", err
	}
	path, err := evalLinks(abs)
	if err != nil {
		return "", err
	}
	canonical, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !canonical.Mode().IsRegular() || !os.SameFile(original, canonical) {
		return "", errors.New("note recovery path resolves to a different database file")
	}
	return path, nil
}

func stoppedNoteTransaction(ctx context.Context, db *sql.DB, path string, apply bool, fn func(*transaction, stoppedNoteTarget) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// A canceled BEGIN may still have reached SQLite. Always release the
	// snapshot or undo the writer, including when the callback fails.
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	begin := "BEGIN DEFERRED"
	if apply {
		begin = "BEGIN IMMEDIATE"
	}
	if _, err := conn.ExecContext(ctx, begin); err != nil {
		return err
	}
	tx := &transaction{conn: conn, ctx: ctx}
	target, err := tx.stoppedNoteTarget(path)
	if err != nil {
		return err
	}
	if err := fn(tx, target); err != nil || !apply {
		return err
	}
	// Once ready to commit, get a definite result even if the caller's
	// deadline passes while SQLite is committing.
	_, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT")
	return err
}

func (t *transaction) stoppedNoteTarget(path string) (stoppedNoteTarget, error) {
	var version int
	if err := t.row("PRAGMA main.user_version").Scan(&version); err != nil {
		return stoppedNoteTarget{}, err
	}
	if version != noteSchemaVersion {
		return stoppedNoteTarget{}, fmt.Errorf("note recovery requires schema %d, found %d", noteSchemaVersion, version)
	}
	// Early draft schema 55 files lack the durable count ladder. An
	// offline command must not infer the missed limits or upgrade the file.
	var countSchema int
	if err := t.row(`SELECT count(*) FROM main.sqlite_schema WHERE
 (type='table' AND name='NoteCountLimit') OR (type='trigger' AND tbl_name='NotePolicy'
 AND name IN ('note_count_monotone','note_count_tighten'))`).Scan(&countSchema); err != nil {
		return stoppedNoteTarget{}, err
	}
	if countSchema != 3 {
		return stoppedNoteTarget{}, errors.New("note schema is missing the durable count ladder or its triggers")
	}
	var pending bool
	if err := t.row("SELECT EXISTS(SELECT 1 FROM RestoreMarker)").Scan(&pending); err != nil {
		return stoppedNoteTarget{}, fmt.Errorf("check the restore marker: %w", err)
	}
	if pending {
		return stoppedNoteTarget{}, errors.New("restore marker is still pending; start and stop the notes-aware hub first")
	}
	target := stoppedNoteTarget{path: path}
	var invalidCountLimits int
	err := t.row(`SELECT m.stream_id,m.boot_epoch,
 (SELECT count(*) FROM NoteCountLimit l WHERE NOT (
  typeof(l.recent_limit)='integer' AND l.recent_limit BETWEEN 1 AND 99
  AND typeof(l.count_generation)='integer' AND l.count_generation BETWEEN 1 AND p.count_generation))
 FROM Meta m
 JOIN NoteStream n ON n.id=m.id AND n.stream_id=m.stream_id
 JOIN FeatureEpoch f ON f.feature='notes' AND f.boot_epoch=m.boot_epoch
 JOIN NotePolicy p ON p.id=m.id
 WHERE m.id=1 AND m.stream_id<>'' AND m.boot_epoch>=0`).Scan(&target.stream, &target.bootEpoch, &invalidCountLimits)
	if errors.Is(err, sql.ErrNoRows) {
		return stoppedNoteTarget{}, errors.New("note stream or boot epoch is not bound to the stopped hub; start and stop the notes-aware hub first")
	}
	if err == nil && invalidCountLimits != 0 {
		return stoppedNoteTarget{}, errors.New("notes recovery found invalid entries in the durable count ladder")
	}
	return target, err
}
