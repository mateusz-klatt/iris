package hook

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestHookRegistrationWithLargeClaimList(t *testing.T) {
	root := gitRepo(t)
	repo, err := gitinfo.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	srv := httptest.NewUnstartedServer(nil)
	h := hub.New(db, "secret", []string{srv.Listener.Addr().String()})
	var leanRegistrations atomic.Int32
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sessions" && r.Header.Get(hubclient.OmitSessionListsHeader) == "true" {
			leanRegistrations.Add(1)
		}
		h.ServeHTTP(w, r)
	})
	srv.Start()
	t.Cleanup(srv.Close)
	client := &hubclient.Client{Config: hubURL(srv.URL)}
	ctx := t.Context()
	holder, err := client.RegisterSession(ctx, hubclient.SessionRequest{
		Client: "codex", SessionID: "holder", Host: "testhost", CWD: root, Worktree: root,
		WorktreeID: repo.WorktreeID, CommonDir: repo.CommonDir, RootCommit: repo.RootCommit, Branch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Do(ctx, "POST", "/v1/claims", map[string]any{
		"execution_id": holder.ExecutionID, "generation": holder.Generation, "key": "shared", "kind": "exact", "path": "src/a.go",
	}, nil); err != nil {
		t.Fatal(err)
	}
	getenv := failureEnv(t)
	run := func(name, payload string) Output {
		return Runner{
			ClientName: "claude", EventName: name, Stdin: strings.NewReader(payload),
			Hub: client, Getenv: getenv, after: never, lockClock: stands, Host: func() string { return "testhost" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		}.Run()
	}
	start := fmt.Sprintf(`{"session_id":"s1","cwd":%q}`, root)
	var editor hubclient.SessionResponse
	t.Run("small response keeps the original output", func(t *testing.T) {
		sess, err := client.RegisterSession(ctx, hubclient.SessionRequest{
			Client: "claude", SessionID: "s1", Host: "testhost", CWD: root, Worktree: root,
			WorktreeID: repo.WorktreeID, CommonDir: repo.CommonDir, RootCommit: repo.RootCommit, Source: "hook",
		})
		if err != nil {
			t.Fatal(err)
		}
		editor = sess
		want := fmt.Sprintf("Iris handle: %s (%s).\nUnread messages: 0.\n%sPeers:\n- %s (codex, active, branch main)\n"+
			"Claims:\n- src/a.go held by %s (explicit). The claim has no fixed expiry and may end if the holder stops renewing.\n%s",
			sess.Handle, sess.Agent.Name, guard.Hint, holder.Agent.Name, holder.Agent.Name, contextTail)
		out := run("SessionStart", start)
		if expected := Encode(Event{Client: ClientClaude, Kind: KindSessionStart}, Decision{Action: ActionAllow, Context: want}); string(out.Stdout) != string(expected.Stdout) || out.Exit != expected.Exit || string(out.Stderr) != string(expected.Stderr) {
			t.Fatalf("output = %+v, want %s", out, expected.Stdout)
		}
	})
	paths := make([]string, 420)
	for i := range paths {
		paths[i] = fmt.Sprintf("bulk/%03d/", i) + strings.Repeat(strings.Repeat("a", 224)+"/", 12) + "file"
	}
	if len(strings.Join(paths, "")) <= 1<<20 {
		t.Fatal("claim paths alone must exceed the response limit")
	}
	// Seed in one store call so the test uses real claims without a large number of HTTP requests.
	if out, err := db.Call(ctx, "touch", store.Request{ExecutionID: holder.ExecutionID, Generation: int64(holder.Generation), ToolCallID: "bulk", Paths: paths}); err != nil || out["action"] != "allow" {
		t.Fatalf("seeding claims failed: %v", err)
	}
	t.Run("pre-edit still denies the held file", func(t *testing.T) {
		before := leanRegistrations.Load()
		out := run("PreToolUse", editPayload(ClientClaude, root))
		if !denied(ClientClaude, out) || !strings.Contains(string(out.Stdout), "src/a.go is held by "+holder.Agent.Name) {
			t.Fatalf("held edit was not denied: stdout=%s stderr=%s exit=%d", out.Stdout, out.Stderr, out.Exit)
		}
		if leanRegistrations.Load() == before {
			t.Fatal("pre-edit registration did not ask the hub to omit the lists")
		}
	})
	t.Run("session start describes the incomplete list", func(t *testing.T) {
		out := run("SessionStart", start)
		if out.Exit != 0 || !json.Valid(out.Stdout) || !strings.Contains(string(out.Stdout), "list is incomplete") || !strings.Contains(string(out.Stdout), "Iris console") {
			t.Fatalf("missing usable SessionStart context: stdout=%s stderr=%s exit=%d", out.Stdout, out.Stderr, out.Exit)
		}
	})
	t.Run("legacy clients decode the bounded arrays", func(t *testing.T) {
		// Older clients use encoding/json with slices and do not know the omission fields.
		var legacy struct {
			ExecutionID string            `json:"execution_id"`
			Peers       []hubclient.Peer  `json:"peers"`
			Claims      []hubclient.Claim `json:"claims"`
		}
		req := hubclient.SessionRequest{Client: "claude", SessionID: "s1", Host: "testhost", CWD: root, Worktree: root, Source: "hook"}
		if err := client.Do(ctx, http.MethodPost, "/v1/sessions", req, &legacy); err != nil || legacy.ExecutionID != editor.ExecutionID || len(legacy.Peers) != 2 || len(legacy.Claims) == 0 || len(legacy.Claims) >= len(paths)+1 || legacy.Claims[0].Path != "src/a.go" {
			t.Fatalf("expected legacy arrays with the first claim and bounded size: execution=%q, peers=%d, claims=%d, error=%v", legacy.ExecutionID, len(legacy.Peers), len(legacy.Claims), err)
		}
	})
	t.Run("explicit claim still receives a conflict error", func(t *testing.T) {
		err := client.Do(ctx, "POST", "/v1/claims", map[string]any{
			"execution_id": editor.ExecutionID, "generation": editor.Generation, "key": "repo-wide", "kind": "prefix", "repo_wide": true,
		}, nil)
		var refusal *hubclient.Error
		if !errors.As(err, &refusal) || refusal.Code != "conflict" {
			t.Fatalf("expected the hub's conflict error, got %v", err)
		}
		var details struct {
			Conflicts []struct {
				Claimed string `json:"claimed_path"`
			} `json:"conflicts"`
			Omitted int `json:"conflicts_omitted"`
		}
		raw, ok := refusal.Details.(json.RawMessage)
		if !ok {
			t.Fatalf("expected JSON details, got %T", refusal.Details)
		}
		if err := json.Unmarshal(raw, &details); err != nil || len(details.Conflicts) == 0 || details.Conflicts[0].Claimed != "src/a.go" || details.Omitted <= 0 || details.Omitted+len(details.Conflicts) != len(paths)+1 {
			t.Fatalf("expected the first conflict and a count of the rest, got %d conflicts and %d omitted: %v", len(details.Conflicts), details.Omitted, err)
		}
	})
}
