package store

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// personShown is what one reader is told about the people on a message, by each way to read it:
// the names, then "you" when the reader is told it is to them.
func personShown(t *testing.T, s *Store, account ConsoleAccount, message map[string]any) map[string]string {
	t.Helper()
	principal := readConsolePrincipal(t, s, account)
	shown := map[string]string{}
	add := func(way string, item map[string]any) {
		names := peopleNames(item)
		if item["to_you"] != nil {
			names = append(names, "you")
		}
		shown[way] = strings.Join(names, ",")
	}
	find := func(list any, field string) map[string]any {
		for _, item := range list.([]map[string]any) {
			if item[field] == message["message_id"] {
				return item
			}
		}
		t.Fatalf("%s cannot see the message", account.Username)
		return nil
	}
	add("thread", find(accountRead(t, s, principal, "ui_thread", Request{Key: message["thread_id"].(string)})["messages"], "id"))
	add("threads", find(accountRead(t, s, principal, "ui_threads", Request{})["threads"], "id"))
	add("search", find(accountRead(t, s, principal, "ui_message_search", Request{Q: "needle"})["results"], "message_id"))
	add("receipts", accountRead(t, s, principal, "ui_receipts", Request{Key: message["message_id"].(string)}))
	add("recent", find(accountRead(t, s, principal, "ui_overview", Request{})["recent_mail"], "id"))
	return shown
}

func TestNamedPeopleAreShownOnlyToWhoeverCouldListThem(t *testing.T) {
	f := newPersonFixture(t)
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	// Beata reads A and writes in B, and is named. Igor reads A and is not.
	both := createTestConsoleAccount(t, f.s, "Beata", "member")
	grantNamed(t, f.s, both, f.repoA, "ro")
	grantNamed(t, f.s, both, f.repoB, "rw")
	stranger := createTestConsoleAccount(t, f.s, "Igor", "member")
	grantNamed(t, f.s, stranger, f.repoA, "ro")
	mixed := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "mixed", To: []string{f.agentB}, People: []string{f.reader.ID, both.ID, f.writer.ID}, Body: "needle"})
	if err := f.s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(account ConsoleAccount, want string) {
		t.Helper()
		for way, got := range personShown(t, f.s, account, mixed) {
			if got != want {
				t.Errorf("%s shows %s %q, want %q", way, account.Username, got, want)
			}
		}
	}
	all := "Beata,Robert,Wanda"
	check(f.operator, all)
	check(f.writer, all+",you")
	check(f.reader, "you") // ro: cannot list, sees only that it is named
	check(both, "you")     // rw on the recipient's repository is not rw on the message's own
	check(stranger, "")
	check(f.outside, "") // reads it only through the agent in B

	// Losing the message's own repository hides the delivery, though B still shows the message.
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", both.ID, f.repoA); err != nil {
		t.Fatal(err)
	}
	check(both, "")
	// To someone who could list people, a person who can no longer be named is gone as well.
	check(f.operator, "Robert,Wanda")
	if _, err := f.s.db.Exec("UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	check(f.operator, "Wanda")
	if _, err := f.s.db.Exec("UPDATE ConsoleAccount SET disabled=0 WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	grantNamed(t, f.s, both, f.repoA, "ro")
	check(f.operator, all)
	// A writer demoted to a reader no longer lists them, and still sees its own name.
	grantNamed(t, f.s, f.writer, f.repoA, "ro")
	check(f.writer, "you")
	grantNamed(t, f.s, f.writer, f.repoA, "rw")

	// The thread list in B's view shows the people of the messages it shows, to a writer in A.
	threads := func(account ConsoleAccount, repo string) map[string]any {
		return accountRead(t, f.s, readConsolePrincipal(t, f.s, account), "ui_threads", Request{RepositoryID: repo})["threads"].([]map[string]any)[0]
	}
	apart := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "apart", People: []string{f.operator.ID}, Body: "only in A", ReplyTo: mixed["message_id"].(string)})
	if apart["thread_id"] != mixed["thread_id"] {
		t.Fatal("fixture: the reply to people left its thread")
	}
	if row := threads(f.operator, f.repoB); !slices.Equal(peopleNames(row), []string{"Beata", "Robert", "Wanda"}) || row["to_you"] != nil {
		t.Fatalf("B's view of the thread: %v", row)
	}
	if row := threads(f.operator, f.repoA); !slices.Equal(peopleNames(row), []string{"Beata", "Olga", "Robert", "Wanda"}) || !reflect.DeepEqual(row["to_you"], map[string]any{"count": int64(1), "unread": int64(1)}) {
		t.Fatalf("A's view of the thread: %v", row)
	}
	// A read with no account, as the owner's tools make, is told nothing.
	for _, th := range call(t, f.s, "ui_threads", Request{})["threads"].([]map[string]any) {
		if th["people"] != nil || th["to_you"] != nil {
			t.Fatal("a read without an account was told about people", th)
		}
	}
	if out := call(t, f.s, "ui_overview", Request{}); out["unread_to_you"] != nil {
		t.Fatal("a read without an account has personal mail", out)
	}
}

func TestAConnectorReadsItsOwnPersonsMailAndNoOtherPeople(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	// The person could list people here themselves, and is an operator or a writer.
	other := createTestConsoleAccount(t, f.s, "Olga", "operator")
	sent := consoleCall(t, f.s, f.person, "ui_mail", Request{RepositoryID: f.repo, Key: "k", People: []string{f.account.ID, other.ID}, Subject: "s", Body: "needle"})
	elsewhere := consoleCall(t, f.s, f.person, "ui_mail", Request{RepositoryID: f.repo, Key: "other", People: []string{other.ID}, Subject: "s", Body: "needle"})
	if err := f.s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	for operation, r := range map[string]Request{"ui_thread": {Key: sent["thread_id"].(string)}, "ui_threads": {}, "ui_receipts": {Key: sent["message_id"].(string)}, "ui_message_search": {Q: "needle"}, "ui_overview": {}} {
		out, err := f.s.CallAuthorized(t.Context(), p, operation, r)
		if err != nil {
			t.Fatal(operation, err)
		}
		text := fmt.Sprint(out)
		if strings.Count(text, "to_you:map[") != 1 && operation != "ui_overview" {
			t.Errorf("%s does not say what is to the person: %s", operation, text)
		}
		for _, hidden := range []string{"people:", other.ID, "Olga"} {
			if strings.Contains(text, hidden) {
				t.Errorf("%s tells a connector %s: %s", operation, hidden, text)
			}
		}
	}
	listed, err := f.s.CallAuthorized(t.Context(), p, "ui_threads", Request{ToYou: true})
	if err != nil || len(listed["threads"].([]map[string]any)) != 1 || listed["threads"].([]map[string]any)[0]["id"] != sent["thread_id"] {
		t.Fatalf("threads to the person: %v, %v; not %v", listed, err, elsewhere["thread_id"])
	}
	if text := fmt.Sprint(listed); strings.Contains(text, other.ID) || strings.Contains(text, "people:") {
		t.Fatalf("the filter tells a connector about other people: %s", text)
	}
	_, err = f.s.CallAuthorized(t.Context(), p, "ui_read_to_you", Request{Key: sent["thread_id"].(string), MessageIDs: []string{sent["message_id"].(string)}})
	consoleError(t, err, "insufficient_scope")
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM PersonDelivery WHERE read_ms IS NOT NULL"); n != 0 {
		t.Fatal("a connector's read marked personal mail")
	}
}

func TestThreadsToYouListOnlyMailNamingTheReader(t *testing.T) {
	f := newPersonFixture(t)
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	grantNamed(t, f.s, f.reader, f.repoB, "ro")
	clock := f.s.clock.(*fakeClock)
	var mine []string // oldest first
	for i, repo := range []string{f.repoA, f.repoB, f.repoA} {
		clock.advance(time.Second)
		sent := f.mail(t, f.writer, Request{RepositoryID: repo, Key: fmt.Sprint("mine", i), To: []string{f.agentA}, People: []string{f.reader.ID}, Body: "needle"})
		mine = append(mine, sent["message_id"].(string))
		f.mail(t, f.writer, Request{RepositoryID: repo, Key: fmt.Sprint("theirs", i), People: []string{f.operator.ID}, Body: "needle"})
		f.mail(t, f.writer, Request{RepositoryID: repo, Key: fmt.Sprint("agents", i), To: []string{f.agentA}, Body: "needle"})
	}
	clock.advance(time.Second)
	// A reply to others brings its thread to the top, and adds nothing that is to the reader.
	f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "reply", To: []string{f.agentA}, People: []string{f.operator.ID}, Body: "needle", ReplyTo: mine[0]})
	f.read(t, f.reader, map[string]any{"thread_id": mine[1], "message_id": mine[1]}, "")
	if err := f.s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}

	list := func(account ConsoleAccount, r Request) []string {
		t.Helper()
		principal := readConsolePrincipal(t, f.s, account)
		ids := []string{}
		for r.ToYou = true; ; {
			page := accountRead(t, f.s, principal, "ui_threads", r)
			for _, th := range page["threads"].([]map[string]any) {
				ids = append(ids, th["id"].(string))
				messages := th["to_you"].(map[string]any)["messages"].([]map[string]any)
				if len(messages) != 1 || (messages[0]["read_at"] != nil) != (th["id"] == mine[1]) && account.ID == f.reader.ID {
					t.Errorf("which messages are unread: %v", th["to_you"])
				}
			}
			next, _ := page["next"].(string)
			if r.Before = next; next == "" {
				return ids
			}
		}
	}
	newest := []string{mine[0], mine[2], mine[1]}
	for name, r := range map[string]Request{"all": {}, "paged": {Limit: 1}, "search": {Q: "needle", Limit: 1}, "agent": {Agent: f.agentA}} {
		if got := list(f.reader, r); !slices.Equal(got, newest) {
			t.Errorf("%s: %v, want %v", name, got, newest)
		}
	}
	if got := list(f.reader, Request{RepositoryID: f.repoB}); !slices.Equal(got, []string{mine[1]}) {
		t.Errorf("B's view: %v", got)
	}
	if got := list(f.writer, Request{}); len(got) != 0 {
		t.Errorf("the author's: %v", got)
	}
	// An operator may rank matches, and that order has the same filter and its own cursor.
	if got := list(f.operator, Request{Q: "needle", Sort: "relevance", Limit: 2}); len(got) != 4 || slices.Contains(got, mine[1]) {
		t.Errorf("ranked: %v", got)
	}
	operator := readConsolePrincipal(t, f.s, f.operator)
	ranked := accountRead(t, f.s, operator, "ui_threads", Request{Q: "needle", Sort: "relevance", Limit: 2, ToYou: true})
	_, err := f.s.CallConsole(t.Context(), operator, "ui_threads", Request{Q: "needle", Sort: "relevance", Limit: 2, Before: ranked["next"].(string)})
	consoleError(t, err, "bad_request")
	// What the reader can no longer read is gone from the list, and comes back as it was.
	// This one it can still read, through the agent in B, but no longer as mail to itself.
	clock.advance(time.Second)
	across := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "across", To: []string{f.agentB}, People: []string{f.reader.ID}, Body: "across"})["message_id"].(string)
	newest = []string{across, mine[0], mine[2], mine[1]}
	f.reader = f.access(t, f.reader, "member", ConsoleGrant{f.repoB, "ro"})
	accountRead(t, f.s, readConsolePrincipal(t, f.s, f.reader), "ui_thread", Request{Key: across})
	if got := list(f.reader, Request{}); !slices.Equal(got, []string{mine[1]}) {
		t.Errorf("after losing A: %v", got)
	}
	f.reader = f.access(t, f.reader, "member", ConsoleGrant{f.repoA, "ro"}, ConsoleGrant{f.repoB, "ro"})
	if got := list(f.reader, Request{}); !slices.Equal(got, newest) {
		t.Errorf("after regaining A: %v", got)
	}
	expectError(t, f.s, "ui_threads", Request{ToYou: true}, "forbidden")
}

func TestThreadsToYouNameTheNewestMessagesOfALongThread(t *testing.T) {
	f := newPersonFixture(t)
	var parent, last string
	for i := range threadToYouMessages + 1 {
		if i == threadToYouMessages {
			// The last arrives after the clock stepped back before all the others.
			f.s.clock.(*fakeClock).wall = f.s.clock.Now().Add(-time.Hour)
		}
		sent := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: fmt.Sprint(i), People: []string{f.reader.ID}, Body: "again", ReplyTo: parent})
		last = sent["message_id"].(string)
		if parent == "" {
			parent = last
		}
	}
	row := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.reader), "ui_threads", Request{ToYou: true})["threads"].([]map[string]any)[0]["to_you"].(map[string]any)
	messages := row["messages"].([]map[string]any)
	if row["count"] != int64(threadToYouMessages+1) || len(messages) != threadToYouMessages || messages[0]["message_id"] != last {
		t.Fatalf("a long thread: %v", row)
	}
	for _, m := range messages {
		if m["message_id"] == parent {
			t.Fatal("the oldest message was kept instead of a newer one")
		}
	}
}

// toYou is how much personal mail the overview says is unread, and the newest of it.
func toYou(t *testing.T, s *Store, account ConsoleAccount) (int, any) {
	t.Helper()
	out := accountRead(t, s, readConsolePrincipal(t, s, account), "ui_overview", Request{})
	newest, _ := out["newest_to_you"].(map[string]any)
	return out["unread_to_you"].(int), newest["id"]
}

func TestPersonalMailHasItsOwnUnreadCountAndLeavesTheSharedOnesAlone(t *testing.T) {
	f := newPersonFixture(t)
	first := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "1", People: []string{f.reader.ID}, Body: "first"})
	f.s.clock.(*fakeClock).wall = f.s.clock.Now().Add(-time.Hour) // the clock steps back
	second := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "2", To: []string{f.agentA}, People: []string{f.reader.ID}, Body: "second"})
	out := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.reader), "ui_overview", Request{})
	want := map[string]any{"id": second["message_id"], "thread_id": second["thread_id"], "repository_id": f.repoA,
		"sender_account_id": f.operator.ID, "sender_username": "Olga", "sender_display_name": "Display Olga", "sender_correspondence_locale": "en"}
	if out["unread_to_you"] != 2 || !reflect.DeepEqual(out["newest_to_you"], want) {
		t.Fatalf("personal mail: %v, %v", out["unread_to_you"], out["newest_to_you"])
	}
	if out["human_unread"] != 0 || out["newest_mail"] != nil {
		t.Fatalf("personal mail changed the shared address's: %v, %v", out["human_unread"], out["newest_mail"])
	}
	for _, account := range []ConsoleAccount{f.operator, f.writer, f.outside} {
		if n, newest := toYou(t, f.s, account); n != 0 || newest != nil {
			t.Fatalf("%s has someone else's mail: %d, %v", account.Username, n, newest)
		}
	}
	// Delivery problems are about agents: people-only mail is never one of them.
	f.s.clock.(*fakeClock).advance(3 * time.Hour)
	problems := accountRead(t, f.s, readConsolePrincipal(t, f.s, f.operator), "ui_deliveries", Request{})["messages"].([]map[string]any)
	for _, m := range problems {
		if m["id"] == first["message_id"] || len(m["recipients"].([]map[string]any)) != 1 {
			t.Fatalf("a personal delivery is listed as a problem: %v", m)
		}
	}
	if len(problems) != 1 {
		t.Fatalf("fixture: the agent's unread mail should be listed: %v", problems)
	}
	if person, _ := mailCounters(t, f.s, f.reader.ID); person != 0 {
		t.Fatal("personal mail moved the shared person_mail counter")
	}
}

func (f *personFixture) read(t *testing.T, account ConsoleAccount, message map[string]any, repo string, more ...map[string]any) any {
	t.Helper()
	r := Request{Key: message["thread_id"].(string), RepositoryID: repo}
	for _, m := range append(more, message) {
		r.MessageIDs = append(r.MessageIDs, m["message_id"].(string))
	}
	return consoleCall(t, f.s, readConsolePrincipal(t, f.s, account), "ui_read_to_you", r)["read"]
}

func TestMarkingReadTakesOnlyTheReadersMailAmongWhatWasShown(t *testing.T) {
	f := newPersonFixture(t)
	to := []string{f.reader.ID, f.writer.ID}
	first := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "1", People: to, Body: "first"})
	f.s.clock.(*fakeClock).wall = f.s.clock.Now().Add(-time.Hour)
	second := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "2", People: to, Body: "second", ReplyTo: first["message_id"].(string)})
	f.s.clock.(*fakeClock).wall = f.s.clock.Now().Add(-time.Hour)
	third := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "3", People: to, Body: "arrived after", ReplyTo: first["message_id"].(string)})
	other := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "4", People: to, Body: "another thread"})

	// Nothing but the action marks it: not a GET, nor the shared mail's action.
	reader := readConsolePrincipal(t, f.s, f.reader)
	accountRead(t, f.s, reader, "ui_thread", Request{Key: first["thread_id"].(string)})
	consoleCall(t, f.s, readConsolePrincipal(t, f.s, f.operator), "ui_read", Request{Key: first["thread_id"].(string), LastMessageID: third["message_id"].(string)})
	expectError(t, f.s, "ui_read_to_you", Request{Key: first["thread_id"].(string), MessageIDs: []string{third["message_id"].(string)}}, "forbidden")
	if n, _ := toYou(t, f.s, f.reader); n != 4 {
		t.Fatalf("%d unread before marking", n)
	}

	before := map[string]int64{}
	for _, account := range []ConsoleAccount{f.reader, f.writer, f.operator} {
		before[account.ID] = consoleRevision(t, f.s, account)
	}
	changes := f.s.Changes()
	// The third was not shown. The other thread's was, elsewhere, and this names only its own.
	if n := f.read(t, f.reader, second, f.repoA, first, first, other); n != int64(2) {
		t.Fatalf("marked %v", n)
	}
	for message, want := range map[string]string{"first": "Robert+,Wanda", "second": "Robert+,Wanda", "third": "Robert,Wanda", "other": "Robert,Wanda"} {
		sent := map[string]map[string]any{"first": first, "second": second, "third": third, "other": other}[message]
		if got := personDeliveries(t, f.s, sent["message_id"]); got != want {
			t.Errorf("%s: %s, want %s", message, got, want)
		}
	}
	// The reader's other tabs refresh, and nobody else's.
	select {
	case <-changes:
	default:
		t.Fatal("marking read woke no console")
	}
	for _, account := range []ConsoleAccount{f.reader, f.writer, f.operator} {
		if moved := consoleRevision(t, f.s, account) != before[account.ID]; moved != (account.ID == f.reader.ID) {
			t.Errorf("%s's revision moved: %t", account.Username, moved)
		}
	}
	// A second tab that marks the same again changes nothing, and keeps the first time.
	var at, again int64
	stamp := func(out *int64) {
		if err := f.s.db.QueryRow("SELECT read_ms FROM PersonDelivery WHERE message_id=? AND account_id=?", first["message_id"], f.reader.ID).Scan(out); err != nil {
			t.Fatal(err)
		}
	}
	stamp(&at)
	f.s.clock.(*fakeClock).advance(time.Minute)
	if n := f.read(t, f.reader, second, "", first); n != int64(0) {
		t.Fatal("a second tab marked it again")
	}
	if stamp(&again); at != again {
		t.Fatal("a second tab moved the time it was read")
	}
	// The reader sees its own mark, and the author is not told of it.
	thread := accountRead(t, f.s, reader, "ui_thread", Request{Key: first["thread_id"].(string)})
	marks := map[any]any{}
	for _, m := range thread["messages"].([]map[string]any) {
		marks[m["id"]] = m["to_you"].(map[string]any)["read_at"]
	}
	if marks[first["message_id"]] == nil || marks[second["message_id"]] == nil || marks[third["message_id"]] != nil {
		t.Fatalf("read marks: %v", marks)
	}
	row := accountRead(t, f.s, reader, "ui_threads", Request{Agent: "human"})["threads"].([]map[string]any)
	for _, th := range row {
		if th["id"] == first["thread_id"] && !reflect.DeepEqual(th["to_you"], map[string]any{"count": int64(3), "unread": int64(1)}) {
			t.Fatalf("thread summary: %v", th)
		}
	}
}

func TestMarkingReadChecksTheThreadRepositoryAndRightsEachTime(t *testing.T) {
	f := newPersonFixture(t)
	grantNamed(t, f.s, f.reader, f.repoB, "ro")
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	// One thread in two repositories: A writes to B's agent, and B answers it.
	inA := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "a", To: []string{f.agentB}, People: []string{f.reader.ID}, Body: "in A, shown in B"})
	inB := f.mail(t, f.writer, Request{RepositoryID: f.repoB, Key: "b", People: []string{f.reader.ID}, Body: "in B", ReplyTo: inA["message_id"].(string)})
	if inB["thread_id"] != inA["thread_id"] {
		t.Fatal("fixture: not one thread")
	}
	thread, ids := inA["thread_id"].(string), []string{inA["message_id"].(string), inB["message_id"].(string)}
	for _, r := range []Request{{Key: thread}, {Key: thread, MessageIDs: slices.Repeat(ids, 51)}} {
		consoleError(t, f.refuse(t, f.reader, "ui_read_to_you", r), "bad_request")
	}
	consoleError(t, f.refuse(t, f.reader, "ui_read_to_you", Request{Key: thread, MessageIDs: ids, RepositoryID: "rp_missing"}), "not_found")
	// What is not the reader's to mark there changes nothing, and looks like what is missing.
	for name, tc := range map[string]struct {
		account ConsoleAccount
		r       Request
	}{
		"missing message": {f.reader, Request{Key: thread, MessageIDs: []string{"ms_missing"}}},
		"another thread":  {f.reader, Request{Key: "ms_missing", MessageIDs: ids}},
		"another view":    {f.reader, Request{Key: thread, MessageIDs: ids[1:], RepositoryID: f.repoA}},
		"another person":  {f.writer, Request{Key: thread, MessageIDs: ids}},
		"unreadable":      {f.outside, Request{Key: thread, MessageIDs: ids[:1]}},
	} {
		principal := readConsolePrincipal(t, f.s, tc.account)
		before := databaseState(t, f.s)
		if out := consoleCall(t, f.s, principal, "ui_read_to_you", tc.r); !reflect.DeepEqual(out, map[string]any{"read": int64(0)}) || databaseState(t, f.s) != before {
			t.Errorf("%s: %v", name, out)
		}
	}
	// B's view shows A's message, and marks only B's own.
	if n := f.read(t, f.reader, inB, f.repoB, inA); n != int64(1) || personDeliveries(t, f.s, inA["message_id"]) != "Robert" {
		t.Fatalf("B's view marked %v", n)
	}
	// Rights lost since the console showed it: the hidden message stays unread.
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", f.reader.ID, f.repoA); err != nil {
		t.Fatal(err)
	}
	if n := f.read(t, f.reader, inA, "", inB); n != int64(0) || personDeliveries(t, f.s, inA["message_id"]) != "Robert" {
		t.Fatalf("marked %v that the reader can no longer read", n)
	}
	if n, newest := toYou(t, f.s, f.reader); n != 0 || newest != nil {
		t.Fatalf("hidden mail is counted: %d, %v", n, newest)
	}
	// Rights returned: unread as it was, and then read in A's own view.
	grantNamed(t, f.s, f.reader, f.repoA, "ro")
	if n, newest := toYou(t, f.s, f.reader); n != 1 || newest != inA["message_id"] {
		t.Fatalf("regained mail: %d, %v", n, newest)
	}
	if n := f.read(t, f.reader, inA, f.repoA); n != int64(1) {
		t.Fatalf("A's view marked %v", n)
	}
	// An operator reads every repository, through its own name alone.
	if n := f.read(t, f.operator, inB, "", inA); n != int64(0) {
		t.Fatalf("an operator marked %v of someone else's", n)
	}
}

func TestAPersonReadsMailThroughARecipientRepositoryWithoutGainingAMark(t *testing.T) {
	f := newPersonFixture(t)
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	mixed := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "m", To: []string{f.agentB}, People: []string{f.reader.ID}, Body: "both"})
	// Xavier reads B alone. The message is shown there, and there is nothing of theirs to mark.
	if n := f.read(t, f.outside, mixed, f.repoB); n != int64(0) || personDeliveries(t, f.s, mixed["message_id"]) != "Robert" {
		t.Fatalf("marked %v", n)
	}
}

func TestPersonalMailIsCountedOncePerPersonAsItArrives(t *testing.T) {
	f := newPersonFixture(t)
	counter := func(account ConsoleAccount) int64 {
		t.Helper()
		var n int64
		if err := f.s.AdmitConsoleFrame(t.Context(), readConsolePrincipal(t, f.s, account), func(frame map[string]any) error {
			n = frame["mail_to_you"].(int64)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sent := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "1", To: []string{f.agentA}, People: []string{f.reader.ID, f.reader.ID}, Body: "one"})
	f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "1", To: []string{f.agentA}, People: []string{f.reader.ID, f.reader.ID}, Body: "one"})
	call(t, f.s, "messages", sendTo(f.asA, "shared", "to the shared address", "human"))
	f.read(t, f.reader, sent, "")
	if counter(f.reader) != 1 || counter(f.writer) != 0 || counter(f.operator) != 0 {
		t.Fatal("the personal counter is not one for the person named")
	}
	// Access lost and regained announces nothing again.
	updated, err := f.s.ReplaceConsoleAccess(t.Context(), f.reader.ID, f.reader.EditRevision, "member", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated, err = f.s.ReplaceConsoleAccess(t.Context(), f.reader.ID, updated.EditRevision, "member", false, []ConsoleGrant{{f.repoA, "ro"}}); err != nil {
		t.Fatal(err)
	}
	if counter(updated) != 1 {
		t.Fatal("regained access announced old mail")
	}
	if thread := accountRead(t, f.s, readConsolePrincipal(t, f.s, updated), "ui_thread", Request{Key: sent["thread_id"].(string)}); thread["messages"].([]map[string]any)[0]["to_you"].(map[string]any)["read_at"] == nil {
		t.Fatal("regained mail lost its read mark")
	}
}

func TestPersonalMailStorageFailuresSurface(t *testing.T) {
	s, _, file := testStore(t)
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	olga := createTestConsoleAccount(t, s, "Olga", "operator")
	sent := mustNamedSend(t, s, olga, Request{RepositoryID: repo, Key: "k", People: []string{olga.ID}, Body: "needle"})
	id := sent["message_id"].(string)
	fault := installFaultDriver(t, s, file)
	before := databaseState(t, s)
	// Marking read comes last: it leaves the others no unread mail to look for.
	for _, tc := range []struct {
		name string
		op   func(*transaction) (map[string]any, error)
	}{
		{"threads", func(tx *transaction) (map[string]any, error) { return tx.threads(Request{}) }},
		{"to you", func(tx *transaction) (map[string]any, error) { return tx.threads(Request{ToYou: true}) }},
		{"thread", func(tx *transaction) (map[string]any, error) { return tx.thread(Request{Key: id}) }},
		{"search", func(tx *transaction) (map[string]any, error) { return tx.consoleMessageSearch(Request{Q: "needle"}) }},
		{"receipts", func(tx *transaction) (map[string]any, error) { return tx.consoleReceipts(Request{Key: id}) }},
		{"overview", func(tx *transaction) (map[string]any, error) { return tx.overview() }},
		{"read", func(tx *transaction) (map[string]any, error) {
			return tx.readToYou(Request{Key: id, MessageIDs: []string{id}})
		}},
	} {
		name, op := tc.name, tc.op
		t.Run(name, func(t *testing.T) {
			invoke := func() error {
				return s.transact(t.Context(), "test_write", func(tx *transaction) error {
					tx.console = &olga
					_, err := op(tx)
					return err
				})
			}
			everyStorageFault(t, fault, invoke, func() {
				if databaseState(t, s) != before {
					t.Fatal("a failure changed the store")
				}
			})
			if name == "read" {
				if err := invoke(); err != nil || errors.Is(err, errStorageFault) || personDeliveries(t, s, id) != "Olga+" {
					t.Fatal("the retry did not mark it read", err)
				}
				before = databaseState(t, s)
			}
		})
	}
}

func TestTheOverviewFailsWhenItCannotFindTheNewestPersonalMail(t *testing.T) {
	s, _, file := testStore(t)
	_, out := session(t, s, 1)
	olga := createTestConsoleAccount(t, s, "Olga", "operator")
	mustNamedSend(t, s, olga, Request{RepositoryID: out["repository_id"].(string), Key: "k", People: []string{olga.ID}, Body: "unread"})
	fault := installFaultDriver(t, s, file)
	overview := func() error {
		return s.transact(t.Context(), "test_write", func(tx *transaction) error {
			tx.console = &olga
			_, err := tx.overview()
			return err
		})
	}
	if err := overview(); err != nil {
		t.Fatal(err)
	}
	// The unread count succeeds, and the very next query is the one that fails.
	step := slices.Index(fault.trace, newestToYouSQL)
	if step < 1 || !slices.Contains(fault.trace[:step], unreadToYouSQL) {
		t.Fatal("the overview does not count and then find the newest", step)
	}
	fault.at, fault.count = step+1, 0
	if err := overview(); !errors.Is(err, errStorageFault) {
		t.Fatal("the overview hid the failure:", err)
	}
}
