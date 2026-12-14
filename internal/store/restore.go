package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

// restoreMarkerTable is the restore marker's table, as migration 025 creates it. A backup of a
// database from before 025 creates it in the copy, so the copy carries the marker whatever its
// schema version (ADR 006).
const restoreMarkerTable = `CREATE TABLE IF NOT EXISTS RestoreMarker (
 id INTEGER PRIMARY KEY CHECK(id=1), made_ms INTEGER NOT NULL
)`

// execer is what the marker is written through: a database, or one connection of it.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// MarkRestore sets the restore marker in db, a hub database that no hub has open, such as a
// backup's copy before it is published (ADR 006). The first start on a file that carries the
// marker runs on a new stream and consumes it. Setting it again leaves one row.
func MarkRestore(ctx context.Context, db *sql.DB, made time.Time) error {
	return markRestore(ctx, db, made)
}

func markRestore(ctx context.Context, db execer, made time.Time) error {
	if _, err := db.ExecContext(ctx, restoreMarkerTable); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO RestoreMarker VALUES(1,?)", made.UnixMilli())
	return err
}

// errNotAHub is MarkRestored's answer for an SQLite database without a hub's Meta row.
var errNotAHub = errors.New("not an Iris hub database")

// legacyRestoreWithoutMeta reports a versioned schema from before the host-token policy
// (migration 034), which can precede the first start that writes the Meta row.
func legacyRestoreWithoutMeta(version int) bool {
	return version > 0 && version < 34
}

// errNotInFile is MarkRestored's answer when the marker is committed but its checkpoint into the
// database file did not complete, as when another process reads the file. The marker can then be
// only in the -wal file beside it, which a copy of the database file alone would lose.
var errNotInFile = errors.New("the restore marker is set, but it may not be in the database file itself yet, only in the -wal file beside it; close any other process that has the database open, then run mark-restored again before copying the file")

// MarkRestored sets the restore marker in the hub database at filename, as `iris admin backup`
// sets it in its copy, so that the next hub start on the file runs on a new stream (ADR 006). It
// is for a copy made some other way, which otherwise keeps its stream. The file must exist and be
// a hub database. The hub's lock on the path Open resolves is held for the whole operation, so a
// database that a hub has open under that path, or under a link to it, is refused; a hard link or
// another mount of the file is a path of its own, which the lock does not see. No Store is opened:
// no epoch, recovery, expiry or migration runs, and a marker already set stays one row.
func MarkRestored(ctx context.Context, filename string, made time.Time) error {
	return markRestored(ctx, filename, made, "sqlite", filepath.Abs, filepath.EvalSymlinks)
}

// MarkRestoredWithHostTokens prepares a stopped copy for an enforced deployment.
// It migrates the copy, revokes its named credentials and marks the restore in
// one transaction. The deployment's external enforcement marker stays separate.
func MarkRestoredWithHostTokens(ctx context.Context, filename string, made time.Time) error {
	return markRestoredCopy(ctx, filename, made, true, true, "sqlite", filepath.Abs, filepath.EvalSymlinks)
}

// PrepareRehearsalCopy readies a restore-check's stopped scratch copy for an enforced loopback
// hub. As MarkRestoredWithHostTokens does, it migrates the copy, revokes every copied named
// credential and records enforced mode in one transaction. It leaves the restore marker as the
// snapshot had it, so the rehearsal still reports a backup that has none (ADR 040).
func PrepareRehearsalCopy(ctx context.Context, filename string, made time.Time) error {
	return markRestoredCopy(ctx, filename, made, true, false, "sqlite", filepath.Abs, filepath.EvalSymlinks)
}

// markRestored lets tests give the driver and the path functions that Open uses.
func markRestored(ctx context.Context, filename string, made time.Time, driverName string, absolute, evalLinks func(string) (string, error)) error {
	return markRestoredCopy(ctx, filename, made, false, true, driverName, absolute, evalLinks)
}

// markRestoredCopy prepares a stopped copy. mark sets the ADR 006 restore marker; only a
// restore-check rehearsal, which reports the snapshot's own marker state, leaves it unset.
func markRestoredCopy(ctx context.Context, filename string, made time.Time, requireHostTokens, mark bool, driverName string, absolute, evalLinks func(string) (string, error)) error {
	// The file must exist first, so that a mistyped path creates no directory and no lock file.
	info, err := os.Stat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filename)
	}
	abs, err := resolveDatabasePath(filename, absolute, evalLinks)
	if err != nil {
		return err
	}
	lock, err := lockDatabase(abs + ".lock")
	if err != nil {
		return err
	}
	defer unlockDatabase(lock)
	if requireHostTokens {
		if err := probeStartupSchema(ctx, abs, driverName, newReadOnlyVFS); err != nil {
			return err
		}
	}
	db, _ := sql.Open(driverName, sqlitefile.URI(abs)) // sql.Open only records the name of a registered driver
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if requireHostTokens {
		// Use the migration connection for these settings, before SQLite starts
		// the transaction and fixes its foreign-key enforcement mode.
		for _, pragma := range []string{"PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL", "PRAGMA temp_store=MEMORY"} {
			if _, err := conn.ExecContext(ctx, pragma); err != nil {
				return err
			}
		}
	}
	// IMMEDIATE takes SQLite's write lock at once, so a process outside Iris that is writing the
	// file makes this fail instead of waiting.
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	var hubs int
	if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM Meta WHERE id=1").Scan(&hubs); err != nil {
		return fmt.Errorf("%w, or it cannot be read: %w", errNotAHub, err)
	}
	if hubs != 1 {
		// A versioned legacy snapshot can predate the first start that writes its Meta row.
		// Only a rehearsal copy, which keeps the snapshot's marker state, may then go on: the
		// migration below brings it to the current schema and the scratch hub's start
		// initializes its stream. mark-restored and a current schema stay strict.
		if hubs != 0 || mark {
			return errNotAHub
		}
		// The PRAGMA statement, unlike the pragma_user_version table function, cannot be
		// shadowed by a table of that name in the snapshot.
		var version int
		if err = conn.QueryRowContext(ctx, "PRAGMA main.user_version").Scan(&version); err != nil {
			return err
		}
		if !legacyRestoreWithoutMeta(version) {
			return errNotAHub
		}
	}
	if requireHostTokens {
		tx := &transaction{conn: conn, ctx: ctx}
		if err := tx.migrateSchema(func() time.Time { return made }); err != nil {
			return err
		}
		if _, err := tx.hostTokenMode(); err != nil {
			return err
		}
		if _, err := tx.execQuiet("UPDATE HostToken SET revoked_ms=? WHERE revoked_ms IS NULL", made.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.execQuiet(revokeAllConnectorGrantsSQL); err != nil {
			return err
		}
		if err := tx.setHostTokensEnforced(); err != nil {
			return err
		}
	}
	if mark {
		if err = markRestore(ctx, conn, made); err != nil {
			return err
		}
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	// A copy of the database file alone must carry the marker, so it is checkpointed into the file
	// now, under the lock. Closing the last connection would checkpoint too, but a reader outside
	// Iris that keeps the file open stops that, and the close reports nothing. A file not in WAL
	// mode answers 0, -1, -1.
	var busy, logged, moved int
	if err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logged, &moved); err != nil {
		return fmt.Errorf("%w: %w", errNotInFile, err)
	}
	if busy != 0 || logged != moved {
		return errNotInFile
	}
	return errors.Join(conn.Close(), db.Close())
}
