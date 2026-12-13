// Package backup takes a consistent copy of a hub database while the hub runs, and checks the
// copy before it is put in place. It is the capture half of ADR 006's restore procedure; the
// other half is restorecheck, which tests a copy in a throwaway hub.
package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"github.com/mateusz-klatt/iris/internal/store"
	_ "modernc.org/sqlite"
)

// protectCopy applies the Windows DACL. Tests can simulate a permission failure.
var protectCopy = config.OwnerOnly

// absPath resolves source and destination once. Tests can simulate a missing working directory.
var absPath = filepath.Abs

// Run copies the database at source to dest. It reads the source in one read transaction, as
// SQLite's VACUUM INTO does, so the copy is a single moment of the live database with its WAL
// applied, and it never writes to the source. It refuses a dest that exists, the live database
// among them. The copy is written beside dest, checked, and then linked into place, which
// fails rather than replace a file that appeared meanwhile, so a dest that exists is always a
// checked copy. It writes what it copied and how to test a restore to out.
func Run(ctx context.Context, source, dest string, out io.Writer) error {
	source, err := absPath(source)
	if err != nil {
		return err
	}
	dest, err = absPath(dest)
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("the database is not a regular file")
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("%s exists; a backup never writes over a file", dest)
	}
	// Stage the partial copy inside a new owner-only directory beside dest so that on Windows
	// neither the copy nor SQLite's journal inherits wider permissions from dest's folder, while
	// staying on the same volume for os.Link.
	stageDir := dest + ".partial"
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s exists, perhaps from a backup that was stopped; remove it first", stageDir)
		}
		return err
	}
	if err := protectCopy(stageDir); err != nil {
		_ = os.Remove(stageDir)
		return fmt.Errorf("protect the partial backup directory: %w", err)
	}
	partial := filepath.Join(stageDir, "copy.db")
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.Remove(stageDir)
		return err
	}
	_ = f.Close()
	defer removeStaging(stageDir, partial)
	if err := protectCopy(partial); err != nil {
		return fmt.Errorf("protect the partial backup: %w", err)
	}
	db, _ := sql.Open("sqlite", readOnly(source)) // the driver only records the name; Exec reports errors
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", partial); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	// The copy carries the restore marker, so a hub started on it runs on a new stream (ADR 006).
	// It is set before the copy is checked and published, so a published backup always has it.
	if err := markCopy(ctx, partial); err != nil {
		return fmt.Errorf("mark the copy for a restore: %w", err)
	}
	s, err := place(partial, dest)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "backup %s: integrity ok, schema %d, %d messages, %d events, %d bytes, restore marker set\n", dest, s.version, s.messages, s.events, s.bytes)
	_, _ = fmt.Fprintf(out, "test a restore on a copy, never the live volume:\n  iris admin restore-check %s <empty scratch directory>\n", dest)
	return nil
}

// markCopy sets the restore marker in the copy at path, opened read-write on its own. The copy
// is in rollback-journal mode, as VACUUM INTO writes it, so the marker is in the file itself once
// the connection closes. It is a variable so a test can make marking fail.
var markCopy = func(ctx context.Context, path string) error {
	db, _ := sql.Open("sqlite", readWrite(path)) // the driver only records the name; Exec reports errors
	defer func() { _ = db.Close() }()
	return store.MarkRestore(ctx, db, time.Now())
}

// removeStaging removes the unpublished copy, anything SQLite left beside it, and the empty
// staging directory. It removes only names this command created, never recursively.
func removeStaging(dir, copyPath string) {
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		_ = os.Remove(copyPath + suffix)
	}
	_ = os.Remove(dir)
}

// place checks the copy and links it in as dest. verify is a variable so a test can make a
// file appear at dest while the copy is checked.
func place(partial, dest string) (summary, error) {
	s, err := verify(partial)
	if err != nil {
		return s, err
	}
	if err := os.Link(partial, dest); err != nil {
		return s, fmt.Errorf("put the backup in place: %w", err)
	}
	return s, nil
}

var verify = summarise

type summary struct {
	version, messages, events int
	bytes                     int64
}

// summarise runs SQLite's integrity check on a copy and reads what it holds. A copy that is not
// a hub database fails here too: it has no Message table.
func summarise(path string) (summary, error) {
	var s summary
	db, _ := sql.Open("sqlite", readOnly(path)) // the driver only records the name; queries report errors
	defer func() { _ = db.Close() }()
	var result string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&result); err != nil {
		return s, fmt.Errorf("check the copy: %w", err)
	}
	if result != "ok" {
		return s, fmt.Errorf("the copy failed SQLite's integrity check: %s", result)
	}
	// A copy without the restore marker fails here too: its made_ms reads as NULL.
	var marked int64
	err := db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),(SELECT COUNT(*) FROM Message),
(SELECT COUNT(*) FROM Event),(SELECT page_count*page_size FROM pragma_page_count,pragma_page_size),
(SELECT made_ms FROM RestoreMarker WHERE id=1)`).Scan(&s.version, &s.messages, &s.events, &s.bytes, &marked)
	if err != nil {
		return s, fmt.Errorf("read the copy: %w", err)
	}
	return s, nil
}

// readOnly names a database for the driver as an SQLite URI, so that it is opened read-only,
// waits up to five seconds while the hub holds a lock, and keeps temporary storage in memory, as
// the hub does since the image has no temporary directory (#171).
func readOnly(path string) string { return backupDSN(path, "ro") }

// readWrite names a database as readOnly does, opened for writing. It is used only on the
// unpublished copy, which no hub has open.
func readWrite(path string) string { return backupDSN(path, "rw") }

func backupDSN(path, mode string) string {
	return sqlitefile.URI(path) + "?mode=" + mode + "&_pragma=busy_timeout(5000)&_pragma=temp_store(2)"
}
