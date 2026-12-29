package store

import (
	"slices"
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
	b, bOut := thirdReadRepository(t, s, "scope-plan-recipient")
	member := createTestConsoleAccount(t, s, "Scope plan reader", "member")
	giveReadGrant(t, s, member, aOut["repository_id"].(string), "ro")
	giveReadGrant(t, s, member, bOut["repository_id"].(string), "ro")
	principal := readConsolePrincipal(t, s, member)

	send := func(key string) string {
		t.Helper()
		out := call(t, s, "messages", sendTo(a, key, "Sample message", agentName(bOut), "human"))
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
	const mainQuery = "SELECT m.thread_id,COUNT(*),MAX(m.created_ms)"
	listMessages := scopePlanMessage{alias: "m"}
	threadMessages := scopePlanMessage{alias: "m", byThread: true}
	cursorMessages := scopePlanMessage{alias: "mc", byThread: true}

	page, statements := trace("ui_threads", Request{Limit: 1})
	cursor, ok := page["next"].(string)
	if !ok || cursor != second {
		t.Fatalf("first page has cursor %v, want %s", page["next"], second)
	}
	assertMemberScopePlan(t, s, statements, mainQuery, listMessages)
	for _, fragment := range []string{
		"SELECT m.thread_id,COUNT(*) FROM ",
		"SELECT m.subject,",
		"SELECT DISTINCT " + mailAgentLabel,
		"SELECT DISTINCT m.sender_account_id",
		"ORDER BY m.created_ms DESC,m.rowid DESC LIMIT 1",
	} {
		assertMemberScopePlan(t, s, statements, fragment, threadMessages)
	}

	page, statements = trace("ui_threads", Request{Limit: 1, Before: cursor})
	threads := page["threads"].([]map[string]any)
	if len(threads) != 1 || threads[0]["id"] != first {
		t.Fatalf("continued page = %v, want thread %s", threads, first)
	}
	assertMemberScopePlan(t, s, statements, "SELECT EXISTS(SELECT 1 FROM ", cursorMessages)
	assertMemberScopePlan(t, s, statements, mainQuery, listMessages, cursorMessages)

	_, statements = trace("ui_thread", Request{Key: first})
	assertMemberScopePlan(t, s, statements, "m.subject,m.body,m.created_ms", threadMessages)

	_, statements = trace("ui_threads", Request{Agent: agentName(bOut)})
	assertMemberScopePlan(t, s, statements, "m.thread_id IN (SELECT mm.thread_id", listMessages, scopePlanMessage{alias: "mm"})
	assertMemberScopePlan(t, s, statements, "SELECT m.thread_id,COUNT(*) FROM ", threadMessages)

	call(t, s, "end", b)
	sentAt := clock.Now().UTC().Format(time.RFC3339Nano)
	for _, compact := range []bool{false, true} {
		overview, statements := trace("ui_overview", Request{Compact: compact})
		agents := agentsByName(t, overview)
		sender, recipient := agents[agentName(aOut)], agents[agentName(bOut)]
		if len(agents) != 2 || sender["last_sent"] != sentAt || sender["unread"] != 0 ||
			recipient["last_sent"] != nil || recipient["unread"] != 2 || overview["human_unread"] != 2 {
			t.Fatalf("overview compact=%t: wrong sender, recipient or human unread counts: %v, %v, %v",
				compact, sender, recipient, overview["human_unread"])
		}
		recent := overview["recent_mail"].([]map[string]any)
		if len(recent) != 2 || recent[0]["thread_id"] != second || recent[1]["thread_id"] != first {
			t.Fatalf("recent mail through overlapping grants = %v, want threads %s and %s", recent, second, first)
		}
		assertMemberRecentScopePlan(t, s, statements, member.ID)
		assertMemberOverviewScopePlan(t, s, statements, compact)
	}
}

type scopePlanMessage struct {
	alias    string
	byThread bool
}

func assertMemberScopePlan(t *testing.T, s *Store, statements []sqlStatementRecord, fragment string, messages ...scopePlanMessage) {
	t.Helper()
	st := memberScopeStatement(t, statements, fragment)
	lines := consoleExplainLines(t, s.db, st.SQL, st.Args)
	grants := memberPlanSeeks(t, st, lines, "grants", "(account_id=?")
	scopes := memberPlanSeeks(t, st, lines, "msg_scope", "(repository_id=?")
	threadScopes := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "SEARCH msg_scope ") && strings.Contains(line, "thread_id=?") {
			threadScopes++
			if !strings.Contains(line, "message_scope_thread ") {
				t.Errorf("thread scope did not use message_scope_thread: %s\n%s", line, st.SQL)
			}
		}
	}
	var lookups, threadLookups int
	for _, message := range messages {
		seeks := memberPlanSeeks(t, st, lines, message.alias, "(id=?)")
		lookups += seeks
		if message.byThread {
			threadLookups += seeks
		}
	}
	// Some statements use the same source in several branches. Each Message
	// lookup needs its own grant and scope seeks, including each cursor branch.
	if grants != lookups || scopes != lookups || threadScopes != threadLookups {
		t.Errorf("wanted one grant and repo seek per Message lookup (%d), with %d thread seeks. Got %d grant, %d repo, %d thread:\n%s\n%s",
			lookups, threadLookups, grants, scopes, threadScopes, st.SQL, strings.Join(lines, "\n"))
	}
}

func assertMemberRecentScopePlan(t *testing.T, s *Store, statements []sqlStatementRecord, accountID string) {
	t.Helper()
	st := memberScopeStatement(t, statements, "SELECT m.id,m.thread_id,chosen.seq")
	query := strings.Join(strings.Fields(st.SQL), " ")
	_, repoWindow, hasWindow := strings.Cut(query, "CROSS JOIN json_each((")
	repoWindow, _, hasWindowEnd := strings.Cut(repoWindow, ")) repo_window")
	const repoLimit = "WHERE recent_scope.repository_id=grants.repository_id ORDER BY recent_scope.arrival_seq DESC LIMIT ?)"
	if !hasWindow || !hasWindowEnd || !strings.Contains(repoWindow, repoLimit) ||
		!strings.Contains(query, "FROM (SELECT DISTINCT json_extract(repo_window.value,") ||
		!strings.Contains(query, "ORDER BY seq DESC LIMIT ?) chosen") {
		t.Errorf("wanted a limited arrival window per grant, followed by deduplication and a global limit:\n%s", st.SQL)
	}
	limit := int64(recentVisibleMailLimit)
	want := []any{limit, accountID, limit}
	if len(st.Args) < len(want) || !slices.Equal(st.Args[len(st.Args)-len(want):], want) {
		t.Errorf("wanted recent window bindings ending in %v, got %v", want, st.Args)
	}
	lines := consoleExplainLines(t, s.db, st.SQL, st.Args)
	memberPlanSeeks(t, st, lines, "grants", "(account_id=?")
	memberPlanSeeks(t, st, lines, "recent_scope", "message_scope_arrival ", "(repository_id=?")
	memberPlanSeeks(t, st, lines, "m", "(id=?)")
}

func assertMemberOverviewScopePlan(t *testing.T, s *Store, statements []sqlStatementRecord, compact bool) {
	t.Helper()
	roster := memberScopeStatement(t, statements, overviewAgentIdentitySQL)
	plan := consoleExplainLines(t, s.db, roster.SQL, roster.Args)
	memberPlanSeeks(t, roster, plan, "grants", "(account_id=?")
	memberPlanSeeks(t, roster, plan, "a", "(repository_id=?")
	memberPlanSeeks(t, roster, plan, "se", "execution_agent ", "(agent_id=?)")
	memberPlanSeeks(t, roster, plan, "m", "(sender_execution_id=?)")
	want := 1
	if compact {
		want++
	}
	if got := memberPlanSeeks(t, roster, plan, "d", "delivery_unacked_recipient ", "(recipient_agent_id=?)"); got != want {
		t.Errorf("overview compact=%t: got %d unread seeks, want %d:\n%s", compact, got, want, strings.Join(plan, "\n"))
	}

	human := memberScopeStatement(t, statements, overviewMemberHumanUnreadSQL)
	plan = consoleExplainLines(t, s.db, human.SQL, human.Args)
	memberPlanSeeks(t, human, plan, "grants", "(account_id=?")
	memberPlanSeeks(t, human, plan, "a", "(repository_id=?")
	memberPlanSeeks(t, human, plan, "d", "delivery_unacked_recipient ", "(recipient_agent_id=?)")
}

func memberScopeStatement(t *testing.T, statements []sqlStatementRecord, fragment string) sqlStatementRecord {
	t.Helper()
	var matched []sqlStatementRecord
	for _, st := range statements {
		if strings.Contains(st.SQL, fragment) {
			matched = append(matched, st)
		}
	}
	if len(matched) != 1 {
		t.Fatalf("matched %d statements containing %q, want 1", len(matched), fragment)
	}
	return matched[0]
}

func memberPlanSeeks(t *testing.T, st sqlStatementRecord, lines []string, alias string, required ...string) int {
	t.Helper()
	seeks := 0
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[1] != alias {
			continue
		}
		if fields[0] == "SCAN" {
			t.Errorf("unexpected scan of %s:\n%s\n%s", alias, st.SQL, strings.Join(lines, "\n"))
		}
		if fields[0] != "SEARCH" {
			continue
		}
		for _, marker := range required {
			if !strings.Contains(line, marker) {
				t.Errorf("seek of %s missing %q in %s:\n%s", alias, marker, line, st.SQL)
			}
		}
		seeks++
	}
	if seeks == 0 {
		t.Errorf("no seek of %s:\n%s\n%s", alias, st.SQL, strings.Join(lines, "\n"))
	}
	return seeks
}
