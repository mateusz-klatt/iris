package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// A reader with little mail among much of other people's looks at little more than its own.
func TestMailToYouIsFoundWithoutReadingOtherPeoplesMail(t *testing.T) {
	clock := newSyncFakeClock(time.Unix(1800000000, 0))
	tr := &sqlTracer{}
	s, err := openDatabase(t.TempDir()+"/plans.db", clock, registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, out := session(t, s, 1)
	repo := out["repository_id"].(string)
	olga, reader := createTestConsoleAccount(t, s, "Olga", "operator"), createTestConsoleAccount(t, s, "Robert", "member")
	grantNamed(t, s, reader, repo, "ro")
	var parent string
	for i := range 3 {
		sent := mustNamedSend(t, s, olga, Request{RepositoryID: repo, Key: fmt.Sprint(i), People: []string{olga.ID, reader.ID}, Body: "needle", ReplyTo: parent})
		parent = sent["message_id"].(string)
	}
	for i := range 40 {
		mustNamedSend(t, s, olga, Request{RepositoryID: repo, Key: fmt.Sprint("other", i), People: []string{olga.ID}, Body: "needle"})
	}
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	principal := readConsolePrincipal(t, s, reader)
	for name, tc := range map[string]struct {
		operation string
		request   Request
		fragment  string // the statement under test
		want      string // how it reaches the deliveries
	}{
		"list":         {"ui_threads", Request{ToYou: true}, "GROUP BY m.thread_id ORDER BY", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=?)"},
		"search":       {"ui_threads", Request{ToYou: true, Q: "needle"}, "GROUP BY m.thread_id ORDER BY", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=?)"},
		"each message": {"ui_threads", Request{ToYou: true}, "ORDER BY pd.rowid DESC", "SEARCH pd USING INDEX person_delivery_thread (account_id=? AND thread_id=?)"},
		"counts":       {"ui_threads", Request{}, "SUM(pd.read_ms IS NULL)", "SEARCH pd USING INDEX person_delivery_thread (account_id=? AND thread_id=?)"},
		"unread":       {"ui_overview", Request{}, "SELECT COUNT(*) FROM PersonDelivery", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=? AND read_ms=?)"},
		"newest":       {"ui_overview", Request{}, "pd.read_ms IS NULL ORDER BY m.rowid DESC", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=? AND read_ms=?)"},
	} {
		t.Run(name, func(t *testing.T) {
			tr.reset(true)
			accountRead(t, s, principal, tc.operation, tc.request)
			statements := tr.snapshot()
			tr.reset(false)
			found := false
			for _, st := range statements {
				if !strings.Contains(st.SQL, tc.fragment) {
					continue
				}
				found = true
				plan := strings.Join(consoleExplainLines(t, s.db, st.SQL, st.Args), "\n")
				if !strings.Contains(plan, tc.want) || strings.Contains(plan, "SCAN pd") || strings.Contains(plan, "SCAN m ") || strings.Contains(plan+"\n", "SCAN m\n") {
					t.Errorf("plan:\n%s", plan)
				}
				// The newest come in the order the index already holds.
				if name == "each message" && (st.Rows != 3 || strings.Contains(plan, "TEMP B-TREE")) {
					t.Errorf("%d rows, plan:\n%s", st.Rows, plan)
				}
			}
			if !found {
				t.Fatalf("no statement has %q", tc.fragment)
			}
		})
	}
}

// pagesRead is how many database pages one query looks at, cached or not. Unlike its rows, that
// counts what it read only to discard.
func pagesRead(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	pages := func() (n int) {
		if err := conn.Raw(func(driver any) error {
			for _, op := range []sqlite.DBStatusOp{sqlite.DBStatusCacheHit, sqlite.DBStatusCacheMiss} {
				count, _, err := driver.(*keepingConn).sqliteConn.(sqlite.DBStatus).Status(op, false)
				if err != nil {
					return err
				}
				n += count
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := pages()
	rows, err := conn.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for rows.Next() {
		found++
	}
	if err = rows.Close(); err != nil || found != 1 {
		t.Fatalf("%d rows: %v", found, err)
	}
	return pages() - before
}

func TestOneMessageToTheReaderInALongThreadIsFoundWithoutWalkingIt(t *testing.T) {
	f := newPersonFixture(t)
	first := f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID}, Body: "to the reader"})
	thread := first["thread_id"].(string)
	ids, _ := json.Marshal([]string{thread})
	work := func() map[string]int {
		return map[string]int{
			"messages": pagesRead(t, f.s.db, threadToYouMessagesSQL, f.reader.ID, thread, "", threadToYouMessages),
			"counts":   pagesRead(t, f.s.db, threadToYouSQL, f.reader.ID, string(ids), ""),
		}
	}
	short := work()
	if _, err := f.s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
 INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_account_id,sender_username,sender_display_name)
 SELECT 'ms_long'||i,m.sender_execution_id,m.subject,m.body,m.created_ms+i,m.repository_id,m.thread_id,m.sender_account_id,m.sender_username,m.sender_display_name
 FROM n,Message m WHERE m.id=?`, first["message_id"]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO PersonDelivery(message_id,account_id,thread_id) SELECT id,?,thread_id FROM Message WHERE id LIKE 'ms_long%'", f.operator.ID); err != nil {
		t.Fatal(err)
	}
	for name, pages := range work() {
		// Deeper indexes cost a few pages more; reading the messages would cost thousands.
		if pages > short[name]+50 {
			t.Errorf("%s: %d pages in the long thread, %d in the short one", name, pages, short[name])
		}
	}
}

// Marking read looks at a message only once it has the caller's own unread delivery of it, so
// naming a message it cannot read costs what naming a missing one does.
func TestMarkingReadLooksForTheReadersOwnDeliveryFirst(t *testing.T) {
	s, _, _ := testStore(t)
	plan := consoleExplainLines(t, s.db, readToYouSQL, []any{1, "ca_reader", `["ms_one"]`, "ms_thread", ""})
	// The message is looked up in a subquery that runs for each delivery found.
	var outer, inner int
	for i, line := range plan {
		// Both keys: a seek for each message named, not a walk through all the caller's own.
		if strings.HasSuffix(line, "SEARCH pd USING INDEX sqlite_autoindex_PersonDelivery_1 (message_id=? AND account_id=?)") {
			outer = i + 1
		}
		if strings.Contains(line, "CORRELATED SCALAR SUBQUERY") {
			inner = i + 1
		}
		if strings.Contains(line, "SEARCH m ") && inner == 0 {
			t.Errorf("the message is looked up first: %s", line)
		}
	}
	if outer == 0 || inner < outer {
		t.Errorf("plan:\n%s", strings.Join(plan, "\n"))
	}
}
