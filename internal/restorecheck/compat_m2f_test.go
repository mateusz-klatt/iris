//go:build compat

package restorecheck

import (
	"bytes"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

type rollbackClock struct{ now time.Time }

func (c *rollbackClock) Now() time.Time { return c.now }
func (c *rollbackClock) Tick() int64    { return c.now.UnixMilli() }

func TestCompatV200UnmarkedBackupStillWarns(t *testing.T) {
	bin := compattest.BuildHistorical(t, compattest.RepoRoot(t), compattest.Ref{
		Name: "v2.0.0", Commit: "0c94d0cc209809c5a6ec14a4e5eb709574a16d6e",
	})
	dir := t.TempDir()
	live := compattest.StartHubAt(t, bin, dir)
	source := filepath.Join(t.TempDir(), "schema54.db")
	compatBackupCommand(t, bin, "backup", filepath.Join(dir, "iris.db"), source)
	live.Stop()
	// Retain the genuine historical schema while exercising an unmarked copy.
	execBackup(t, source, "DELETE FROM RestoreMarker")
	if version, err := scalar(source, "PRAGMA user_version"); err != nil || version != 54 {
		t.Fatalf("historical database has schema %d instead of 54: %v", version, err)
	}
	var out bytes.Buffer
	if err := Run(t.Context(), source, filepath.Join(t.TempDir(), "scratch"), Options{}, &out); err != nil ||
		!strings.Contains(out.String(), "warn the backup has no restore marker") {
		t.Fatalf("historical pre-notes restore report: %v\n%s", err, &out)
	}
}

func TestCompatM2fPre029BackupRollback(t *testing.T) {
	ctx := t.Context()
	bin := compattest.BuildHistorical(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v0.1.15"])
	liveDir := t.TempDir()
	live := compattest.StartHubAt(t, bin, liveDir)
	reg, err := live.Client().RegisterSession(ctx, hubclient.SessionRequest{
		Client: "codex", Host: "laptop", SessionID: "rollback", CWD: "/repo",
		Worktree: "/repo", Source: "hook",
	})
	if err != nil || reg.Generation != 1 || reg.ExecutionID == "" {
		t.Fatalf("seed historical hub: %+v, %v", reg, err)
	}

	backup := filepath.Join(t.TempDir(), "backup.db")
	compatBackupCommand(t, bin, "backup", filepath.Join(liveDir, "iris.db"), backup)
	live.Stop()
	before, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}

	// The stage-1b restore check upgrades its scratch copy and verifies the restore
	// guard, stream reset and retention there. Create a hookless child in that copy.
	upgradedDir := filepath.Join(t.TempDir(), "upgraded")
	var report bytes.Buffer
	if err := Run(ctx, backup, upgradedDir, Options{}, &report); err != nil {
		t.Fatalf("stage-1b restore check: %v\n%s", err, &report)
	}
	assertCompatBackupReport(t, report.String())
	dbPath := filepath.Join(upgradedDir, "hub.db")
	clock := &rollbackClock{now: time.Now()}
	upgraded, err := store.Open(dbPath, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgraded.Close() })
	if _, err := upgraded.Call(ctx, "heartbeat", store.Request{
		ExecutionID: reg.ExecutionID, Generation: int64(reg.Generation), Source: "shim",
	}); err != nil {
		t.Fatalf("resume predecessor on upgraded copy: %v", err)
	}
	clock.now = clock.now.Add(16 * time.Minute)
	child, err := upgraded.Call(ctx, "succeed", store.Request{
		Client: "codex", Host: "laptop", SessionID: "rollback", Source: "shim",
		PriorExecutionID: reg.ExecutionID, PriorGeneration: int64(reg.Generation),
	})
	if err != nil || child["generation"] != int64(2) || child["prior_execution_id"] != reg.ExecutionID ||
		child["creation_proof"] != "shim_succession" || child["hook_seen"] != false {
		t.Fatalf("create a hookless child on the upgraded database: %+v, %v", child, err)
	}

	// Roll back from the marked backup. The historical restore tool checks a copy,
	// and the historical hub starts independently from another byte-for-byte copy.
	assertCompatBackupReport(t, compatBackupCommand(t, bin, "restore-check", backup, filepath.Join(t.TempDir(), "checked")))
	rollbackDir := t.TempDir()
	restoredPath := filepath.Join(rollbackDir, "iris.db")
	if err := os.WriteFile(restoredPath, before, 0o600); err != nil {
		t.Fatal(err)
	}
	restored := compattest.StartHubAt(t, bin, rollbackDir)
	resumed, err := restored.Client().Heartbeat(ctx, reg.ExecutionID, hubclient.HeartbeatRequest{
		Generation: reg.Generation, Source: "shim",
	})
	if err != nil || resumed.ExecutionID != reg.ExecutionID || resumed.Generation != 1 {
		t.Fatalf("resume backup generation on historical hub: %+v, %v", resumed, err)
	}
	db, err := sql.Open("sqlite", restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var schema, rows int
	err = db.QueryRowContext(ctx, `SELECT (SELECT user_version FROM pragma_user_version),
		count(*) FROM Execution WHERE host_id='laptop' AND client='codex' AND session_id='rollback'`).Scan(&schema, &rows)
	if err != nil || schema != 28 || rows != 1 {
		t.Fatalf("restored schema=%d session rows=%d, want schema 28 and only the predecessor: %v", schema, rows, err)
	}
	if after, err := os.ReadFile(backup); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("backup changed after restore checks: %v", err)
	}
}

func compatBackupCommand(t *testing.T, bin string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), bin, append([]string{"admin"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("iris admin %s: %v\n%s", args[0], err, out)
	}
	return string(out)
}

func assertCompatBackupReport(t *testing.T, report string) {
	t.Helper()
	for _, expected := range []string{"gets no restored authority", "runs on a new stream", "gets a reset"} {
		if !strings.Contains(report, expected) {
			t.Fatalf("restore report lacks %q:\n%s", expected, report)
		}
	}
}
