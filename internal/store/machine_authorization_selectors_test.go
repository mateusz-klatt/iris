package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"
)

func machineTestPrincipal(t *testing.T, s *Store, name, host string) Principal {
	t.Helper()
	token, err := s.AddToken(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		if _, err := s.db.Exec("UPDATE HostToken SET host_id=? WHERE name=?", host, name); err != nil {
			t.Fatal(err)
		}
	}
	digest := sha256.Sum256([]byte(token))
	return Principal{Kind: HostPrincipal, CredentialDigest: digest[:]}
}

func machineTestCall(t *testing.T, s *Store, principal Principal, operation string, r Request) map[string]any {
	t.Helper()
	out, err := s.CallAuthorized(context.Background(), principal, operation, r)
	if err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
	return out
}

func machineTestError(t *testing.T, err error, code, reason string) {
	t.Helper()
	var got *Error
	if !errors.As(err, &got) || got.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	details, _ := got.Details.(map[string]any)
	if actual, _ := details["reason"].(string); actual != reason {
		t.Fatalf("reason %q, want %q", actual, reason)
	}
}

func TestBoundMachineUsesTheHostEachOperationConsumes(t *testing.T) {
	s, _, _ := testStore(t)
	principal := machineTestPrincipal(t, s, "operators-workstation", "host")
	registration := Request{
		Host: "host", Client: "codex", SessionID: "inside", Source: "hook",
		Cwd: "/repo/inside", Worktree: "/repo/inside", RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
	}
	for _, tc := range []struct {
		operation string
		request   Request
	}{
		{"sessions", registration},
		{"sessions_outside", Request{Host: "host", Client: "codex", SessionID: "outside", Source: "hook", Cwd: "/tmp/outside"}},
		{"check", registration},
		{"hooks_seen", Request{Host: "host"}},
		{"ui_doctor_put", Request{Host: "host", Clients: []map[string]any{{"client": "codex", "status": "ok"}}}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			otherHost := tc.request
			otherHost.Host = "another-host"
			_, err := s.CallAuthorized(context.Background(), principal, tc.operation, otherHost)
			machineTestError(t, err, "unauthorized", "host_mismatch")
			machineTestCall(t, s, principal, tc.operation, tc.request)
		})
	}
}

func TestBoundMachineShellReconcileUsesTheSelectedForm(t *testing.T) {
	for _, tc := range []struct {
		operation string
		scope     *ShellScope
	}{
		{operation: "reconcile"},
		{operation: "reconcile_scoped", scope: &ShellScope{Mode: "dirty", Submodules: []string{"lib"}}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			s, _, _ := testStore(t)
			principal := machineTestPrincipal(t, s, "workstation", "host")
			r := Request{
				Host: "another-host", Client: "codex", SessionID: "shell", Source: "hook",
				Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
				Kind: "before", Status: map[string]string{}, Scope: tc.scope,
			}
			_, err := s.CallAuthorized(context.Background(), principal, tc.operation, r)
			machineTestError(t, err, "unauthorized", "host_mismatch")

			r.Host = "host"
			out := machineTestCall(t, s, principal, tc.operation, r)
			binding := out["session"].(map[string]any)
			r.ExecutionID, r.Generation = binding["execution_id"].(string), binding["generation"].(int64)
			// These fields describe a registration. The existing Execution selects this call.
			r.Host, r.Client, r.SessionID = "another-host", "human", "stale-session"
			out = machineTestCall(t, s, principal, tc.operation, r)
			if out["attention"] == nil || out["session"] != nil {
				t.Fatalf("expected reconciliation without registration, got %v", out)
			}
			r.ExecutionID = "ex_missing"
			_, err = s.CallAuthorized(context.Background(), principal, tc.operation, r)
			machineTestError(t, err, "unauthorized", "execution_unavailable")
		})
	}
}

func TestBoundMachineBindSelectsItsExplicitHandle(t *testing.T) {
	s, _, _ := testStore(t)
	actor, _ := session(t, s, 1)
	principal := machineTestPrincipal(t, s, "workstation", "host")
	r := Request{Host: "host", Client: "codex", Execution: actor.ExecutionID, ExecutionID: "ex_missing"}
	if got := machineTestCall(t, s, principal, "bind", r)["execution_id"]; got != actor.ExecutionID {
		t.Fatalf("bind selected %v, want %s", got, actor.ExecutionID)
	}

	r.Execution, r.ExecutionID = "ex_missing", actor.ExecutionID
	_, err := s.CallAuthorized(context.Background(), principal, "bind", r)
	machineTestError(t, err, "unauthorized", "execution_unavailable")
	r.Host = "another-host"
	_, err = s.CallAuthorized(context.Background(), principal, "bind", r)
	machineTestError(t, err, "unauthorized", "host_mismatch")
}

func TestBoundMachineDiscoveryValidatesOptionalActor(t *testing.T) {
	s, clock, _ := testStore(t)
	actor, own := session(t, s, 1)
	_, peer := outsideSession(t, s, "another-host", "peer", "/tmp/outside")
	principal := machineTestPrincipal(t, s, "workstation", "host")
	ownRepo, otherRepo := own["repository_id"].(string), peer["repository_id"].(string)
	all := actor
	all.All = true
	for _, selector := range []Request{{All: true}, all} {
		agents := machineTestCall(t, s, principal, "agents", selector)["agents"].([]map[string]any)
		repos := map[string]bool{}
		for _, agent := range agents {
			repos[agent["repository_id"].(string)] = true
		}
		if len(agents) != 2 || !repos[ownRepo] || !repos[otherRepo] {
			t.Fatalf("want fleet discovery, got %v", agents)
		}
	}

	machineTestCall(t, s, principal, "claim", claimRequest(actor, "discovery", "file.go", "exact"))
	actor.RepositoryID = otherRepo
	for _, selector := range []Request{{RepositoryID: ownRepo}, actor} {
		claims := machineTestCall(t, s, principal, "claims", selector)["claims"].([]map[string]any)
		if len(claims) != 1 || claims[0]["path"] != "file.go" {
			t.Fatalf("want claims from the selected repository, got %v", claims)
		}
	}

	discovery := []struct {
		operation string
		actor     Request
	}{{"agents", all}, {"agents_page", all}, {"claims", actor}}
	for _, tc := range discovery {
		missing := tc.actor
		missing.ExecutionID = "ex_missing"
		_, err := s.CallAuthorized(context.Background(), principal, tc.operation, missing)
		machineTestError(t, err, "unauthorized", "execution_unavailable")

		stale := tc.actor
		stale.Generation++
		_, err = s.CallAuthorized(context.Background(), principal, tc.operation, stale)
		machineTestError(t, err, "lost", "")
	}
	clock.advance(time.Hour)
	for _, tc := range discovery {
		_, err := s.CallAuthorized(context.Background(), principal, tc.operation, tc.actor)
		machineTestError(t, err, "lost", "")
	}
}

func TestBoundMonitorCursorHonorsTheSelectedGeneration(t *testing.T) {
	s, _, _ := testStore(t)
	actor, _ := session(t, s, 1)
	principal := machineTestPrincipal(t, s, "workstation", "host")
	exact := machineTestCall(t, s, principal, "monitor_cursor", actor)
	stale := actor
	stale.Generation++
	_, err := s.CallAuthorized(context.Background(), principal, "monitor_cursor", stale)
	machineTestError(t, err, "lost", "")
	actor.Generation = 0
	legacy := machineTestCall(t, s, principal, "monitor_cursor", actor)
	if legacy["cursor"] != exact["cursor"] || legacy["pending"] != exact["pending"] {
		t.Fatalf("unqualified cursor %v differs from current generation %v", legacy, exact)
	}
}

// In compatibility mode an owner or legacy token keeps the earlier fleet directory: agents with
// all ignores the named Execution, so a stale, missing or human one still gets the directory, as
// docs/api.md says. Only a host-bound credential has its actor checked there.
func TestUnboundFleetDirectoryIgnoresTheNamedExecution(t *testing.T) {
	s, _, _ := testStore(t)
	actor, _ := session(t, s, 1)
	outsideSession(t, s, "another-host", "peer", "/tmp/outside")
	human, _ := session(t, s, 2)
	if _, err := s.db.Exec("UPDATE Execution SET client='human' WHERE id=?", human.ExecutionID); err != nil {
		t.Fatal(err)
	}
	legacy := machineTestPrincipal(t, s, "legacy", "")
	for _, principal := range []Principal{{Kind: OwnerPrincipal}, legacy} {
		stale, missing, person := actor, actor, human
		stale.All, missing.All, person.All = true, true, true
		stale.Generation++
		missing.ExecutionID = "ex_missing"
		for _, r := range []Request{stale, missing, person} {
			if agents := machineTestCall(t, s, principal, "agents", r)["agents"].([]map[string]any); len(agents) != 3 {
				t.Fatalf("%s fleet directory = %v, want every agent", principal.Kind, agents)
			}
		}
	}
	// A host-bound credential still may not name a human Execution there.
	bound := machineTestPrincipal(t, s, "bound", "host")
	human.All = true
	_, err := s.CallAuthorized(context.Background(), bound, "agents", human)
	machineTestError(t, err, "unauthorized", "execution_unavailable")
	// Nor one on another host, and enforcement refuses an unbound token outright.
	foreign, _ := outsideSession(t, s, "another-host", "foreign", "/tmp/foreign")
	foreign.All = true
	_, err = s.CallAuthorized(context.Background(), bound, "agents", foreign)
	machineTestError(t, err, "unauthorized", "execution_unavailable")
	s.hostTokensEnforced = true
	_, err = s.CallAuthorized(context.Background(), legacy, "agents", Request{All: true})
	consoleError(t, err, "unauthorized")
}
