package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRestoreRehearsalRefusesCurrentSchemaWithoutMeta(t *testing.T) {
	for name, extra := range map[string]string{
		"plain": "",
		// A table named after the pragma function shadows it in a FROM clause; the version read
		// must still be the file's own.
		"shadowed version": "; CREATE TABLE pragma_user_version(user_version INTEGER); INSERT INTO pragma_user_version VALUES(20)",
	} {
		t.Run(name, func(t *testing.T) {
			path := liveHub(t)
			execStoppedHostTokenDB(t, path, "DELETE FROM Meta"+extra)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := InspectRestorePolicy(t.Context(), path, false); !errors.Is(err, errNotAHub) {
				t.Fatalf("inspection accepted a current schema with no Meta row: %v", err)
			}
			if err := PrepareRestoreRehearsal(t.Context(), path, time.Now()); !errors.Is(err, errNotAHub) {
				t.Fatalf("preparation accepted a current schema with no Meta row: %v", err)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("a refused preparation changed the copy: %v", err)
			}
		})
	}
}

// A legacy copy without a stream whose version cannot be read is refused with that failure, and
// the copy keeps its credentials and policy.
func TestRestoreRehearsalReportsAnUnreadableLegacyVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	schemaThrough32(t, db)
	if _, err := db.Exec("INSERT INTO HostToken(name,digest,created_ms) VALUES('legacy',X'12',10)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trace := &storageFault{}
	probe := filepath.Join(t.TempDir(), "probe.db")
	if err := os.WriteFile(probe, before, 0o600); err != nil {
		t.Fatal(err)
	}
	options := restorePreparation{requireHostTokens: true}
	if err := prepareRestoreCopy(t.Context(), probe, time.Now(), options, registerFaultDriver(trace), filepath.Abs, filepath.EvalSymlinks); err != nil {
		t.Fatal(err)
	}
	at := slices.Index(trace.trace, "PRAGMA main.user_version") + 1
	if at == 0 {
		t.Fatalf("the legacy preparation no longer reads the version: %v", trace.trace)
	}
	err = prepareRestoreCopy(t.Context(), path, time.Now(), options, registerFaultDriver(&storageFault{at: at}), filepath.Abs, filepath.EvalSymlinks)
	if !errors.Is(err, errStorageFault) {
		t.Fatalf("an unreadable version: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("a refused preparation changed the copy: %v", err)
	}
}

func TestInspectRestorePolicyCountsPreBindingCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup #1.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schemaThrough32(t, db)
	if _, err := db.Exec(`
INSERT INTO Meta VALUES(1,'old-stream',7);
INSERT INTO HostToken(name,digest,created_ms) VALUES('legacy',X'12',10);
INSERT INTO HostToken(name,digest,created_ms,revoked_ms) VALUES('retired',X'34',10,11);
`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, require := range []bool{false, true} {
		want := RestorePolicy{Stream: "old-stream", Enforced: require}
		if require {
			want.BlockingCredentials = 1
		}
		policy, err := InspectRestorePolicy(t.Context(), path, require)
		if err != nil || policy != want {
			t.Fatalf("restore policy %+v, want %+v: %v", policy, want, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("snapshot changed during inspection: %v", err)
	}
}

func TestPrepareRestoreRehearsalPreservesTheExistingMarkerState(t *testing.T) {
	for _, name := range []string{"marked", "unmarked"} {
		t.Run(name, func(t *testing.T) {
			path := liveHub(t)
			if name == "marked" {
				if err := MarkRestored(t.Context(), path, time.UnixMilli(1800000000000)); err != nil {
					t.Fatal(err)
				}
			}
			execStoppedHostTokenDB(t, path, "INSERT INTO HostToken(name,digest,created_ms,host_id) VALUES('copied',X'12',10,'host-a')")
			before := readFileState(t, path)
			if err := PrepareRestoreRehearsal(t.Context(), path, time.UnixMilli(1800000001234)); err != nil {
				t.Fatal(err)
			}
			if after := readFileState(t, path); after != before {
				t.Fatalf("preparation changed restore or lifecycle state: before %+v after %+v", before, after)
			}
			if mode := stoppedHostTokenMode(t, path); mode != "enforced" {
				t.Fatalf("scratch policy: %s", mode)
			}
			policy, err := InspectRestorePolicy(t.Context(), path, false)
			if err != nil || policy.BlockingCredentials != 0 || !policy.Enforced || policy.Marked != (name == "marked") {
				t.Fatalf("prepared scratch policy: %+v, %v", policy, err)
			}
		})
	}
}

// Inspection reads the snapshot or refuses it; a snapshot it cannot read is never taken for an
// unmarked or compatibility one.
func TestInspectRestorePolicyRefusesWhatItCannotRead(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InspectRestorePolicy(cancelled, liveHub(t), false); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled inspection: %v", err)
	}
	for name, setup := range map[string]string{
		// The unversioned file has a saved stream, so only the startup-schema check refuses it.
		"unversioned schema objects":  "CREATE TABLE Meta(id INTEGER PRIMARY KEY, stream_id TEXT); INSERT INTO Meta VALUES(1,'stream')",
		"versioned file with no Meta": "PRAGMA user_version=20",
	} {
		path := filepath.Join(t.TempDir(), "snapshot.db")
		execStoppedHostTokenDB(t, path, setup)
		policy, err := InspectRestorePolicy(t.Context(), path, true)
		want := "no such table: Meta"
		if name == "unversioned schema objects" {
			want = "cannot open an unversioned database with existing schema objects"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s inspected as %+v: %v", name, policy, err)
		}
	}
	if _, err := InspectRestorePolicy(t.Context(), filepath.Join(t.TempDir(), "missing.db"), false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing snapshot: %v", err)
	}
	// A marker table that cannot be read leaves the marker unknown, not absent.
	marker := liveHub(t)
	execStoppedHostTokenDB(t, marker, "DROP TABLE RestoreMarker; PRAGMA writable_schema=ON; INSERT INTO sqlite_schema VALUES('table','RestoreMarker','RestoreMarker',0,'CREATE VIRTUAL TABLE RestoreMarker USING unknown_module()')")
	if _, err := InspectRestorePolicy(t.Context(), marker, false); err == nil || !strings.Contains(err.Error(), "unknown_module") {
		t.Fatalf("an unreadable marker: %v", err)
	}
	policy := liveHub(t)
	execStoppedHostTokenDB(t, policy, "DELETE FROM HostTokenPolicy")
	if _, err := InspectRestorePolicy(t.Context(), policy, false); err == nil || !strings.Contains(err.Error(), "host token policy") {
		t.Fatalf("a snapshot without its host-token policy: %v", err)
	}
}

func TestInspectRestorePolicyReadsARelativePath(t *testing.T) {
	path := liveHub(t)
	t.Chdir(filepath.Dir(path))
	policy, err := InspectRestorePolicy(t.Context(), filepath.Base(path), false)
	if err != nil || policy.Stream == "" || policy.Marked {
		t.Fatalf("relative snapshot: %+v, %v", policy, err)
	}
}
