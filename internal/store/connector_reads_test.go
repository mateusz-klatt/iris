package store

import (
	"context"
	"database/sql"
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

// The console and the assistants share the read connections. The hub tells a check that found none
// from a token that is not valid and from a broken store by this error.
func TestConnectorTokenCheckWithoutAReadConnectionEndsWithTheDeadline(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, ConnectorScopeRead, 0)
	check := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		_, err := f.s.AuthenticateConnectorToken(ctx, tokens.AccessToken, connectorTestResource)
		return err
	}
	var held []*sql.Conn
	for range f.s.readDB.Stats().MaxOpenConnections {
		c, err := f.s.readDB.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	var domain *Error
	if err := check(20 * time.Millisecond); !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &domain) {
		t.Errorf("a check without a free read connection ended with %v", err)
	}
	for _, c := range held {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := check(5 * time.Second); err != nil {
		t.Errorf("the same token was refused when a connection was free again: %v", err)
	}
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
			if strings.Contains(record.SQL, "FROM Repository r") {
				plan := strings.Join(consoleExplainLines(t, f.s.db, record.SQL, record.Args), "; ")
				if !strings.Contains(plan, "SEARCH RepositoryAlias "+outsideAliasLookup) {
					t.Errorf("whoami reads every alias once for each repository: %s", plan)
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

func TestConnectorFleetListsLiveAgentsFirst(t *testing.T) {
	f := newConnectorFixture(t)
	agentID := func(out map[string]any) string { return out["agent"].(map[string]any)["id"].(string) }
	rename := func(id, name string) {
		t.Helper()
		if _, err := f.s.db.Exec("UPDATE Agent SET name=? WHERE id=?", name, id); err != nil {
			t.Fatal(err)
		}
	}
	n := 1
	register := func(name string) Request {
		t.Helper()
		n++
		r, out := session(t, f.s, n)
		rename(agentID(out), name)
		return r
	}
	rename(f.agent, "y-recovering")
	// Ended sessions, each seen a second after the one before. They sort first by name.
	for i := range 100 {
		f.clock.advance(time.Second)
		call(t, f.s, "end", register(fmt.Sprintf("a-ended-%03d", i)))
	}
	f.clock.advance(time.Second)
	register("b-lapsed") // its lease runs out below and no writer marks it lost
	f.clock.advance(14 * time.Minute)
	call(t, f.s, "end", register("c-ended-last"))
	register("x-live-tied")
	register("z-live-older")
	register("w-live-tied")
	if _, err := f.s.db.Exec(`UPDATE Execution SET last_seen_ms=last_seen_ms-1 WHERE agent_id=(SELECT id FROM Agent WHERE name='z-live-older')`); err != nil {
		t.Fatal(err)
	}
	// A retired agent is in no list or count.
	call(t, f.s, "end", register("r-retired"))
	if _, err := f.s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE name='r-retired'"); err != nil {
		t.Fatal(err)
	}
	// A live agent of a repository the account may not read.
	_, hidden := thirdReadRepository(t, f.s, "unreadable")
	rename(agentID(hidden), "v-hidden")
	f.clock.advance(2 * time.Minute)
	// A session from before a hub restart, within its recovery window.
	if _, err := f.s.db.Exec("UPDATE Execution SET state='active',recovery_deadline=?,boot_epoch=boot_epoch-1 WHERE agent_id=?", f.clock.Now().Add(time.Minute).UnixMilli(), f.agent); err != nil {
		t.Fatal(err)
	}
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	fleet := func() (map[string]any, []string) {
		t.Helper()
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, agent := range out["agents"].([]map[string]any) {
			names = append(names, agent["name"].(string))
		}
		return out, names
	}
	verify := func(count any, first ...string) {
		t.Helper()
		want := first
		for i := 99; len(want) < connectorFleetLimit; i-- {
			want = append(want, fmt.Sprintf("a-ended-%03d", i))
		}
		out, names := fleet()
		if !slices.Equal(names, want) {
			t.Errorf("fleet order\n got %v\nwant %v", names, want)
		}
		if out["truncated"] != true || out["agent_count"] != count {
			t.Errorf("fleet says truncated=%v agent_count=%v, want true and %v", out["truncated"], out["agent_count"], count)
		}
	}
	verify(106, "w-live-tied", "x-live-tied", "z-live-older", "y-recovering", "c-ended-last", "b-lapsed")

	// The hidden agent enters the list and the count only with a grant.
	grantNamed(t, f.s, f.account, hidden["repository_id"].(string), "ro")
	verify(107, "v-hidden", "w-live-tied", "x-live-tied", "z-live-older", "y-recovering", "c-ended-last", "b-lapsed")
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE repository_id=?", hidden["repository_id"]); err != nil {
		t.Fatal(err)
	}

	// Once the recovery window closes, that agent is the least recently seen of all: cut.
	f.clock.advance(time.Minute)
	verify(106, "w-live-tied", "x-live-tied", "z-live-older", "c-ended-last", "b-lapsed")

	console, err := f.s.CallConsole(t.Context(), f.person, "ui_overview", Request{})
	if err != nil {
		t.Fatal(err)
	}
	agents := console["agents"].([]map[string]any)
	if len(agents) != 106 || console["agent_count"] != nil || console["truncated"] != nil ||
		!slices.IsSortedFunc(agents, func(a, b map[string]any) int {
			return strings.Compare(a["name"].(string), b["name"].(string))
		}) {
		t.Error("the console's overview is no longer the whole roster by name")
	}

	// A count that cannot be read fails the call rather than leave the list unexplained.
	tracer := traceConnectorReads(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer.setQueryHook(func(q string) {
		if strings.HasPrefix(q, connectorAgentCountSQL) {
			cancel()
		}
	})
	if out, err := f.s.CallAuthorized(ctx, p, "ui_overview", Request{}); out != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("fleet answered without its agent count: %v", err)
	}
	tracer.setQueryHook(nil)

	// Exactly the limit is a whole list, with no flag or count.
	if _, err := f.s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE name IN ('a-ended-000','a-ended-001','a-ended-002','a-ended-003','a-ended-004','y-recovering')"); err != nil {
		t.Fatal(err)
	}
	if out, names := fleet(); len(names) != connectorFleetLimit || out["truncated"] != nil || out["agent_count"] != nil {
		t.Errorf("a whole list of %d agents has truncated=%v agent_count=%v", len(names), out["truncated"], out["agent_count"])
	}
}

func TestConnectorFleetOmitsLapsedClaimsBeforeTheLimit(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	now, tick, epoch := f.clock.Now().UnixMilli(), f.clock.Tick(), f.s.epoch
	const lease = "UPDATE Execution SET recovery_deadline=?,boot_epoch=?,deadline_tick_ms=? WHERE id=?"
	const expiry = "UPDATE Claim SET expires_ms=? WHERE execution_id=?"
	// Each holder is put one way on one side of a deadline. A deadline that is now has
	// lapsed, and one that is a millisecond away has not.
	holders := []struct {
		name, sql string
		args      []any
		claims    int
	}{
		{"lapsed-lease", lease, []any{nil, epoch, tick}, 30},
		{"lapsed-earlier-boot", lease, []any{nil, epoch - 1, tick + 60000}, 30},
		{"lapsed-recovery", lease, []any{now, epoch, tick + 60000}, 30},
		{"lapsed-claim", expiry, []any{now}, 30},
		{"live-lease", lease, []any{nil, epoch, tick + 1}, 1},
		{"live-recovery", lease, []any{now + 1, epoch - 1, tick}, 1},
		{"live-claim", expiry, []any{now + 1}, 1},
		{"live-no-expiry", lease, []any{nil, epoch, tick + 60000}, 1},
	}
	// Every claim is made first: a writer's own expiry would revoke the lapsed ones.
	var all []string
	ids := make([]string, len(holders))
	for i, h := range holders {
		r, _ := session(t, f.s, 2+i)
		ids[i] = r.ExecutionID
		for n := range h.claims {
			path := fmt.Sprintf("%s-%02d", h.name, n)
			call(t, f.s, "claim", claimRequest(r, path, path, "exact"))
			all = append(all, path)
		}
	}
	for i, h := range holders {
		if _, err := f.s.db.Exec(h.sql, append(h.args, ids[i])...); err != nil {
			t.Fatal(err)
		}
	}
	paths := func(out map[string]any, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if out["truncated"] != nil {
			t.Error("a list with no live entry omitted says it is truncated")
		}
		var got []string
		for _, c := range out["claims"].([]map[string]any) {
			got = append(got, c["path"].(string))
		}
		return got
	}
	verify := func(want ...string) {
		t.Helper()
		if got := paths(f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{})); !slices.Equal(got, want) {
			t.Errorf("fleet claims\n got %v\nwant %v", got, want)
		}
		if got := paths(f.s.CallConsole(t.Context(), f.person, "ui_overview", Request{})); !slices.Equal(got, all) {
			t.Errorf("console claims\n got %v\nwant %v", got, all)
		}
	}
	verify("live-lease-00", "live-recovery-00", "live-claim-00", "live-no-expiry-00")
	f.clock.advance(time.Millisecond)
	verify("live-no-expiry-00")
}

// The fleet's filter is for showing claims. A connector's send runs expiry first, and the
// waiters that wakes are decided by the claims expiry left in force, not by the fleet's filter.
func TestConnectorSendWakesNoWaiterBeforeItsPathIsReleased(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, "iris.read iris.send", 0).AccessToken, connectorTestResource)
	first, _ := session(t, f.s, 2)
	second, _ := session(t, f.s, 3)
	waiter, waiterOut := session(t, f.s, 4)
	call(t, f.s, "claim", claimRequest(first, "first", "src/a.go", "exact"))
	call(t, f.s, "claim", claimRequest(second, "second", "src/b.go", "exact"))
	expectError(t, f.s, "claim", claimRequest(waiter, "w", "src", "prefix"), "conflict")
	// The first claim lapses now and the second a millisecond later, which passes while
	// the send's expiry is already under way.
	now := f.clock.Now().UnixMilli()
	for r, expires := range map[string]int64{first.ExecutionID: now, second.ExecutionID: now + 1} {
		if _, err := f.s.db.Exec("UPDATE Claim SET expires_ms=? WHERE execution_id=?", expires, r); err != nil {
			t.Fatal(err)
		}
	}
	tracer := &sqlTracer{}
	writer, err := openSQLite(registerTraceDriver(tracer), f.file, 1, "PRAGMA foreign_keys=ON")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.s.db = writer
	wakes := 0
	tracer.setQueryHook(func(q string) {
		if strings.HasPrefix(q, "SELECT w.execution_id,e.agent_id") {
			wakes++
			f.clock.advance(time.Millisecond)
		}
	})
	if _, err = f.s.CallAuthorized(t.Context(), p, "ui_messages", Request{
		RepositoryID: f.repo, Key: "send", To: []string{waiterOut["agent"].(map[string]any)["id"].(string)}, Body: "hello",
	}); err != nil {
		t.Fatal(err)
	}
	tracer.setQueryHook(nil)
	if wakes != 1 {
		t.Fatalf("the send's expiry looked for waiters %d times, want once for the lapsed claim", wakes)
	}
	if woken(t, f.s, waiter) != 0 || waiting(t, f.s) != 1 {
		t.Fatal("the waiter was woken while a claim that expiry had not revoked still held its path")
	}
	call(t, f.s, "expire", Request{})
	if woken(t, f.s, waiter) != 1 {
		t.Fatal("the waiter was not woken when expiry released its path")
	}
}

// steppingClock moves a millisecond each time the wall clock is read.
type steppingClock struct{ *fakeClock }

func (c steppingClock) Now() time.Time {
	c.advance(time.Millisecond)
	return c.fakeClock.Now()
}

func TestConnectorFleetJudgesAClaimAndItsHolderAtOneMoment(t *testing.T) {
	f := newConnectorFixture(t)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	tracer := traceConnectorReads(t, f)
	f.s.clock = steppingClock{f.clock}
	tracer.reset(true)
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_overview", Request{}); err != nil {
		t.Fatal(err)
	}
	records := tracer.snapshot()
	i := slices.IndexFunc(records, func(r sqlStatementRecord) bool { return strings.HasPrefix(r.SQL, claimsSQL) })
	if i < 0 {
		t.Fatal("fleet did not read claims")
	}
	// The arguments are the repository, the recovery window's now, the boot epoch, the tick,
	// the claim expiry's now and the limit.
	if args := records[i].Args; len(args) != 6 || args[1] != args[4] {
		t.Errorf("the holder and the claim were judged at different times: %v", args)
	}
}

func TestConnectorFleetSelectsItsRosterWithoutScanningHistory(t *testing.T) {
	s, clock, _ := testStore(t)
	details := queryPlan(t, s, connectorFleetAgentsSQL("1=1"), clock.Now().UnixMilli(), s.epoch, clock.Tick(), connectorFleetLimit+1)
	if !slices.Contains(details, "MATERIALIZE picked") {
		t.Errorf("the roster is not selected first: %v", details)
	}
	for _, detail := range details {
		// Agent and the picked roster, both called a, are the only tables read whole.
		if strings.HasPrefix(detail, "SCAN ") && detail != "SCAN a" && !strings.HasPrefix(detail, "SCAN a ") {
			t.Errorf("fleet scans history: %v", details)
		}
	}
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
		if count, ok := out["visible_mail"]; ok {
			t.Errorf("a connector got the console's count of arrivals: %v", count)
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

// A page of a conversation for an assistant has a limit of bytes. It leaves out the IDs that the
// console sends a reply to.
func TestAnAssistantsPageOfAConversationHasNoAgentIDs(t *testing.T) {
	f := newConnectorFixture(t)
	reader := ConnectorPrincipalFor(f.tokens(t, "iris.read", 1).AccessToken, connectorTestResource)
	sender, _ := session(t, f.s, 2)
	sent := call(t, f.s, "messages", sendTo(sender, "one", "hello", f.agent))
	page, err := f.s.CallAuthorized(t.Context(), reader, "ui_thread", Request{Key: sent["message_id"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	message := page["messages"].([]map[string]any)[0]
	recipient := message["recipients"].([]map[string]any)[0]
	if message["body"] != "hello" || message["sender_id"] != nil || recipient["name"] == nil || recipient["id"] != nil {
		t.Fatalf("%v", message)
	}
}
