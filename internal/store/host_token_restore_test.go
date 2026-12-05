package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMarkRestoredWithHostTokensRevokesCopiedCredentials(t *testing.T) {
	file := liveHub(t)
	legacy := sha256.Sum256([]byte("copied-legacy"))
	bound := sha256.Sum256([]byte("copied-bound"))
	revoked := sha256.Sum256([]byte("copied-revoked"))
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec(`INSERT INTO HostToken(name,digest,created_ms,revoked_ms,last_used_ms,requests,host_id)
 VALUES('legacy',?,10,NULL,20,3,NULL),('bound',?,11,NULL,19,4,'east'),('revoked',?,12,18,17,5,'west')`, legacy[:], bound[:], revoked[:]); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := readFileState(t, file)
	made := time.UnixMilli(1800000000123)
	if err := MarkRestoredWithHostTokens(t.Context(), file, made); err != nil {
		t.Fatal(err)
	}
	again := made.Add(time.Second)
	if err := MarkRestoredWithHostTokens(t.Context(), file, again); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(file + ".host-tokens"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy preparation must not create a deployment marker: %v", err)
	}

	// Copy only the database file before examining the prepared copy. A marker
	// or revocation still in a sidecar would be lost in this handoff.
	alone := filepath.Join(t.TempDir(), "prepared.db")
	copyFile(t, file, alone)
	want := before
	want.markers, want.markedMS = 1, again.UnixMilli()
	if after := readFileState(t, alone); after != want {
		t.Fatalf("preparation changed the running state or failed to persist the marker:\nwant %+v\ngot  %+v", want, after)
	}
	dbCopy, err := sql.Open("sqlite", alone)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dbCopy.Close() }()
	var mode string
	if err := dbCopy.QueryRow("SELECT mode FROM HostTokenPolicy WHERE id=1").Scan(&mode); err != nil || mode != "enforced" {
		t.Fatalf("prepared mode = %q: %v", mode, err)
	}
	var preserved int
	if err := dbCopy.QueryRow(`SELECT COUNT(*) FROM HostToken WHERE
 (name='legacy' AND digest=? AND host_id IS NULL AND created_ms=10 AND last_used_ms=20 AND requests=3 AND revoked_ms=?)
 OR (name='bound' AND digest=? AND host_id='east' AND created_ms=11 AND last_used_ms=19 AND requests=4 AND revoked_ms=?)
 OR (name='revoked' AND digest=? AND host_id='west' AND created_ms=12 AND last_used_ms=17 AND requests=5 AND revoked_ms=18)`,
		legacy[:], made.UnixMilli(), bound[:], made.UnixMilli(), revoked[:]).Scan(&preserved); err != nil || preserved != 3 {
		t.Fatalf("preserved credential metadata and revocations: %d of 3, %v", preserved, err)
	}
}

func TestMarkRestoredWithHostTokensReportsStorageFailures(t *testing.T) {
	source := liveHub(t)
	execStoppedHostTokenDB(t, source, "INSERT INTO HostToken(name,digest,created_ms,host_id) VALUES('bound',X'12',1,'Host')")
	before := readFileState(t, source)
	made := time.UnixMilli(1800000000789)
	probe := filepath.Join(t.TempDir(), "probe.db")
	copyFile(t, source, probe)
	trace := &storageFault{}
	if err := markRestoredCopy(t.Context(), probe, made, true, registerFaultDriver(trace), filepath.Abs, filepath.EvalSymlinks); err != nil {
		t.Fatal(err)
	}
	commit := slices.Index(trace.trace, "COMMIT")
	if commit < 0 || !slices.Contains(trace.trace, "PRAGMA wal_checkpoint(TRUNCATE)") {
		t.Fatalf("missing durable write stages: %v", trace.trace)
	}
	for at, sqlText := range trace.trace {
		path := filepath.Join(t.TempDir(), "faulty.db")
		copyFile(t, source, path)
		driver := registerFaultDriver(&storageFault{at: at + 1})
		err := markRestoredCopy(t.Context(), path, made, true, driver, filepath.Abs, filepath.EvalSymlinks)
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("failure at %d (%s) lost: %v", at, sqlText, err)
		}
		want, mode := before, "compatibility"
		var revoked sql.NullInt64
		if at > commit {
			if !errors.Is(err, errNotInFile) {
				t.Fatalf("checkpoint failure did not report a live sidecar: %v", err)
			}
			want.markers, want.markedMS = 1, made.UnixMilli()
			mode = "enforced"
			revoked = sql.NullInt64{Int64: made.UnixMilli(), Valid: true}
		}
		var gotRevoked sql.NullInt64
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		err = db.QueryRow("SELECT revoked_ms FROM HostToken WHERE name='bound'").Scan(&gotRevoked)
		if err := errors.Join(err, db.Close()); err != nil {
			t.Fatal(err)
		}
		if got := readFileState(t, path); got != want || stoppedHostTokenMode(t, path) != mode || gotRevoked != revoked {
			t.Fatalf("failure at %d (%s) left inconsistent data: want %+v/%q/%v; got %+v/%v", at, sqlText, want, mode, revoked, got, gotRevoked)
		}
	}
}

func TestMarkRestoredWithHostTokensMigratesAndMarksAtomically(t *testing.T) {
	file := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schemaThrough32(t, db)
	legacy := sha256.Sum256([]byte("copied-legacy-token"))
	if _, err := db.Exec(`
INSERT INTO Meta VALUES(1,'old-stream',7);
INSERT INTO Repository(id,root_commit,name) VALUES('repo','root','old');
INSERT INTO Agent VALUES('ag_old','previous agent','repo','host','codex','/w',1);
INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,
 deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session,last_seen_ms)
 VALUES('ex_old','ag_old','repo','host','codex','old',1,'/w','main',7,0,'ended',0,0,0,1);
INSERT INTO HostToken(name,digest,created_ms,requests) VALUES('legacy',?,10,3);
CREATE TRIGGER refuse_restore_marker BEFORE INSERT ON RestoreMarker BEGIN
 SELECT RAISE(ABORT,'restore marker write refused');
END;
`, legacy[:]); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before := readFileState(t, file)
	made := time.UnixMilli(1800000000456)
	if err := MarkRestoredWithHostTokens(t.Context(), file, made); err == nil || !strings.Contains(err.Error(), "restore marker write refused") {
		t.Fatalf("expected marker failure after migrating and revoking: %v", err)
	}
	if after := readFileState(t, file); after != before {
		t.Fatalf("failed preparation changed the copy:\nbefore %+v\nafter  %+v", before, after)
	}
	dbOld, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbOld.Close() })
	var active int
	if err := dbOld.QueryRow("SELECT COUNT(*) FROM HostToken WHERE name='legacy' AND revoked_ms IS NULL").Scan(&active); err != nil || active != 1 {
		t.Fatalf("legacy credential was revoked by a failed preparation: %d, %v", active, err)
	}
	if _, err := dbOld.Exec("DROP TRIGGER refuse_restore_marker"); err != nil {
		t.Fatal(err)
	}
	if err := dbOld.Close(); err != nil {
		t.Fatal(err)
	}
	if err := MarkRestoredWithHostTokens(t.Context(), file, made); err != nil {
		t.Fatal(err)
	}
	dbPrepared, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dbPrepared.Close() }()
	var version, epoch, markedMS, retiredClock, revokedMS int64
	var stream, mode string
	if err := dbPrepared.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), stream_id, boot_epoch,
 (SELECT mode FROM HostTokenPolicy WHERE id=1), (SELECT made_ms FROM RestoreMarker WHERE id=1),
 (SELECT latest_terminal_ms FROM Agent WHERE id='ag_old' AND latest_terminal_state='ended'),
 (SELECT revoked_ms FROM HostToken WHERE name='legacy' AND host_id IS NULL AND digest=? AND requests=3)
 FROM Meta WHERE id=1`, legacy[:]).Scan(&version, &stream, &epoch, &mode, &markedMS, &retiredClock, &revokedMS); err != nil {
		t.Fatal(err)
	}
	if version != latestVersion || stream != before.stream || epoch != before.epoch || mode != "enforced" ||
		markedMS != made.UnixMilli() || retiredClock != made.UnixMilli() || revokedMS != made.UnixMilli() {
		t.Fatalf("prepared state: schema %d stream %q epoch %d mode %q marker %d retention %d revocation %d",
			version, stream, epoch, mode, markedMS, retiredClock, revokedMS)
	}
}
