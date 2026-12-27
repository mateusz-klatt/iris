package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestConsoleCompactOverviewAgentsAndRepoAliasesRoutes(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, opCookie, opCSRF := routeConsoleAccount(t, h, "OverviewOp", "operator")
	member, _, _ := routeConsoleAccount(t, h, "OverviewMember", "member")

	// Register two repositories and three agents: one active in repo A, one ended (0 unread) in
	// repo A, and one ended in repo B (hidden from member).
	activeA, err := h.store.Call(context.Background(), "sessions", store.Request{
		Client: "claude", SessionID: "s-active", Host: "home", Cwd: "/work/a", Worktree: "/work/a",
		RemoteURL: "git@example.test:org/repo-a.git", RootCommit: "1111111111111111111111111111111111111111",
	})
	if err != nil {
		t.Fatal(err)
	}
	repoA := activeA["repository_id"].(string)
	activeName := activeA["agent"].(map[string]any)["name"].(string)

	endedA, err := h.store.Call(context.Background(), "sessions", store.Request{
		Client: "codex", SessionID: "s-ended-a", Host: "home", Cwd: "/work/a2", Worktree: "/work/a2",
		RemoteURL: "git@example.test:org/repo-a.git", RootCommit: "1111111111111111111111111111111111111111",
	})
	if err != nil {
		t.Fatal(err)
	}
	endedAName := endedA["agent"].(map[string]any)["name"].(string)
	if _, err := h.store.Call(context.Background(), "end", store.Request{
		ExecutionID: endedA["execution_id"].(string), Generation: endedA["generation"].(int64),
	}); err != nil {
		t.Fatal(err)
	}

	endedB, err := h.store.Call(context.Background(), "sessions", store.Request{
		Client: "claude", SessionID: "s-ended-b", Host: "home", Cwd: "/work/b", Worktree: "/work/b",
		RemoteURL: "git@example.test:org/repo-b.git", RootCommit: "2222222222222222222222222222222222222222",
	})
	if err != nil {
		t.Fatal(err)
	}
	repoB := endedB["repository_id"].(string)
	if _, err := h.store.Call(context.Background(), "end", store.Request{
		ExecutionID: endedB["execution_id"].(string), Generation: endedB["generation"].(int64),
	}); err != nil {
		t.Fatal(err)
	}

	// Grant member read-only access to repo A only.
	if _, err := h.store.ReplaceConsoleAccess(context.Background(), member.ID, member.EditRevision, "member", false, []store.ConsoleGrant{{RepositoryID: repoA, Mode: "ro"}}); err != nil {
		t.Fatal(err)
	}
	// Re-issue session because ReplaceConsoleAccess signs out existing sessions.
	memberToken := secret()
	updatedMember, err := h.store.GetConsoleAccount(context.Background(), member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.IssueConsoleSession(context.Background(), updatedMember, h.console.mac("session", memberToken)); err != nil {
		t.Fatal(err)
	}
	memberCookie := &http.Cookie{Name: consoleCookieName, Value: memberToken}
	memberCSRF := h.console.csrf("session-csrf", memberToken)

	// Default overview remains full with aliases and all agents.
	full := consoleRoute(t, h, server, opCookie, opCSRF, "GET", "/v1/ui/overview", "", 200)
	if len(full["agents"].([]any)) != 3 {
		t.Fatalf("full overview agents = %d, want 3", len(full["agents"].([]any)))
	}
	for _, rawRepo := range full["repositories"].([]any) {
		if rawRepo.(map[string]any)["aliases"] == nil {
			t.Fatalf("full overview omitted aliases: %v", rawRepo)
		}
	}

	// Compact overview omits inactive/0-unread agents and repository aliases, adding counters and place.
	compact := consoleRoute(t, h, server, opCookie, opCSRF, "GET", "/v1/ui/overview?compact=1", "", 200)
	if compact["agent_count"] != float64(3) || compact["hidden_agents"] != float64(2) {
		t.Fatalf("compact counts = %v / %v, want 3 / 2", compact["agent_count"], compact["hidden_agents"])
	}
	compactAgents := compact["agents"].([]any)
	if len(compactAgents) != 1 || compactAgents[0].(map[string]any)["name"] != activeName {
		t.Fatalf("compact agents = %v, want [%s]", compactAgents, activeName)
	}
	for _, rawRepo := range compact["repositories"].([]any) {
		repo := rawRepo.(map[string]any)
		if _, leaked := repo["aliases"]; leaked {
			t.Fatalf("compact overview leaked aliases: %v", repo)
		}
		if repo["alias_count"].(float64) < 1 || repo["place"] == "" {
			t.Fatalf("compact repo missing alias_count/place: %v", repo)
		}
	}

	// GET /v1/ui/agents supports filtering, paging and repository scoping.
	page1 := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/agents?repository_id="+url.QueryEscape(repoA)+"&limit=1", "", 200)
	if len(page1["agents"].([]any)) != 1 || page1["next"] == "" || page1["as_of"] == "" {
		t.Fatalf("paged /v1/ui/agents = %v", page1)
	}
	page2 := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/agents?repository_id="+url.QueryEscape(repoA)+"&limit=1&before="+url.QueryEscape(page1["next"].(string)), "", 200)
	if len(page2["agents"].([]any)) != 1 || page2["next"] != nil {
		t.Fatalf("second /v1/ui/agents page = %v", page2)
	}
	byName := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/agents?name="+url.QueryEscape(endedAName)+"&state=ended", "", 200)
	if len(byName["agents"].([]any)) != 1 || byName["agents"].([]any)[0].(map[string]any)["name"] != endedAName {
		t.Fatalf("filtered /v1/ui/agents by name/state = %v", byName)
	}
	byPrefix := consoleRoute(t, h, server, opCookie, opCSRF, "GET", "/v1/ui/agents?name_prefix="+url.QueryEscape(activeName), "", 200)
	if len(byPrefix["agents"].([]any)) != 1 {
		t.Fatalf("filtered /v1/ui/agents by name_prefix = %v", byPrefix)
	}
	_ = consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/agents?state=bogus", "", 400)

	// By ID the operator gets both ended agents, and the member not the one of the hidden repository.
	idA, idB := endedA["agent"].(map[string]any)["id"].(string), endedB["agent"].(map[string]any)["id"].(string)
	byID := "/v1/ui/agents?id=" + url.QueryEscape(idA+","+idB)
	if agents := consoleRoute(t, h, server, opCookie, opCSRF, "GET", byID, "", 200)["agents"].([]any); len(agents) != 2 {
		t.Fatalf("operator's agents by ID = %v", agents)
	}
	if agents := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", byID, "", 200)["agents"].([]any); len(agents) != 1 || agents[0].(map[string]any)["id"] != idA {
		t.Fatalf("member's agents by ID = %v", agents)
	}
	_ = consoleRoute(t, h, server, opCookie, opCSRF, "GET", "/v1/ui/agents?id="+strings.Repeat("ag_x,", 100)+idA, "", 400)

	// GET /v1/ui/repositories/{id}/aliases enforces repository visibility with 404 not_found.
	aliasesA := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/repositories/"+url.PathEscape(repoA)+"/aliases", "", 200)
	if aliasesA["repository_id"] != repoA || len(aliasesA["aliases"].([]any)) < 1 {
		t.Fatalf("visible repo aliases = %v", aliasesA)
	}
	hidden := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/repositories/"+url.PathEscape(repoB)+"/aliases", "", 404)
	missing := consoleRoute(t, h, server, opCookie, opCSRF, "GET", "/v1/ui/repositories/rp_missing/aliases", "", 404)
	rawHidden, _ := json.Marshal(hidden)
	rawMissing, _ := json.Marshal(missing)
	if string(rawHidden) != string(rawMissing) {
		t.Fatalf("hidden vs missing repo aliases differ: %s vs %s", rawHidden, rawMissing)
	}
}
