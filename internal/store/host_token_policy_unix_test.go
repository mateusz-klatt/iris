//go:build !windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The enforcement marker lives in the service's state, not beside the database. Retargeting a
// database file symlink, or a directory symlink above it, to a compatibility backup therefore
// keeps enforcement, and the backup is enforced on its first start.
func TestHostTokenEnforcementSurvivesRetargetingTheDatabaseToACompatibilityBackup(t *testing.T) {
	for _, link := range []string{"file", "directory"} {
		t.Run(link, func(t *testing.T) {
			state := t.TempDir()
			marker := filepath.Join(state, "host-tokens")
			primaryDir, backupDir := t.TempDir(), t.TempDir()
			primary := filepath.Join(primaryDir, "hub.db")
			copyFile(t, liveHub(t), primary)
			backup := filepath.Join(backupDir, "hub.db")
			copyFile(t, primary, backup)

			served := filepath.Join(t.TempDir(), "served")
			target := func(file, dir string) string {
				if link == "file" {
					return file
				}
				return dir
			}
			database := served
			if link == "directory" {
				database = filepath.Join(served, "hub.db")
			}
			if err := os.Symlink(target(primary, primaryDir), served); err != nil {
				t.Fatal(err)
			}
			s, err := OpenWithHostTokens(database, nil, marker, true)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if found, err := readHostTokenMarker(marker); err != nil || !found {
				t.Fatalf("enforced start left no service marker: %v, %v", found, err)
			}

			if err := os.Remove(served); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target(backup, backupDir), served); err != nil {
				t.Fatal(err)
			}
			if mode := stoppedHostTokenMode(t, backup); mode != "compatibility" {
				t.Fatalf("backup policy before the retarget: %s", mode)
			}
			s, err = OpenWithHostTokens(database, nil, marker, false)
			if err != nil {
				t.Fatal(err)
			}
			if !s.HostTokensEnforced() {
				t.Fatal("retargeting the database to a compatibility backup dropped enforcement")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if mode := stoppedHostTokenMode(t, backup); mode != "enforced" {
				t.Fatalf("backup policy after its first start: %s", mode)
			}
		})
	}
}

// A symlink in the marker's place is not a marker, even when it points at a valid one: the
// path is made absolute without resolving its final component, so startup refuses it.
func TestHostTokenMarkerLeafSymlinkIsRefused(t *testing.T) {
	path := liveHub(t)
	state := t.TempDir()
	real := filepath.Join(state, "real")
	if err := writeHostTokenMarker(real); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(state, "host-tokens")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenWithHostTokens(path, nil, link, false); err == nil {
		_ = s.Close()
		t.Fatal("a symlinked marker was accepted")
	}
}
func TestHostTokenMarkerDirectorySyncReportsMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if err := syncHostTokenMarkerDirectory(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory sync ignored the missing parent: %v", err)
	}
}

func TestHostTokenMarkerDirectorySyncFailureRetainsFloorAndRetries(t *testing.T) {
	for _, mode := range []string{"compatibility", "enforced"} {
		t.Run(mode, func(t *testing.T) {
			testHostTokenMarkerDirectorySyncFailureRetainsFloorAndRetries(t, mode)
		})
	}
}

func testHostTokenMarkerDirectorySyncFailureRetainsFloorAndRetries(t *testing.T, mode string) {
	t.Helper()
	path, err := filepath.EvalSymlinks(liveHub(t))
	if err != nil {
		t.Fatal(err)
	}
	mark := MarkRestored
	if mode == "enforced" {
		mark = MarkRestoredWithHostTokens
	}
	if err := mark(t.Context(), path, time.Now()); err != nil {
		t.Fatal(err)
	}
	marker := path + hostTokenMarkerSuffix
	before := readFileState(t, path)
	want := errors.New("marker directory sync failed")
	original := syncHostTokenMarkerDirectory
	t.Cleanup(func() { syncHostTokenMarkerDirectory = original })
	syncs := 0
	syncHostTokenMarkerDirectory = func(dir string) error {
		syncs++
		if dir != filepath.Dir(path) {
			t.Errorf("sync directory = %q, want %q", dir, filepath.Dir(path))
		}
		if found, err := readHostTokenMarker(marker); err != nil || !found {
			t.Errorf("marker was unavailable at directory sync: %v, %v", found, err)
		}
		return want
	}

	for _, require := range []bool{true, false} {
		s, err := openDatabaseWithHostTokens(path, nil, "sqlite", path+hostTokenMarkerSuffix, require)
		if s != nil {
			_ = s.Close()
		}
		if !errors.Is(err, want) {
			t.Fatalf("require=%v: startup did not propagate the directory sync error: %v", require, err)
		}
		if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != mode {
			t.Fatalf("require=%v: failed sync changed SQLite state: before %+v after %+v", require, before, after)
		}
	}
	if syncs != 2 {
		t.Fatalf("directory synced %d times, want one attempt per startup", syncs)
	}

	syncHostTokenMarkerDirectory = original
	s, err := OpenWithHostTokens(path, nil, path+hostTokenMarkerSuffix, false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.HostTokensEnforced() || !s.Restored() {
		t.Error("startup did not enforce host tokens and consume the pending restore marker")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if mode := stoppedHostTokenMode(t, path); mode != "enforced" {
		t.Fatalf("stored policy: %s", mode)
	}
}
