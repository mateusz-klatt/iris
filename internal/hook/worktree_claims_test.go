package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestLinkedWorktreesUseTheOwnerPolicyThroughTheHookAndGuard(t *testing.T) {
	ctx := context.Background()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(dir, "main"), filepath.Join(dir, "linked")
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "--initial-branch=main", main)
	const target = "allowed.txt"
	if err := os.WriteFile(filepath.Join(main, target), []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", main, "remote", "add", "origin", "https://example.com/iris-worktree-test.git")
	git("-C", main, "add", target)
	git("-C", main, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial")
	git("-C", main, "worktree", "add", "-b", "delegate", linked)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(db, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()
	client := &hubclient.Client{Config: hubURL(srv.URL)}
	memory := newFileMemory(t)
	fixture, err := os.ReadFile(filepath.Join("testdata", "claude", "PreToolUse-write.json"))
	if err != nil {
		t.Fatal(err)
	}
	event, err := Decode(ClientClaude, "PreToolUse", fixture)
	if err != nil {
		t.Fatal(err)
	}
	run := func(checkout, session, call string) Output {
		t.Helper()
		var payload map[string]any
		if err := json.Unmarshal(fixture, &payload); err != nil {
			t.Fatal(err)
		}
		rewriteCapturedPaths(payload, event.CWD, filepath.ToSlash(checkout))
		payload["session_id"], payload["tool_use_id"] = session, call
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return (Runner{
			ClientName: "claude", EventName: "PreToolUse", Stdin: bytes.NewReader(body),
			Getenv: func(string) string { return "" }, Hub: client, Memory: memory, Host: func() string { return host },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands,
		}).Run()
	}
	register := func(checkout, session string) hubclient.SessionResponse {
		t.Helper()
		repo, err := gitinfo.Find(checkout)
		if err != nil {
			t.Fatal(err)
		}
		out, err := client.RegisterSession(ctx, hubclient.SessionRequest{
			Client: "claude", Host: host, SessionID: session, CWD: checkout, Worktree: repo.Worktree, WorktreeID: repo.WorktreeID,
			CommonDir: repo.CommonDir, RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Branch: repo.Branch, Source: "hook",
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	holder := register(main, "holder")
	assertAllow(t, ClientClaude, run(main, "holder", "first-edit"))
	assertRealDeny(t, ClientClaude, run(linked, "editor", "denied-edit"), target, holder.Agent.Name)

	git("-C", linked, "branch", "-m", "delegated")
	assertRealDeny(t, ClientClaude, run(linked, "editor", "denied-edit"), target, holder.Agent.Name)
	if err := client.Do(ctx, "POST", "/v1/admin/policy", map[string]string{"repository_id": holder.RepositoryID, "claim_auto_scope": "worktree"}, nil); err != nil {
		t.Fatal(err)
	}
	assertRealDeny(t, ClientClaude, run(linked, "editor", "denied-edit"), target, holder.Agent.Name)
	allowed := run(linked, "editor", "exempt-edit")
	var decision hookOut
	if err := json.Unmarshal(allowed.Stdout, &decision); err != nil || allowed.Exit != 0 ||
		decision.HookSpecificOutput.HookEventName != "PreToolUse" || decision.HookSpecificOutput.PermissionDecision != "" {
		t.Fatalf("the overlap should allow editing: %+v %q %v", decision, allowed.Stdout, err)
	}
	for _, text := range []string{"also auto-claimed by " + holder.Agent.Name, "on branch main", "rebase or merge"} {
		if !strings.Contains(decision.HookSpecificOutput.AdditionalContext, text) {
			t.Fatalf("hook omitted advisory %q: %s", text, allowed.Stdout)
		}
	}
	var listed struct {
		Claims []struct {
			Path, Origin, Branch string
			Worktree             string `json:"worktree_path"`
		}
	}
	if err := client.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(holder.RepositoryID), nil, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Claims) != 2 || listed.Claims[0].Path != target || listed.Claims[1].Path != target ||
		listed.Claims[0].Origin != "auto" || listed.Claims[1].Origin != "auto" ||
		listed.Claims[0].Branch != "main" || listed.Claims[1].Branch != "delegated" ||
		listed.Claims[0].Worktree == "" || listed.Claims[1].Worktree == "" || listed.Claims[0].Worktree == listed.Claims[1].Worktree {
		t.Fatalf("expected separate live automatic claims: %+v", listed)
	}

	if err := os.WriteFile(filepath.Join(linked, target), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", linked, "add", target)
	report, err := guard.Classify(ctx, linked, client)
	if err != nil || report.Message != "" || len(report.Advisories) != 1 ||
		report.Advisories[0].Path != target || report.Advisories[0].Holder != holder.Agent.Name ||
		report.Advisories[0].Branch != "main" || !strings.Contains(guard.AdvisoryText(report.Advisories, report.AdvisoryCount, report.AdvisoriesTruncated), "This commit is allowed") {
		t.Fatalf("guard did not allow the staged overlap with an advisory: %+v %v", report, err)
	}

	editor := register(linked, "editor")
	if err := client.Do(ctx, "POST", "/v1/claims/release", map[string]any{"execution_id": editor.ExecutionID, "generation": editor.Generation, "all": true}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Do(ctx, "POST", "/v1/claims", map[string]any{
		"execution_id": holder.ExecutionID, "generation": holder.Generation, "key": "explicit", "kind": "exact", "path": target,
	}, nil); err != nil {
		t.Fatal(err)
	}
	assertRealDeny(t, ClientClaude, run(linked, "editor", "exempt-edit"), target, holder.Agent.Name)

	const shellTarget = "shell-edit.txt"
	holderRepo, err := gitinfo.Find(main)
	if err != nil {
		t.Fatal(err)
	}
	if reply, err := client.TouchFiles(ctx, hubclient.TouchFilesRequest{
		ExecutionID: holder.ExecutionID, Generation: holder.Generation, ToolCallID: "held-shell-path",
		Groups: []hubclient.ClaimGroup{{
			Worktree: holderRepo.Worktree, WorktreeID: holderRepo.WorktreeID, CommonDir: holderRepo.CommonDir,
			RemoteURL: holderRepo.RemoteURL, RootCommit: holderRepo.RootCommit, Branch: holderRepo.Branch, Paths: []string{shellTarget},
		}},
	}); err != nil || reply.Action != "allow" {
		t.Fatalf("holder could not take shell path: %+v %v", reply, err)
	}
	shell := func(event string) Output {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"session_id": "editor", "cwd": linked, "tool_name": "Bash", "tool_input": map[string]string{"command": "edit " + shellTarget},
		})
		if err != nil {
			t.Fatal(err)
		}
		return (Runner{
			ClientName: "claude", EventName: event, Stdin: bytes.NewReader(body), ShellDeadline: time.Minute,
			Getenv: func(string) string { return "" }, Hub: client, Memory: memory, Host: func() string { return host },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands,
		}).Run()
	}
	assertAllow(t, ClientClaude, shell("PreToolUse"))
	if err := os.WriteFile(filepath.Join(linked, shellTarget), []byte("shell change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	warned := shell("PostToolUse")
	decision = hookOut{}
	if err := json.Unmarshal(warned.Stdout, &decision); err != nil || warned.Exit != 0 || decision.HookSpecificOutput.HookEventName != "PostToolUse" {
		t.Fatalf("shell advisory output: %q %v", warned.Stdout, err)
	}
	for _, text := range []string{"Shell edit detected", shellTarget + " is also auto-claimed by " + holder.Agent.Name, "cannot undo"} {
		if !strings.Contains(decision.HookSpecificOutput.AdditionalContext, text) {
			t.Fatalf("shell warning omitted %q: %s", text, warned.Stdout)
		}
	}
	endFixture, err := os.ReadFile(filepath.Join("testdata", "claude", "SessionEnd.json"))
	if err != nil {
		t.Fatal(err)
	}
	var endPayload map[string]any
	if err := json.Unmarshal(endFixture, &endPayload); err != nil {
		t.Fatal(err)
	}
	endPayload["session_id"], endPayload["cwd"] = "editor", linked
	endBody, err := json.Marshal(endPayload)
	if err != nil {
		t.Fatal(err)
	}
	ended := (Runner{
		ClientName: "claude", EventName: "SessionEnd", Stdin: bytes.NewReader(endBody),
		Getenv: func(string) string { return "" }, Hub: client, Memory: memory, Host: func() string { return host },
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands,
	}).Run()
	assertAllow(t, ClientClaude, ended)
	if err := client.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(holder.RepositoryID), nil, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Claims) != 2 || listed.Claims[0].Branch != "main" || listed.Claims[1].Branch != "main" {
		t.Fatalf("SessionEnd must remove the delegate's automatic claims and leave the holder's claims: %+v", listed)
	}

}
