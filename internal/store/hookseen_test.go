package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func seenOn(t *testing.T, s *Store, host string) map[string]any {
	t.Helper()
	return call(t, s, "hooks_seen", Request{Host: host})["clients"].(map[string]any)
}

// Doctor's "last hook" is hook activity only: a session a hook registered, an automatic claim
// or a shell reconcile. A heartbeat from the MCP shim or the monitor is not a hook (C4).
func TestOnlyHooksCountAsTheLastHook(t *testing.T) {
	s, c, _ := testStore(t)
	// session() registers as a hook does.
	a, _ := session(t, s, 1)
	if got := seenOn(t, s, "host")["codex"]; got != "2027-01-15T08:00:00Z" {
		t.Fatalf("after a hook's session: %v", got)
	}
	c.advance(10 * time.Second)
	hb := a
	hb.Source = "shim"
	call(t, s, "heartbeat", hb)
	if got := seenOn(t, s, "host")["codex"]; got != "2027-01-15T08:00:00Z" {
		t.Fatalf("a heartbeat moved it: %v", got)
	}
	call(t, s, "touch", touchRequest(a, "edit", "file"))
	if got := seenOn(t, s, "host")["codex"]; got != "2027-01-15T08:00:10Z" {
		t.Fatalf("after an automatic claim: %v", got)
	}
	c.advance(10 * time.Second)
	shell := a
	shell.Kind = "before"
	call(t, s, "reconcile", shell)
	if got := seenOn(t, s, "host")["codex"]; got != "2027-01-15T08:00:20Z" {
		t.Fatalf("after a shell reconcile: %v", got)
	}
	// An MCP process that registers its own session is not a hook either.
	c.advance(10 * time.Second)
	call(t, s, "sessions", Request{Client: "claude", Host: "host", Cwd: "/repo/w9", Worktree: "/repo/w9", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "mcp-9", Source: "mcp"})
	if _, seen := seenOn(t, s, "host")["claude"]; seen {
		t.Fatal("an MCP session counted as a hook")
	}
	if len(seenOn(t, s, "elsewhere")) != 0 {
		t.Fatal("another host's hooks were reported")
	}
	expectError(t, s, "hooks_seen", Request{}, "bad_request")
}

// Windows and WSL on one computer can share a host name. Each doctor asks about the hooks of its own
// system, and the folders of the sessions tell which those are (#987).
func TestTheLastHookIsTheOneOfTheDoctorsOwnSystem(t *testing.T) {
	s, c, _ := testStore(t)
	for i, in := range []struct{ client, folder string }{
		{"claude", "/home/me/one"}, {"codex", "/home/me/two"}, {"claude", `D:\work\one`}, {"kimi", "//nas/work"}, {"grok", `\\nas\work`}, {"cursor", "c:/work"}, {"antigravity", `\/nas/work`},
	} {
		c.advance(10 * time.Second)
		call(t, s, "sessions", Request{Client: in.client, Host: "pc", Cwd: in.folder, Worktree: in.folder, RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: fmt.Sprint("s", i), Source: "hook"})
	}
	c.advance(10 * time.Second)
	call(t, s, "sessions_outside", Request{Client: "copilot", Host: "pc", Cwd: "/tmp/elsewhere", SessionID: "s-outside", Source: "hook"})
	seen := func(platform string) map[string]any {
		t.Helper()
		return call(t, s, "hooks_seen", Request{Host: "pc", Platform: platform})["clients"].(map[string]any)
	}
	all := map[string]any{"claude": "2027-01-15T08:00:30Z", "codex": "2027-01-15T08:00:20Z", "kimi": "2027-01-15T08:00:40Z", "grok": "2027-01-15T08:00:50Z", "cursor": "2027-01-15T08:01:00Z", "antigravity": "2027-01-15T08:01:10Z", "copilot": "2027-01-15T08:01:20Z"}
	for platform, want := range map[string]map[string]any{
		"":        all, // an older doctor
		"windows": {"claude": all["claude"], "kimi": all["kimi"], "grok": all["grok"], "cursor": all["cursor"], "antigravity": all["antigravity"]},
		"linux":   {"claude": "2027-01-15T08:00:10Z", "codex": all["codex"], "copilot": all["copilot"]},
	} {
		if got := seen(platform); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", platform, got, want)
		}
	}
}

// The guard's check also says the repository's case policy, which doctor needs to warn of a
// sensitive repository on a checkout that folds case (ADR 003).
func TestTheCheckSaysTheCasePolicy(t *testing.T) {
	s, _, _ := testStore(t)
	_, out := session(t, s, 1)
	check := Request{Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root"}
	if got := call(t, s, "check", check)["case_policy"]; got != "folded" {
		t.Fatalf("policy %v", got)
	}
	if err := s.SetRepositoryPolicy(context.Background(), out["repository_id"].(string), "sensitive", "deny"); err != nil {
		t.Fatal(err)
	}
	if got := call(t, s, "check", check)["case_policy"]; got != "sensitive" {
		t.Fatalf("policy %v", got)
	}
}
