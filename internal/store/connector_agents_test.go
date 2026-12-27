package store

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestConnectorAgentsPagesMoreThan100AuthorizedAgentsAndHidesUnauthorized(t *testing.T) {
	f := newConnectorFixture(t)
	agentID := func(out map[string]any) string { return out["agent"].(map[string]any)["id"].(string) }
	rename := func(id, name string) {
		t.Helper()
		if _, err := f.s.db.Exec("UPDATE Agent SET name=? WHERE id=?", name, id); err != nil {
			t.Fatal(err)
		}
	}
	// Second readable repository plus one unreadable repository.
	_, secondOut := thirdReadRepository(t, f.s, "second-readable")
	secondRepo := secondOut["repository_id"].(string)
	grantNamed(t, f.s, f.account, secondRepo, "ro")
	rename(agentID(secondOut), "s-live-second-repo")

	_, hiddenOut := thirdReadRepository(t, f.s, "hidden-repo")
	hiddenRepo := hiddenOut["repository_id"].(string)
	rename(agentID(hiddenOut), "a-hidden-live-00")

	n := 1
	registerIn := func(repo, name string) (Request, string) {
		t.Helper()
		n++
		r, out := session(t, f.s, n)
		id := agentID(out)
		rename(id, name)
		if repo != f.repo {
			if _, err := f.s.db.Exec("UPDATE Agent SET repository_id=? WHERE id=?", repo, id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.db.Exec("UPDATE Execution SET repository_id=? WHERE agent_id=?", repo, id); err != nil {
				t.Fatal(err)
			}
		}
		return r, id
	}

	// Rename fixture's initial agent and mark it recovering within window.
	rename(f.agent, "y-recovering")
	if _, err := f.s.db.Exec("UPDATE Agent SET label='Recovery Lead',tone='bell' WHERE id=?", f.agent); err != nil {
		t.Fatal(err)
	}

	// 115 ended sessions in repo 1 (well past 100), each seen 1s apart.
	for i := range 115 {
		f.clock.advance(time.Second)
		r, _ := registerIn(f.repo, fmt.Sprintf("a-ended-%03d", i))
		call(t, f.s, "end", r)
	}
	// 1 lapsed execution (stored state stays 'active' because no expire runs, but live=false).
	f.clock.advance(time.Second)
	_, lapsedID := registerIn(f.repo, "b-lapsed-active")

	// 1 lost execution (explicitly stored as lost).
	f.clock.advance(time.Second)
	_, lostID := registerIn(f.repo, "c-lost")
	if _, err := f.s.db.Exec("UPDATE Execution SET state='lost' WHERE agent_id=?", lostID); err != nil {
		t.Fatal(err)
	}

	// Advance 14 minutes (still under 15m lease) before registering remaining sessions,
	// then advance 2 more minutes after the last write so b-lapsed-active crosses 15m
	// without any subsequent write running expire().
	f.clock.advance(14 * time.Minute)

	// 2 live agents tied on exact last_seen_ms to prove deterministic name/id tie-breaker.
	_, liveTiedB := registerIn(f.repo, "m-live-tied-b")
	_, liveTiedA := registerIn(f.repo, "m-live-tied-a")
	if _, err := f.s.db.Exec("UPDATE Execution SET last_seen_ms=(SELECT last_seen_ms FROM Execution WHERE agent_id=?) WHERE agent_id=?", liveTiedB, liveTiedA); err != nil {
		t.Fatal(err)
	}

	// 1 offline agent with NO Execution row at all (LEFT JOIN -> NULL live/state/last_seen_ms).
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot,label,tone) VALUES('ag_noexec','z-offline-noexec',?,'h','codex','/w/noexec',1,'','')", f.repo); err != nil {
		t.Fatal(err)
	}
	// 1 retired agent and 1 human mailbox (both must be excluded).
	rRetired, retiredID := registerIn(f.repo, "r-retired")
	call(t, f.s, "end", rRetired)
	if _, err := f.s.db.Exec("UPDATE Agent SET retired_ms=1 WHERE id=?", retiredID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('human_extra','human_extra',?,'operator','human','',2)", f.repo); err != nil {
		t.Fatal(err)
	}

	// 29 more unauthorized agents in hiddenRepo (30 total unauthorized).
	for i := 1; i < 30; i++ {
		registerIn(hiddenRepo, fmt.Sprintf("a-hidden-live-%02d", i))
	}

	// Keep secondOut live at the exact same last_seen_ms as the tied live agents,
	// advance 2 minutes so b-lapsed-active expires without expire() running,
	// and mark y-recovering within its recovery window (seen 1m before the live tie).
	if _, err := f.s.db.Exec("UPDATE Execution SET state='active',deadline_tick_ms=?,last_seen_ms=? WHERE agent_id=?", f.clock.Tick()+300000, f.clock.Now().UnixMilli(), agentID(secondOut)); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Minute)
	if _, err := f.s.db.Exec("UPDATE Execution SET state='active',recovery_deadline=?,boot_epoch=boot_epoch-1,last_seen_ms=? WHERE agent_id=?", f.clock.Now().Add(time.Minute).UnixMilli(), f.clock.Now().Add(-3*time.Minute).UnixMilli(), f.agent); err != nil {
		t.Fatal(err)
	}

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Authorized total: 115 ended + 1 lapsed + 1 lost + 2 live tied + 1 recovering + 1 secondRepo live + 1 offline noexec = 122.
	const wantTotal = 122
	var all []map[string]any
	seenNames := map[string]bool{}
	before := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{Limit: 30, Before: before})
		if err != nil {
			t.Fatal(err)
		}
		if asOf, _ := out["as_of"].(string); asOf == "" {
			t.Fatalf("missing as_of on page %d: %v", pages, out)
		}
		batch := out["agents"].([]map[string]any)
		for _, a := range batch {
			name := a["name"].(string)
			if seenNames[name] {
				t.Fatalf("duplicate agent %q across pages", name)
			}
			if strings.HasPrefix(name, "a-hidden-") || name == "r-retired" || name == "human_extra" {
				t.Fatalf("unauthorized, retired or human agent leaked: %q", name)
			}
			seenNames[name] = true
			all = append(all, a)
		}
		next, ok := out["next"].(string)
		if !ok {
			break
		}
		before = next
	}
	if len(all) != wantTotal {
		t.Fatalf("paged %d authorized agents, want %d", len(all), wantTotal)
	}

	// Verify live-first ordering and deterministic name tie-breaker.
	gotNames := make([]string, len(all))
	for i, a := range all {
		gotNames[i] = a["name"].(string)
	}
	if !slices.Equal(gotNames[:4], []string{"m-live-tied-a", "m-live-tied-b", "s-live-second-repo", "y-recovering"}) {
		t.Fatalf("top live ordering wrong: %v", gotNames[:6])
	}
	for i := range 4 {
		if all[i]["live"] != true {
			t.Fatalf("agent %s should be live=true", gotNames[i])
		}
	}
	if all[3]["label"] != "Recovery Lead" || all[3]["tone"] != "bell" {
		t.Fatalf("recovering agent lost presence label/tone: %v", all[3])
	}
	// Non-live agents follow: c-lost (newest inactive), b-lapsed-active (state='active' but live=false), then a-ended-114..000, and z-offline-noexec last (seen=0).
	if gotNames[4] != "c-lost" || all[4]["live"] != false || all[4]["state"] != "lost" {
		t.Fatalf("expected c-lost at index 4, got %v", all[4])
	}
	if gotNames[5] != "b-lapsed-active" || all[5]["id"] != lapsedID || all[5]["live"] != false || all[5]["state"] != "active" {
		t.Fatalf("expected lapsed active agent with live=false at index 5, got %v", all[5])
	}
	last := all[len(all)-1]
	if last["name"] != "z-offline-noexec" || last["id"] != "ag_noexec" || last["live"] != false || last["state"] != "offline" || last["last_seen"] != nil {
		t.Fatalf("expected no-execution offline agent last, got %v", last)
	}

	// Default limit is 50; limit > 100 caps at 100; exact boundary omits next.
	defOut, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{})
	if err != nil || len(defOut["agents"].([]map[string]any)) != 50 || defOut["next"] == nil {
		t.Fatalf("default page wrong: len=%d next=%v err=%v", len(defOut["agents"].([]map[string]any)), defOut["next"], err)
	}
	capOut, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{Limit: 250})
	if err != nil || len(capOut["agents"].([]map[string]any)) != 100 || capOut["next"] == nil {
		t.Fatalf("capped page wrong: len=%d next=%v err=%v", len(capOut["agents"].([]map[string]any)), capOut["next"], err)
	}
	exactOut, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{RepositoryID: secondRepo, Limit: 1})
	if err != nil || len(exactOut["agents"].([]map[string]any)) != 1 || exactOut["next"] != nil {
		t.Fatalf("exact boundary emitted extra cursor: %v %v", exactOut, err)
	}

	// Single clock snapshot: as_of and connectorLiveSQL use the exact same wall-clock sample.
	tracer := traceConnectorReads(t, f)
	f.s.clock = steppingClock{f.clock}
	tracer.reset(true)
	snap, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	records := tracer.snapshot()
	var liveNow int64
	for _, rec := range records {
		if strings.Contains(rec.SQL, "FROM matched") {
			liveNow = rec.Args[0].(int64)
		}
	}
	wantAsOf := time.UnixMilli(liveNow).UTC().Format(time.RFC3339Nano)
	if snap["as_of"] != wantAsOf {
		t.Fatalf("as_of %v != live SQL sample %v", snap["as_of"], wantAsOf)
	}
}

func TestConnectorAgentsFiltersBeforeCursorAndLimit(t *testing.T) {
	f := newConnectorFixture(t)
	agentID := func(out map[string]any) string { return out["agent"].(map[string]any)["id"].(string) }
	rename := func(id, name string) {
		t.Helper()
		if _, err := f.s.db.Exec("UPDATE Agent SET name=? WHERE id=?", name, id); err != nil {
			t.Fatal(err)
		}
	}
	_, repoBOut := thirdReadRepository(t, f.s, "repo-b")
	repoB := repoBOut["repository_id"].(string)
	grantNamed(t, f.s, f.account, repoB, "ro")
	rename(agentID(repoBOut), "repo-b-live")

	_, hiddenOut := thirdReadRepository(t, f.s, "hidden-c")
	hiddenRepo := hiddenOut["repository_id"].(string)
	rename(agentID(hiddenOut), "target-hidden")

	n := 1
	add := func(name string) (Request, string) {
		t.Helper()
		n++
		r, out := session(t, f.s, n)
		id := agentID(out)
		rename(id, name)
		return r, id
	}

	// Add 105 filler ended agents so targeted lookups sit past position 100.
	for i := range 105 {
		f.clock.advance(time.Second)
		r, _ := add(fmt.Sprintf("filler-%03d", i))
		call(t, f.s, "end", r)
	}
	// Literal wildcard names and raw 0xff edge cases.
	rWildHit, _ := add("wild%_hit")
	call(t, f.s, "end", rWildHit)
	rWildMiss, _ := add("wildXYhit")
	call(t, f.s, "end", rWildMiss)
	rByteA, _ := add("a\xff-hit")
	call(t, f.s, "end", rByteA)
	rByteB, _ := add("b-miss")
	call(t, f.s, "end", rByteB)
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('ag_ff',?,?,'h','codex','/w/ff',1)", "\xff-agent", f.repo); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('ag_off','target-offline',?,'h','codex','/w/off',2)", f.repo); err != nil {
		t.Fatal(err)
	}
	// Lapsed stored-active vs explicit lost (1s apart so target-lost is strictly newer).
	f.clock.advance(time.Second)
	_, _ = add("target-lapsed")
	f.clock.advance(time.Second)
	_, lostID := add("target-lost")
	if _, err := f.s.db.Exec("UPDATE Execution SET state='lost' WHERE agent_id=?", lostID); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(14 * time.Minute)
	_, _ = add("target-live")
	if _, err := f.s.db.Exec("UPDATE Execution SET state='active',deadline_tick_ms=?,last_seen_ms=? WHERE agent_id=?", f.clock.Tick()+300000, f.clock.Now().UnixMilli(), agentID(repoBOut)); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Minute)

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	namesOf := func(req Request) ([]string, map[string]any) {
		t.Helper()
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", req)
		if err != nil {
			t.Fatalf("ui_agents(%+v): %v", req, err)
		}
		var names []string
		for _, a := range out["agents"].([]map[string]any) {
			names = append(names, a["name"].(string))
		}
		return names, out
	}

	// Exact name lookup past index 100 and hiding unauthorized exact match.
	if names, out := namesOf(Request{Agent: "filler-000"}); !slices.Equal(names, []string{"filler-000"}) || out["next"] != nil {
		t.Fatalf("exact name lookup failed: %v %v", names, out)
	}
	if names, _ := namesOf(Request{Agent: "target-hidden"}); len(names) != 0 {
		t.Fatalf("exact name leaked unauthorized agent: %v", names)
	}

	// Literal prefix lookup (SQL LIKE wildcards % and _ stay literal).
	if names, _ := namesOf(Request{AgentPrefix: "wild%_"}); !slices.Equal(names, []string{"wild%_hit"}) {
		t.Fatalf("prefix treated SQL wildcards non-literally: %v", names)
	}
	// Multi-byte / 0xff boundary prefix checks.
	if names, _ := namesOf(Request{AgentPrefix: "a\xff"}); !slices.Equal(names, []string{"a\xff-hit"}) {
		t.Fatalf("a\\xff prefix wrong: %v", names)
	}
	if names, _ := namesOf(Request{AgentPrefix: "\xff"}); !slices.Equal(names, []string{"\xff-agent"}) {
		t.Fatalf("all-0xff prefix wrong: %v", names)
	}

	// State filters: live, inactive, lost, ended, offline.
	if names, _ := namesOf(Request{AgentPrefix: "target-", AgentState: "live"}); !slices.Equal(names, []string{"target-live"}) {
		t.Fatalf("state=live wrong: %v", names)
	}
	if names, _ := namesOf(Request{AgentPrefix: "target-", AgentState: "inactive"}); !slices.Equal(names, []string{"target-lost", "target-lapsed", "target-offline"}) {
		t.Fatalf("state=inactive wrong (must include lapsed active and no-exec offline): %v", names)
	}
	if names, _ := namesOf(Request{AgentPrefix: "target-", AgentState: "lost"}); !slices.Equal(names, []string{"target-lost"}) {
		t.Fatalf("state=lost wrong (must not include lapsed active before expiry): %v", names)
	}
	if names, _ := namesOf(Request{AgentPrefix: "wild", AgentState: "ended"}); !slices.Equal(names, []string{"wild%_hit", "wildXYhit"}) {
		t.Fatalf("state=ended wrong: %v", names)
	}
	if names, _ := namesOf(Request{AgentPrefix: "target-", AgentState: "offline"}); !slices.Equal(names, []string{"target-offline"}) {
		t.Fatalf("state=offline wrong: %v", names)
	}
	// Invalid and retired/disallowed 'active' state filters are refused.
	for _, bad := range []string{"active", "bogus"} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{AgentState: bad})
		consoleError(t, err, "bad_request")
	}

	// By ID come agents in every state, however far down the list they are, but none that the list
	// without this filter leaves out: a retired one, a person's inbox, one of a hidden repository.
	rRetired, retiredID := add("target-retired")
	call(t, f.s, "end", rRetired)
	var fillers []string
	var listed []byte
	if err := f.s.db.QueryRow("SELECT json_group_array(id) FROM (SELECT id FROM Agent WHERE name LIKE 'filler-%' ORDER BY name LIMIT 101)").Scan(&listed); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(listed, &fillers); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"UPDATE Agent SET retired_ms=1 WHERE name='target-retired'",
		"INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) SELECT 'ag_inbox','target-inbox',repository_id,'operator','human','',2 FROM Agent WHERE id='ag_off'",
	} {
		if _, err := f.s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	asked := []string{"ag_off", fillers[0], agentID(repoBOut), agentID(hiddenOut), retiredID, "ag_inbox", "ag_missing"}
	if names, out := namesOf(Request{AgentIDs: asked}); !slices.Equal(names, []string{"repo-b-live", "filler-000", "target-offline"}) || out["next"] != nil {
		t.Fatalf("agents by ID: %v %v", names, out)
	}
	if names, _ := namesOf(Request{AgentIDs: asked, AgentState: "inactive", AgentPrefix: "filler-", RepositoryID: f.repo}); !slices.Equal(names, []string{"filler-000"}) {
		t.Fatalf("agents by ID with the other filters: %v", names)
	}
	// One page has room for as many as can be asked for. More are refused, not cut off.
	if names, out := namesOf(Request{AgentIDs: fillers[:100], Limit: 100}); len(names) != 100 || out["next"] != nil {
		t.Fatalf("100 IDs: %d agents, next %v", len(names), out["next"])
	}
	_, tooMany := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{AgentIDs: fillers, Limit: 100})
	consoleError(t, tooMany, "bad_request")

	// Unreadable and nonexistent repository_id produce identical not_found.
	for _, badRepo := range []string{hiddenRepo, "rp_missing"} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{RepositoryID: badRepo})
		consoleError(t, err, "not_found")
	}

	// Revoking access between pages:
	// (a) multi-repo paging drops newly revoked repo's agents on page 2.
	page1Names, page1 := namesOf(Request{AgentState: "live", Limit: 1})
	if !slices.Equal(page1Names, []string{"repo-b-live"}) && !slices.Equal(page1Names, []string{"target-live"}) {
		t.Fatalf("unexpected page 1 live agent: %v", page1Names)
	}
	firstCursor := page1["next"].(string)
	revokeRepo := repoB
	if page1Names[0] == "repo-b-live" {
		revokeRepo = f.repo
	}
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", f.account.ID, revokeRepo); err != nil {
		t.Fatal(err)
	}
	page2Names, page2 := namesOf(Request{AgentState: "live", Limit: 1, Before: firstCursor})
	if len(page2Names) != 0 || page2["next"] != nil {
		t.Fatalf("revoked repo leaked on page 2: %v %v", page2Names, page2)
	}
	// (b) explicit repository_id grant revoked between pages returns not_found.
	_, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{RepositoryID: revokeRepo})
	consoleError(t, err, "not_found")
}

func TestConnectorAgentsCursorScopeAndValidation(t *testing.T) {
	f := newConnectorFixture(t)
	_, _ = session(t, f.s, 2)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	other := f.anotherPerson(t, 1)
	grantNamed(t, f.s, other.account, f.repo, "ro")
	pOther := ConnectorPrincipalFor(other.tokens(t, ConnectorScopeRead, 2).AccessToken, connectorTestResource)

	page, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	validCursor, _ := page["next"].(string)
	if validCursor == "" {
		t.Fatal("expected continuation cursor")
	}

	raw, _ := base64.RawURLEncoding.DecodeString(validCursor)
	var decoded agentsCursor
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	// A list that was opened with v1.8.1, before the filter by ID, goes on after the hub's update.
	if decoded.Scope != sha256.Sum256([]byte(`["ui-agents","`+f.account.ID+`","","","",""]`)) {
		t.Error("the cursor of a list without IDs has another scope than in v1.8.1")
	}
	encode := func(c agentsCursor) string {
		b, _ := json.Marshal(c)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	badVersion := decoded
	badVersion.Version = 2
	badLive := decoded
	badLive.Live = 2
	badSeen := decoded
	badSeen.SeenMS = -1
	badName := decoded
	badName.Name = ""
	badID := decoded
	badID.ID = ""

	for name, tc := range map[string]struct {
		principal Principal
		req       Request
	}{
		"malformed base64":  {p, Request{Before: "!!!"}},
		"invalid json":      {p, Request{Before: base64.RawURLEncoding.EncodeToString([]byte("{"))}},
		"wrong version":     {p, Request{Before: encode(badVersion)}},
		"invalid live":      {p, Request{Before: encode(badLive)}},
		"negative seen":     {p, Request{Before: encode(badSeen)}},
		"empty name":        {p, Request{Before: encode(badName)}},
		"empty id":          {p, Request{Before: encode(badID)}},
		"changed repo":      {p, Request{RepositoryID: f.repo, Before: validCursor}},
		"changed name":      {p, Request{Agent: "someone", Before: validCursor}},
		"changed prefix":    {p, Request{AgentPrefix: "a", Before: validCursor}},
		"changed state":     {p, Request{AgentState: "live", Before: validCursor}},
		"changed ids":       {p, Request{AgentIDs: []string{f.agent}, Before: validCursor}},
		"different account": {pOther, Request{Before: validCursor}},
	} {
		if _, err := f.s.CallAuthorized(t.Context(), tc.principal, "ui_agents", tc.req); err == nil {
			t.Errorf("%s: accepted invalid cursor", name)
		} else {
			consoleError(t, err, "bad_request")
		}
	}
}

func TestConnectorAgentsBoundsSQLAndAuthorization(t *testing.T) {
	f := newConnectorFixture(t)
	from, _ := session(t, f.s, 2)
	call(t, f.s, "messages", sendTo(from, "m1", "unrelated mail", "human"))
	call(t, f.s, "claim", claimRequest(from, "c1", "src/file.go", "exact"))
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Zero Message, Delivery or Claim queries on ui_agents; also verify real query plans from traced SQL.
	tracer := traceConnectorReads(t, f)
	tracedQuery := func(req Request) sqlStatementRecord {
		t.Helper()
		tracer.reset(true)
		if _, err := f.s.CallAuthorized(t.Context(), p, "ui_agents", req); err != nil {
			t.Fatalf("ui_agents(%+v): %v", req, err)
		}
		var found sqlStatementRecord
		for _, rec := range tracer.snapshot() {
			for _, table := range []string{"Message", "Delivery", "Claim"} {
				if strings.Contains(rec.SQL, "FROM "+table) || strings.Contains(rec.SQL, "JOIN "+table) {
					t.Errorf("ui_agents touched unrelated table %s: %s", table, rec.SQL)
				}
			}
			if strings.Contains(rec.SQL, "FROM matched") {
				found = rec
			}
		}
		if found.SQL == "" {
			t.Fatalf("ui_agents(%+v) did not execute matched query", req)
		}
		return found
	}
	_ = tracedQuery(Request{})

	// Exact name, prefix and repository filters use indexes on Agent.
	for label, tc := range map[string]struct {
		req  Request
		want string
	}{
		"exact name": {Request{Agent: "x"}, "SEARCH a USING INDEX sqlite_autoindex_Agent_2 (name=?)"},
		"prefix":     {Request{AgentPrefix: "x-"}, "SEARCH a USING INDEX sqlite_autoindex_Agent_2 (name>? AND name<?)"},
		"repository": {Request{RepositoryID: f.repo}, "SEARCH a USING INDEX agent_repository (repository_id=?)"},
		"ids":        {Request{AgentIDs: []string{f.agent, "ag_x"}}, "SEARCH a USING INDEX sqlite_autoindex_Agent_1 (id=?)"},
	} {
		rec := tracedQuery(tc.req)
		details := queryPlan(t, f.s, rec.SQL, rec.Args...)
		if !slices.Contains(details, tc.want) {
			t.Errorf("%s plan missed %q: %v", label, tc.want, details)
		}
	}

	// Authorization & cancellation.
	expectError(t, f.s, "ui_agents", Request{}, "forbidden")
	_, err := f.s.CallAuthorized(t.Context(), Principal{Kind: OwnerPrincipal}, "ui_agents", Request{})
	consoleError(t, err, "forbidden")
	other := f.anotherAssistant(t)
	noRead := ConnectorPrincipalFor(other.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET access_scopes='offline_access' WHERE client_id=?", other.client.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), noRead, "ui_agents", Request{})
	consoleError(t, err, "insufficient_scope")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer.setQueryHook(func(q string) {
		if strings.Contains(q, "FROM matched") {
			cancel()
		}
	})
	if out, err := f.s.CallAuthorized(ctx, p, "ui_agents", Request{}); out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ui_agents returned (%v, %v), want (nil, Canceled)", out, err)
	}
}
