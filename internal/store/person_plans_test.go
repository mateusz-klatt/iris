package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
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
	principal := readConsolePrincipal(t, s, reader)
	for name, tc := range map[string]struct {
		operation string
		request   Request
		fragment  string // the statement under test
		want      string // how it reaches the deliveries
	}{
		"list":         {"ui_threads", Request{ToYou: true}, "GROUP BY m.thread_id ORDER BY", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=?)"},
		"search":       {"ui_threads", Request{ToYou: true, Q: "needle"}, "GROUP BY m.thread_id ORDER BY", "SEARCH pd USING COVERING INDEX person_delivery_account (account_id=?)"},
		"each message": {"ui_threads", Request{ToYou: true}, "CROSS JOIN PersonDelivery", "SEARCH pd USING INDEX sqlite_autoindex_PersonDelivery_1 (message_id=? AND account_id=?)"},
		"counts":       {"ui_threads", Request{}, "SUM(pd.read_ms IS NULL)", "SEARCH pd USING"},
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
				// A thread's newest come in the order the index already holds.
				if name == "each message" && (st.Rows != 3 || strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, "SEARCH m USING INDEX message_thread (thread_id=?)")) {
					t.Errorf("%d rows, plan:\n%s", st.Rows, plan)
				}
			}
			if !found {
				t.Fatalf("no statement has %q", tc.fragment)
			}
		})
	}
}
