package store

import (
	"testing"
	"time"
)

func (f *personFixture) endSessions(t *testing.T) {
	t.Helper()
	call(t, f.s, "end", f.asA)
	call(t, f.s, "end", f.asB)
}

func (f *personFixture) access(t *testing.T, account ConsoleAccount, role string, grants ...ConsoleGrant) ConsoleAccount {
	t.Helper()
	current, err := f.s.GetConsoleAccount(t.Context(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := f.s.ReplaceConsoleAccess(t.Context(), account.ID, current.EditRevision, role, false, grants)
	if err != nil {
		t.Fatal(err)
	}
	return updated
}

func TestForgettingARepositoryTakesItsPersonalMailAndKeepsTheRetryRecord(t *testing.T) {
	f := newPersonFixture(t)
	gone := Request{RepositoryID: f.repoA, Key: "gone", People: []string{f.reader.ID, f.operator.ID}, Body: "in A"}
	f.mail(t, f.writer, gone)
	mixed := Request{RepositoryID: f.repoB, Key: "mixed", To: []string{f.agentA}, People: []string{f.operator.ID}, Body: "from B to A's agent"}
	kept := f.mail(t, f.operator, mixed)
	f.endSessions(t)
	before := databaseState(t, f.s)
	plan := call(t, f.s, "forget", Request{RepositoryID: f.repoA, DryRun: true})
	if plan["counts"].(map[string]int)["PersonDelivery"] != 2 {
		t.Fatalf("the dry run counts %v", plan["counts"])
	}
	if databaseState(t, f.s) != before {
		t.Fatal("a dry run changed the store")
	}
	// The account keeps its own access to write elsewhere, so only the retry record can refuse.
	call(t, f.s, "forget", Request{RepositoryID: f.repoA})
	if rowCount(t, f.s, "SELECT COUNT(*) FROM PersonDelivery") != 1 || personDeliveries(t, f.s, kept["message_id"]) != "Olga" {
		t.Fatal("forget removed other mail, or left a delivery without its message")
	}
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	principal := readConsolePrincipal(t, f.s, f.access(t, f.writer, "member", ConsoleGrant{f.repoB, "rw"}))
	_, err := f.s.CallConsole(t.Context(), principal, "ui_mail", gone)
	consoleError(t, err, "not_found")
	// B's mixed message lost its delivery to A's agent, so its retry is refused as well rather
	// than sent to the person a second time.
	consoleError(t, f.refuse(t, f.operator, "ui_mail", mixed), "not_found")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != 1 {
		t.Fatal("a repeat sent forgotten mail again")
	}
	// Reply to it, and the agent that answers still opens a thread of its own: nothing but
	// people is left on the parent.
	reply := f.mail(t, f.operator, Request{RepositoryID: f.repoB, Key: "reply", To: []string{f.agentB}, Body: "joins", ReplyTo: kept["message_id"].(string)})
	if reply["thread_id"] != reply["message_id"] {
		t.Fatal("an agent joined what is left of a conversation between people")
	}
	// Its repository goes too, and takes the last of it.
	call(t, f.s, "forget", Request{RepositoryID: f.repoB})
	if rowCount(t, f.s, "SELECT COUNT(*) FROM PersonDelivery") != 0 {
		t.Fatal("a personal delivery outlived its message")
	}
}

func TestForgettingAnAgentLeavesMailBetweenPeople(t *testing.T) {
	f := newPersonFixture(t)
	sent := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "k", To: []string{f.agentA}, People: []string{f.reader.ID}, Body: "both"})
	f.endSessions(t)
	var name string
	if err := f.s.db.QueryRow("SELECT name FROM Agent WHERE id=?", f.agentA).Scan(&name); err != nil {
		t.Fatal(err)
	}
	plan := call(t, f.s, "forget", Request{Agent: name})["counts"].(map[string]int)
	if plan["PersonDelivery"] != 0 || plan["Delivery"] != 1 || personDeliveries(t, f.s, sent["message_id"]) != "Robert" {
		t.Fatalf("forgetting the agent: %v", plan)
	}
}

func TestMergedMailBelongsToTheRepositoryMergedInto(t *testing.T) {
	f := newPersonFixture(t)
	sent := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID, f.operator.ID}, Body: "needle"})
	retry := Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID, f.operator.ID}, Body: "needle"}
	f.read(t, f.reader, sent, "")
	// A merge is refused while a member holds a grant on either side.
	for _, account := range []*ConsoleAccount{&f.writer, &f.reader, &f.outside} {
		*account = f.access(t, *account, "member")
	}
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess"); err != nil {
		t.Fatal(err)
	}
	before := databaseState(t, f.s)
	call(t, f.s, "merge", mergeRequest(f.repoA, f.repoB, true))
	if databaseState(t, f.s) != before {
		t.Fatal("a dry run changed the store")
	}
	call(t, f.s, "merge", mergeRequest(f.repoA, f.repoB, false))
	if personDeliveries(t, f.s, sent["message_id"]) != "Olga,Robert+" {
		t.Fatal("the merge changed deliveries or marks")
	}
	if n, newest := toYou(t, f.s, f.operator); n != 1 || newest != sent["message_id"] {
		t.Fatalf("the operator's merged mail: %d, %v", n, newest)
	}
	// The reader sees it through a grant on the repository merged into, still read.
	f.reader = f.access(t, f.reader, "member", ConsoleGrant{f.repoB, "ro"})
	thread := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.reader), "ui_thread", Request{Key: sent["thread_id"].(string), RepositoryID: f.repoB})
	if mark := thread["messages"].([]map[string]any)[0]["to_you"]; mark == nil || mark.(map[string]any)["read_at"] == nil {
		t.Fatalf("merged mail lost its mark: %v", thread)
	}
	// The sender's retry follows it there, under its current rights, and sends nothing new.
	f.writer = f.access(t, f.writer, "member", ConsoleGrant{f.repoB, "ro"})
	consoleError(t, f.refuse(t, f.writer, "ui_mail", retry), "forbidden")
	f.writer = f.access(t, f.writer, "member", ConsoleGrant{f.repoB, "rw"})
	if again := f.mail(t, f.writer, retry); again["message_id"] != sent["message_id"] || len(peopleNames(again)) != 2 {
		t.Fatalf("the retry after a merge: %v", again)
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != 1 {
		t.Fatal("the retry after a merge sent again")
	}
}

func TestRetentionKeepsPersonalMailAndItsMark(t *testing.T) {
	f := newPersonFixture(t)
	request := Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID, f.operator.ID}, Body: "kept"}
	sent := f.mail(t, f.writer, request)
	f.read(t, f.reader, sent, "")
	f.endSessions(t)
	for range 3 { // past the idempotency, session and empty-repository horizons
		f.s.clock.(*fakeClock).advance(40 * 24 * time.Hour)
		sweep(t, f.s)
	}
	if personDeliveries(t, f.s, sent["message_id"]) != "Olga,Robert+" {
		t.Fatal("retention removed personal mail or its mark")
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleOperation") != 0 {
		t.Fatal("fixture: the retry record should have expired")
	}
	if n, newest := toYou(t, f.s, f.operator); n != 1 || newest != sent["message_id"] {
		t.Fatalf("after retention: %d, %v", n, newest)
	}
}

func TestDemotionHidesPersonalMailUntilAccessReturns(t *testing.T) {
	f := newPersonFixture(t)
	second := createTestConsoleAccount(t, f.s, "Otto", "operator")
	sent := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "k", People: []string{second.ID}, Body: "to an operator"})
	for _, step := range []struct {
		role   string
		grants []ConsoleGrant
		unread int
	}{
		{"member", nil, 0},
		{"member", []ConsoleGrant{{f.repoB, "rw"}}, 0},
		{"member", []ConsoleGrant{{f.repoA, "ro"}}, 1},
		{"operator", nil, 1},
	} {
		second = f.access(t, second, step.role, step.grants...)
		n, newest := toYou(t, f.s, second)
		if n != step.unread || (n == 1) != (newest == sent["message_id"]) {
			t.Errorf("as %s with %v: %d unread, newest %v", step.role, step.grants, n, newest)
		}
	}
}

func TestMailAMergeBringsIntoAnOpenViewIsNotMarkedWithIt(t *testing.T) {
	f := newPersonFixture(t)
	// Olga has B's view of a thread open. It shows A's question to B's agent, and not A's aside.
	question := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "question", To: []string{f.agentB}, Body: "for B"})
	aside := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "aside", People: []string{f.operator.ID}, Body: "in A alone", ReplyTo: question["message_id"].(string)})
	shown := f.mail(t, f.operator, Request{RepositoryID: f.repoB, Key: "shown", People: []string{f.operator.ID}, Body: "in B", ReplyTo: question["message_id"].(string)})
	if aside["thread_id"] != question["thread_id"] || shown["thread_id"] != question["thread_id"] {
		t.Fatal("fixture: not one thread")
	}
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess"); err != nil {
		t.Fatal(err)
	}
	call(t, f.s, "merge", mergeRequest(f.repoA, f.repoB, false))
	if n := f.read(t, f.operator, shown, f.repoB, question); n != int64(1) {
		t.Fatalf("marked %v", n)
	}
	if n, newest := toYou(t, f.s, f.operator); n != 1 || newest != aside["message_id"] {
		t.Fatalf("the aside was marked though it was never shown: %d unread, newest %v", n, newest)
	}
}

func TestLosingOrRegainingAccessRefreshesWhoeverIsShownThePerson(t *testing.T) {
	f := newPersonFixture(t)
	second := createTestConsoleAccount(t, f.s, "Otto", "operator")
	elsewhere := createTestConsoleAccount(t, f.s, "Elsa", "member")
	grantNamed(t, f.s, elsewhere, f.repoB, "ro")
	sent := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID, second.ID}, Body: "to both"})
	names := func() int {
		out := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.writer), "ui_receipts", Request{Key: sent["message_id"].(string)})
		return len(peopleNames(out))
	}
	state := func(account ConsoleAccount) (revision, mail int64) {
		t.Helper()
		if err := f.s.db.QueryRow("SELECT revision,person_mail+visible_mail+mail_to_you FROM ConsoleRevision WHERE account_id=?", account.ID).Scan(&revision, &mail); err != nil {
			t.Fatal(err)
		}
		return revision, mail
	}
	none := []ConsoleGrant(nil)
	inA := []ConsoleGrant{{f.repoA, "ro"}}
	steps := []struct {
		name     string
		account  *ConsoleAccount
		role     string
		disabled bool
		grants   []ConsoleGrant
		shown    int  // how many of the two the writer is shown afterwards
		writerB  bool // whether a writer of B, where the person could be named too, refreshes
	}{
		{"grant lost", &f.reader, "member", false, none, 1, false},
		{"grant regained", &f.reader, "member", false, inA, 2, false},
		{"disabled", &f.reader, "member", true, none, 1, false},
		{"enabled", &f.reader, "member", false, inA, 2, false},
		{"operator disabled", &second, "operator", true, none, 1, true},
		{"operator enabled", &second, "operator", false, none, 2, true},
		{"operator demoted", &second, "member", false, none, 1, true},
		{"operator again", &second, "operator", false, none, 2, true},
	}
	for _, step := range steps {
		type was struct{ revision, mail int64 }
		before := map[string]was{}
		watchers := map[string]ConsoleAccount{"writer": f.writer, "writer of B": f.outside, "reader of B": elsewhere}
		for name, account := range watchers {
			revision, mail := state(account)
			before[name] = was{revision, mail}
		}
		current, err := f.s.GetConsoleAccount(t.Context(), step.account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.s.ReplaceConsoleAccess(t.Context(), current.ID, current.EditRevision, step.role, step.disabled, step.grants); err != nil {
			t.Fatal(err)
		}
		if n := names(); n != step.shown {
			t.Errorf("%s: the writer is shown %d people, want %d", step.name, n, step.shown)
		}
		want := map[string]bool{"writer": true, "writer of B": step.writerB, "reader of B": false}
		for name, account := range watchers {
			revision, mail := state(account)
			if refreshed := revision != before[name].revision; refreshed != want[name] {
				t.Errorf("%s: the %s's tabs refresh: %t", step.name, name, refreshed)
			}
			if mail != before[name].mail {
				t.Errorf("%s: the %s is told of mail", step.name, name)
			}
		}
	}
}
