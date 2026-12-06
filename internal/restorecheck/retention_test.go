package restorecheck

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestRestoreCheckStartsLegacyRetentionOnTheCopy(t *testing.T) {
	src := filepath.Join(t.TempDir(), "pre-migration.db")
	initial, err := os.ReadFile("../store/migrations/001.sql")
	if err != nil {
		t.Fatal(err)
	}
	versioned, err := os.ReadFile("../store/migrations/002.sql")
	if err != nil {
		t.Fatal(err)
	}
	// Migration 002 records the historical schema version used by this backup.
	seedRetentionBackup(t, src, string(initial)+string(versioned)+`
INSERT INTO Repository(id,root_commit) VALUES('repo','root');
INSERT INTO Agent VALUES('legacy','legacy','repo','host','codex','/w',1);
INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,
 boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session)
 VALUES('end','legacy','repo','host','codex','s',1,'/w','main',1,0,'ended',0,0,0);
`)
	copy := rehearseRetentionBackup(t, src, "retire 0 Agents and remove 0 repositories")
	if n, err := scalar(copy, "SELECT COUNT(*) FROM Agent WHERE id='legacy' AND latest_terminal_state='ended' AND latest_terminal_ms>=? AND retired_ms IS NULL", time.Now().Add(-time.Minute).UnixMilli()); err != nil || n != 1 {
		t.Fatalf("scratch did not start a fresh clock for the legacy Agent: %d, %v", n, err)
	}
}

// For an enforced destination, a versioned legacy snapshot whose first start never wrote its
// Meta row is rehearsed, not refused as "not an Iris hub database": the scratch copy is migrated,
// gets a stream and runs enforced (#548, ported onto #584).
func TestRestoreCheckRehearsesAnUninitializedLegacySnapshotForAnEnforcedDestination(t *testing.T) {
	src := filepath.Join(t.TempDir(), "pre-migration.db")
	initial, err := os.ReadFile("../store/migrations/001.sql")
	if err != nil {
		t.Fatal(err)
	}
	versioned, err := os.ReadFile("../store/migrations/002.sql")
	if err != nil {
		t.Fatal(err)
	}
	seedRetentionBackup(t, src, string(initial)+string(versioned)+`
INSERT INTO Repository(id,root_commit) VALUES('repo','root');
`)
	scratch := filepath.Join(t.TempDir(), "scratch")
	var out bytes.Buffer
	if err := Run(t.Context(), src, scratch, Options{RequireHostTokens: true}, &out); err != nil {
		t.Fatalf("restore-check = %v\n%s", err, &out)
	}
	copy := filepath.Join(scratch, "hub.db")
	if n, err := scalar(copy, "SELECT COUNT(*) FROM Meta WHERE id=1 AND stream_id<>'' AND EXISTS(SELECT 1 FROM HostTokenPolicy WHERE mode='enforced')"); err != nil || n != 1 {
		t.Fatalf("scratch did not initialize an enforced stream: %d, %v", n, err)
	}
}

func TestRestoreCheckRetiresOnlyEligibleRecordsInAPreSweepBackup(t *testing.T) {
	src := backup(t, true)
	old := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	seedRetentionBackup(t, src, `
INSERT INTO Repository(id,root_commit,name,empty_since_ms) VALUES('empty','root','empty',?1);
INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot,latest_terminal_state,latest_terminal_ms)
 SELECT 'sender','sender',id,'old','codex','/w',1,'ended',?1 FROM Repository WHERE id<>'empty'
 UNION ALL SELECT 'protected','protected',id,'old','codex','/w',2,'ended',?1 FROM Repository WHERE id<>'empty';
INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,
 boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session,last_seen_ms)
 SELECT 'sent',id,repository_id,host,client,'sent',1,worktree,'main',1,0,'ended',0,0,0,?1 FROM Agent WHERE id='sender';
-- Record the end after inserting the Execution, as the hub does.
UPDATE Agent SET latest_terminal_state='ended',latest_terminal_ms=?1 WHERE id='sender';
INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id)
 SELECT 'kept','sent','kept','body',?1,repository_id,'kept' FROM Agent WHERE id='sender';
INSERT INTO Delivery(id,message_id,recipient_agent_id) VALUES('pending','kept','protected');
`, old)
	markBackup(t, src)
	copy := rehearseRetentionBackup(t, src, "retire 1 Agents and remove 1 repositories")
	for _, probe := range []struct {
		query string
		want  int
	}{
		{"SELECT COUNT(*) FROM Agent WHERE id='sender' AND name='sender' AND retired_ms IS NOT NULL", 1},
		{"SELECT COUNT(*) FROM Agent WHERE id='protected' AND retired_ms IS NULL", 1},
		{"SELECT COUNT(*) FROM DeliveryState WHERE id='pending' AND state='pending'", 1},
		{"SELECT COUNT(*) FROM Repository WHERE id='empty'", 0},
		{"SELECT COUNT(*) FROM pragma_foreign_key_check", 0},
	} {
		if got, err := scalar(copy, probe.query); err != nil || got != probe.want {
			t.Fatalf("%s = %d, want %d: %v", probe.query, got, probe.want, err)
		}
	}
	s, err := store.Open(copy, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if counts, err := s.Sweep(t.Context()); err != nil || counts["agents"] != 0 || counts["repositories"] != 0 {
		t.Fatalf("second sweep = %v, %v", counts, err)
	}
}

func seedRetentionBackup(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func rehearseRetentionBackup(t *testing.T, src, counts string) string {
	t.Helper()
	read := func() []byte {
		t.Helper()
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := read()
	scratch := filepath.Join(t.TempDir(), "scratch")
	var out bytes.Buffer
	if err := Run(t.Context(), src, scratch, Options{}, &out); err != nil || !strings.Contains(out.String(), counts) {
		t.Fatalf("restore-check = %v\n%s", err, &out)
	}
	if !bytes.Equal(before, read()) {
		t.Fatal("restore-check changed the backup")
	}
	return filepath.Join(scratch, "hub.db")
}
