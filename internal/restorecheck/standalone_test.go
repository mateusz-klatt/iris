package restorecheck

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

func TestRestoreCheckRejectsBackupSidecars(t *testing.T) {
	for _, tc := range []struct {
		name      string
		suffix    string
		directory bool
	}{
		{name: "nonempty WAL", suffix: "-wal"},
		{name: "nonempty rollback journal", suffix: "-journal"},
		{name: "nonregular sidecar", suffix: "-wal", directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := backup(t, false)
			before, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			sidecar := src + tc.suffix
			sidecarData := []byte("preserve the source sidecar")
			if tc.directory {
				if err := os.Mkdir(sidecar, 0o700); err != nil {
					t.Fatal(err)
				}
				sidecar = filepath.Join(sidecar, "keep")
			}
			if err := os.WriteFile(sidecar, sidecarData, 0o600); err != nil {
				t.Fatal(err)
			}

			scratch := filepath.Join(t.TempDir(), "scratch")
			err = Run(t.Context(), src, scratch, Options{}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "sidecar") || !strings.Contains(err.Error(), tc.suffix) {
				t.Fatalf("restore-check did not identify the %s sidecar: %v", tc.suffix, err)
			}
			if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("sidecar refusal created scratch: %v", err)
			}
			if after, err := os.ReadFile(src); err != nil || !bytes.Equal(after, before) {
				t.Fatalf("sidecar refusal changed the source: %v", err)
			}
			if after, err := os.ReadFile(sidecar); err != nil || !bytes.Equal(after, sidecarData) {
				t.Fatalf("sidecar refusal changed the source sidecar: %v", err)
			}
		})
	}
}

func TestRestoreCheckRefusesWhenSidecarsCannotBeInspected(t *testing.T) {
	// The name fits in one path component on the standard CI filesystems.
	// Its WAL name would require a 256-character component.
	src := filepath.Join(t.TempDir(), strings.Repeat("x", 252))
	if err := os.WriteFile(src, []byte("backup"), 0o600); err != nil {
		t.Skipf("the scratch filesystem does not support a 252-character filename: %v", err)
	}

	scratch := filepath.Join(t.TempDir(), "scratch")
	err := Run(t.Context(), src, scratch, Options{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "inspect the backup's -wal sidecar") {
		t.Fatalf("restore-check did not report the sidecar inspection error: %v", err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sidecar inspection failure created scratch: %v", err)
	}
}

func TestRestoreCheckAcceptsEmptyRegularSidecars(t *testing.T) {
	src, err := filepath.EvalSymlinks(backup(t, false))
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{src + "-wal", src + "-journal"}
	for _, path := range paths {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scratch := filepath.Join(t.TempDir(), "scratch")
	if err := Run(t.Context(), src, scratch, Options{}, io.Discard); err != nil {
		t.Fatalf("restore-check refused empty sidecars: %v", err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != 0 {
			t.Fatalf("restore-check changed the empty sidecar %q", path)
		}
	}
}

func TestRestoreCheckFailsIfTheCopiedSourceChangesOrDisappears(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(string) error
	}{
		{"contents change", "the backup's contents changed", func(path string) error {
			return os.WriteFile(path, []byte("different bytes"), 0o600)
		}},
		{"source disappears", "", os.Remove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := backup(t, false)
			changeSourceAfterCopy(t, func() {
				if err := tc.change(src); err != nil {
					t.Fatal(err)
				}
			})

			var out bytes.Buffer
			err := Run(t.Context(), src, filepath.Join(t.TempDir(), "scratch"), Options{}, &out)
			reason := tc.reason
			if reason == "" {
				reason = src
			}
			_, detail, found := strings.Cut(out.String(), "FAIL verify that the backup is unchanged: ")
			if err == nil || !found || !strings.Contains(detail, reason) {
				t.Fatalf("restore-check did not fail the final source check: %v\n%s", err, &out)
			}
		})
	}
}

func changeSourceAfterCopy(t *testing.T, change func()) {
	t.Helper()
	real := now
	now = func() time.Time {
		change()
		return real()
	}
	t.Cleanup(func() { now = real })
}

func TestRestoreCheckRejectsInconsistentBackupBeforeRehearsal(t *testing.T) {
	src := backup(t, false)
	db, err := sql.Open("sqlite", sqlitefile.URI(src)+"?_pragma=ignore_check_constraints(1)")
	if err != nil {
		t.Fatal(err)
	}
	// The invalid audit row stays readable but fails SQLite's integrity check. Ordinary
	// restore rehearsal does not inspect the console audit log.
	_, err = db.ExecContext(t.Context(), `INSERT INTO ConsoleAction(action,outcome,created_ms,actor_kind) VALUES('probe','ok',1,'invalid')`)
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := sql.Open("sqlite", sqlitefile.URI(src)+"?mode=ro&immutable=1")
	var actor string
	err = snapshot.QueryRowContext(t.Context(), `SELECT actor_kind FROM ConsoleAction WHERE action='probe'`).Scan(&actor)
	if err := errors.Join(err, snapshot.Close()); err != nil || actor != "invalid" {
		t.Fatalf("the standalone fixture has actor kind %q: %v", actor, err)
	}
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}

	scratch := filepath.Join(t.TempDir(), "scratch")
	var out bytes.Buffer
	err = Run(t.Context(), src, scratch, Options{}, &out)
	if err == nil || !strings.Contains(err.Error(), "integrity check") || !strings.Contains(err.Error(), "ConsoleAction") {
		t.Fatalf("restore-check did not report the failed integrity check: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "== recovery rehearsal") {
		t.Fatalf("restore-check began rehearsal on an inconsistent copy:\n%s", out.String())
	}
	if after, err := os.ReadFile(src); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("integrity refusal changed the source: %v", err)
	}
	if copied, err := os.ReadFile(filepath.Join(scratch, "hub.db")); err != nil || !bytes.Equal(copied, before) {
		t.Fatalf("integrity refusal changed the scratch copy: %v", err)
	}
}
