package store

import (
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// personFixture is two repositories, A and B, with one agent each, and one account of every
// kind that matters to mail between people.
type personFixture struct {
	s                                 *Store
	repoA, repoB, agentA, agentB      string
	asA, asB                          Request
	operator, writer, reader, outside ConsoleAccount
	disabled                          ConsoleAccount
}

func newPersonFixture(t *testing.T) *personFixture {
	t.Helper()
	s, ar, aout, br, bout := crossRepo(t)
	f := &personFixture{s: s, asA: ar, asB: br,
		repoA: aout["repository_id"].(string), repoB: bout["repository_id"].(string),
		agentA: aout["agent"].(map[string]any)["id"].(string), agentB: bout["agent"].(map[string]any)["id"].(string)}
	f.operator = createTestConsoleAccount(t, s, "Olga", "operator")
	f.writer = createTestConsoleAccount(t, s, "Wanda", "member")
	f.reader = createTestConsoleAccount(t, s, "Robert", "member")
	f.outside = createTestConsoleAccount(t, s, "Xavier", "member")
	f.disabled = createTestConsoleAccount(t, s, "Dora", "member")
	grantNamed(t, s, f.writer, f.repoA, "rw")
	grantNamed(t, s, f.reader, f.repoA, "ro")
	grantNamed(t, s, f.outside, f.repoB, "rw")
	grantNamed(t, s, f.disabled, f.repoA, "rw")
	if _, err := s.db.Exec("UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.disabled.ID); err != nil {
		t.Fatal(err)
	}
	return f
}

func peopleNames(out map[string]any) []string {
	names := []string{}
	people, _ := out["people"].([]map[string]any)
	for _, person := range people {
		names = append(names, person["username"].(string))
	}
	return names
}

func TestPeopleListsOnlyAccountsThatCanBeNamedAndOnlyToAWriter(t *testing.T) {
	f := newPersonFixture(t)
	for _, account := range []ConsoleAccount{f.operator, f.writer} {
		out := accountRead(t, f.s, readConsolePrincipal(t, f.s, account), "ui_people", Request{RepositoryID: f.repoA})
		want := []map[string]any{
			{"id": f.operator.ID, "username": "Olga", "display_name": "Display Olga"},
			{"id": f.reader.ID, "username": "Robert", "display_name": "Display Robert"},
			{"id": f.writer.ID, "username": "Wanda", "display_name": "Display Wanda"},
		}
		if !reflect.DeepEqual(out, map[string]any{"people": want}) {
			t.Fatalf("%s listed %v", account.Username, out)
		}
	}
	if names := peopleNames(accountRead(t, f.s, readConsolePrincipal(t, f.s, f.operator), "ui_people", Request{RepositoryID: f.repoB})); !slices.Equal(names, []string{"Olga", "Xavier"}) {
		t.Fatalf("repository B listed %v", names)
	}
	_, err := f.s.CallConsole(t.Context(), readConsolePrincipal(t, f.s, f.reader), "ui_people", Request{RepositoryID: f.repoA})
	consoleError(t, err, "not_found")
	// A repository the account cannot read looks like one that does not exist.
	_, hidden := f.s.CallConsole(t.Context(), readConsolePrincipal(t, f.s, f.writer), "ui_people", Request{RepositoryID: f.repoB})
	_, unknown := f.s.CallConsole(t.Context(), readConsolePrincipal(t, f.s, f.writer), "ui_people", Request{RepositoryID: "rp_missing"})
	consoleError(t, hidden, "not_found")
	if !reflect.DeepEqual(hidden, unknown) {
		t.Fatalf("a hidden repository differs from a missing one: %v, %v", hidden, unknown)
	}
	for _, r := range []Request{{}, {RepositoryID: f.repoA, Before: "!"}, {RepositoryID: f.repoA, Before: base64.RawURLEncoding.EncodeToString([]byte("a\x00b"))}} {
		_, err := f.s.CallConsole(t.Context(), readConsolePrincipal(t, f.s, f.operator), "ui_people", r)
		consoleError(t, err, "bad_request")
	}
	expectError(t, f.s, "ui_people", Request{RepositoryID: f.repoA}, "forbidden")
	_, err = f.s.CallAuthorized(t.Context(), Principal{Kind: OwnerPrincipal}, "ui_people", Request{RepositoryID: f.repoA})
	consoleError(t, err, "forbidden")
}

func TestPeoplePagesContinueByNameWithoutResolvingAnAccount(t *testing.T) {
	f := newPersonFixture(t)
	principal := readConsolePrincipal(t, f.s, f.writer)
	var names []string
	before := ""
	for range 3 {
		page := accountRead(t, f.s, principal, "ui_people", Request{RepositoryID: f.repoA, Limit: 1, Before: before})
		names = append(names, peopleNames(page)...)
		before, _ = page["next"].(string)
	}
	if !slices.Equal(names, []string{"Olga", "Robert", "Wanda"}) || before != "" {
		t.Fatalf("pages listed %v, next %q", names, before)
	}
	// The name of an account the list omits continues the page exactly as a name nobody has.
	for _, name := range []string{"Dora", "Dorb"} {
		page := accountRead(t, f.s, principal, "ui_people", Request{RepositoryID: f.repoA, Before: base64.RawURLEncoding.EncodeToString([]byte(name))})
		if !slices.Equal(peopleNames(page), []string{"Olga", "Robert", "Wanda"}) {
			t.Fatalf("cursor %q listed %v", name, page)
		}
	}
}

func TestPeopleStorageFailureIsNotAnEmptyList(t *testing.T) {
	s, _, file := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	operator := createTestConsoleAccount(t, s, "Olga", "operator")
	fault := installFaultDriver(t, s, file)
	list := func() (map[string]any, error) {
		var people map[string]any
		err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
			tx.console = &operator
			var err error
			people, err = tx.consolePeople(Request{RepositoryID: repo})
			return err
		})
		return people, err
	}
	everyStorageFault(t, fault, func() error { _, err := list(); return err })
	if people, err := list(); err != nil || !slices.Equal(peopleNames(people), []string{"Olga"}) {
		t.Fatal("the list did not recover", people, err)
	}
}

// everyStorageFault fails each storage step of invoke in turn. Each must surface as the fault,
// and check, when given, runs after each.
func everyStorageFault(t *testing.T, fault *storageFault, invoke func() error, check ...func()) {
	t.Helper()
	fault.discover, fault.trace = true, nil
	if err := invoke(); !errors.Is(err, errStorageFault) {
		t.Fatal("discovery", err)
	}
	steps := len(fault.trace)
	fault.discover = false
	for i := range steps {
		fault.at, fault.count = i+1, 0
		err := invoke()
		fault.at = 0
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("storage step %d of %d: %v", i+1, steps, err)
		}
		for _, c := range check {
			c()
		}
	}
}

func TestPersonDeliveryMigrationStartsEveryAccountUnannounced(t *testing.T) {
	s, clock, file := testStore(t)
	account := createTestConsoleAccount(t, s, "Before", "operator")
	if _, err := s.db.Exec(removeConnectorOwnerSchema + removePersonDeliverySchema + "PRAGMA user_version=41"); err != nil {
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
	var version, mail, rows int
	if err = reopened.db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),
 (SELECT mail_to_you FROM ConsoleRevision WHERE account_id=?),(SELECT COUNT(*) FROM PersonDelivery)`, account.ID).Scan(&version, &mail, &rows); err != nil || version != latestVersion || mail != 0 || rows != 0 {
		t.Fatalf("version=%d mail_to_you=%d rows=%d: %v", version, mail, rows, err)
	}
	// Each of these is wrong in one way only, so each foreign key is what refuses it.
	_, out := session(t, reopened, 1)
	sent := mustNamedSend(t, reopened, account, Request{RepositoryID: out["repository_id"].(string), Key: "k", People: []string{account.ID}, Body: "real"})
	for name, values := range map[string][]any{
		"message": {"ms_missing", account.ID},
		"account": {sent["message_id"], "ca_missing"},
	} {
		if _, err = reopened.db.Exec("INSERT INTO PersonDelivery(message_id,account_id,thread_id) VALUES(?,?,?)", append(values, sent["thread_id"])...); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Errorf("a delivery with no %s was stored: %v", name, err)
		}
	}
}
