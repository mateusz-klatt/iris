package store

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// threadRows walks a list of threads to its end, page by page.
func threadRows(t *testing.T, s *Store, account ConsoleAccount, r Request) []map[string]any {
	t.Helper()
	principal := readConsolePrincipal(t, s, account)
	rows := []map[string]any{}
	for {
		page := accountRead(t, s, principal, "ui_threads", r)
		rows = append(rows, page["threads"].([]map[string]any)...)
		next, more := page["next"].(string)
		if !more {
			return rows
		}
		r.Before = next
	}
}

func TestAThreadsRowSaysWhereItBeganAndWhoWroteLast(t *testing.T) {
	f := newPersonFixture(t)
	clock := f.s.clock.(*fakeClock)
	if _, err := f.s.db.Exec("UPDATE Agent SET label='Reviewer' WHERE id=?", f.agentB); err != nil {
		t.Fatal(err)
	}
	var nameA, nameB string
	if err := f.s.db.QueryRow("SELECT (SELECT name FROM Agent WHERE id=?),(SELECT name FROM Agent WHERE id=?)", f.agentA, f.agentB).Scan(&nameA, &nameB); err != nil {
		t.Fatal(err)
	}
	thread := call(t, f.s, "messages", sendTo(f.asA, "ask", "Which one?", nameB))["thread_id"].(string)
	clock.advance(time.Second)
	reply := sendTo(f.asB, "answer", "This one.", nameA)
	reply.ReplyTo = thread
	call(t, f.s, "messages", reply)

	check := func(account ConsoleAccount, repo any, last map[string]any) {
		t.Helper()
		rows := threadRows(t, f.s, account, Request{})
		if len(rows) != 1 || !reflect.DeepEqual(rows[0]["repository_id"], repo) || !reflect.DeepEqual(rows[0]["last_message"], last) {
			t.Errorf("%s sees %v, want the repository %v and %v", account.Username, rows, repo, last)
		}
	}
	labelled := map[string]any{"sender": nameB, "label": "Reviewer"}
	check(f.operator, f.repoA, labelled)
	// The label belongs to an agent in B, and the thread to A. Each is shown to whoever may read there.
	check(f.reader, f.repoA, map[string]any{"sender": nameB})
	check(f.outside, nil, labelled)

	clock.advance(time.Second)
	f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "person", To: []string{f.agentA}, Body: "Agreed.", ReplyTo: thread})
	wanda := map[string]any{"sender": "human", "sender_account_id": f.writer.ID, "sender_username": "Wanda", "sender_display_name": "Display Wanda", "sender_correspondence_locale": "en"}
	check(f.operator, f.repoA, wanda)
	check(f.outside, nil, labelled) // it can't read what stays in A

	// The author goes with the time in the row, also after the clock stepped back.
	clock.wall = clock.wall.Add(-1500 * time.Millisecond)
	reply.Key, reply.Body = "late", "One more thing."
	call(t, f.s, "messages", reply)
	check(f.operator, f.repoA, wanda)
}

func TestConnectorAnswersDoNotGrowWithTheConsole(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	mustNamedSend(t, f.s, f.account, Request{RepositoryID: f.repo, Key: "k", People: []string{f.account.ID}, Body: "needle"})
	page, err := f.s.CallAuthorized(t.Context(), p, "ui_threads", Request{})
	if err != nil || len(page["threads"].([]map[string]any)) != 1 {
		t.Fatal(page, err)
	}
	expectNone(t, page["threads"].([]map[string]any)[0], "repository_id", "last_message")
	overview, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})
	if err != nil {
		t.Fatal(err)
	}
	expectNone(t, overview, "open_votes")
}

// The filter keeps exactly the threads whose rows show something unread, in the order of the whole
// list, however many read ones lie between them.
func TestTheUnreadFilterKeepsWhatTheRowsShowAsUnread(t *testing.T) {
	f := newPersonFixture(t)
	f.writer = f.access(t, f.writer, "member", ConsoleGrant{f.repoA, "rw"}, ConsoleGrant{f.repoB, "rw"})
	f.reader = f.access(t, f.reader, "member", ConsoleGrant{f.repoA, "ro"}, ConsoleGrant{f.repoB, "ro"})
	clock := f.s.clock.(*fakeClock)
	ids := map[string]string{}
	agent := func(key string, from Request, to ...string) {
		clock.advance(time.Second)
		ids[key] = call(t, f.s, "messages", sendTo(from, key, "needle", to...))["thread_id"].(string)
	}
	person := func(key, repo string, people ...string) {
		clock.advance(time.Second)
		ids[key] = f.mail(t, f.writer, Request{RepositoryID: repo, Key: key, People: people, Body: "needle"})["thread_id"].(string)
	}
	human := func(thread string) {
		consoleCall(t, f.s, readConsolePrincipal(t, f.s, f.operator), "ui_read", Request{Key: thread, LastMessageID: thread})
	}
	agent("in A", f.asA, "human")
	agent("in B", f.asB, "human")
	agent("A to B's person", f.asA, "human:"+f.repoB)
	agent("read in A", f.asA, "human")
	agent("between agents", f.asA, f.agentB)
	person("to both", f.repoB, f.reader.ID, f.operator.ID)
	person("to the reader", f.repoA, f.reader.ID)
	person("read by the reader", f.repoA, f.reader.ID)
	human(ids["read in A"])
	readByReader := map[string]any{"thread_id": ids["read by the reader"], "message_id": ids["read by the reader"]}
	f.read(t, f.reader, readByReader, "")
	if err := f.s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}

	named := func(rows []map[string]any) []string {
		names := []string{}
		for _, row := range rows {
			for name, id := range ids {
				if id == row["id"] {
					names = append(names, name)
				}
			}
		}
		return names
	}
	agree := func() {
		t.Helper()
		requests := map[string]Request{
			"all": {}, "A": {RepositoryID: f.repoA}, "B": {RepositoryID: f.repoB}, "the person's": {Agent: "human"}, "search": {Q: "needle"},
			"to you": {ToYou: true}, "to you in B": {ToYou: true, RepositoryID: f.repoB}, "ranked": {Q: "needle", Sort: "relevance"}, "ranked to you": {Q: "needle", Sort: "relevance", ToYou: true},
		}
		for _, account := range []ConsoleAccount{f.operator, f.writer, f.reader, f.outside} {
			for view, r := range requests {
				if account.ID == f.outside.ID && r.RepositoryID == f.repoA {
					continue // it can't choose a repository that it can't read
				}
				want := []map[string]any{}
				for _, row := range threadRows(t, f.s, account, r) {
					toYou, _ := row["to_you"].(map[string]any)
					if toYou != nil && toYou["unread"] != int64(0) || !r.ToYou && row["unread"] != int64(0) {
						want = append(want, row)
					}
				}
				r.Unread, r.Limit = true, 1
				if got := threadRows(t, f.s, account, r); !reflect.DeepEqual(got, want) {
					t.Errorf("%s, %s: %q, want %q", account.Username, view, named(got), named(want))
				}
			}
		}
	}
	list := func(account ConsoleAccount, r Request, want ...string) {
		t.Helper()
		r.Unread = true
		if got := named(threadRows(t, f.s, account, r)); !slices.Equal(got, want) {
			t.Errorf("%s has unread %q, want %q", account.Username, got, want)
		}
	}
	agree()
	list(f.operator, Request{}, "to both", "A to B's person", "in B", "in A")
	list(f.operator, Request{RepositoryID: f.repoA}, "in A")
	list(f.reader, Request{ToYou: true}, "to the reader", "to both")
	list(f.outside, Request{}, "A to B's person", "in B")

	// A page can end at a thread that is read before the next page is asked for.
	operator := readConsolePrincipal(t, f.s, f.operator)
	first := accountRead(t, f.s, operator, "ui_threads", Request{Unread: true, Limit: 2})
	human(ids["A to B's person"])
	rest := accountRead(t, f.s, operator, "ui_threads", Request{Unread: true, Before: first["next"].(string)})
	if first["next"] != ids["A to B's person"] || !slices.Equal(named(rest["threads"].([]map[string]any)), []string{"in B", "in A"}) {
		t.Errorf("after %v: %v", first, rest)
	}
	f.read(t, f.reader, map[string]any{"thread_id": ids["to both"], "message_id": ids["to both"]}, "")
	agree()
	list(f.operator, Request{}, "to both", "in B", "in A")
	list(f.reader, Request{ToYou: true}, "to the reader")

	// A ranked page continues only the list that it came from.
	ranked := accountRead(t, f.s, operator, "ui_threads", Request{Q: "needle", Sort: "relevance", Limit: 1})
	_, err := f.s.CallConsole(t.Context(), operator, "ui_threads", Request{Q: "needle", Sort: "relevance", Limit: 1, Unread: true, Before: ranked["next"].(string)})
	consoleError(t, err, "bad_request")
	expectError(t, f.s, "ui_threads", Request{Unread: true}, "forbidden")
}

// Both thread views find unread deliveries by their indexes. Members then
// look up message IDs in the repository scope they may read.
func TestTheUnreadFilterStartsAtTheUnreadDeliveries(t *testing.T) {
	tr := &sqlTracer{}
	s, err := openDatabase(t.TempDir()+"/plans.db", newSyncFakeClock(time.Unix(1800000000, 0)), registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	in, out := session(t, s, 1)
	olga, reader := createTestConsoleAccount(t, s, "Olga", "operator"), createTestConsoleAccount(t, s, "Robert", "member")
	grantNamed(t, s, reader, out["repository_id"].(string), "ro")
	call(t, s, "messages", sendTo(in, "unread", "needle", "human"))
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, account := range map[string]ConsoleAccount{"operator": olga, "member": reader} {
		for list, r := range map[string]Request{"newest": {}, "search": {Q: "needle"}, "ranked": {Q: "needle", Sort: "relevance"}} {
			r.Unread = true
			principal := readConsolePrincipal(t, s, account)
			tr.reset(true)
			page := accountRead(t, s, principal, "ui_threads", r)
			statements := tr.snapshot()
			tr.reset(false)
			at := slices.IndexFunc(statements, func(st sqlStatementRecord) bool { return strings.Contains(st.SQL, "d.acked=0") })
			if at < 0 || len(page["threads"].([]map[string]any)) != 1 {
				t.Fatalf("%s, %s: %v", name, list, page)
			}
			plan := strings.Join(consoleExplainLines(t, s.db, statements[at].SQL, statements[at].Args), "\n") + "\n"
			indexSeeks := strings.ReplaceAll(plan, " USING COVERING INDEX ", " USING INDEX ")
			wanted := []string{
				"SEARCH pd USING INDEX person_delivery_account (account_id=? AND read_ms=?)",
				"SEARCH d USING INDEX delivery_unacked_recipient (recipient_agent_id=?)",
			}
			if name == "member" {
				wanted = append(wanted, "SEARCH m USING INDEX sqlite_autoindex_Message_1 (id=?)", "SEARCH msg_scope USING INDEX message_scope_")
			} else {
				wanted = append(wanted, "SEARCH m USING INDEX message_thread (thread_id=?)")
			}
			for _, want := range wanted {
				if !strings.Contains(indexSeeks, want) {
					t.Errorf("%s, %s: no %q in\n%s", name, list, want, plan)
				}
			}
			for _, table := range []string{"m", "mu", "pd", "d"} {
				if strings.Contains(plan, "SCAN "+table+"\n") || strings.Contains(plan, "SCAN "+table+" ") {
					t.Errorf("%s, %s reads all of %s:\n%s", name, list, table, plan)
				}
			}
		}
	}
}
