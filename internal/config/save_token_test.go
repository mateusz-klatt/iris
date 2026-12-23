package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDefaultPrefersAnOwnerFile(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, dir)
	}
	shared, err := Default()
	if err != nil || filepath.Base(shared.TokenFile) != "hub.token" {
		t.Fatalf("%+v (%v)", shared, err)
	}
	owner := filepath.Join(filepath.Dir(shared.TokenFile), OwnerTokenName)
	if _, err = Token(owner); err != nil {
		t.Fatal(err)
	}
	separate, err := Default()
	if err != nil || separate.TokenFile != owner || separate.Database != shared.Database {
		t.Fatalf("%+v (%v)", separate, err)
	}
}

func TestSaveTokenReplacesTheFileOrLeavesIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "iris")
	path := filepath.Join(dir, "hub.token")
	saved := func(want string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		entries, errDir := os.ReadDir(dir)
		if err != nil || errDir != nil || string(raw) != want+"\n" || len(entries) != 1 {
			t.Fatalf("%q beside %v (%v, %v)", raw, entries, err, errDir)
		}
	}
	for _, token := range []string{"first", "second"} {
		if err := SaveToken(path, token); err != nil {
			t.Fatal(err)
		}
		saved(token)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("%v (%v)", info.Mode(), err)
	}
	for _, name := range []string{"hub.token", "missing.token"} {
		if err := CheckTokenFile(filepath.Join(dir, name)); err != nil {
			t.Fatal(name, err)
		}
		saved("second")
	}

	original := syncTokenFile
	t.Cleanup(func() { syncTokenFile = original })
	syncTokenFile = func(*os.File) error { return errors.New("disk full") }
	for name, try := range tokenFileCalls {
		if err := try(path); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatal(name, err)
		}
		saved("second")
	}
}

// tokenFileCalls save a token or check whether one could be saved. Both stop at the same things.
var tokenFileCalls = map[string]func(string) error{
	"SaveToken":      func(path string) error { return SaveToken(path, "third") },
	"CheckTokenFile": CheckTokenFile,
}

func TestSaveTokenRefusesWhatIsNotATokenFile(t *testing.T) {
	for name, try := range tokenFileCalls {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := try(dir); err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Fatalf("a directory was accepted: %v", err)
			}
			file := filepath.Join(dir, "file")
			if err := try(file); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := try(filepath.Join(file, "hub.token")); err == nil {
				t.Fatal("a file was used as a directory")
			}
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				return // neither obeys the mode bits below
			}
			closed := filepath.Join(dir, "closed")
			if err := os.Mkdir(closed, 0o500); err != nil {
				t.Fatal(err)
			}
			if err := try(filepath.Join(closed, "hub.token")); !errors.Is(err, os.ErrPermission) {
				t.Fatal(err)
			}
		})
	}
}
