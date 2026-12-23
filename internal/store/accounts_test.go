package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

// Synthetic syntax-valid record. These storage tests never run a KDF and never
// inspect a source account database.
const consoleTestHash = consoleArgonTestHash
const consoleLegacyScryptHash = "scrypt$16384$8$1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// removeAttentionIdentitySchema undoes migration 023, which a fixture that reconstructs an older
// version must do first: SQLite cannot add a column that is already there, nor drop one that a
// trigger names.
const removeAttentionIdentitySchema = "DROP TRIGGER delivery_attention_seq;\nALTER TABLE Delivery DROP COLUMN attention_seq;\n"

const removeProcessHookIndexSchema = "DROP INDEX IF EXISTS execution_process_hook;\n"

const removeSuccessionProvenanceSchema = removeProcessHookIndexSchema + "DROP INDEX IF EXISTS execution_prior;\nALTER TABLE Execution DROP COLUMN creation_proof;\nALTER TABLE Execution DROP COLUMN creation_source;\nALTER TABLE Execution DROP COLUMN prior_execution_id;\n"

// removeLeaseRenewedTickSchema undoes migrations 029 and 028 so older-version migration tests can reopen
// and replay without duplicate-column errors.
const removeLeaseRenewedTickSchema = removeSuccessionProvenanceSchema + "ALTER TABLE Execution DROP COLUMN lease_renewed_tick_ms;\n"

// dropHistoricalWorktreeColumns removes the columns, triggers and tables historicalStore adds so
// today's statements can name them. A fixture that then opens below version 37 must
// drop visible mail (037), the agent presence schema (036) and the correspondence
// label (035) first: migration 037 adds ConsoleRevision.visible_mail again,
// migration 036 adds Agent label/tone and ConsoleRevision.person_mail again, and
// migration 035 adds the correspondence column and updates both authorship triggers
// after returning them to their migration-017 shape. Migrations 031-033 add the
// worktree and retention objects again. Removing mailbox retention restores the bare
// Repository update trigger before dropping auto_claim_scope. These fixtures still
// have the version-18 claim trigger, which does not name the columns, so this is
// not removeWorktreeScopeSchema. Migration 034 is undone as well, because it adds the host of a
// token again. A fixture that never received the columns must not run this.
var dropHistoricalWorktreeColumns = removeVisibleMailSchema + removeAgentPresenceSchema + removeCorrespondenceLabelSchema + removeHostTokenBindingSchema + removeMailboxRetentionSchema + `
DROP TABLE IF EXISTS ClaimDelegation;
DROP TABLE IF EXISTS WorktreeIdentity;
ALTER TABLE Event DROP COLUMN repository_id;
ALTER TABLE Event DROP COLUMN worktree_key;
ALTER TABLE Waiter DROP COLUMN worktree_key;
ALTER TABLE Claim DROP COLUMN branch;
ALTER TABLE Claim DROP COLUMN worktree_path;
ALTER TABLE Claim DROP COLUMN worktree_key;
ALTER TABLE Execution DROP COLUMN worktree_key;
ALTER TABLE Repository DROP COLUMN auto_claim_scope;
`

// removeWorktreeScopeSchema undoes migrations 036 through 031 before version 31. The claim trigger
// names the new columns, so it is restored to its version-27 shape before those columns are dropped.
// Migrations 036 to 034 are undone by the included dropHistoricalWorktreeColumns, so they are not repeated here.
// A fixture that never applied 031 does not have the columns and must not run this.
var removeWorktreeScopeSchema = `
DROP TRIGGER console_revision_claim_update;
CREATE TRIGGER console_revision_claim_update AFTER UPDATE OF execution_id,repository_id,kind,path,origin,revoked_ms ON Claim
WHEN OLD.execution_id IS NOT NEW.execution_id OR OLD.repository_id IS NOT NEW.repository_id OR OLD.kind IS NOT NEW.kind OR OLD.path IS NOT NEW.path OR OLD.origin IS NOT NEW.origin OR OLD.revoked_ms IS NOT NEW.revoked_ms BEGIN
 INSERT INTO ConsoleRepositoryChange SELECT OLD.repository_id UNION SELECT NEW.repository_id;
END;
` + dropHistoricalWorktreeColumns

// Old-schema fixtures undo only this migration before reconstructing their
// historical version. Fresh-migration tests remain backed by captured old SQL.
const removeConsoleRevisionSchema = `
DROP TABLE ConsoleAssignmentImport;
DROP TRIGGER console_repository_change;
DROP TRIGGER console_revision_account_insert;
DROP TRIGGER console_revision_account_update;
DROP TRIGGER console_revision_grant_insert;
DROP TRIGGER console_revision_grant_update;
DROP TRIGGER console_revision_grant_delete;
DROP TRIGGER console_revision_repository_insert;
DROP TRIGGER console_revision_repository_update;
DROP TRIGGER console_revision_repository_delete;
DROP TRIGGER console_revision_repositoryalias_insert;
DROP TRIGGER console_revision_repositoryalias_update;
DROP TRIGGER console_revision_repositoryalias_delete;
DROP TRIGGER console_revision_agent_insert;
DROP TRIGGER console_revision_agent_update;
DROP TRIGGER console_revision_agent_delete;
DROP TRIGGER console_revision_execution_insert;
DROP TRIGGER console_revision_execution_update;
DROP TRIGGER console_revision_execution_delete;
DROP TRIGGER console_revision_claim_insert;
DROP TRIGGER console_revision_claim_update;
DROP TRIGGER console_revision_claim_delete;
DROP TRIGGER console_revision_message_insert;
DROP TRIGGER console_revision_message_update;
DROP TRIGGER console_revision_message_delete;
DROP TRIGGER console_revision_delivery_insert;
DROP TRIGGER console_revision_delivery_update;
DROP TRIGGER console_revision_delivery_delete;
DROP TRIGGER console_revision_ack_insert;
DROP TRIGGER console_revision_ack_update;
DROP TRIGGER console_revision_ack_delete;
DROP TRIGGER console_revision_hostreport_insert;
DROP TRIGGER console_revision_hostreport_update;
DROP TRIGGER console_revision_hostreport_delete;
DROP VIEW ConsoleRepositoryChange;
DROP TABLE ConsoleRevision;
`

const removeConsoleSchema = removeConsoleRevisionSchema + `
DROP TRIGGER console_authorship_insert;
DROP TRIGGER console_authorship_immutable;
DROP TRIGGER console_operation_message_delete;
DROP TRIGGER console_operation_delivery_delete;
DROP TRIGGER console_operation_recipient_delete;
DROP TABLE ConsoleOperation;
DROP TABLE ConsoleAction;
DROP TABLE ConsoleImport;
DROP TABLE ConsoleSession;
DROP TABLE ConsoleRepositoryAccess;
ALTER TABLE Message DROP COLUMN sender_account_id;
ALTER TABLE Message DROP COLUMN sender_username;
ALTER TABLE Message DROP COLUMN sender_display_name;
DROP TABLE ConsoleAccount;
`

func createTestConsoleAccount(t *testing.T, s *Store, username, role string) ConsoleAccount {
	t.Helper()
	a, err := s.CreateConsoleAccount(context.Background(), ConsoleAccountInput{Username: username, PasswordHash: consoleTestHash, Role: role, DisplayName: "Display " + username, UILocale: "pl", CorrespondenceLocale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func consoleError(t *testing.T, err error, code string) {
	t.Helper()
	var domain *Error
	if !errors.As(err, &domain) || domain.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestConsoleAccountIdentityStorageAndSafeProjection(t *testing.T) {
	s, clock, _ := testStore(t)
	a := createTestConsoleAccount(t, s, "Caf\u00e9", "member")
	if !strings.HasPrefix(a.ID, "ca_") || a.Username != "Caf\u00e9" || a.LoginKey != "caf\u00e9" || a.PasswordHash != consoleTestHash || a.AuthVersion != 1 || a.EditRevision != 1 || a.LastLoginMS != nil || a.CreatedMS != clock.Now().UnixMilli() || !a.Enabled() {
		t.Fatal("account identity/defaults were not retained")
	}
	got, err := s.LookupConsoleAccount(context.Background(), "CAFE\u0301")
	if err != nil || got.ID != a.ID {
		t.Fatal("normalized lookup did not select the original identity", err)
	}
	_, err = s.CreateConsoleAccount(context.Background(), ConsoleAccountInput{Username: "CAFE\u0301", PasswordHash: consoleTestHash, Role: "operator"})
	consoleError(t, err, "conflict")
	projection, err := json.Marshal(got)
	if err != nil || strings.Contains(string(projection), consoleTestHash) || strings.Contains(string(projection), "login_key") || strings.Contains(string(projection), "password_hash") {
		t.Fatal("account projection contains credential data")
	}
	if _, err = s.db.Exec("UPDATE ConsoleAccount SET last_login_ms=123 WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetConsoleAccount(context.Background(), a.ID)
	if err != nil || got.LastLoginMS == nil || *got.LastLoginMS != 123 {
		t.Fatal("nullable historical login time was lost", err)
	}
	var agents, executions int
	if err = s.db.QueryRow("SELECT (SELECT COUNT(*) FROM Agent),(SELECT COUNT(*) FROM Execution)").Scan(&agents, &executions); err != nil || agents != 0 || executions != 0 {
		t.Fatal("an account created an agent session", err)
	}
}

func TestConsoleCreationRefusesInvalidRecordsAndDefaultsToDisabledNone(t *testing.T) {
	s, _, _ := testStore(t)
	for _, mutate := range []func(*ConsoleAccountInput){
		func(i *ConsoleAccountInput) { i.Username = " leading" },
		func(i *ConsoleAccountInput) { i.PasswordHash = "invalid" },
		func(i *ConsoleAccountInput) { i.PasswordHash = consoleLegacyScryptHash },
		func(i *ConsoleAccountInput) { i.DisplayName = strings.Repeat("x", 129) },
		func(i *ConsoleAccountInput) { i.UILocale = "en-US" },
		func(i *ConsoleAccountInput) { i.CorrespondenceLocale = "ar bn" },
		func(i *ConsoleAccountInput) { i.Role = "admin" },
	} {
		input := ConsoleAccountInput{Username: "Member", PasswordHash: consoleTestHash, Role: "member"}
		mutate(&input)
		_, err := s.CreateConsoleAccount(context.Background(), input)
		consoleError(t, err, "bad_request")
	}
	a, err := s.CreateConsoleAccount(context.Background(), ConsoleAccountInput{Username: "Default", PasswordHash: consoleTestHash})
	if err != nil || a.Role != "none" || !a.Disabled || a.Enabled() {
		t.Fatal("omitted role acquired authority", err)
	}
	_, err = s.LookupConsoleAccount(context.Background(), "bad\nname")
	consoleError(t, err, "bad_request")
	_, err = s.LookupConsoleAccount(context.Background(), "absent")
	consoleError(t, err, "not_found")
	_, err = s.GetConsoleAccount(context.Background(), "absent")
	consoleError(t, err, "not_found")
	for _, tc := range []struct {
		account ConsoleAccount
		enabled bool
	}{
		{ConsoleAccount{Role: "operator"}, true},
		{ConsoleAccount{Role: "member"}, true},
		{ConsoleAccount{Role: "member", Disabled: true}, false},
		{ConsoleAccount{Role: "none"}, false},
		{ConsoleAccount{Role: "unknown"}, false},
		{ConsoleAccount{}, false},
	} {
		if tc.account.Enabled() != tc.enabled {
			t.Fatal("role did not deny by default")
		}
	}
}

func TestConsoleProfileRevisionDoesNotChangeCredentials(t *testing.T) {
	s, _, _ := testStore(t)
	a := createTestConsoleAccount(t, s, "Member", "member")
	updated, err := s.UpdateConsoleProfile(context.Background(), a.ID, a.EditRevision, "<b>text only</b>", "zh-Hant", "")
	if err != nil || updated.EditRevision != 2 || updated.AuthVersion != 1 || updated.DisplayName != "<b>text only</b>" || updated.UILocale != "zh-Hant" || updated.CorrespondenceLocale != "" || updated.PasswordHash != a.PasswordHash || updated.Role != a.Role || updated.Username != a.Username {
		t.Fatal("profile update changed authority or lost text", err)
	}
	_, err = s.UpdateConsoleProfile(context.Background(), a.ID, a.EditRevision, "stale", "", "")
	consoleError(t, err, "conflict")
	_, err = s.UpdateConsoleProfile(context.Background(), "missing", 1, "", "", "")
	consoleError(t, err, "not_found")
	_, err = s.UpdateConsoleProfile(context.Background(), a.ID, 2, "", "bad", "")
	consoleError(t, err, "bad_request")
}

func TestConsoleAccessGrantsAreStrictAndAtomic(t *testing.T) {
	s, _, _ := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	a := createTestConsoleAccount(t, s, "Member", "member")
	for _, account := range []string{a.ID, "unknown"} {
		mode, err := s.ConsoleRepositoryMode(context.Background(), account, repo)
		if err != nil || mode != "" {
			t.Fatal("missing grant acquired access", err)
		}
	}
	if _, err := s.db.Exec("INSERT INTO ConsoleSession VALUES(zeroblob(32),?,1,0,43200000)", a.ID); err != nil {
		t.Fatal(err)
	}
	updated, err := s.ReplaceConsoleAccess(context.Background(), a.ID, 1, "member", false, []ConsoleGrant{{repo, "ro"}})
	if err != nil || updated.AuthVersion != 2 || updated.EditRevision != 2 {
		t.Fatal("access revision did not advance atomically", err)
	}
	mode, err := s.ConsoleRepositoryMode(context.Background(), a.ID, repo)
	if err != nil || mode != "ro" {
		t.Fatal("ro grant was not retained", err)
	}
	var count int
	if err = s.db.QueryRow("SELECT COUNT(*) FROM ConsoleSession WHERE account_id=?", a.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("old sessions survived access change", err)
	}
	before := databaseState(t, s)
	_, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "member", false, []ConsoleGrant{{"unknown", "rw"}})
	if err == nil || databaseState(t, s) != before {
		t.Fatal("missing repository committed partial access change")
	}
	for _, grants := range [][]ConsoleGrant{{{repo, "read"}}, {{repo, "ro"}, {repo, "rw"}}, {{"", "ro"}}} {
		_, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "member", false, grants)
		consoleError(t, err, "bad_request")
	}
	_, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "operator", false, []ConsoleGrant{{repo, "rw"}})
	consoleError(t, err, "bad_request")
	_, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "unknown", false, nil)
	consoleError(t, err, "bad_request")
	_, err = s.ReplaceConsoleAccess(context.Background(), "missing", 1, "member", false, nil)
	consoleError(t, err, "not_found")
	_, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 1, "member", false, nil)
	consoleError(t, err, "conflict")
	updated, err = s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "member", false, []ConsoleGrant{{repo, "rw"}})
	if err != nil {
		t.Fatal(err)
	}
	mode, err = s.ConsoleRepositoryMode(context.Background(), a.ID, repo)
	if err != nil || mode != "rw" {
		t.Fatal("rw mode lost", err)
	}
	updated, err = s.ReplaceConsoleAccess(context.Background(), a.ID, updated.EditRevision, "member", true, []ConsoleGrant{{repo, "rw"}})
	if err != nil {
		t.Fatal(err)
	}
	mode, err = s.ConsoleRepositoryMode(context.Background(), a.ID, repo)
	if err != nil || mode != "" {
		t.Fatal("disabled account retained grant authority", err)
	}
	updated, err = s.ReplaceConsoleAccess(context.Background(), a.ID, updated.EditRevision, "none", false, nil)
	if err != nil || !updated.Disabled || updated.Enabled() {
		t.Fatal("none was enabled", err)
	}
}

func TestConsoleMalformedStoredRolesAndModesDeny(t *testing.T) {
	s, _, _ := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	a := createTestConsoleAccount(t, s, "Member", "member")
	if _, err := s.db.Exec("PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
	for _, roleMode := range [][2]string{{"unknown", "rw"}, {"member", "admin"}, {"none", "rw"}} {
		if _, err := s.db.Exec("UPDATE ConsoleAccount SET role=?,disabled=0 WHERE id=?", roleMode[0], a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("INSERT OR REPLACE INTO ConsoleRepositoryAccess VALUES(?,?,?)", a.ID, repo, roleMode[1]); err != nil {
			t.Fatal(err)
		}
		mode, err := s.ConsoleRepositoryMode(context.Background(), a.ID, repo)
		if err != nil || mode != "" {
			t.Fatal("malformed stored authority was accepted", err)
		}
	}
}

func TestConsoleConcurrentRevisionsPermitOneAccessEdit(t *testing.T) {
	s, _, _ := testStore(t)
	a := createTestConsoleAccount(t, s, "Member", "member")
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			_, err := s.ReplaceConsoleAccess(context.Background(), a.ID, 1, "member", false, nil)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	success, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else {
			consoleError(t, err, "conflict")
			conflicts++
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatal("concurrent stale revisions both changed access")
	}
}

func TestConsoleSchemaRefusesMalformedRecords(t *testing.T) {
	s, _, _ := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	a := createTestConsoleAccount(t, s, "Member", "member")
	for _, test := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO ConsoleRepositoryAccess VALUES(?,?,'admin')", []any{a.ID, repo}},
		{"INSERT INTO ConsoleRepositoryAccess VALUES(?,'missing','ro')", []any{a.ID}},
		{"INSERT INTO ConsoleSession VALUES(NULL,?,1,0,43200000)", []any{a.ID}},
		{"INSERT INTO ConsoleSession VALUES(zeroblob(31),?,1,0,43200000)", []any{a.ID}},
		{"INSERT INTO ConsoleSession VALUES(zeroblob(32),?,1,0,43200001)", []any{a.ID}},
		{"UPDATE ConsoleAccount SET role='admin' WHERE id=?", []any{a.ID}},
		{"UPDATE ConsoleAccount SET auth_version=0 WHERE id=?", []any{a.ID}},
		{"UPDATE ConsoleAccount SET edit_revision=0 WHERE id=?", []any{a.ID}},
		{"UPDATE ConsoleAccount SET role='none',disabled=0 WHERE id=?", []any{a.ID}},
	} {
		if _, err := s.db.Exec(test.query, test.args...); err == nil {
			t.Fatal("malformed storage record accepted")
		}
	}
	if _, err := s.db.Exec("INSERT INTO ConsoleRepositoryAccess VALUES(?,?,'ro')", a.ID, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO ConsoleRepositoryAccess VALUES(?,?,'rw')", a.ID, repo); err == nil {
		t.Fatal("duplicate grant accepted")
	}
}

func TestConsoleMessageAuthorshipIsCompleteImmutableAndHistorical(t *testing.T) {
	s, _, _ := testStore(t)
	r, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	a := createTestConsoleAccount(t, s, "Member", "member")
	insert := `INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_account_id,sender_username,sender_display_name) VALUES(?,?,'subject','body',0,?,'thread',?,?,?)`
	for _, attribution := range [][3]any{{a.ID, nil, a.DisplayName}, {nil, a.Username, a.DisplayName}, {a.ID, a.Username, nil}} {
		if _, err := s.db.Exec(insert, "invalid", r.ExecutionID, repo, attribution[0], attribution[1], attribution[2]); err == nil {
			t.Fatal("partial authorship was accepted")
		}
	}
	if _, err := s.db.Exec(insert, "authored", r.ExecutionID, repo, a.ID, a.Username, a.DisplayName); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(insert, "legacy", r.ExecutionID, repo, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	refusedLocale := `INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_account_id,sender_username,sender_display_name,sender_correspondence_locale) VALUES(?,?,'subject','body',0,?,'thread',?,?,?,?)`
	for _, tc := range []struct {
		id, locale string
		account    any
	}{
		{"locale-without-account", "pl", nil},
		{"blank-without-account", "", nil},
		{"blank-on-attributed", "", a.ID},
	} {
		username, display := any(nil), any(nil)
		if tc.account != nil {
			username, display = a.Username, a.DisplayName
		}
		if _, err := s.db.Exec(refusedLocale, tc.id, r.ExecutionID, repo, tc.account, username, display, tc.locale); err == nil || !strings.Contains(err.Error(), "incomplete console authorship") {
			t.Fatal("accepted a correspondence locale that is not a person label", tc.id, err)
		}
	}
	labeled := `INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_account_id,sender_username,sender_display_name,sender_correspondence_locale) VALUES('labeled',?,'subject','body',0,?,'thread',?,?,?,'pl')`
	if _, err := s.db.Exec(labeled, r.ExecutionID, repo, a.ID, a.Username, a.DisplayName); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE Message SET sender_correspondence_locale='pl' WHERE id='labeled'"); err != nil {
		t.Fatal("keeping the frozen correspondence locale was refused", err)
	}
	for _, edit := range []string{
		"UPDATE Message SET sender_account_id=NULL WHERE id='authored'",
		"UPDATE Message SET sender_username='forged' WHERE id='authored'",
		"UPDATE Message SET sender_display_name='forged' WHERE id='authored'",
		"UPDATE Message SET sender_account_id=NULL,sender_username=NULL,sender_display_name=NULL WHERE id='authored'",
		"UPDATE Message SET sender_account_id='" + a.ID + "',sender_username='Member',sender_display_name='new' WHERE id='legacy'",
		"UPDATE Message SET sender_correspondence_locale='pl' WHERE id='authored'",
		"UPDATE Message SET sender_correspondence_locale='de' WHERE id='labeled'",
	} {
		if _, err := s.db.Exec(edit); err == nil {
			t.Fatal("historical authorship was rewritten")
		}
	}
	if _, err := s.UpdateConsoleProfile(context.Background(), a.ID, 1, "Updated display", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceConsoleAccess(context.Background(), a.ID, 2, "none", false, nil); err != nil {
		t.Fatal(err)
	}
	var author, username, display string
	if err := s.db.QueryRow("SELECT sender_account_id,sender_username,sender_display_name FROM Message WHERE id='authored'").Scan(&author, &username, &display); err != nil || author != a.ID || username != a.Username || display != a.DisplayName {
		t.Fatal("profile/role change altered at-send metadata", err)
	}
	var legacyAuthor, legacyUsername, legacyDisplay, legacyLocale sql.NullString
	if err := s.db.QueryRow("SELECT sender_account_id,sender_username,sender_display_name,sender_correspondence_locale FROM Message WHERE id='legacy'").Scan(&legacyAuthor, &legacyUsername, &legacyDisplay, &legacyLocale); err != nil || legacyAuthor.Valid || legacyUsername.Valid || legacyDisplay.Valid || legacyLocale.Valid {
		t.Fatal("legacy mail was attributed to a person", err)
	}
	var labeledLocale string
	if err := s.db.QueryRow("SELECT sender_correspondence_locale FROM Message WHERE id='labeled'").Scan(&labeledLocale); err != nil || labeledLocale != "pl" {
		t.Fatal("profile change rewrote the frozen correspondence locale", labeledLocale, err)
	}
	if _, err := s.db.Exec("INSERT INTO Repository(id,root_commit) VALUES('moved-repository','root')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE Message SET sender_username=sender_username,repository_id='moved-repository' WHERE id='authored'"); err != nil {
		t.Fatal("identity-preserving message repair was refused", err)
	}
	var moved string
	if err := s.db.QueryRow("SELECT repository_id,sender_account_id,sender_username,sender_display_name FROM Message WHERE id='authored'").Scan(&moved, &author, &username, &display); err != nil || moved != "moved-repository" || author != a.ID || username != a.Username || display != a.DisplayName {
		t.Fatal("repository move lost authorship", err)
	}
}

func TestCorrespondenceLocaleMigrationLeavesOldMailUnlabeled(t *testing.T) {
	s, clock, file := testStore(t)
	r, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	// A database that stopped at migration 034 has the message and neither 035's
	// correspondence column nor 036's agent presence objects. The rewind removes 037
	// and 036 first and restores both migration-017 authorship triggers. Reopening
	// applies 035, 036 and 037 without labeling mail that was already stored.
	if _, err := s.db.Exec(removeVisibleMailSchema + removeAgentPresenceSchema + removeCorrespondenceLabelSchema + "PRAGMA user_version=34"); err != nil {
		t.Fatal(err)
	}
	var rewoundVersion, column int
	var trigger, insertTrigger string
	if err := s.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT COUNT(*) FROM pragma_table_info('Message') WHERE name='sender_correspondence_locale'),
 (SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='console_authorship_immutable'),
 (SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='console_authorship_insert')`).Scan(&rewoundVersion, &column, &trigger, &insertTrigger); err != nil || rewoundVersion != 34 || column != 0 || strings.Contains(trigger, "sender_correspondence_locale") || strings.Contains(insertTrigger, "sender_correspondence_locale") || !strings.Contains(trigger, "BEFORE UPDATE OF sender_account_id,sender_username,sender_display_name ON Message") || !strings.Contains(insertTrigger, "NEW.sender_account_id IS NULL AND NEW.sender_username IS NULL AND NEW.sender_display_name IS NULL") {
		t.Fatal("rewind did not restore the migration-017 authorship triggers", rewoundVersion, column, trigger, insertTrigger, err)
	}
	if _, err := s.db.Exec(`INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id) VALUES('old',?,'subject','body',1,?,'old')`, r.ExecutionID, repo); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil
	reopened, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var version int
	var locale sql.NullString
	if err = reopened.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), sender_correspondence_locale,
 (SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='console_authorship_immutable'),
 (SELECT sql FROM sqlite_schema WHERE type='trigger' AND name='console_authorship_insert')
 FROM Message WHERE id='old'`).Scan(&version, &locale, &trigger, &insertTrigger); err != nil || version != latestVersion || locale.Valid || !strings.Contains(trigger, "BEFORE UPDATE OF sender_account_id,sender_username,sender_display_name,sender_correspondence_locale ON Message") || !strings.Contains(trigger, "OLD.sender_correspondence_locale IS NOT NEW.sender_correspondence_locale") || !strings.Contains(insertTrigger, "NEW.sender_correspondence_locale IS NULL") || !strings.Contains(insertTrigger, "NEW.sender_correspondence_locale<>''") {
		t.Fatal("migration labeled old mail or left an authorship trigger short", version, locale, trigger, insertTrigger, err)
	}
	if _, err = reopened.db.Exec("UPDATE Message SET sender_correspondence_locale='pl' WHERE id='old'"); err == nil {
		t.Fatal("migration left an old message's correspondence locale writable")
	}
}

func TestConsoleSessionAndImportSchemaPreserveIndependentRecords(t *testing.T) {
	s, _, _ := historicalStore(t, 23)
	a := createTestConsoleAccount(t, s, "One", "member")
	b := createTestConsoleAccount(t, s, "Two", "member")
	insert := "INSERT INTO ConsoleImport VALUES(?,?,?,1,zeroblob(32),0)"
	if _, err := s.db.Exec(insert, "source", "10", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(insert, "source", "10", b.ID); err == nil {
		t.Fatal("a source identity was remapped")
	}
	if _, err := s.db.Exec(insert, "other-source", "10", b.ID); err != nil {
		t.Fatal("source row IDs became global identities", err)
	}
	for _, query := range []string{
		"INSERT INTO ConsoleImport VALUES('source','11','" + a.ID + "',1,zeroblob(32),0)",
		"INSERT INTO ConsoleImport VALUES('source','12','missing',1,zeroblob(32),0)",
		"UPDATE ConsoleImport SET fingerprint_version=2",
		"UPDATE ConsoleImport SET source_fingerprint=zeroblob(31)",
	} {
		if _, err := s.db.Exec(query); err == nil {
			t.Fatal("malformed or duplicate import lineage was accepted")
		}
	}
	if _, err := s.db.Exec("INSERT INTO ConsoleSession VALUES(zeroblob(32),?,1,10,43200010)", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO ConsoleSession VALUES(zeroblob(32),?,1,10,43200010)", b.ID); err == nil {
		t.Fatal("a persisted session digest identified two accounts")
	}
}

func TestConsoleMigrationPreservesLegacyMailAndRetryNamespaces(t *testing.T) {
	s, clock, file := historicalStore(t, 23)
	_, registered := session(t, s, 1)
	repo := registered["repository_id"].(string)
	r := Request{RepositoryID: repo, Key: "legacy-retry", To: []string{registered["agent"].(map[string]any)["id"].(string)}, Body: "unattributed shared mail"}
	accepted := call(t, s, "ui_messages", r)
	if _, err := s.db.Exec(dropHistoricalWorktreeColumns + removeLeaseRenewedTickSchema + removeAttentionIdentitySchema + removeConsoleSchema + "PRAGMA user_version=16"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.lock = nil
	reopened, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var author, username, display sql.NullString
	if err = reopened.db.QueryRow("SELECT sender_account_id,sender_username,sender_display_name FROM Message WHERE id=?", accepted["message_id"]).Scan(&author, &username, &display); err != nil || author.Valid || username.Valid || display.Valid {
		t.Fatal("migration attributed old shared mail", err)
	}
	var accounts, namedOperations, legacyOperations int
	if err = reopened.db.QueryRow("SELECT (SELECT COUNT(*) FROM ConsoleAccount),(SELECT COUNT(*) FROM ConsoleOperation),(SELECT COUNT(*) FROM Operation)").Scan(&accounts, &namedOperations, &legacyOperations); err != nil || accounts != 0 || namedOperations != 0 || legacyOperations != 1 {
		t.Fatal("migration adopted legacy identities or retry records", err)
	}
	if retried := call(t, reopened, "ui_messages", r); retried["message_id"] != accepted["message_id"] {
		t.Fatal("migration changed an accepted legacy retry")
	}
}
