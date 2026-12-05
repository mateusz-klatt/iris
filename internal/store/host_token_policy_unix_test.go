//go:build !windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A deployment that keeps its database behind a symlink and retargets it to a compatibility
// backup must not lose enforcement: the marker beside the configured path still applies, and
// the backup is enforced and marked on its first start.
func TestHostTokenEnforcementSurvivesASymlinkRetargetedToACompatibilityBackup(t *testing.T) {
	primary := liveHub(t)
	dir := t.TempDir()
	backup := filepath.Join(dir, "compatibility.db")
	copyFile(t, primary, backup)
	link := filepath.Join(dir, "hub.db")
	if err := os.Symlink(primary, link); err != nil {
		t.Fatal(err)
	}
	s, err := OpenWithHostTokens(link, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{link + hostTokenMarkerSuffix, primary + hostTokenMarkerSuffix} {
		if found, err := readHostTokenMarker(marker); err != nil || !found {
			t.Fatalf("enforced start left no marker at %s: %v, %v", marker, found, err)
		}
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(backup, link); err != nil {
		t.Fatal(err)
	}
	if mode := stoppedHostTokenMode(t, backup); mode != "compatibility" {
		t.Fatalf("backup policy before the retarget: %s", mode)
	}
	s, err = OpenWithHostTokens(link, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.HostTokensEnforced() {
		t.Fatal("retargeting the database symlink to a compatibility backup dropped enforcement")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if mode := stoppedHostTokenMode(t, backup); mode != "enforced" {
		t.Fatalf("backup policy after its first start: %s", mode)
	}
	if found, err := readHostTokenMarker(backup + hostTokenMarkerSuffix); err != nil || !found {
		t.Fatalf("backup was not marked: %v, %v", found, err)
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
		s, err := openDatabaseWithHostTokens(path, nil, "sqlite", require)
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
	s, err := Open(path, nil)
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
