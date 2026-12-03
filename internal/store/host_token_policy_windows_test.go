package store

import (
	"errors"
	"os"
	"strings"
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
	s, err := Open(path, nil)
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
	s, err = Open(path, nil)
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
}
