package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Every testStore used to open an empty file and replay every migration, which made this
// package the slowest in the repository: under -race on macOS it outgrew a 30-minute limit
// (#562). The migrations now run once per test binary into a template, and testStore starts
// from a byte copy of it. Open still runs its full startup on the copy. Only the idempotent
// note migration runs again, binding a fresh stream and clock at boot epoch 1.
//
// The template is built in TestMain, before any test runs, so a test that changes the
// process environment (TMPDIR, for one) cannot affect it.
//
// Tests of migration, restore, host-token startup and fault drivers keep opening real files
// themselves and are unaffected.

var templateDB []byte

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "iris-store-template-")
	if err == nil {
		templateDB, err = buildTemplate(filepath.Join(dir, "template.db"))
		_ = os.RemoveAll(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrated template:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// buildTemplate migrates a new database at file and returns its bytes with no stream identity.
func buildTemplate(file string) ([]byte, error) {
	s, err := Open(file, &fakeClock{wall: time.Unix(1800000000, 0)})
	if err != nil {
		return nil, err
	}
	// Drop the stream identity and fold the WAL into the main file, so the copy is the whole
	// database and its first Open behaves as a fresh one.
	for _, q := range []string{
		"DELETE FROM NoteStream", "DELETE FROM NotePolicy", "DELETE FROM Meta",
		fmt.Sprintf("PRAGMA user_version=%d", eventExecutionIndexVersion),
		"PRAGMA wal_checkpoint(TRUNCATE)",
	} {
		if _, err = s.db.Exec(q); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	if err = s.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(file)
}
