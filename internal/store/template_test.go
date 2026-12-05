package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Every testStore used to open an empty file and replay every migration, which made this
// package the slowest in the repository: under -race on macOS it outgrew a 30-minute limit
// (#562). The migrations now run once per test binary into a template, and testStore starts
// from a byte copy of it. Open still runs its full startup on the copy, where every version
// step is already applied. The template carries no Meta row, so each copy draws its own
// stream and starts at boot epoch 1, as a fresh database does.
//
// Tests of migration, restore, host-token startup and fault drivers keep opening real files
// themselves and are unaffected.

var template struct {
	once sync.Once
	dir  string
	raw  []byte
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if template.dir != "" {
		_ = os.RemoveAll(template.dir)
	}
	os.Exit(code)
}

// migratedTemplate returns the bytes of a fully migrated database with no stream identity.
func migratedTemplate(t *testing.T) []byte {
	t.Helper()
	template.once.Do(func() {
		template.dir, template.err = os.MkdirTemp("", "iris-store-template-")
		if template.err != nil {
			return
		}
		file := filepath.Join(template.dir, "template.db")
		s, err := Open(file, &fakeClock{wall: time.Unix(1800000000, 0)})
		if err != nil {
			template.err = err
			return
		}
		// Drop the stream identity and fold the WAL into the main file, so the copy is the
		// whole database and its first Open behaves as a fresh one.
		for _, q := range []string{"DELETE FROM Meta", "PRAGMA wal_checkpoint(TRUNCATE)"} {
			if _, err = s.db.Exec(q); err != nil {
				_ = s.Close()
				template.err = err
				return
			}
		}
		if err = s.Close(); err != nil {
			template.err = err
			return
		}
		template.raw, template.err = os.ReadFile(file)
	})
	if template.err != nil {
		t.Fatal("migrated template:", template.err)
	}
	return template.raw
}
