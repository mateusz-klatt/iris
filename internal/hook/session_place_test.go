package hook

import (
	"bytes"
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
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func superprojectWithSubmodule(t *testing.T) (super, sub string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subSrc := filepath.Join(dir, "sub-src")
	super = filepath.Join(dir, "super")
	sub = filepath.Join(super, "sub")
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "--initial-branch=sub-main", subSrc)
	if err := os.WriteFile(filepath.Join(subSrc, "sub.txt"), []byte("sub\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", subSrc, "add", "sub.txt")
	git("-C", subSrc, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial sub")

	git("init", "--initial-branch=main", super)
	git("-C", super, "remote", "add", "origin", "https://example.com/team/super.git")
	if err := os.WriteFile(filepath.Join(super, "README.md"), []byte("super\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", super, "add", "README.md")
	git("-C", super, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial super")
	git("-C", super, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "sub")
	git("-C", super, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add submodule")
	git("-C", sub, "remote", "set-url", "origin", "https://example.com/team/sub.git")

	superRepo, err := gitinfo.Find(super)
	if err != nil {
		t.Fatalf("gitinfo.Find(super): %v", err)
	}
	subRepo, err := gitinfo.Find(sub)
	if err != nil {
		t.Fatalf("gitinfo.Find(sub): %v", err)
	}
	if superRepo.Worktree == subRepo.Worktree || superRepo.RemoteURL == subRepo.RemoteURL {
		t.Fatalf("expected distinct checkouts: super=%+v sub=%+v", superRepo, subRepo)
	}
	return super, sub
}

func rewriteClaudeFixture(t *testing.T, fixture, event, dir string) ([]byte, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "claude", fixture))
	if err != nil {
		t.Fatal(err)
	}
	captured, err := Decode(ClientClaude, event, raw)
	if err != nil {
		t.Fatal(err)
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	payload = rewriteCapturedPaths(payload, captured.CWD, filepath.ToSlash(dir))
	out, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return out, captured.SessionID
}

// TestALostSessionKeepsItsPlaceThroughTheRealHook verifies ADR 049 test 13: a session starts
// in a superproject, its lease expires, and the next hook event comes from the submodule as a
// prompt or as a shell command.
func TestALostSessionKeepsItsPlaceThroughTheRealHook(t *testing.T) {
	for _, nextEvent := range []string{"prompt", "shell"} {
		t.Run(nextEvent, func(t *testing.T) {
			ctx := t.Context()
			super, sub := superprojectWithSubmodule(t)
			clock := &hookClock{wall: time.Unix(1_800_000_000, 0)}
			db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			srv := httptest.NewUnstartedServer(nil)
			srv.Config.Handler = hub.New(db, "secret", []string{srv.Listener.Addr().String()})
			srv.Start()
			defer srv.Close()

			token := tokenFile(t)
			getenv := func(key string) string {
				switch key {
				case "IRIS_TOKEN_FILE":
					return token
				case "IRIS_HUB_URL":
					return srv.URL
				}
				return ""
			}
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
			mem := pinnedSessions(getenv)
			const pid = 500
			const startMS = int64(5_000_000)

			runHook := func(fixture, event, dir string, procStart int64) (Output, string) {
				t.Helper()
				body, sessionID := rewriteClaudeFixture(t, fixture, event, dir)
				out := (Runner{
					ClientName: "claude", EventName: event, Stdin: bytes.NewReader(body),
					Getenv: getenv, Hub: client, Memory: mem,
					Host: func() string { return "testhost" },
					Ancestor: func() (proc.Ancestor, error) {
						return proc.Ancestor{PID: pid, StartMS: procStart, Name: "claude"}, nil
					},
					ShellDeadline: 30 * time.Second, after: never, logAfter: never,
				}).Run()
				if out.Exit != 0 || len(out.Stderr) != 0 {
					t.Fatalf("%s exit=%d stderr=%q stdout=%q", event, out.Exit, out.Stderr, out.Stdout)
				}
				var decision hookOut
				if err := json.Unmarshal(out.Stdout, &decision); err != nil {
					t.Fatalf("%s invalid JSON %q: %v", event, out.Stdout, err)
				}
				if decision.HookSpecificOutput.PermissionDecision == "deny" {
					t.Fatalf("%s denied unexpectedly: %s", event, out.Stdout)
				}
				return out, sessionID
			}

			startOut, sessionID := runHook("SessionStart.json", "SessionStart", super, startMS)
			if !strings.Contains(string(startOut.Stdout), "claude-testhost-super") {
				t.Fatalf("SessionStart did not name superproject agent: %s", startOut.Stdout)
			}
			first, err := client.Bind(ctx, hubclient.BindRequest{
				Client: "claude", Host: "testhost", SessionID: sessionID, SuccessionProof: true,
			})
			if err != nil {
				t.Fatalf("bind after SessionStart: %v", err)
			}
			if first.Generation != 1 || first.Worktree == "" {
				t.Fatalf("unexpected initial Execution: %+v", first)
			}

			superRepo, err := gitinfo.Find(super)
			if err != nil {
				t.Fatal(err)
			}
			sender, err := client.RegisterSession(ctx, hubclient.SessionRequest{
				Client: "codex", Host: "testhost", SessionID: "sender",
				CWD: super, Worktree: superRepo.Worktree, WorktreeID: superRepo.WorktreeID,
				CommonDir: superRepo.CommonDir, RemoteURL: superRepo.RemoteURL,
				RootCommit: superRepo.RootCommit, Branch: superRepo.Branch, Source: "hook",
			})
			if err != nil {
				t.Fatalf("register sender: %v", err)
			}
			if sender.RepositoryID != first.RepositoryID {
				t.Fatalf("sender repository = %q, want %q", sender.RepositoryID, first.RepositoryID)
			}
			if err := client.Do(ctx, "POST", "/v1/messages", map[string]any{
				"execution_id": sender.ExecutionID, "generation": sender.Generation,
				"key": "waiting-mail", "to": []string{first.Agent.Name}, "body": "waiting after loss",
			}, nil); err != nil {
				t.Fatalf("send waiting mail: %v", err)
			}

			// Expire the 15-minute hook lease.
			clock.advance(16 * time.Minute)

			if nextEvent == "prompt" {
				out, _ := runHook("UserPromptSubmit.json", "UserPromptSubmit", sub, startMS+1000)
				if !strings.Contains(string(out.Stdout), "1 unread message") {
					t.Fatalf("prompt after loss did not surface waiting mail: %s", out.Stdout)
				}
			} else {
				runHook("PreToolUse-bash.json", "PreToolUse", sub, startMS+1000)
				if err := os.WriteFile(filepath.Join(sub, "sub.txt"), []byte("changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
				runHook("PostToolUse-bash.json", "PostToolUse", sub, startMS+1000)
			}

			next, err := client.Bind(ctx, hubclient.BindRequest{
				Client: "claude", Host: "testhost", SessionID: sessionID, SuccessionProof: true,
			})
			if err != nil {
				t.Fatalf("bind after %s in submodule: %v", nextEvent, err)
			}
			if next.ExecutionID == first.ExecutionID || next.Generation != 2 {
				t.Fatalf("expected generation 2 replacement:\nfirst=%+v\nnext=%+v", first, next)
			}
			if next.RepositoryID != first.RepositoryID || next.Agent.Name != first.Agent.Name || next.Worktree != first.Worktree {
				t.Fatalf("session lost its superproject place:\nfirst=%+v\nnext=%+v", first, next)
			}

			overview, err := db.Call(ctx, "ui_overview", store.Request{})
			if err != nil {
				t.Fatalf("ui_overview: %v", err)
			}
			repos := overview["repositories"].([]map[string]any)
			if len(repos) != 1 || repos[0]["id"] != first.RepositoryID {
				t.Fatalf("submodule event changed repositories: %+v", repos)
			}
			agents := overview["agents"].([]map[string]any)
			if len(agents) != 2 {
				t.Fatalf("submodule event created an extra agent: %+v", agents)
			}

			var inbox struct {
				Deliveries []struct {
					Body string `json:"body"`
				} `json:"deliveries"`
			}
			inboxURL := "/v1/inbox?execution_id=" + url.QueryEscape(next.ExecutionID) + "&generation=2"
			if err := client.Do(ctx, "GET", inboxURL, nil, &inbox); err != nil {
				t.Fatalf("inbox: %v", err)
			}
			if len(inbox.Deliveries) != 1 || inbox.Deliveries[0].Body != "waiting after loss" {
				t.Fatalf("waiting mail did not arrive: %+v", inbox)
			}

			if nextEvent == "shell" {
				var claims struct{ Claims []hubclient.Claim }
				if err := client.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(first.RepositoryID), nil, &claims); err != nil {
					t.Fatalf("claims: %v", err)
				}
				if len(claims.Claims) != 0 {
					t.Fatalf("submodule shell change took a claim in the superproject: %+v", claims.Claims)
				}
			}

			failures, err := ReadRecentFailures(token, 20)
			if err != nil || len(failures) != 0 {
				t.Fatalf("hook logged failures: %+v %v", failures, err)
			}

			// A separate session registering in the submodule must get its own repository,
			// proving the superproject learned no alias from the post-loss submodule event.
			subRepo, err := gitinfo.Find(sub)
			if err != nil {
				t.Fatal(err)
			}
			otherInSub, err := client.RegisterSession(ctx, hubclient.SessionRequest{
				Client: "codex", Host: "testhost", SessionID: "other-in-sub",
				CWD: sub, Worktree: subRepo.Worktree, WorktreeID: subRepo.WorktreeID,
				CommonDir: subRepo.CommonDir, RemoteURL: subRepo.RemoteURL,
				RootCommit: subRepo.RootCommit, Branch: subRepo.Branch, Source: "hook",
			})
			if err != nil {
				t.Fatalf("register other session in submodule: %v", err)
			}
			if otherInSub.RepositoryID == first.RepositoryID {
				t.Fatalf("superproject learned submodule alias: both resolved to %q", first.RepositoryID)
			}
		})
	}
}
