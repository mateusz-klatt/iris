package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestGuardAllowsADifferentBranchAcrossHostsButTheEditHookRefuses(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("IRIS_EPHEMERAL", "")
	t.Setenv("IRIS_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	const path = "held.txt"
	git("init", "-b", "main")
	git("remote", "add", "origin", "https://example.com/guard-two-hosts.git")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	holderRepo, err := gitinfo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(db, "test-token", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()
	configDir := t.TempDir()
	token := filepath.Join(configDir, "hub.token")
	if err := os.WriteFile(token, []byte("test-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := hubclient.UpdateConfig(filepath.Join(configDir, "client.json"), hubclient.FileConfig{Hub: server.URL, HostID: "host-b"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_TOKEN_FILE", token)
	t.Setenv("IRIS_HUB_URL", server.URL)
	client := &hubclient.Client{Config: hubclient.NewConfig()}
	holder, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{
		Client: "claude", Host: "host-a", SessionID: "holder", Source: "hook", CWD: holderRepo.Worktree,
		Worktree: holderRepo.Worktree, WorktreeID: holderRepo.WorktreeID, CommonDir: holderRepo.CommonDir,
		RemoteURL: holderRepo.RemoteURL, RootCommit: holderRepo.RootCommit, Branch: holderRepo.Branch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if reply, err := client.TouchFiles(t.Context(), hubclient.TouchFilesRequest{
		ExecutionID: holder.ExecutionID, Generation: holder.Generation, ToolCallID: "hold",
		Groups: []hubclient.ClaimGroup{{
			Worktree: holderRepo.Worktree, WorktreeID: holderRepo.WorktreeID, CommonDir: holderRepo.CommonDir,
			RemoteURL: holderRepo.RemoteURL, RootCommit: holderRepo.RootCommit, Branch: holderRepo.Branch, Paths: []string{path},
		}},
	}); err != nil || reply.Action != "allow" {
		t.Fatalf("holder could not claim the path: %+v %v", reply, err)
	}

	checkout := filepath.Join(t.TempDir(), "committer")
	git("worktree", "add", "-b", "topic", checkout)
	dir = checkout
	t.Chdir(dir)
	payload, err := json.Marshal(map[string]any{
		"session_id": "editor", "cwd": dir, "tool_name": "Write", "tool_use_id": "try-edit",
		"tool_input": map[string]string{"file_path": filepath.Join(dir, path), "content": "editor's change\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var hookOut, hookErr bytes.Buffer
	code := runHookIO([]string{"--client", "claude", "--event", "PreToolUse"}, bytes.NewReader(payload), &hookOut, &hookErr, os.Getenv, 10*time.Second)
	var edit struct {
		Decision struct {
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(hookOut.Bytes(), &edit); code != 0 || err != nil || edit.Decision.PermissionDecision != "deny" ||
		!strings.Contains(edit.Decision.PermissionDecisionReason, path+" is held by "+holder.Agent.Name) {
		t.Fatalf("mediated edit was not refused by the holder's claim: exit %d, %s %s (%v)", code, &hookOut, &hookErr, err)
	}

	// Stage a change independently of the edit hook to exercise the Git checkpoint.
	if err := os.WriteFile(filepath.Join(dir, path), []byte("staged independently\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", path)
	check := func(want int) string {
		t.Helper()
		code := -1
		_, output := capture(t, func() { code = dispatch([]string{"guard", "check"}) })
		if code != want {
			t.Fatalf("guard exited %d, want %d: %s", code, want, output)
		}
		return output
	}
	const allowed = "This commit is allowed. These edits can still conflict at rebase or merge."
	if output := check(0); !strings.Contains(output, path+" is also auto-claimed by "+holder.Agent.Name) ||
		!strings.Contains(output, " on branch main. "+allowed) {
		t.Fatalf("different branches did not warn about the holder: %s", output)
	}
	git("switch", "--detach")
	if output := check(1); !strings.Contains(output, path+" is held by "+holder.Agent.Name) || strings.Contains(output, allowed) {
		t.Fatalf("detached HEAD did not keep the refusal: %s", output)
	}
}
