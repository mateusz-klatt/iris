package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestCompactOverviewFiltersAgentsBatchesAliasesAndKeepsClaimHolderLabels(t *testing.T) {
	s, _, file := testStore(t)
	// Repo A (visible to member): has both local: and remote: aliases so remote: wins for place.
	activeA, joinedActive := session(t, s, 1)
	repoA := joinedActive["repository_id"].(string)
	activeName := joinedActive["agent"].(map[string]any)["name"].(string)

	// Add a second agent in repo A that will end with unread mail -> stays in compact overview.
	unreadEnded, joinedUnread := session(t, s, 2)
	unreadName := joinedUnread["agent"].(map[string]any)["name"].(string)
	call(t, s, "messages", mailTo(activeA, "for-ended", unreadName))
	call(t, s, "end", unreadEnded)

	// Add a third agent in repo A whose active Execution holds a claim with a label, while a newer
	// Execution for the same agent has ended (0 unread): omitted from compact agents, yet its
	// holder_label must stay on the claim row!
	claimHolder, joinedHolder := session(t, s, 3)
	holderID := joinedHolder["agent"].(map[string]any)["id"].(string)
	holderName := joinedHolder["agent"].(map[string]any)["name"].(string)
	holderLabel := "Lost holder label"
	if _, err := s.Call(t.Context(), "agent_presence", Request{ExecutionID: claimHolder.ExecutionID, Generation: claimHolder.Generation, Label: &holderLabel}); err != nil {
		t.Fatal(err)
	}
	call(t, s, "claim", claimRequest(claimHolder, "compact-claim", "src/keep.go", "exact"))
	if _, err := s.db.Exec("INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session) VALUES('ex_newer',?,?,'home','claude','s-newer',1,'','main',1,1,'ended',0,0,0)", holderID, repoA); err != nil {
		t.Fatal(err)
	}

	// Repo B (hidden from member): has only a local: alias and an outside host alias.
	reqB := Request{
		Client: "claude", SessionID: "s-b", Host: "home",
		RootCommit: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Cwd:        "/tmp/other-repo", Worktree: "/tmp/other-repo",
	}
	joinedB := call(t, s, "sessions", reqB)
	repoB := joinedB["repository_id"].(string)
	call(t, s, "end", Request{ExecutionID: joinedB["execution_id"].(string), Generation: number(joinedB["generation"])})
	if _, err := s.db.Exec("DELETE FROM RepositoryAlias WHERE repository_id=?", repoB); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias(alias,repository_id) VALUES('local:/work/local-only',?),('local:/work/second-local',?)", repoB, repoB); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias(alias,repository_id) VALUES('remote:git@example.test:org/repo-a.git',?),('local:/work/aaa-local',?)", repoA, repoA); err != nil {
		t.Fatal(err)
	}

	// Outside-git repository (ADR 034) must stay kind=outside with host and omit claim_auto_scope.
	if _, err := s.db.Exec("INSERT INTO Repository(id,name,root_commit,auto_claim_scope) VALUES('rp_outside','outside','','repository'),('rp_empty','empty','','repository')"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias(alias,repository_id) VALUES(?,'rp_outside')", outsidePrefix+"laptop"); err != nil {
		t.Fatal(err)
	}

	// Full overview keeps aliases and all 3 non-human agents; no compact counters.
	op := createTestConsoleAccount(t, s, "Compact operator", "operator")
	opP := consoleTestPrincipal(t, s, op)
	member, err := s.CreateConsoleAccount(t.Context(), ConsoleAccountInput{
		Username: "compact-member", PasswordHash: consoleTestHash, Role: "member", DisplayName: "Member",
	})
	if err != nil {
		t.Fatal(err)
	}
	if member, err = s.ReplaceConsoleAccess(t.Context(), member.ID, member.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: repoA, Mode: "ro"}}); err != nil {
		t.Fatal(err)
	}
	memberP := consoleTestPrincipal(t, s, member)

	full, err := s.CallConsole(t.Context(), opP, "ui_overview", Request{})
	if err != nil {
		t.Fatal(err)
	}
	if _, hasHidden := full["hidden_agents"]; hasHidden {
		t.Fatalf("full overview unexpectedly set hidden_agents: %v", full["hidden_agents"])
	}
	if len(full["agents"].([]map[string]any)) != 4 {
		t.Fatalf("full overview agents = %d, want 4", len(full["agents"].([]map[string]any)))
	}
	for _, repo := range full["repositories"].([]map[string]any) {
		if _, hasAliases := repo["aliases"]; !hasAliases {
			t.Fatalf("full overview repo missing aliases: %v", repo)
		}
		if repo["id"] == "rp_outside" {
			if repo["kind"] != "outside" || repo["host"] != "laptop" {
				t.Fatalf("outside repo wrong: %v", repo)
			}
			if _, hasScope := repo["claim_auto_scope"]; hasScope {
				t.Fatalf("outside repo leaked claim_auto_scope: %v", repo)
			}
		}
	}

	// Compact overview for operator: only active + unread agents (2 of 3), hidden_agents=1,
	// repos omit aliases and carry alias_count + place (remote wins over local), holder_label preserved.
	compact, err := s.CallConsole(t.Context(), opP, "ui_overview", Request{Compact: true})
	if err != nil {
		t.Fatal(err)
	}
	if compact["agent_count"] != 4 || compact["hidden_agents"] != 2 {
		t.Fatalf("compact counts = agent_count:%v hidden_agents:%v, want 4 / 2", compact["agent_count"], compact["hidden_agents"])
	}
	gotAgents := map[string]bool{}
	for _, a := range compact["agents"].([]map[string]any) {
		gotAgents[a["name"].(string)] = true
	}
	if !gotAgents[activeName] || !gotAgents[unreadName] || gotAgents[holderName] {
		t.Fatalf("compact agents = %v; want active=%s unread=%s, omit holder=%s", gotAgents, activeName, unreadName, holderName)
	}
	foundClaimLabel := false
	for _, c := range compact["claims"].([]map[string]any) {
		if c["holder"] == holderName {
			foundClaimLabel = true
			if c["holder_label"] != holderLabel {
				t.Fatalf("compact claim holder_label = %v, want %q (holderID=%s)", c["holder_label"], holderLabel, holderID)
			}
		}
	}
	if !foundClaimLabel {
		t.Fatalf("lost holder claim missing from compact overview: %v", compact["claims"])
	}
	repoByID := map[string]map[string]any{}
	for _, r := range compact["repositories"].([]map[string]any) {
		repoByID[r["id"].(string)] = r
		if _, hasAliases := r["aliases"]; hasAliases {
			t.Fatalf("compact overview repo leaked aliases: %v", r)
		}
	}
	if repoByID[repoA]["place"] != "example.com/team/project" {
		t.Fatalf("repoA place = %v, want first remote alias stripped", repoByID[repoA]["place"])
	}
	if repoByID[repoB]["place"] != "/work/local-only" || repoByID[repoB]["alias_count"] != 2 {
		t.Fatalf("repoB summary = %v, want local place and alias_count=2", repoByID[repoB])
	}
	if repoByID["rp_empty"]["alias_count"] != 0 {
		t.Fatalf("rp_empty alias_count = %v, want 0", repoByID["rp_empty"]["alias_count"])
	}
	if _, hasPlace := repoByID["rp_empty"]["place"]; hasPlace {
		t.Fatalf("rp_empty unexpectedly set place: %v", repoByID["rp_empty"])
	}

	// ui_repo_aliases requires a console session, enforces visibility (not_found for hidden/unknown),
	// and matches full overview's aliases slice for visible repos.
	expectError(t, s, "ui_repo_aliases", Request{RepositoryID: repoA}, "forbidden")
	_, err = s.CallConsole(t.Context(), memberP, "ui_repo_aliases", Request{RepositoryID: repoB})
	consoleError(t, err, "not_found")
	_, err = s.CallConsole(t.Context(), opP, "ui_repo_aliases", Request{RepositoryID: "rp_missing"})
	consoleError(t, err, "not_found")
	_, err = s.CallConsole(t.Context(), opP, "ui_repo_aliases", Request{})
	consoleError(t, err, "not_found")

	aliasesOut, err := s.CallConsole(t.Context(), memberP, "ui_repo_aliases", Request{RepositoryID: repoA})
	if err != nil {
		t.Fatal(err)
	}
	var wantAliases []string
	for _, r := range full["repositories"].([]map[string]any) {
		if r["id"] == repoA {
			wantAliases = r["aliases"].([]string)
		}
	}
	if aliasesOut["repository_id"] != repoA || !reflect.DeepEqual(aliasesOut["aliases"], wantAliases) {
		t.Fatalf("ui_repo_aliases = %v, want %v", aliasesOut, wantAliases)
	}

	// Fault-driver sweep across compact ui_overview and ui_repo_aliases covers every SQL error return.
	for _, tc := range []struct {
		op  string
		req Request
	}{
		{"ui_overview", Request{Compact: true}},
		{"ui_repo_aliases", Request{RepositoryID: repoA}},
	} {
		t.Run("fault_"+tc.op, func(t *testing.T) {
			fault := installFaultDriver(t, s, file)
			fault.discover = true
			if _, err := s.CallConsole(t.Context(), opP, tc.op, tc.req); !errors.Is(err, errStorageFault) {
				t.Fatalf("discovery %s: %v", tc.op, err)
			}
			trace := append([]string(nil), fault.trace...)
			fault.discover = false
			for i := range trace {
				fault.count, fault.at, fault.trace = 0, i+1, nil
				_, err := s.CallConsole(t.Context(), opP, tc.op, tc.req)
				fault.at = 0
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("%s boundary %d: %v", tc.op, i+1, err)
				}
			}
			if _, err := s.CallConsole(t.Context(), opP, tc.op, tc.req); err != nil {
				t.Fatalf("%s retry after faults: %v", tc.op, err)
			}
		})
	}
}
