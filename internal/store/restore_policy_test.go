package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoreRehearsalRefusesCurrentSchemaWithoutMeta(t *testing.T) {
	path := liveHub(t)
	execStoppedHostTokenDB(t, path, "DELETE FROM Meta")
	if _, err := InspectRestorePolicy(t.Context(), path, false); !errors.Is(err, errNotAHub) {
		t.Fatalf("inspection accepted a current schema with no Meta row: %v", err)
	}
	if err := PrepareRestoreRehearsal(t.Context(), path, time.Now()); !errors.Is(err, errNotAHub) {
		t.Fatalf("preparation accepted a current schema with no Meta row: %v", err)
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
