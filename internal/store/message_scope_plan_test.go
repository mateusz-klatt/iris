package store

import (
	"strings"
	"testing"
	"time"
)

func TestMemberThreadAndRecentMailReadPlansUseAuthorizedScope(t *testing.T) {
	tr := &sqlTracer{}
	clock := newSyncFakeClock(time.Unix(1800000000, 0))
	s, err := openDatabase(t.TempDir()+"/message-scope-plan.db", clock, registerTraceDriver(tr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	a, aOut := thirdReadRepository(t, s, "scope-plan-origin")
	_, bOut := thirdReadRepository(t, s, "scope-plan-recipient")
	member := createTestConsoleAccount(t, s, "Scope plan reader", "member")
	giveReadGrant(t, s, member, aOut["repository_id"].(string), "ro")
	giveReadGrant(t, s, member, bOut["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, member)

	send := func(key string) string {
		t.Helper()
		out := call(t, s, "messages", sendTo(a, key, "Sample message", agentName(bOut)))
		return out["thread_id"].(string)
	}
	first := send("scope-plan-first")
	clock.advance(time.Second)
	second := send("scope-plan-second")

	trace := func(op string, request Request) (map[string]any, []sqlStatementRecord) {
		t.Helper()
		tr.reset(true)
		result := accountRead(t, s, principal, op, request)
		statements := tr.snapshot()
		tr.reset(false)
		return result, statements
	}
	mainQuery := func(st sqlStatementRecord) bool {
		return st.Label == "threads_main_query"
	}

	page, statements := trace("ui_threads", Request{Limit: 1})
	cursor, ok := page["next"].(string)
	if !ok || cursor != second {
		t.Fatalf("first page has cursor %v, want %s", page["next"], second)
	}
	assertMemberScopePlan(t, s, statements, mainQuery, false, "m")

	page, statements = trace("ui_threads", Request{Limit: 1, Before: cursor})
	threads := page["threads"].([]map[string]any)
	if len(threads) != 1 || threads[0]["id"] != first {
		t.Fatalf("continued page = %v, want thread %s", threads, first)
	}
	assertMemberScopePlan(t, s, statements, func(st sqlStatementRecord) bool {
		return mainQuery(st) && strings.Contains(st.SQL, " HAVING ")
	}, true, "m", "mc")

	_, statements = trace("ui_thread", Request{Key: first})
	assertMemberScopePlan(t, s, statements, func(st sqlStatementRecord) bool {
		return strings.Contains(st.SQL, "m.subject,m.body,m.created_ms")
	}, true, "m")

	_, statements = trace("ui_threads", Request{Agent: agentName(bOut)})
	assertMemberScopePlan(t, s, statements, func(st sqlStatementRecord) bool {
		return mainQuery(st) && strings.Contains(st.SQL, "m.thread_id IN (SELECT mm.thread_id")
	}, false, "m", "mm")

	_, statements = trace("ui_overview", Request{})
	assertMemberScopePlan(t, s, statements, func(st sqlStatementRecord) bool {
		return strings.Contains(st.SQL, "SELECT picked.id FROM ") &&
			strings.Contains(st.SQL, "ORDER BY picked.rowid DESC LIMIT")
	}, false, "picked")
}

func assertMemberScopePlan(t *testing.T, s *Store, statements []sqlStatementRecord, match func(sqlStatementRecord) bool, thread bool, aliases ...string) {
	t.Helper()
	var matched int
	for _, st := range statements {
		if !match(st) {
			continue
		}
		matched++
		lines := consoleExplainLines(t, s.db, st.SQL, st.Args)
		plan := strings.Join(lines, "\n")
		var grantSeek, scopeSeek bool
		for _, line := range lines {
			if strings.HasPrefix(line, "SEARCH grants ") && strings.Contains(line, "(account_id=") {
				grantSeek = true
			}
			if !strings.HasPrefix(line, "SEARCH msg_scope ") || !strings.Contains(line, "(repository_id=") {
				continue
			}
			threadIndex := strings.Contains(line, "message_scope_thread")
			if threadIndex && (!thread || strings.Contains(line, "thread_id=?")) ||
				!thread && strings.Contains(line, "message_scope_time") {
				scopeSeek = true
			}
		}
		if !grantSeek {
			t.Errorf("query did not seek the member's grants:\n%s\n%s", st.SQL, plan)
		}
		if !scopeSeek {
			t.Errorf("query did not seek authorized scope, threaded=%t:\n%s\n%s", thread, st.SQL, plan)
		}
		for _, alias := range aliases {
			var sought bool
			for _, line := range lines {
				fields := strings.Fields(line)
				if len(fields) < 2 || fields[1] != alias {
					continue
				}
				if fields[0] == "SCAN" {
					t.Errorf("query scanned Message as %s:\n%s\n%s", alias, st.SQL, plan)
				}
				if fields[0] == "SEARCH" && strings.Contains(line, "(id=?)") {
					sought = true
				}
			}
			if !sought {
				t.Errorf("query did not seek Message as %s by ID:\n%s\n%s", alias, st.SQL, plan)
			}
		}
	}
	if matched != 1 {
		t.Fatalf("matched %d statements, want 1", matched)
	}
}
