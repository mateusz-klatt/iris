package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestHostTokenMarkerWindowsPathsPreserveLongAndUNCNames(t *testing.T) {
	local := `C:\` + strings.Repeat(`deployment\`, 30) + `hub.db.host-tokens`
	for _, path := range []struct{ input, want string }{
		{local, `\\?\` + local},
		{`\\server\share\hub.db.host-tokens`, `\\?\UNC\server\share\hub.db.host-tokens`},
		{`\\?\C:\deployment\hub.db.host-tokens`, `\\?\C:\deployment\hub.db.host-tokens`},
	} {
		got, err := hostTokenMarkerWindowsPath(path.input)
		if err != nil {
			t.Fatal(err)
		}
		if name := windows.UTF16PtrToString(got); name != path.want {
			t.Errorf("Win32 path = %q, want %q", name, path.want)
		}
	}
}

func TestHostTokenMarkerWindowsRejectsNULInEitherPublishPath(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, "pending")
	target := filepath.Join(dir, "hub.db"+hostTokenMarkerSuffix)
	if err := os.WriteFile(temp, []byte(hostTokenMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []struct {
		name, from, to string
	}{
		{"source", temp + "\x00suffix", target},
		{"destination", temp, target + "\x00suffix"},
	} {
		t.Run(path.name, func(t *testing.T) {
			if err := publishHostTokenMarkerFile(path.from, path.to); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("publish with NUL in %s path: %v", path.name, err)
			}
			if got, err := os.ReadFile(temp); err != nil || string(got) != hostTokenMarker {
				t.Fatalf("publish changed the pending marker: %q, %v", got, err)
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("publish touched the destination without the NUL suffix: %v", err)
			}
		})
	}
}

func TestHostTokenMarkerWindowsFlushFailureRollsBackStartup(t *testing.T) {
	path := liveHub(t)
	marker := path + hostTokenMarkerSuffix
	if err := writeHostTokenMarker(marker); err != nil {
		t.Fatal(err)
	}
	before := readFileState(t, path)
	want := errors.New("marker file flush failed")
	original := syncHostTokenMarkerFile
	t.Cleanup(func() { syncHostTokenMarkerFile = original })
	syncHostTokenMarkerFile = func(*os.File) error { return want }
	s, err := OpenWithHostTokens(path, nil, path+hostTokenMarkerSuffix, false)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, want) {
		t.Fatalf("startup ignored marker flush failure: %v", err)
	}
	if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != "compatibility" {
		t.Fatalf("failed flush changed SQLite state: before %+v after %+v", before, after)
	}
	if found, err := readHostTokenMarker(marker); err != nil || !found {
		t.Fatalf("failed flush removed the marker: %v, %v", found, err)
	}

	syncHostTokenMarkerFile = original
	s, err = OpenWithHostTokens(path, nil, path+hostTokenMarkerSuffix, false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.HostTokensEnforced() {
		t.Error("startup did not retry enforcement from the existing marker")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if mode := stoppedHostTokenMode(t, path); mode != "enforced" {
		t.Fatalf("stored policy: %s", mode)
	}

	syncHostTokenMarkerFile = func(*os.File) error { return want }
	s, err = OpenWithHostTokens(path, nil, path+hostTokenMarkerSuffix, false)
	if err != nil {
		t.Fatalf("startup repeated the marker flush after SQLite committed enforcement: %v", err)
	}
	defer func() { _ = s.Close() }()
	if !s.HostTokensEnforced() {
		t.Fatal("startup lost committed enforcement")
	}
}

func TestHostTokenMarkerWindowsRemovedBeforeFlushRollsBackStartup(t *testing.T) {
	path := liveHub(t)
	marker := path + hostTokenMarkerSuffix
	if err := writeHostTokenMarker(marker); err != nil {
		t.Fatal(err)
	}
	before := readFileState(t, path)
	original := readHostTokenMarkerFile
	t.Cleanup(func() { readHostTokenMarkerFile = original })
	readHostTokenMarkerFile = func(name string) ([]byte, error) {
		data, err := original(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		return data, nil
	}

	s, err := OpenWithHostTokens(path, nil, path+hostTokenMarkerSuffix, false)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup ignored marker removal before the flush: %v", err)
	}
	if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != "compatibility" {
		t.Fatalf("startup changed SQLite state without the marker: before %+v after %+v", before, after)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup recreated the marker: %v", err)
	}
}
