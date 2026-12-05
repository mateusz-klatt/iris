package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func execStoppedHostTokenDB(t *testing.T, path, sqlText string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, execErr := db.Exec(sqlText)
	if err := errors.Join(execErr, db.Close()); err != nil {
		t.Fatal(err)
	}
}

// A database opened through a different configured path has a marker beside each; the same
// path is marked once.
func TestHostTokenMarkerPathsCoverConfiguredAndResolved(t *testing.T) {
	if got := hostTokenMarkerPaths("/srv/hub.db", "/srv/hub.db"); len(got) != 1 || got[0] != "/srv/hub.db"+hostTokenMarkerSuffix {
		t.Fatalf("same path: %v", got)
	}
	got := hostTokenMarkerPaths("/srv/hub.db", "/data/primary.db")
	if len(got) != 2 || got[0] != "/data/primary.db"+hostTokenMarkerSuffix || got[1] != "/srv/hub.db"+hostTokenMarkerSuffix {
		t.Fatalf("configured and resolved: %v", got)
	}
}

func stoppedHostTokenMode(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var mode string
	if err := db.QueryRow("SELECT mode FROM HostTokenPolicy WHERE id=1").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return mode
}

func TestHostTokenStartupPersistsEveryEnforcementSource(t *testing.T) {
	for _, source := range []string{"explicit requirement", "SQLite", "deployment marker"} {
		t.Run(source, func(t *testing.T) {
			path := liveHub(t)
			execStoppedHostTokenDB(t, path, `
INSERT INTO HostToken(name,digest,created_ms,host_id) VALUES('bound',X'12',1,'Host');
INSERT INTO HostToken(name,digest,created_ms,revoked_ms) VALUES('legacy-retired',X'34',2,3);
`)
			switch source {
			case "SQLite":
				execStoppedHostTokenDB(t, path, "UPDATE HostTokenPolicy SET mode='enforced'")
			case "deployment marker":
				if err := writeHostTokenMarker(path + hostTokenMarkerSuffix); err != nil {
					t.Fatal(err)
				}
			}
			// The exported entry point is what iris serve uses for --require-host-tokens.
			s, err := OpenWithHostTokens(path, nil, source == "explicit requirement")
			if err != nil {
				t.Fatal(err)
			}
			if !s.HostTokensEnforced() || rowCount(t, s, "SELECT COUNT(*) FROM HostToken WHERE revoked_ms IS NULL AND host_id='Host'") != 1 {
				t.Fatal("startup lost enforcement or changed a bound credential")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if mode := stoppedHostTokenMode(t, path); mode != "enforced" {
				t.Fatalf("stored policy: %s", mode)
			}
			if found, err := readHostTokenMarker(path + hostTokenMarkerSuffix); err != nil || !found {
				t.Fatalf("enforcement marker: %v, %v", found, err)
			}
		})
	}
}

func TestHostTokenStartupRefusesBeforeRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name, host, refusal string
		restore             bool
	}{
		{"unbound credential", "NULL", "active unbound host tokens", false},
		{"bound copied credential", "'Host'", "revocation of all copied host tokens", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path := liveHub(t)
			execStoppedHostTokenDB(t, path, "INSERT INTO HostToken(name,digest,created_ms,host_id) VALUES('active',X'12',1,"+scenario.host+")")
			if scenario.restore {
				if err := MarkRestored(t.Context(), path, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			before := readFileState(t, path)
			if s, err := openDatabaseWithHostTokens(path, nil, "sqlite", true); err == nil {
				_ = s.Close()
				t.Fatal("enforcement accepted a forbidden credential")
			} else if !strings.Contains(err.Error(), scenario.refusal) {
				t.Fatal(err)
			}
			if state := readFileState(t, path); state != before {
				t.Fatalf("refused startup changed the database state: before %+v after %+v", before, state)
			}
			if mode := stoppedHostTokenMode(t, path); mode != "compatibility" {
				t.Fatalf("refused startup changed the database policy to %q", mode)
			}
			if found, err := readHostTokenMarker(path + hostTokenMarkerSuffix); err != nil || found {
				t.Fatalf("refused startup wrote the marker: %v, %v", found, err)
			}
		})
	}
}

func TestHostTokenMarkerKeepsTheFloorAfterInterruptedCommitAndReplacement(t *testing.T) {
	path := liveHub(t)
	backup := filepath.Join(t.TempDir(), "compat.db")
	copyFile(t, path, backup)
	before := readFileState(t, path)
	driver := registerFaultDriver(&storageFault{discover: true})
	if s, err := openDatabaseWithHostTokens(path, nil, driver, true); !errors.Is(err, errStorageFault) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("commit fault: %v", err)
	}
	if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != "compatibility" {
		t.Fatalf("interrupted startup changed SQLite state: before %+v after %+v", before, after)
	}
	if found, err := readHostTokenMarker(path + hostTokenMarkerSuffix); err != nil || !found {
		t.Fatalf("interrupted commit did not leave the enforcement floor: %v, %v", found, err)
	}
	copyFile(t, backup, path)
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if !s.HostTokensEnforced() || rowCount(t, s, "SELECT COUNT(*) FROM HostTokenPolicy WHERE mode='enforced'") != 1 {
		t.Fatal("compatibility backup removed the enforcement floor")
	}
}

func TestCorruptHostTokenPolicyRefusesStartup(t *testing.T) {
	for _, scenario := range []struct {
		name string
		seed func(*testing.T, string)
		want string
	}{
		{
			"missing singleton",
			func(t *testing.T, path string) { execStoppedHostTokenDB(t, path, "DELETE FROM HostTokenPolicy") },
			"read host token policy",
		},
		{
			"invalid database mode",
			func(t *testing.T, path string) {
				execStoppedHostTokenDB(t, path, "PRAGMA ignore_check_constraints=ON; UPDATE HostTokenPolicy SET mode='unknown'")
			},
			"invalid host token policy",
		},
		{
			"nonregular marker",
			func(t *testing.T, path string) {
				if err := os.Mkdir(path+hostTokenMarkerSuffix, 0700); err != nil {
					t.Fatal(err)
				}
			},
			"invalid host token enforcement marker",
		},
		{
			"invalid marker content",
			func(t *testing.T, path string) {
				if err := os.WriteFile(path+hostTokenMarkerSuffix, []byte(strings.Repeat("x", len(hostTokenMarker))), 0600); err != nil {
					t.Fatal(err)
				}
			},
			"invalid host token enforcement marker",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path := liveHub(t)
			scenario.seed(t, path)
			before := readFileState(t, path)
			if s, err := Open(path, nil); err == nil {
				_ = s.Close()
				t.Fatal("opened with an invalid policy")
			} else if !strings.Contains(err.Error(), scenario.want) {
				t.Fatal(err)
			}
			if after := readFileState(t, path); after != before {
				t.Fatalf("invalid policy changed the database state: before %+v after %+v", before, after)
			}
		})
	}
}

func TestHostTokenMarkerReadFailureCannotRelaxTheFloor(t *testing.T) {
	badPath := filepath.Join(t.TempDir(), "invalid\x00marker")
	if found, err := readHostTokenMarker(badPath); err == nil || found || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid path was treated as absent: %v, %v", found, err)
	}

	path := liveHub(t)
	if err := writeHostTokenMarker(path + hostTokenMarkerSuffix); err != nil {
		t.Fatal(err)
	}
	before := readFileState(t, path)
	want := errors.New("marker read unavailable")
	original := readHostTokenMarkerFile
	t.Cleanup(func() { readHostTokenMarkerFile = original })
	readHostTokenMarkerFile = func(string) ([]byte, error) { return nil, want }
	if s, err := Open(path, nil); !errors.Is(err, want) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("startup ignored marker read error: %v", err)
	}
	if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != "compatibility" {
		t.Fatalf("marker read failure changed the database: before %+v after %+v", before, after)
	}
}

func TestHostTokenMarkerWriteFailureRollsBackStartup(t *testing.T) {
	want := errors.New("marker storage unavailable")
	for _, step := range []string{"protect", "write", "sync"} {
		t.Run(step, func(t *testing.T) {
			path := liveHub(t)
			before := readFileState(t, path)
			protect, write, sync := protectHostTokenMarkerFile, writeHostTokenMarkerFile, syncHostTokenMarkerFile
			t.Cleanup(func() {
				protectHostTokenMarkerFile, writeHostTokenMarkerFile, syncHostTokenMarkerFile = protect, write, sync
			})
			switch step {
			case "protect":
				protectHostTokenMarkerFile = func(string) error { return want }
			case "write":
				writeHostTokenMarkerFile = func(*os.File, string) (int, error) { return 0, want }
			case "sync":
				syncHostTokenMarkerFile = func(*os.File) error { return want }
			}
			if s, err := openDatabaseWithHostTokens(path, nil, "sqlite", true); !errors.Is(err, want) {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("startup ignored marker %s error: %v", step, err)
			}
			if state := readFileState(t, path); state != before || stoppedHostTokenMode(t, path) != "compatibility" {
				t.Fatalf("failed publication changed the database: before %+v after %+v", before, state)
			}
			if matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".host-tokens-*")); err != nil || len(matches) != 0 {
				t.Fatalf("failed publication left temporary marker material: %v, %v", matches, err)
			}
			if found, err := readHostTokenMarker(path + hostTokenMarkerSuffix); err != nil || found {
				t.Fatalf("failed publication left a policy at the final path: %v, %v", found, err)
			}
		})
	}
}

func TestHostTokenMarkerNeverOverwritesAnExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db"+hostTokenMarkerSuffix)
	const original = "repair-required"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeHostTokenMarker(path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected refusal to overwrite deployment state: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != original {
		t.Fatalf("failed publication changed the existing marker: %v", err)
	}
	if err := writeHostTokenMarker(filepath.Join(dir, "missing", filepath.Base(path))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publishing without the deployment directory silently succeeded: %v", err)
	}
}

func TestHostTokenStartupRollsBackOnPolicySQLFailure(t *testing.T) {
	source := liveHub(t)
	before := readFileState(t, source)
	probe := filepath.Join(t.TempDir(), "probe.db")
	copyFile(t, source, probe)
	trace := &storageFault{discover: true}
	if s, err := openDatabaseWithHostTokens(probe, nil, registerFaultDriver(trace), true); !errors.Is(err, errStorageFault) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("discover enforced startup: %v", err)
	}
	checks := 0
	for at, sqlText := range trace.trace {
		if !strings.Contains(sqlText, "HostToken") {
			continue
		}
		checks++
		path := filepath.Join(t.TempDir(), "faulty.db")
		copyFile(t, source, path)
		fault := registerFaultDriver(&storageFault{at: at + 1})
		if s, err := openDatabaseWithHostTokens(path, nil, fault, true); !errors.Is(err, errStorageFault) {
			if s != nil {
				_ = s.Close()
			}
			t.Fatalf("policy statement %q: %v", sqlText, err)
		}
		if after := readFileState(t, path); after != before || stoppedHostTokenMode(t, path) != "compatibility" {
			t.Fatalf("failed %q changed startup state: before %+v after %+v", sqlText, before, after)
		}
		if found, err := readHostTokenMarker(path + hostTokenMarkerSuffix); err != nil || found {
			t.Fatalf("failed %q wrote a deployment marker: %v, %v", sqlText, found, err)
		}
	}
	if checks != 3 {
		t.Fatalf("expected to fault policy read, credential validation and policy persistence; found %d statements", checks)
	}
}
