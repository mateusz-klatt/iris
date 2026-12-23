package store

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

// peersHub has a repository with an agent in every state, a person's inbox and a retired agent,
// and a second repository with one live agent. It returns the session that asks, api-live, and the
// ids of both repositories.
func peersHub(t *testing.T) (*Store, *fakeClock, Request, string, string) {
	t.Helper()
	s, clock, _ := testStore(t)
	named := func(out map[string]any, name string) {
		t.Helper()
		if _, err := s.db.Exec("UPDATE Agent SET name=? WHERE id=?", name, out["agent"].(map[string]any)["id"]); err != nil {
			t.Fatal(err)
		}
		clock.advance(time.Second)
	}
	_, out := session(t, s, 1)
	named(out, "api-lost")
	clock.advance(16 * time.Minute)
	for n, name := range map[int]string{2: "api-ended", 3: "api-retired"} {
		r, out := session(t, s, n)
		call(t, s, "end", r)
		named(out, name)
	}
	r, out := session(t, s, 4)
	call(t, s, "end", r)
	named(out, "web-ended")
	other := call(t, s, "sessions", Request{Client: "claude", Host: "other", SessionID: "x", Cwd: "/src/sample", Worktree: "/src/sample", RemoteURL: "https://example.com/team/sample.git", RootCommit: "sample-root", Source: "hook"})
	named(other, "api-elsewhere")
	_, out = session(t, s, 5)
	named(out, "web-live")
	asks, out := session(t, s, 6)
	named(out, "api-live")
	repo := out["repository_id"].(string)
	call(t, s, "messages", sendTo(asks, "to the person", "hello", "human"))
	for _, q := range []string{
		"UPDATE Agent SET retired_ms=1 WHERE name='api-retired'",
		"UPDATE Execution SET branch='topic/'||session_id",
		"INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) SELECT 'ag_offline','api-offline',repository_id,'host','codex','/repo/gone',1 FROM Agent WHERE name='api-live'",
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return s, clock, asks, repo, other["repository_id"].(string)
}

func peerNames(out map[string]any) []string {
	names := []string{}
	for _, agent := range out["agents"].([]map[string]any) {
		names = append(names, agent["name"].(string))
	}
	return names
}

func TestPeersPageKeepsTheAgentsThatMatch(t *testing.T) {
	s, _, asks, repo, elsewhere := peersHub(t)
	rows := map[bool]map[any]map[string]any{false: {}, true: {}}
	for all, byID := range rows {
		for _, row := range call(t, s, "agents", Request{RepositoryID: repo, All: all})["agents"].([]map[string]any) {
			byID[row["id"]] = row
		}
	}
	// The unfiltered list keeps the person's inbox and has seven rows. A page has no person.
	if len(rows[false]) != 7 {
		t.Fatalf("unfiltered list: %v", rows[false])
	}
	everyone := []string{"api-live", "web-live", "api-ended", "api-lost", "api-offline", "web-ended"}
	for name, tc := range map[string]struct {
		ask  Request
		want []string
	}{
		"only a limit":              {Request{RepositoryID: repo, Limit: 100}, everyone},
		"live":                      {Request{RepositoryID: repo, AgentState: "live"}, everyone[:2]},
		"inactive":                  {Request{RepositoryID: repo, AgentState: "inactive"}, everyone[2:]},
		"ended":                     {Request{RepositoryID: repo, AgentState: "ended"}, []string{"api-ended", "web-ended"}},
		"lost":                      {Request{RepositoryID: repo, AgentState: "lost"}, []string{"api-lost"}},
		"offline":                   {Request{RepositoryID: repo, AgentState: "offline"}, []string{"api-offline"}},
		"exact name":                {Request{RepositoryID: repo, Agent: "api-ended"}, []string{"api-ended"}},
		"part of a name":            {Request{RepositoryID: repo, Agent: "api"}, []string{}},
		"prefix":                    {Request{RepositoryID: repo, AgentPrefix: "web-"}, []string{"web-live", "web-ended"}},
		"prefix and state":          {Request{RepositoryID: repo, AgentPrefix: "api-", AgentState: "live"}, []string{"api-live"}},
		"retired":                   {Request{RepositoryID: repo, Agent: "api-retired"}, []string{}},
		"name elsewhere":            {Request{RepositoryID: repo, Agent: "api-elsewhere"}, []string{}},
		"another repository":        {Request{RepositoryID: elsewhere, Limit: 9}, []string{"api-elsewhere"}},
		"every repository":          {Request{RepositoryID: repo, All: true, AgentState: "live"}, []string{"api-elsewhere", "api-live", "web-live"}},
		"no repository and not all": {Request{Limit: 9}, []string{}},
		// The Execution knows its repository better than a client that cached another id.
		"the session's repository": {Request{ExecutionID: asks.ExecutionID, Generation: asks.Generation, RepositoryID: elsewhere, AgentState: "live"}, everyone[:2]},
	} {
		t.Run(name, func(t *testing.T) {
			out := call(t, s, "agents_page", tc.ask)
			if got := peerNames(out); !slices.Equal(got, tc.want) || out["next"] != nil {
				t.Fatalf("got %v with next %v, want %v", got, out["next"], tc.want)
			}
			if tc.ask.RepositoryID == elsewhere && tc.ask.ExecutionID == "" {
				return
			}
			// A row says exactly what the unfiltered list says of the same agent.
			for _, row := range out["agents"].([]map[string]any) {
				if want := rows[tc.ask.All][row["id"]]; !reflect.DeepEqual(row, want) {
					t.Errorf("row %v, but the unfiltered list has %v", row, want)
				}
			}
		})
	}
	expectError(t, s, "agents_page", Request{RepositoryID: repo, AgentState: "active"}, "bad_request")
}

func TestPeersPagesFollowOneList(t *testing.T) {
	s, _, _, repo, elsewhere := peersHub(t)
	ask := Request{RepositoryID: repo, Limit: 4}
	first := call(t, s, "agents_page", ask)
	next, _ := first["next"].(string)
	if got := peerNames(first); !slices.Equal(got, []string{"api-live", "web-live", "api-ended", "api-lost"}) || next == "" {
		t.Fatalf("first page %v, next %q", got, next)
	}
	ask.Before = next
	if last := call(t, s, "agents_page", ask); !slices.Equal(peerNames(last), []string{"api-offline", "web-ended"}) || last["next"] != nil {
		t.Fatalf("last page %v", last)
	}
	for name, other := range map[string]Request{
		"another repository": {RepositoryID: elsewhere, Before: next},
		"every repository":   {RepositoryID: repo, All: true, Before: next},
		"another state":      {RepositoryID: repo, AgentState: "ended", Before: next},
		"another name":       {RepositoryID: repo, Agent: "api-lost", Before: next},
		"another prefix":     {RepositoryID: repo, AgentPrefix: "api-", Before: next},
		"no cursor":          {RepositoryID: repo, Before: "api-ended"},
	} {
		t.Run(name, func(t *testing.T) { expectError(t, s, "agents_page", other, "bad_request") })
	}
}

// Agents renew their leases all the time, and that moves none of them to another page. Nor does the
// cursor tell that it happened: anyone may page through every agent, and a row shows no time (ADR 004).
func TestAHeartbeatChangesNoPageOfPeers(t *testing.T) {
	for _, all := range []bool{false, true} {
		s, clock, asks, repo, _ := peersHub(t)
		ask := Request{RepositoryID: repo, All: all, AgentState: "live", Limit: 1}
		want := peerNames(call(t, s, "agents_page", Request{RepositoryID: repo, All: all, AgentState: "live"}))
		before := call(t, s, "agents_page", ask)
		got := peerNames(before)
		for next := before["next"]; next != nil; {
			clock.advance(time.Second)
			call(t, s, "heartbeat", Request{ExecutionID: asks.ExecutionID, Generation: asks.Generation, Source: "shim"})
			if again := call(t, s, "agents_page", ask); !reflect.DeepEqual(again, before) {
				t.Fatalf("all=%t: a heartbeat changed the page %v to %v", all, before, again)
			}
			if _, err := s.db.Exec("UPDATE Execution SET last_seen_ms=? WHERE state='active'", clock.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			ask.Before = next.(string)
			before = call(t, s, "agents_page", ask)
			got, next = append(got, peerNames(before)...), before["next"]
		}
		if len(want) < 2 || !slices.Equal(got, want) {
			t.Errorf("all=%t: the pages have %v, the whole list %v", all, got, want)
		}
	}
}

// Expiry runs before the list is read, so a session that stopped renewing its lease is not live.
func TestPeersPageDoesNotCallALapsedSessionLive(t *testing.T) {
	s, clock, _, repo, _ := peersHub(t)
	clock.advance(16 * time.Minute)
	if live := peerNames(call(t, s, "agents_page", Request{RepositoryID: repo, AgentState: "live"})); len(live) != 0 {
		t.Fatalf("lapsed sessions are listed as live: %v", live)
	}
	if lost := peerNames(call(t, s, "agents_page", Request{RepositoryID: repo, AgentState: "lost"})); !slices.Equal(lost, []string{"api-live", "api-lost", "web-live"}) {
		t.Fatalf("lost: %v", lost)
	}
}

// The old list with all ignores the Execution that an owner or legacy token names, for clients from
// before ADR 040. The filtered one has no such clients and checks it for every token.
func TestPeersPageChecksTheNamedExecutionForEveryToken(t *testing.T) {
	s, _, asks, _, _ := peersHub(t)
	asks.All, asks.AgentState = true, "live"
	stale, missing := asks, asks
	stale.Generation++
	missing.ExecutionID = "ex_missing"
	for _, principal := range []Principal{{Kind: OwnerPrincipal}, machineTestPrincipal(t, s, "legacy", "")} {
		if got := peerNames(machineTestCall(t, s, principal, "agents_page", asks)); len(got) != 3 {
			t.Fatalf("%s: %v", principal.Kind, got)
		}
		machineTestCall(t, s, principal, "agents", stale)
		for _, r := range []Request{stale, missing} {
			_, err := s.CallAuthorized(t.Context(), principal, "agents_page", r)
			machineTestError(t, err, "lost", "")
		}
	}
	bound := machineTestPrincipal(t, s, "bound", "another-host")
	_, err := s.CallAuthorized(t.Context(), bound, "agents_page", asks)
	machineTestError(t, err, "unauthorized", "execution_unavailable")
	asks.ExecutionID = ""
	if got := peerNames(machineTestCall(t, s, bound, "agents_page", asks)); len(got) != 3 {
		t.Fatalf("discovery without an Execution: %v", got)
	}
}
