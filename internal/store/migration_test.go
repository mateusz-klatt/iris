package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestUpgradeBackfillsNamesAndPreservesTokens(t *testing.T) {
	file := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{schema, threadsSchema, `INSERT INTO Repository(id,root_commit) VALUES('remote','root'),('local','root'),('empty','root')`, `INSERT INTO RepositoryAlias VALUES('remote:example.com/team/iris','remote'),('local:host:/work/local','local')`} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for id, want := range map[string]string{"remote": "iris", "local": "local", "empty": "."} {
		var got string
		if err = s.db.QueryRow("SELECT name FROM Repository WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Fatal(id, got, want, err)
		}
	}
	var version int
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestVersion {
		t.Fatal(version, err)
	}
	if _, err = s.AddToken(context.Background(), "after-upgrade"); err != nil {
		t.Fatal(err)
	}
}

// A hub runs only the migrations above its database's version. If 045 came out before 044, no hub
// that has run 045 would ever run 044. So the numbers have no gap, and each file sets its own.
func TestMigrationNumbersHaveNoGap(t *testing.T) {
	files, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for i, file := range files {
		number := i + 1
		if want := fmt.Sprintf("%03d.sql", number); file.Name() != want {
			t.Fatalf("%s is in the place of %s", file.Name(), want)
		}
		if number == 1 {
			continue // It runs at every start, so it must not set the version back.
		}
		text, err := os.ReadFile(filepath.Join("migrations", file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		last := strings.ReplaceAll(strings.TrimSpace(string(text)), " = ", "=")
		if want := fmt.Sprintf("PRAGMA user_version=%d;", number); !strings.HasSuffix(last, want) {
			t.Fatalf("%s does not end with %q", file.Name(), want)
		}
	}
	if len(files) != latestVersion {
		t.Fatalf("%d migrations, but a store reaches version %d", len(files), latestVersion)
	}
}

func schemaThrough32(t *testing.T, db *sql.DB) {
	t.Helper()
	migrations := []string{
		schema, threadsSchema, namesSchema, shellSchema, tokensSchema, pathKeySchema,
		waiterSchema, attentionSchema, contactSchema, watchSeenSchema, receiptsSchema,
		hookSeenSchema, retentionSchema, hostReportSchema, worktreeAliasSchema,
		receiptDueSchema, consoleAccountsSchema, consoleRevisionSchema,
		consoleOwnerActionsSchema, consoleAssignmentImportSchema, idleExpirySchema,
		reducedShellSchema, attentionIdentitySchema, attentionHighWaterSQL, attentionNewestEventSQL,
		removeConsoleImportSchema, restoreMarkerSchema, presenceCursorSchema,
		coordinationCursorSchema, leaseRenewedTickSchema, successionProvenanceSchema,
		processHookIndexSchema, worktreeScopeSchema, claimDelegationSchema,
	}
	for i, migration := range migrations {
		if _, err := db.Exec(migration); err != nil {
			t.Fatalf("schema migration %d: %v", i+1, err)
		}
	}
}

func schemaThrough54(t *testing.T, db *sql.DB) {
	t.Helper()
	schemaThrough32(t, db)
	if _, err := db.Exec("BEGIN;\n" + mailboxRetentionSchema + hostTokenBindingSchema + correspondenceLabelSchema + agentPresenceSchema + visibleMailSchema + connectorSchema + connectorOAuthSchema + connectorRetentionSchema + connectorSenderSchema + personDeliverySchema + connectorRetryTimeSchema + retryClockSchema + connectorOwnerSchema + hostTokenOwnerSchema + duplicateCopySchema + voteSchema + connectorActionSchema + deliveryAckedSchema + eventNumbersSchema + messageScopeSchema + repositorySearchSchema + eventExecutionIndexSchema + "COMMIT;"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(firstRetryClockSQL, 0); err != nil {
		t.Fatal(err)
	}
}

func TestOpenLatestSchemaLeavesTablesUnchanged(t *testing.T) {
	file := filepath.Join(t.TempDir(), "latest.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	schemaThrough54(t, db)
	if _, err := db.Exec(noteSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(firstNotePolicySQL, 0, -30*86400000); err != nil {
		t.Fatal(err)
	}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestVersion {
		t.Fatalf("schema user_version=%d, err=%v", version, err)
	}
	before := databaseTables(t, db)
	beforeIndexes := databaseIndexes(t, db)
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestVersion {
		t.Fatalf("opened user_version=%d, latest=%d, err=%v", version, latestVersion, err)
	}
	if after := databaseTables(t, s.db); !slices.Equal(after, before) {
		t.Fatalf("Open changed latest schema tables\nbefore: %q\nafter:  %q", before, after)
	}
	if afterIndexes := databaseIndexes(t, s.db); !slices.Equal(afterIndexes, beforeIndexes) {
		t.Fatalf("Open changed latest schema indexes\nbefore: %q\nafter:  %q", beforeIndexes, afterIndexes)
	}
}

func TestEventExecutionIndexUpgradeAndSweep(t *testing.T) {
	s, clock, file := testStore(t)
	// The partial index is the only object added in migration 054.
	execAll(t, s, "DROP INDEX event_execution", "PRAGMA user_version=53")
	ended, endedInfo := session(t, s, 1)
	active, activeInfo := session(t, s, 2)
	call(t, s, "end", ended)
	if err := s.transact(t.Context(), "test_events", func(tx *transaction) error {
		if err := tx.event("", "", "changed", "fixture:global"); err != nil {
			return err
		}
		if err := tx.event(endedInfo["agent"].(map[string]any)["id"].(string), ended.ExecutionID, "claim_available", "fixture:ended"); err != nil {
			return err
		}
		return tx.event(activeInfo["agent"].(map[string]any)["id"].(string), active.ExecutionID, "claim_available", "fixture:active")
	}); err != nil {
		t.Fatal(err)
	}
	fixtureEvents := func(s *Store, includeEnded bool) string {
		t.Helper()
		var snapshot string
		if err := s.db.QueryRow(`SELECT json_group_array(json_array(seq,kind,agent_id,execution_id,object_id,created_ms,agent_seq) ORDER BY seq)
 FROM Event WHERE object_id IN ('fixture:global','fixture:ended','fixture:active') AND (? OR object_id<>'fixture:ended')`, includeEnded).Scan(&snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	before, survivors := fixtureEvents(s, true), fixtureEvents(s, false)
	s = restart(t, s, file, clock)
	if version := count(t, s, "PRAGMA user_version"); version != latestVersion {
		t.Fatalf("upgraded to schema %d, want %d", version, latestVersion)
	}
	if partial := count(t, s, `SELECT partial FROM pragma_index_list('Event') WHERE name='event_execution'`); partial != 1 {
		t.Fatal("event_execution must exclude global events")
	}
	if got := fixtureEvents(s, true); got != before {
		t.Fatalf("migration changed events: got %s, want %s", got, before)
	}
	for _, query := range []string{"DELETE FROM Event WHERE execution_id=?", "DELETE FROM Execution WHERE id=?"} {
		plan := queryPlan(t, s, query, ended.ExecutionID)
		if !slices.ContainsFunc(plan, func(detail string) bool {
			return strings.HasPrefix(detail, "SEARCH Event ") && strings.Contains(detail, "INDEX event_execution (execution_id=?)")
		}) {
			t.Errorf("%s did not seek Event by execution_id: %v", query, plan)
		}
	}
	removed := map[string]int64{}
	if err := s.sweepExecutions(t.Context(), clock.Now().UnixMilli()+1, removed); err != nil || removed["executions"] != 1 {
		t.Fatalf("sweep removed %v: %v", removed, err)
	}
	if got := fixtureEvents(s, true); got != survivors {
		t.Fatalf("sweep retained %s, want %s", got, survivors)
	}
	if violations := count(t, s, "SELECT COUNT(*) FROM pragma_foreign_key_check"); violations != 0 {
		t.Fatalf("sweep left %d foreign key violations", violations)
	}
}

func databaseTables(t *testing.T, db *sql.DB) []string {
	return databaseSchemaObjects(t, db, "table")
}

func databaseIndexes(t *testing.T, db *sql.DB) []string {
	return databaseSchemaObjects(t, db, "index")
}

func databaseSchemaObjects(t *testing.T, db *sql.DB, kind string) []string {
	t.Helper()
	rows, err := db.Query("SELECT name,COALESCE(sql,'') FROM sqlite_schema WHERE type=? ORDER BY name", kind)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var objects []string
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, name+"\x00"+definition)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return objects
}

func TestOpenRejectsInvalidFilesystemAndSchema(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("not SQLite"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(filepath.Join(file, "db"), nil); err == nil {
		_ = s.Close()
		t.Fatal("regular-file parent accepted")
	}
	if s, err := Open(file, nil); err == nil {
		_ = s.Close()
		t.Fatal("corrupt SQLite accepted")
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(loop, nil); err == nil {
		_ = s.Close()
		t.Fatal("symlink loop accepted")
	}
	// A malformed migration must roll back without retaining the database lock.
	bad := filepath.Join(dir, "bad.db")
	db, err := sql.Open("sqlite", bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE Repository(wrong TEXT); PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	for i := 0; i < 2; i++ {
		if s, err := Open(bad, nil); err == nil {
			_ = s.Close()
			t.Fatal("malformed existing schema accepted")
		}
	}
}

func TestMigration029AddsSuccessionProvenanceAndRollsBack(t *testing.T) {
	s, clock, file := testStore(t)
	first := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "S", Cwd: "/repo/w", Worktree: "/repo/w", Source: "hook"})
	if _, err := s.db.Exec(removeWorktreeScopeSchema + removeSuccessionProvenanceSchema + "PRAGMA user_version=28"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil

	f := &storageFault{discover: true}
	name := registerFaultDriver(f)
	if failed, err := openDatabase(file, clock, name); !errors.Is(err, errStorageFault) {
		if failed != nil {
			_ = failed.Close()
		}
		t.Fatal("discovery", err)
	}
	trace := append([]string(nil), f.trace...)
	f.discover = false
	if !strings.Contains(strings.Join(trace, "\n"), "prior_execution_id") {
		t.Fatalf("migration 029 missing from fault trace: %v", trace)
	}
	for i, label := range trace {
		f.count, f.at, f.trace = 0, i+1, nil
		failed, err := openDatabase(file, clock, name)
		f.at = 0
		if !errors.Is(err, errStorageFault) {
			if failed != nil {
				_ = failed.Close()
			}
			t.Fatalf("fault %d %s: %v", i+1, label, err)
		}
		raw, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err = raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 28 {
			_ = raw.Close()
			t.Fatalf("fault %d %s changed version to %d: %v", i+1, label, version, err)
		}
		_ = raw.Close()
	}

	retried, err := openDatabase(file, clock, name)
	if err != nil {
		t.Fatal("migration 029 retry failed", err)
	}
	defer func() { _ = retried.Close() }()
	var version, idx int
	if err = retried.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != latestVersion {
		t.Fatalf("version=%d want=%d err=%v", version, latestVersion, err)
	}
	if err = retried.db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='execution_prior'").Scan(&idx); err != nil || idx != 1 {
		t.Fatalf("execution_prior index missing: count=%d err=%v", idx, err)
	}
	var prior, source, proof sql.NullString
	if err = retried.db.QueryRow("SELECT prior_execution_id,creation_source,creation_proof FROM Execution WHERE id=?", first["execution_id"]).Scan(&prior, &source, &proof); err != nil || prior.Valid || source.Valid || proof.Valid {
		t.Fatalf("migrated existing row had non-null provenance: prior=%+v source=%+v proof=%+v err=%v", prior, source, proof, err)
	}
}

func TestMigration030AddsProcessHookIndexAndRollsBack(t *testing.T) {
	s, clock, file := testStore(t)
	first := call(t, s, "sessions", Request{
		Client: "cursor", Host: "host", SessionID: "S-30", Cwd: "/repo/w", Worktree: "/repo/w",
		Source: "hook", ClientPID: 42, ClientPIDStartMS: 100, SingleSession: true,
	})
	if _, err := s.db.Exec(removeWorktreeScopeSchema + removeProcessHookIndexSchema + "PRAGMA user_version=29"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil

	f := &storageFault{discover: true}
	name := registerFaultDriver(f)
	if failed, err := openDatabase(file, clock, name); !errors.Is(err, errStorageFault) {
		if failed != nil {
			_ = failed.Close()
		}
		t.Fatal("discovery", err)
	}
	trace := append([]string(nil), f.trace...)
	f.discover = false
	if !strings.Contains(strings.Join(trace, "\n"), "execution_process_hook") {
		t.Fatalf("migration 030 missing from fault trace: %v", trace)
	}
	for i, label := range trace {
		f.count, f.at, f.trace = 0, i+1, nil
		failed, err := openDatabase(file, clock, name)
		f.at = 0
		if !errors.Is(err, errStorageFault) {
			if failed != nil {
				_ = failed.Close()
			}
			t.Fatalf("fault %d %s: %v", i+1, label, err)
		}
		raw, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		var version, idx int
		if err = raw.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='execution_process_hook')").Scan(&version, &idx); err != nil || version != 29 || idx != 0 {
			_ = raw.Close()
			t.Fatalf("fault %d %s changed version/index: version=%d idx=%d err=%v", i+1, label, version, idx, err)
		}
		_ = raw.Close()
	}

	retried, err := openDatabase(file, clock, name)
	if err != nil {
		t.Fatal("migration 030 retry failed", err)
	}
	defer func() { _ = retried.Close() }()
	var version, idx int
	if err = retried.db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='execution_process_hook')").Scan(&version, &idx); err != nil || version != latestVersion || idx != 1 {
		t.Fatalf("version=%d want=%d idx=%d err=%v", version, latestVersion, idx, err)
	}
	var gotPID, gotStart, gotSeen int64
	if err = retried.db.QueryRow("SELECT client_pid,client_pid_start_ms,hook_seen_ms FROM Execution WHERE id=?", first["execution_id"]).Scan(&gotPID, &gotStart, &gotSeen); err != nil || gotPID != 42 || gotStart != 100 || gotSeen == 0 {
		t.Fatalf("migrated existing row altered: pid=%d start=%d hook_seen=%d err=%v", gotPID, gotStart, gotSeen, err)
	}
}

const adr037Migration029SQL = `
ALTER TABLE Repository ADD COLUMN auto_claim_scope TEXT NOT NULL DEFAULT 'repository' CHECK(auto_claim_scope IN ('repository','worktree'));
ALTER TABLE Execution ADD COLUMN worktree_key TEXT;
ALTER TABLE Claim ADD COLUMN worktree_key TEXT;
ALTER TABLE Claim ADD COLUMN worktree_path TEXT;
ALTER TABLE Claim ADD COLUMN branch TEXT;
ALTER TABLE Waiter ADD COLUMN worktree_key TEXT;
ALTER TABLE Event ADD COLUMN worktree_key TEXT;
CREATE TABLE WorktreeIdentity (
 host_id TEXT NOT NULL, worktree_id TEXT NOT NULL, worktree_key TEXT NOT NULL UNIQUE,
 PRIMARY KEY (host_id, worktree_id)
);
DROP TRIGGER console_revision_claim_update;
CREATE TRIGGER console_revision_claim_update AFTER UPDATE OF execution_id,repository_id,kind,path,origin,revoked_ms,worktree_key,worktree_path,branch ON Claim
WHEN OLD.execution_id IS NOT NEW.execution_id OR OLD.repository_id IS NOT NEW.repository_id OR OLD.kind IS NOT NEW.kind OR OLD.path IS NOT NEW.path OR OLD.origin IS NOT NEW.origin OR OLD.revoked_ms IS NOT NEW.revoked_ms OR OLD.worktree_key IS NOT NEW.worktree_key OR OLD.worktree_path IS NOT NEW.worktree_path OR OLD.branch IS NOT NEW.branch BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;
PRAGMA user_version=29;
`

const adr037Migration030SQL = `
ALTER TABLE Event ADD COLUMN repository_id TEXT;
PRAGMA user_version=30;
`

var v28Schemas = []string{
	schema, threadsSchema, namesSchema, shellSchema, tokensSchema, pathKeySchema,
	waiterSchema, attentionSchema, contactSchema, watchSeenSchema, receiptsSchema,
	hookSeenSchema, retentionSchema, hostReportSchema, worktreeAliasSchema,
	receiptDueSchema, consoleAccountsSchema, consoleRevisionSchema,
	consoleOwnerActionsSchema, consoleAssignmentImportSchema, idleExpirySchema,
	reducedShellSchema, attentionIdentitySchema, attentionHighWaterSQL, attentionNewestEventSQL,
	removeConsoleImportSchema, restoreMarkerSchema, presenceCursorSchema,
	coordinationCursorSchema, leaseRenewedTickSchema,
}

func TestRefusesRevertedADR037DatabaseWithoutWritesAndUpgrades028(t *testing.T) {
	// Genuine v028 upgrade still succeeds cleanly alongside ADR 037 refusal tests.
	t.Run("genuine v28 upgrades to the current schema", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "v28.db")
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		for i, q := range v28Schemas {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("v28 migration %d: %v", i+1, err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := Open(file, nil)
		if err != nil {
			t.Fatalf("v28 upgrade failed: %v", err)
		}
		defer func() { _ = s.Close() }()
		var version, priorCol, procIdx int
		if err := s.db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT COUNT(*) FROM pragma_table_info('Execution') WHERE name='prior_execution_id'),(SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='execution_process_hook')").Scan(&version, &priorCol, &procIdx); err != nil || version != latestVersion || priorCol != 1 || procIdx != 1 {
			t.Fatalf("v28 did not reach v%d with prior_execution_id and execution_process_hook: version=%d priorCol=%d procIdx=%d err=%v", latestVersion, version, priorCol, procIdx, err)
		}
	})

	for _, version := range []int{29, 30} {
		t.Run("reverted ADR 037 version "+string(rune('0'+version/10))+string(rune('0'+version%10)), func(t *testing.T) {
			s, _, file := testStore(t)
			call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "S", Cwd: "/repo/w", Worktree: "/repo/w", Source: "hook"})
			if _, err := s.db.Exec(removeWorktreeScopeSchema + removeSuccessionProvenanceSchema + "PRAGMA user_version=28"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.Exec(adr037Migration029SQL); err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			if version == 30 {
				if _, err := raw.Exec(adr037Migration030SQL); err != nil {
					_ = raw.Close()
					t.Fatal(err)
				}
			}
			if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE); PRAGMA journal_mode=DELETE"); err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := Open(file, nil)
			if err == nil {
				_ = opened.Close()
				t.Fatalf("opened reverted ADR 037 version %d database", version)
			}
			if !strings.Contains(err.Error(), "reverted ADR 037") || !strings.Contains(err.Error(), "pre-ADR-037 backup") {
				t.Fatalf("unexpected refusal error: %v", err)
			}
			after, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("Open modified reverted ADR 037 version %d database before refusing", version)
			}
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Stat(file + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("Open left sidecar %s on refused ADR 037 DB: %v", suffix, err)
				}
			}
		})
	}
}

const (
	envStartupWALCrashDB   = "IRIS_TEST_STARTUP_WAL_CRASH_DB"
	envStartupWALCrashMode = "IRIS_TEST_STARTUP_WAL_CRASH_MODE"
)

func TestStartupWALCrashHelper(t *testing.T) {
	file := os.Getenv(envStartupWALCrashDB)
	if file == "" {
		return
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	mode := os.Getenv(envStartupWALCrashMode)
	if mode == "unversioned_view" {
		if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE); CREATE VIEW unversioned_view AS SELECT 1"); err != nil {
			t.Fatal(err)
		}
		// The user-defined view exists only in committed WAL frames.
		os.Exit(0)
	}
	for i, q := range v28Schemas {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("v28 migration %d: %v", i+1, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO Repository(id,name,root_commit) VALUES('rp_crash','repo','root')`); err != nil {
		t.Fatal(err)
	}
	if mode != "wal_only_029" {
		if _, err := db.Exec(adr037Migration029SQL); err != nil {
			t.Fatal(err)
		}
		if mode == "migrated_030" {
			if _, err := db.Exec(adr037Migration030SQL); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if mode == "wal_only_029" {
		if _, err := db.Exec(adr037Migration029SQL); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := db.Exec(`INSERT INTO WorktreeIdentity(host_id,worktree_id,worktree_key) VALUES('host','wt1','wk_crash')`); err != nil {
			t.Fatal(err)
		}
	}
	// Exit without closing so SQLite leaves pending WAL frames and -shm sidecars on disk.
	os.Exit(0)
}

func TestStartupRefusalPreservesDatabaseAndWALBytes(t *testing.T) {
	hashFile := func(path string) [sha256.Size]byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if len(raw) == 0 {
			t.Fatalf("expected non-empty %s", path)
		}
		return sha256.Sum256(raw)
	}

	for _, mode := range []string{"wal_only_029", "migrated_029", "migrated_030", "unversioned_view"} {
		t.Run(mode, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), mode+".db")
			cmd := exec.Command(os.Args[0], "-test.run=^TestStartupWALCrashHelper$")
			cmd.Env = append(os.Environ(), envStartupWALCrashDB+"="+file, envStartupWALCrashMode+"="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("wal crash helper %s: %v\n%s", mode, err, out)
			}

			paths := []string{file, file + "-wal", file + "-shm"}
			before := make(map[string][sha256.Size]byte, len(paths))
			for _, p := range paths {
				before[p] = hashFile(p)
			}

			opened, err := Open(file, nil)
			if err == nil {
				_ = opened.Close()
				t.Fatalf("opened unsupported WAL database in mode %s", mode)
			}
			want := "restore the pre-ADR-037 backup"
			if mode == "unversioned_view" {
				want = "unversioned database with existing schema objects"
			}
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("unexpected refusal error: %v", err)
			}

			for _, p := range paths {
				after := hashFile(p)
				if after != before[p] {
					t.Fatalf("refused Open modified %s: before=%x after=%x", p, before[p], after)
				}
			}
		})
	}

	t.Run("cleanly closed WAL leaves main unchanged and creates no sidecars", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "clean-wal-029.db")
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
			t.Fatal(err)
		}
		for i, q := range v28Schemas {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("v28 migration %d: %v", i+1, err)
			}
		}
		if _, err := db.Exec(adr037Migration029SQL); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before := hashFile(file)
		opened, err := Open(file, nil)
		if err == nil {
			_ = opened.Close()
			t.Fatal("opened cleanly closed reverted ADR 037 WAL database")
		}
		if after := hashFile(file); after != before {
			t.Fatalf("refused Open modified clean WAL main db: before=%x after=%x", before, after)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(file + suffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused Open created %s on clean WAL DB: %v", suffix, err)
			}
		}
	})

	t.Run("cleanly closed unversioned schema", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "unversioned.db")
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE VIEW legacy_view AS SELECT 1"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before := hashFile(file)
		if s, err := Open(file, nil); err == nil {
			_ = s.Close()
			t.Fatal("opened an unversioned schema")
		} else if !strings.Contains(err.Error(), "unversioned database with existing schema objects") {
			t.Fatal(err)
		}
		if hashFile(file) != before {
			t.Fatal("refusal changed the database")
		}
		for _, suffix := range []string{"-journal", "-wal", "-shm"} {
			if _, err := os.Lstat(file + suffix); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal created %s: %v", suffix, err)
			}
		}
	})

	t.Run("ambiguous rollback journal", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "unverified.db")
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("PRAGMA user_version=1"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		journal := file + "-journal"
		if err := os.WriteFile(journal, []byte("unverified rollback journal"), 0600); err != nil {
			t.Fatal(err)
		}
		before, beforeJournal := hashFile(file), hashFile(journal)
		if s, err := Open(file, nil); err == nil {
			_ = s.Close()
			t.Fatal("opened a database with a nonempty rollback journal")
		} else if !strings.Contains(err.Error(), "nonempty rollback journal") {
			t.Fatal(err)
		}
		if hashFile(file) != before || hashFile(journal) != beforeJournal {
			t.Fatal("refusal changed the database or rollback journal")
		}
	})

	t.Run("nonregular WAL sidecar", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "unverified.db")
		if err := os.Mkdir(file+"-wal", 0700); err != nil {
			t.Fatal(err)
		}
		if s, err := Open(file, nil); err == nil {
			_ = s.Close()
			t.Fatal("opened a database with a nonregular WAL sidecar")
		} else if !strings.Contains(err.Error(), "sidecar is not a regular file") {
			t.Fatal(err)
		}
	})

	t.Run("invalid sidecar path is not a missing file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "invalid\x00database")
		err := probeStartupSchema(t.Context(), file, "sqlite", newReadOnlyVFS)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != file+"-journal" || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar inspection lost the invalid-path error: %v", err)
		}
	})

	t.Run("probe VFS failure returns error", func(t *testing.T) {
		wantErr := errors.New("vfs registration unavailable")
		file := filepath.Join(t.TempDir(), "probe.db")
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file+"-wal", nil, 0600); err != nil {
			t.Fatal(err)
		}
		err := probeStartupSchema(context.Background(), file, "sqlite", func(fs.FS) (string, io.Closer, error) {
			return "", nil, wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("got %v want %v", err, wantErr)
		}
	})
}

func TestOpenRefusesMemoryNamedDatabaseWithWAL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain a colon")
	}
	file := filepath.Join(t.TempDir(), ":memory:")
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartupWALCrashHelper$")
	cmd.Env = append(os.Environ(), envStartupWALCrashDB+"="+file, envStartupWALCrashMode+"=unversioned_view")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wal crash helper: %v\n%s", err, out)
	}
	beforeDB, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	beforeWAL, err := os.ReadFile(file + "-wal")
	if err != nil || len(beforeWAL) == 0 {
		t.Fatalf("expected non-empty WAL sidecar: len=%d err=%v", len(beforeWAL), err)
	}
	opened, err := Open(file, nil)
	if err == nil {
		_ = opened.Close()
		t.Fatal("opened unversioned :memory: database with pending WAL frames")
	}
	if !strings.Contains(err.Error(), "unversioned database with existing schema objects") {
		t.Fatalf("unexpected refusal error: %v", err)
	}
	if afterDB, err := os.ReadFile(file); err != nil || !bytes.Equal(afterDB, beforeDB) {
		t.Fatalf("refusal modified :memory: main db: %v", err)
	}
	if afterWAL, err := os.ReadFile(file + "-wal"); err != nil || !bytes.Equal(afterWAL, beforeWAL) {
		t.Fatalf("refusal modified :memory:-wal: %v", err)
	}
}
