package store

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// historicalStore builds the fixture from the embedded migrations through its
// requested version. In particular it never runs 024 and then invents old ledger
// tables: schema tests for 017 and 020 still exercise their original SQL.
func historicalStore(t *testing.T, version int) (*Store, *fakeClock, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "historical.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA foreign_keys=ON", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL", "BEGIN"} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	migrations := []string{schema, threadsSchema, namesSchema, shellSchema, tokensSchema, pathKeySchema, waiterSchema, attentionSchema, contactSchema, watchSeenSchema, receiptsSchema, hookSeenSchema, retentionSchema, hostReportSchema, worktreeAliasSchema, receiptDueSchema, consoleAccountsSchema, consoleRevisionSchema, consoleOwnerActionsSchema, consoleAssignmentImportSchema, idleExpirySchema, reducedShellSchema, attentionIdentitySchema}
	for _, migration := range migrations[:version] {
		if _, err = db.Exec(migration); err != nil {
			t.Fatal("could not build historical schema", err)
		}
	}
	// Today's sessions code writes lease_renewed_tick_ms and succession provenance; migration tests drop them before reopening.
	for _, ddl := range []string{
		"ALTER TABLE Execution ADD COLUMN lease_renewed_tick_ms INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE Execution ADD COLUMN prior_execution_id TEXT",
		"ALTER TABLE Execution ADD COLUMN creation_source TEXT",
		"ALTER TABLE Execution ADD COLUMN creation_proof TEXT",
	} {
		if _, err = db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	// Today's claim, end, and retention paths also use the additive columns, delegation table, and retention projection.
	// Preserve the fixture's original trigger and user_version while populating its rows.
	columns, _, _ := strings.Cut(worktreeScopeSchema, "DROP TRIGGER console_revision_claim_update;")
	delegations, _, _ := strings.Cut(claimDelegationSchema, "PRAGMA user_version=")
	if _, err = db.Exec(columns + delegations); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(mailboxRetentionSchema); err != nil {
		t.Fatal(err)
	}
	// Current mail queries read the frozen correspondence label and connector name. Keep both on the
	// fixture without moving user_version, the same way other additive columns
	// let today's code populate an older schema. Migrations 035 and 041 still own the
	// real upgrade, including databases that do not have the column yet.
	if _, err = db.Exec("ALTER TABLE Message ADD COLUMN sender_correspondence_locale TEXT; ALTER TABLE Message ADD COLUMN sender_connector TEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(agentPresenceSchema); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(visibleMailSchema); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(personDeliverySchema); err != nil {
		t.Fatal(err)
	}
	// Today's code dates every retry record (ADR 047).
	if _, err = db.Exec(retryClockSchema); err != nil {
		t.Fatal(err)
	}
	// A change of an account's access ends what its computers may no longer do (ADR 051).
	if _, err = db.Exec(hostTokenBindingSchema + hostTokenOwnerSchema); err != nil {
		t.Fatal(err)
	}
	// Today's ack asks whether a settled copy is only a duplicate (ADR 005).
	if _, err = db.Exec(duplicateCopySchema); err != nil {
		t.Fatal(err)
	}
	// Today's handover and sweep look for votes (ADR 052).
	if _, err = db.Exec(voteSchema); err != nil {
		t.Fatal(err)
	}
	// Today's console audit records the connector name (ADR 053).
	if version >= 17 {
		if _, err = db.Exec("ALTER TABLE ConsoleAction ADD COLUMN actor_connector TEXT"); err != nil {
			t.Fatal(err)
		}
	}
	// Today's overview and fleet unread counts read Delivery.acked (#778).
	if _, err = db.Exec(deliveryAckedSchema); err != nil {
		t.Fatal(err)
	}
	// Today's event reads and writes use per-agent sequences and FeatureEpoch (ADR 048).
	if _, err = db.Exec(eventNumbersSchema); err != nil {
		t.Fatal(err)
	}
	// Today's registration passes over a repository that has ended (ADR 057). Migration 055 makes this table only
	// where it is missing, so no fixture has to drop it.
	_, scope, _ := strings.Cut(noteSchema, "CREATE TABLE IF NOT EXISTS RepositoryNoteScope")
	scope, _, _ = strings.Cut(scope, ";")
	if _, err = db.Exec("CREATE TABLE RepositoryNoteScope" + scope); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA user_version=23"); err != nil {
		t.Fatal(err)
	}
	stream := newStreamID()
	if _, err = db.Exec("INSERT INTO Meta VALUES(1,?,1)", stream); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("COMMIT"); err != nil {
		t.Fatal(err)
	}
	lock, err := lockDatabase(file + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{wall: time.Unix(1800000000, 0)}
	s := &Store{db: db, lock: lock, clock: clock, epoch: 1, stream: stream, changed: make(chan struct{})}
	t.Cleanup(func() {
		if s.lock != nil {
			_ = s.Close()
		}
	})
	return s, clock, file
}

func TestFreshDatabaseHasVersion24WithoutImportLedgers(t *testing.T) {
	s, _, _ := testStore(t)
	assertImportRemoval(t, s.db)
}

// latestVersion is the schema version a store reaches when it opens: the last migration's.
const latestVersion = noteSchemaVersion

func assertImportRemoval(t *testing.T, db *sql.DB) {
	t.Helper()
	var version, ledgers, mail int
	if err := db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('ConsoleImport','ConsoleAssignmentImport')),(SELECT COUNT(*) FROM ConsoleRevision WHERE person_mail<>0)").Scan(&version, &ledgers, &mail); err != nil || version != latestVersion || ledgers != 0 || mail != 0 {
		t.Fatalf("migration did not reach version %d without import ledgers: version=%d ledgers=%d person_mail=%d error=%v", latestVersion, version, ledgers, mail, err)
	}
}

func populateVersion23(t *testing.T) (*Store, *fakeClock, string) {
	t.Helper()
	s, clock, file := historicalStore(t, 23)
	_, registered := session(t, s, 1)
	repository := registered["repository_id"].(string)
	operator := createTestConsoleAccount(t, s, "Historical operator", "operator")
	member := createTestConsoleAccount(t, s, "Historical member", "member")
	disabled, err := s.CreateConsoleAccount(t.Context(), ConsoleAccountInput{Username: "Historical disabled", PasswordHash: consoleTestHash, Role: "member", Disabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, account := range []ConsoleAccount{operator, member, disabled} {
		hash := consoleTestHash
		if i > 0 {
			hash = consoleLegacyScryptHash
		}
		if _, err = s.db.Exec("UPDATE ConsoleAccount SET password_hash=?,created_ms=1000,last_login_ms=2000,auth_version=3,edit_revision=7 WHERE id=?", hash, account.ID); err != nil {
			t.Fatal(err)
		}
		now := clock.Now().UnixMilli()
		if _, err = s.db.Exec("INSERT INTO ConsoleSession VALUES(?,?,3,?,?)", bytes.Repeat([]byte{byte(i + 1)}, 32), account.ID, now, now+time.Hour.Milliseconds()); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec("INSERT INTO ConsoleImport VALUES('historical-source',?,?,1,zeroblob(32),?)", i, account.ID, now); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec("INSERT INTO ConsoleAction(actor_kind,target_account_id,action,outcome,created_ms) VALUES('owner',?,'owner_import','accepted',?)", account.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []ConsoleAccount{member, disabled} {
		if _, err = s.db.Exec("INSERT INTO ConsoleRepositoryAccess VALUES(?,?,'ro')", account.ID, repository); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec("INSERT INTO ConsoleAssignmentImport VALUES('historical-source',?,?,?,1,zeroblob(32),0)", account.ID, account.ID, repository); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec("INSERT INTO ConsoleAction(actor_kind,target_account_id,action,outcome,created_ms) VALUES('owner',?,'owner_assignment_import','accepted',0)", account.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.Exec(dropHistoricalWorktreeColumns + removeLeaseRenewedTickSchema); err != nil {
		t.Fatal(err)
	}
	return s, clock, file
}

func retainedConsoleRows(t *testing.T, db *sql.DB) map[string][][]any {
	t.Helper()
	result := map[string][][]any{}
	for _, table := range []string{"ConsoleAccount", "ConsoleRepositoryAccess", "ConsoleSession"} {
		result[table] = consoleMigrationRows(t, db, "SELECT * FROM "+table+" ORDER BY rowid")
	}
	// actor_connector is new in 049 and NULL on historical rows; person_mail is new in 036.
	result["ConsoleAction"] = consoleMigrationRows(t, db, "SELECT id,actor_account_id,target_account_id,action,outcome,created_ms,actor_kind FROM ConsoleAction ORDER BY rowid")
	result["ConsoleRevision"] = consoleMigrationRows(t, db, "SELECT account_id,revision FROM ConsoleRevision ORDER BY rowid")
	return result
}

func TestVersion24PreservesAllAccountsGrantsSessionsAndAuditAcrossReopen(t *testing.T) {
	s, clock, file := populateVersion23(t)
	before := retainedConsoleRows(t, s.db)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil
	for range 2 {
		reopened, err := Open(file, clock)
		if err != nil {
			t.Fatal("migration or reopen failed", err)
		}
		assertImportRemoval(t, reopened.db)
		if !reflect.DeepEqual(retainedConsoleRows(t, reopened.db), before) {
			t.Error("migration or reopen changed retained console records")
		}
		if err = reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVersion24SecondDropAndCommitFailuresPreserveVersion23AndRetry(t *testing.T) {
	for _, failure := range []string{"second-drop", "commit"} {
		t.Run(failure, func(t *testing.T) {
			s, clock, file := populateVersion23(t)
			if failure == "second-drop" {
				// SQLite refuses dropping a referenced parent with live children. The
				// first DROP has already run; the migration transaction must restore it.
				if _, err := s.db.Exec("CREATE TABLE HistoricalReference(account_id TEXT REFERENCES ConsoleImport(account_id)); INSERT INTO HistoricalReference SELECT account_id FROM ConsoleImport"); err != nil {
					t.Fatal(err)
				}
			}
			before, ledgers := retainedConsoleRows(t, s.db), map[string][][]any{}
			for _, table := range []string{"ConsoleImport", "ConsoleAssignmentImport"} {
				ledgers[table] = consoleMigrationRows(t, s.db, "SELECT * FROM "+table+" ORDER BY rowid")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s.lock = nil
			fault := &storageFault{discover: failure == "commit"}
			name := registerFaultDriver(fault)
			failed, err := openDatabase(file, clock, name)
			if failed != nil || err == nil || (failure == "commit" && !errors.Is(err, errStorageFault)) {
				t.Fatal("failed migration returned a store or lost its failure", err)
			}
			raw, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			var version int
			if err = raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 23 {
				t.Fatal("failed migration changed schema version", err)
			}
			if !reflect.DeepEqual(retainedConsoleRows(t, raw), before) {
				t.Fatal("failed migration changed retained console records")
			}
			for table, rows := range ledgers {
				if !reflect.DeepEqual(consoleMigrationRows(t, raw, "SELECT * FROM "+table+" ORDER BY rowid"), rows) {
					t.Fatal("failed migration lost ledger rows", table)
				}
			}
			if failure == "second-drop" {
				if _, err = raw.Exec("DROP TABLE HistoricalReference"); err != nil {
					t.Fatal(err)
				}
			}
			if err = raw.Close(); err != nil {
				t.Fatal(err)
			}
			fault.discover = false
			retried, err := openDatabase(file, clock, name)
			if err != nil {
				t.Fatal("migration retry failed", err)
			}
			defer func() { _ = retried.Close() }()
			assertImportRemoval(t, retried.db)
			if !reflect.DeepEqual(retainedConsoleRows(t, retried.db), before) {
				t.Fatal("retry changed retained console records")
			}
		})
	}
}
