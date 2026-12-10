package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func traceConnectorReads(t *testing.T, f *connectorFixture) *sqlTracer {
	t.Helper()
	tracer := &sqlTracer{}
	reader, err := openSQLite(registerTraceDriver(tracer), readOnlyDSN(f.file), 4, "PRAGMA query_only=ON")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.readDB.Close(); err != nil {
		t.Fatal(err)
	}
	f.s.readDB = reader
	return tracer
}

func TestConnectorReadProjectionsBoundSQLRows(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, ConnectorScopeRead, 0)
	p := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)
	tracer := traceConnectorReads(t, f)

	from, _ := session(t, f.s, 2)
	var thread string
	for i := range 60 {
		_, to := session(t, f.s, 3+i)
		body := "short"
		if i < 20 {
			body = strings.Repeat("x", 16000)
		}
		if _, err := f.s.db.Exec("UPDATE ConsoleAccount SET display_name=? WHERE id=?", fmt.Sprint("Author snapshot ", i), f.account.ID); err != nil {
			t.Fatal(err)
		}
		msg, err := f.s.CallConsole(t.Context(), f.person, "ui_messages", Request{
			RepositoryID: f.repo, Key: fmt.Sprint(i), ReplyTo: thread, To: []string{to["agent"].(map[string]any)["id"].(string)}, Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		thread = msg["thread_id"].(string)
		f.clock.advance(time.Millisecond)
	}
	for i := 63; i <= 105; i++ {
		session(t, f.s, i)
	}
	for i := range 105 {
		path := fmt.Sprintf("claim-%03d", i)
		call(t, f.s, "claim", claimRequest(from, path, path, "exact"))
	}
	read := func(op string, req Request) (map[string]any, []sqlStatementRecord) {
		t.Helper()
		tracer.reset(true)
		out, err := f.s.CallAuthorized(t.Context(), p, op, req)
		if err != nil {
			t.Fatal(err)
		}
		return out, tracer.snapshot()
	}
	assertRows := func(records []sqlStatementRecord, fragment string, queries, rows int) {
		t.Helper()
		var count, loaded int
		for _, record := range records {
			if strings.Contains(record.SQL, fragment) {
				count++
				loaded += record.Rows
			}
		}
		if count != queries || loaded != rows {
			t.Errorf("%s fetched %d rows in %d queries, want %d rows in %d queries", fragment, loaded, count, rows, queries)
		}
	}
	t.Run("thread reads only the page", func(t *testing.T) {
		page, records := read("ui_thread", Request{Key: thread})
		assertRows(records, "m.subject,m.body", 1, 16)
		assertRows(records, "FROM DeliveryState", 16, 16)
		if page["message_count"] != 60 || page["next_offset"] != 16 {
			t.Error("thread page has incorrect continuation or count")
		}
		page, records = read("ui_thread", Request{Key: thread, ConnectorThreadOffset: 20})
		assertRows(records, "m.subject,m.body", 1, 40)
		assertRows(records, "FROM DeliveryState", 40, 40)
		if len(page["messages"].([]map[string]any)) != 40 || page["next_offset"] != nil {
			t.Error("thread page repeated messages or returned an extra continuation")
		}
	})
	t.Run("thread summaries bound participants and authors", func(t *testing.T) {
		out, records := read("ui_threads", Request{})
		assertRows(records, "SELECT DISTINCT CASE WHEN", 1, 33)
		assertRows(records, "SELECT DISTINCT m.sender_account_id", 1, 33)
		summary := out["threads"].([]map[string]any)[0]
		if summary["truncated"] != true || len(summary["participants"].([]string)) != 32 || len(summary["authors"].([]map[string]any)) != 32 {
			t.Error("summary did not flag omitted participants or authors")
		}
	})
	t.Run("whoami projects the live account and repositories only", func(t *testing.T) {
		out, records := read("ui_overview", Request{ConnectorIdentityOnly: true})
		assertRows(records, "FROM Repository r", 1, 1)
		for _, record := range records {
			for _, table := range []string{"Agent", "Execution", "Message", "Claim", "Delivery"} {
				if strings.Contains(record.SQL, "FROM "+table) || strings.Contains(record.SQL, "JOIN "+table) {
					t.Errorf("whoami queried %s", table)
				}
			}
		}
		account, _ := out["account"].(map[string]any)
		if account["id"] != f.account.ID || account["role"] != "member" ||
			account["display_name"] != "Author snapshot 59" || out["agents"] != nil {
			t.Error("whoami did not return just the live identity and grants")
		}
	})
	t.Run("fleet caps agents and claims in SQL", func(t *testing.T) {
		out, records := read("ui_overview", Request{})
		assertRows(records, "AS MATERIALIZED (SELECT a.id", 1, 101)
		assertRows(records, "SELECT c.fence,c.execution_id", 1, 101)
		if out["truncated"] != true || len(out["agents"].([]map[string]any)) != 100 || len(out["claims"].([]map[string]any)) != 100 {
			t.Error("fleet did not flag omitted agents or claims")
		}
	})
}

func TestConnectorFleetUnreadQueryUsesOnlyVisibilityArguments(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	from, _ := session(t, f.s, 2)
	call(t, f.s, "messages", sendTo(from, "unread", "visible", "human"))
	tracer := traceConnectorReads(t, f)
	tracer.reset(true)
	out, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})
	if err != nil || out["human_unread"] != 1 {
		t.Fatal("fleet failed to count visible human mail", err)
	}
	records := tracer.snapshot()
	i := slices.IndexFunc(records, func(r sqlStatementRecord) bool { return strings.HasPrefix(r.SQL, overviewHumanUnreadSQL) })
	if i < 0 || !slices.Equal(records[i].Args, []any{f.account.ID}) {
		t.Fatal("human unread query received arguments beyond its visibility predicate")
	}
}

func TestConnectorFleetFlagsOmittedRecentMail(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	from, _ := session(t, f.s, 2)
	for i := range recentVisibleMailLimit + 1 {
		newest := call(t, f.s, "messages", sendTo(from, fmt.Sprint(i), "visible", "human"))
		if i < recentVisibleMailLimit-1 {
			continue
		}
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})
		if err != nil {
			t.Fatal(err)
		}
		truncated, _ := out["truncated"].(bool)
		recent := out["recent_mail"].([]map[string]any)
		if truncated != (i == recentVisibleMailLimit) || len(recent) != recentVisibleMailLimit || recent[0]["id"] != newest["message_id"] {
			t.Errorf("Fleet did not accurately mark the capped recent mail after %d messages", i+1)
		}
	}
}

func TestConnectorRepositoryTruncationRequiresAnOmittedRow(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	addRepository := func(n int) {
		_, out := outsideSession(t, f.s, fmt.Sprintf("outside-%03d", n), "o", "/tmp/outside")
		grantNamed(t, f.s, f.account, out["repository_id"].(string), "ro")
	}
	verify := func(wantTruncated bool) {
		t.Helper()
		for _, whoami := range []bool{true, false} {
			out, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{ConnectorIdentityOnly: whoami})
			if err != nil {
				t.Fatal(err)
			}
			truncated, _ := out["truncated"].(bool)
			if truncated != wantTruncated || len(out["repositories"].([]map[string]any)) != 100 {
				t.Errorf("whoami=%t: expected 100 repositories and truncated=%t", whoami, wantTruncated)
			}
		}
	}
	for i := range 99 {
		addRepository(i)
	}
	verify(false)
	addRepository(99)
	verify(true)
}
func TestConnectorProjectionsUseLiveOutsideRepositoryAccess(t *testing.T) {
	f := newConnectorFixture(t)
	_, out := outsideSession(t, f.s, "outside-host", "o", "/tmp/outside")
	repoID := out["repository_id"].(string)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	repositories := func(identityOnly bool) []map[string]any {
		t.Helper()
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{ConnectorIdentityOnly: identityOnly})
		if err != nil {
			t.Fatal(err)
		}
		return out["repositories"].([]map[string]any)
	}
	outside := func(row map[string]any) bool { return row["id"] == repoID }
	if slices.ContainsFunc(repositories(true), outside) {
		t.Fatal("whoami listed an unreadable outside repository")
	}
	grantNamed(t, f.s, f.account, repoID, "ro")
	who := repositories(true)
	i := slices.IndexFunc(who, outside)
	if i < 0 || who[i]["kind"] != "outside" || who[i]["access"] != "ro" {
		t.Fatal("whoami missed the new outside repository grant")
	}
	fleet := repositories(false)
	i = slices.IndexFunc(fleet, outside)
	if i < 0 || fleet[i]["kind"] != "outside" || fleet[i]["host"] != "outside-host" ||
		fleet[i]["console_access"] != "ro" || fleet[i]["claim_auto_scope"] != nil {
		t.Fatal("fleet did not project the outside repository correctly")
	}
}

func TestConnectorThreadHidesUnreadableAndUnknownThreads(t *testing.T) {
	f := newConnectorFixture(t)
	from, _ := thirdReadRepository(t, f.s, "hidden")
	hidden := call(t, f.s, "messages", sendTo(from, "hidden-thread", "private body", "human"))
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	for _, id := range []string{hidden["thread_id"].(string), "missing"} {
		result, err := f.s.CallAuthorized(t.Context(), p, "ui_thread", Request{Key: id})
		if result != nil {
			t.Fatal("inaccessible thread returned data")
		}
		consoleError(t, err, "not_found")
	}
}

func TestCanceledConnectorProjectionReturnsNoPartialData(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	tracer := traceConnectorReads(t, f)
	for _, tc := range []struct {
		op, query string
		req       Request
	}{
		{"ui_overview", "FROM Repository r WHERE", Request{ConnectorIdentityOnly: true}},
		{"ui_thread", "SELECT COUNT(*) FROM Message m WHERE m.thread_id=", Request{Key: "unknown"}},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		tracer.setQueryHook(func(q string) {
			if strings.Contains(q, tc.query) {
				cancel()
			}
		})
		result, err := f.s.CallAuthorized(ctx, p, tc.op, tc.req)
		cancel()
		if result != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("%s returned a partial result or lost cancellation: %v", tc.op, err)
		}
	}
}
