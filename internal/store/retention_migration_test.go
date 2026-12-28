package store

import (
	"database/sql"
	_ "embed"
	"path/filepath"
	"testing"
	"time"
)

// Tests reconstructing a legacy database remove this schema before undoing older migrations.
//
//go:embed testdata/remove-mailbox-retention.sql
var removeMailboxRetentionSchema string

func TestMailboxRetentionMigrationStartsAtFirstObservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v32.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	schemaThrough32(t, db)
	if _, err = db.Exec(`
INSERT INTO Repository(id,root_commit,name) VALUES('repo','root','active'),('empty','empty','empty');
INSERT INTO Agent VALUES
 ('ended','ended','repo','host','codex','/w',1),('lost','lost','repo','host','codex','/w',2),('offline','offline','repo','host','codex','/w',3);
INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,
 deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session,last_seen_ms)
 VALUES ('end1','ended','repo','host','codex','end',1,'/w','main',0,0,'lost',0,0,0,1),
 ('end2','ended','repo','host','codex','end',2,'/w','main',0,0,'ended',0,0,0,1),
 ('lost1','lost','repo','host','codex','lost',1,'/w','main',0,0,'ended',0,0,0,1),
 ('lost2','lost','repo','host','codex','lost',2,'/w','main',0,0,'lost',0,0,0,1);
INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('changed','ended','',1);
`); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{wall: time.Unix(1_800_000_000, 0)}
	s, err := Open(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var started int64
	if err := s.db.QueryRow("SELECT latest_terminal_ms FROM Agent WHERE id='ended' AND latest_terminal_state='ended'").Scan(&started); err != nil || started != clock.wall.UnixMilli() {
		t.Fatalf("legacy end started at %d, %v", started, err)
	}
	var offClock, empty, fk int
	if err := s.db.QueryRow(`SELECT
 (SELECT COUNT(*) FROM Agent WHERE id IN ('lost','offline') AND latest_terminal_ms IS NULL),
 (SELECT COUNT(*) FROM Repository WHERE id='empty' AND empty_since_ms=?),
 (SELECT COUNT(*) FROM pragma_foreign_key_check)`, started).Scan(&offClock, &empty, &fk); err != nil || offClock != 2 || empty != 1 || fk != 0 {
		t.Fatalf("migrated clocks and links: off=%d empty=%d violations=%d: %v", offClock, empty, fk, err)
	}
	if removed, err := s.Sweep(t.Context()); err != nil || removed["executions"] != 4 || removed["agents"] != 0 || removed["repositories"] != 0 {
		t.Fatalf("immediate sweep = %v, %v", removed, err)
	}
	clock.advance(29 * 24 * time.Hour)
	if removed, err := s.Sweep(t.Context()); err != nil || removed["agents"] != 0 || removed["repositories"] != 0 {
		t.Fatalf("29-day sweep = %v, %v", removed, err)
	}
	clock.advance(24 * time.Hour)
	if removed, err := s.Sweep(t.Context()); err != nil || removed["agents"] != 1 || removed["repositories"] != 1 {
		t.Fatalf("30-day sweep = %v, %v", removed, err)
	}
	var survivors int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Agent WHERE id IN ('lost','offline') AND retired_ms IS NULL").Scan(&survivors); err != nil || survivors != 2 {
		t.Fatalf("lost and offline survivors = %d, %v", survivors, err)
	}
}

func TestMailboxRetentionMigrationRollsBackWithBrokenReferences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken-v32.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	schemaThrough32(t, raw)
	if _, err = raw.Exec("INSERT INTO Event(kind,agent_id,object_id,created_ms) VALUES('changed','missing','',1)"); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path, nil); err == nil {
		_ = s.Close()
		t.Fatal("migration accepted a dangling Event reference")
	}
	var version, columns int
	if err = raw.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT COUNT(*) FROM pragma_table_info('Agent') WHERE name='retired_ms')`).Scan(&version, &columns); err != nil || version != 32 || columns != 0 {
		t.Fatalf("failed rebuild left schema %d with %d retirement columns: %v", version, columns, err)
	}
	if _, err = raw.Exec("DELETE FROM Event WHERE agent_id='missing'"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal("a repaired database could not retry the migration", err)
	}
	defer func() { _ = s.Close() }()
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestVersion {
		t.Fatalf("retried database reached schema %d: %v", version, err)
	}
}

func TestAgentTerminalEvidenceFollowsExecutionTransitions(t *testing.T) {
	s, clock, _ := testStore(t)
	reg := Request{Client: "codex", Host: "host", SessionID: "end-twice", Source: "hook",
		Cwd: "/w", Worktree: "/w", RemoteURL: "https://example.com/team/clock.git", RootCommit: "root"}
	first := call(t, s, "sessions", reg)
	agent := first["agent"].(map[string]any)["id"]
	end := Request{ExecutionID: first["execution_id"].(string), Generation: 1}
	call(t, s, "end", end)
	when := clock.Now().UnixMilli()
	clock.advance(time.Hour)
	call(t, s, "end", end)
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND latest_terminal_state='ended' AND latest_terminal_ms=?", agent, when) != 1 {
		t.Fatal("repeated end moved the original clock")
	}
	next := call(t, s, "sessions", reg)
	replay := call(t, s, "sessions", reg)
	if next["agent"].(map[string]any)["id"] != agent || next["generation"] != int64(2) ||
		replay["execution_id"] != next["execution_id"] ||
		rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND latest_terminal_state IS NULL AND latest_terminal_ms IS NULL", agent) != 1 {
		t.Fatal("registration did not clear the clock on its own mailbox or replayed a different Execution", next, replay)
	}
	clock.advance(16 * time.Minute)
	call(t, s, "expire", Request{})
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND latest_terminal_state='lost' AND latest_terminal_ms=?", agent, clock.Now().UnixMilli()) != 1 {
		t.Fatal("losing the newest Execution did not record the transition")
	}
	setUp(t, s, first["repository_id"])
	clock.advance(finishedHorizon)
	if removed := sweep(t, s); removed["agents"] != 0 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", agent) != 1 {
		t.Fatal("loss started an end clock", removed)
	}
}
