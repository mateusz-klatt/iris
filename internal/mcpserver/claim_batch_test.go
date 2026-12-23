package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type batchTestClock struct {
	mu   sync.Mutex
	wall time.Time
	tick int64
}

func (c *batchTestClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.wall }
func (c *batchTestClock) Tick() int64    { c.mu.Lock(); defer c.mu.Unlock(); return c.tick }

func (c *batchTestClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall, c.tick = c.wall.Add(d), c.tick+d.Milliseconds()
}

type batchHubConfig struct {
	url, token string
}

func (c batchHubConfig) HubURL() string         { return c.url }
func (c batchHubConfig) Token() (string, error) { return c.token, nil }

func connectBatchResolver(t *testing.T, resolver *binding.Resolver) *mcp.ClientSession {
	t.Helper()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := New(resolver).Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestTheClaimToolSupportsBatchClaimsAndOlderHubRefusal(t *testing.T) {
	root := superproject(t)
	// Add a second file in frontend so two paths in one submodule collapse into one group.
	if err := os.WriteFile(filepath.Join(root, "frontend", "src", "y.ts"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree, _ := json.Marshal(root)

	// 1. An opted answer from an older hub names succession_proof but not batch_claims, so the
	// tool refuses locally without contacting the hub.
	older := &fakeHub{
		reply: `{"fence":1,"token":"t","expires_at":null}`,
		bind:  fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"session_id":"s","capabilities":["shell_scope","file_claims","succession_proof"],"hook_seen":true,"prior_execution_id":null,"creation_source":null,"creation_proof":null,"lease_ms":60000}`, worktree),
	}
	olderSess, olderResolver := lostSession(t, older, "claude", map[string]string{"IRIS_EXECUTION": "ex"})
	olderResolver.SuccessionEnabled = func(context.Context) bool { return true }
	out, failed := use(t, olderSess, "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "a.go"}, {"kind": "exact", "path": "b.go"}},
	})
	// The refusal points to an upgrade or one prefix claim, and never tells the agent to claim
	// path by path, which would not be all-or-nothing.
	if text := fmt.Sprint(out); !failed || !strings.Contains(text, "older") || !strings.Contains(text, "unsupported") || !strings.Contains(text, "prefix claim") || strings.Contains(text, "individually") || len(older.calls) != 0 {
		t.Fatalf("expected unsupported refusal with 0 hub calls, got out=%v failed=%v calls=%v", out, failed, older.calls)
	}

	// Single-path claim still works unchanged on an older hub (byte-compatible).
	if out, failed := use(t, olderSess, "claim", map[string]any{"kind": "exact", "path": "a.go", "key": "single-old"}); failed {
		t.Fatalf("single claim on older hub failed: %v", out)
	}
	single := older.last(t)
	if single.path != "/v1/claims" || single.body["kind"] != "exact" || single.body["path"] != "a.go" || single.body["claims"] != nil {
		t.Fatalf("single claim body changed: %s %v", single.path, single.body)
	}

	// 1b. An un-opted binding gets the frozen list, which never names batch_claims, so it cannot
	// tell an older hub apart. It calls the route, and the older hub's unknown API route is the
	// same plain refusal, with one call and no claim made path by path.
	unopted := &fakeHub{
		status: http.StatusNotFound,
		reply:  `{"error":{"code":"not_found","message":"unknown API route"}}`,
		bind:   fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims"]}`, worktree),
	}
	unOut, unFailed := use(t, connect(t, unopted), "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "a.go"}, {"kind": "exact", "path": "b.go"}},
	})
	if unErr, _ := unOut["error"].(map[string]any); !unFailed || unErr["code"] != "unsupported" || len(unopted.calls) != 1 || unopted.last(t).path != "/v1/claims/batch" {
		t.Fatalf("un-opted older hub: out=%v failed=%v calls=%v", unOut, unFailed, unopted.calls)
	}

	// 2. Rolled-back hub that advertised batch_claims on bind but answers 404 unknown API route maps to unsupported with key.
	rolledBack := &fakeHub{
		status: http.StatusNotFound,
		reply:  `{"error":{"code":"not_found","message":"unknown API route"}}`,
		bind:   fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims","batch_claims"]}`, worktree),
	}
	rbOut, rbFailed := use(t, connect(t, rolledBack), "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "a.go"}},
		"key":    "rb-key",
	})
	rbErr := rbOut["error"].(map[string]any)
	if !rbFailed || rbErr["code"] != "unsupported" || rbErr["details"].(map[string]any)["key"] != "rb-key" {
		t.Fatalf("rolled back hub: %v", rbOut)
	}

	// 3. Capable hub sends own-repo + grouped submodule claims, own-only, and submodule-only on POST /v1/claims/batch.
	capable := &fakeHub{
		reply: `{"claims":[{"repository_id":"rp","kind":"exact","path":"README.md","fence":1,"token":"t1","expires_at":null},{"repository_id":"rp_fe","kind":"exact","path":"src/x.ts","fence":2,"token":"t2","expires_at":null},{"repository_id":"rp_fe","kind":"prefix","path":"src/y.ts","fence":3,"token":"t3","expires_at":null}]}`,
		bind:  fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims","batch_claims"]}`, worktree),
	}
	sess := connect(t, capable)
	out, failed = use(t, sess, "claim", map[string]any{
		"claims": []map[string]any{
			{"kind": "exact", "path": "README.md"},
			{"kind": "exact", "path": "frontend/src/x.ts"},
			{"kind": "prefix", "path": "frontend/src/y.ts"},
		},
		"ttl_s":     60,
		"repo_wide": false,
	})
	if failed || out["key"] == "" {
		t.Fatalf("capable batch failed: out=%v failed=%v", out, failed)
	}
	got := capable.last(t)
	if got.path != "/v1/claims/batch" || got.body["ttl_s"] != float64(60) || got.body["key"] != out["key"] {
		t.Fatalf("unexpected request: %s %v", got.path, got.body)
	}
	ownClaims := got.body["claims"].([]any)
	groups := got.body["groups"].([]any)
	if len(ownClaims) != 1 || len(groups) != 1 {
		t.Fatalf("expected 1 own claim and 1 group, got own=%v groups=%v", ownClaims, groups)
	}
	group := groups[0].(map[string]any)
	if group["prefix"] != "frontend" || len(group["claims"].([]any)) != 2 {
		t.Fatalf("unexpected group: %v", group)
	}

	// Own-only batch omits groups; submodule-only batch omits claims.
	if out, failed := use(t, sess, "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "README.md"}, {"kind": "prefix", "path": "docs/"}},
	}); failed {
		t.Fatalf("own-only batch failed: %v", out)
	}
	ownOnly := capable.last(t)
	if ownOnly.body["groups"] != nil || len(ownOnly.body["claims"].([]any)) != 2 {
		t.Fatalf("own-only body: %v", ownOnly.body)
	}
	if out, failed := use(t, sess, "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "frontend/src/x.ts"}},
	}); failed {
		t.Fatalf("submodule-only batch failed: %v", out)
	}
	subOnly := capable.last(t)
	if subOnly.body["claims"] != nil || len(subOnly.body["groups"].([]any)) != 1 {
		t.Fatalf("submodule-only body: %v", subOnly.body)
	}

	// 4. Local validation errors make zero hub calls.
	capable.calls = nil
	for _, bad := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"kind": "exact", "path": "a.go", "claims": []map[string]any{{"kind": "exact", "path": "b.go"}}}, "not both"},
		{map[string]any{"claims": []map[string]any{}}, "at least one"},
	} {
		errOut, isErr := use(t, sess, "claim", bad.args)
		if !isErr || !strings.Contains(fmt.Sprint(errOut), bad.want) {
			t.Fatalf("%v: got %v, want %q", bad.args, errOut, bad.want)
		}
	}
	if len(capable.calls) != 0 {
		t.Fatalf("validation errors made hub calls: %v", capable.calls)
	}

	// Outside-git session refuses batch claims locally.
	outHub := &fakeHub{
		reply: `{}`,
		bind:  `{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":"/nowhere","capabilities":["shell_scope","file_claims","batch_claims"],"outside_git":true}`,
	}
	outRes, outFailed := use(t, connect(t, outHub), "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "a.go"}},
	})
	if !outFailed || !strings.Contains(fmt.Sprint(outRes), "outside_git") || len(outHub.calls) != 0 {
		t.Fatalf("outside git batch: %v %v calls=%v", outRes, outFailed, outHub.calls)
	}

	// Absent worktree refuses batch claims locally without hitting the hub.
	gone, _ := json.Marshal(filepath.Join(t.TempDir(), "gone"))
	goneHub := &fakeHub{
		reply: `{}`,
		bind:  fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims","batch_claims"]}`, gone),
	}
	goneRes, goneFailed := use(t, connect(t, goneHub), "claim", map[string]any{
		"claims": []map[string]any{{"kind": "exact", "path": "frontend/src/x.ts"}},
	})
	if !goneFailed || !strings.Contains(fmt.Sprint(goneRes), "not a directory") || len(goneHub.calls) != 0 {
		t.Fatalf("absent worktree batch: %v %v calls=%v", goneRes, goneFailed, goneHub.calls)
	}
}

func TestTheClaimToolBatchEndToEndWithRealHub(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), &batchTestClock{wall: time.Unix(1800000000, 0), tick: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()

	c := &hubclient.Client{Config: batchHubConfig{url: srv.URL, token: "secret"}}
	root := superproject(t)
	otherRoot := t.TempDir()

	regA, err := c.RegisterSession(t.Context(), hubclient.SessionRequest{
		Client: "codex", Host: "host", SessionID: "s-a", CWD: root, Worktree: root,
		RemoteURL: "https://example.com/super.git", RootCommit: "super-root", Branch: "main", Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	regC, err := c.RegisterSession(t.Context(), hubclient.SessionRequest{
		Client: "codex", Host: "host", SessionID: "s-c", CWD: otherRoot, Worktree: otherRoot,
		RemoteURL: "https://example.com/super.git", RootCommit: "super-root", Branch: "other", Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}

	resA := &binding.Resolver{Hub: c, Client: "codex", Host: "host", CWD: root, Getenv: func(string) string { return "" }, Grace: time.Millisecond}
	sessA := connectBatchResolver(t, resA)

	// s-c claims conflict.go first.
	resC := &binding.Resolver{Hub: c, Client: "codex", Host: "host", CWD: otherRoot, Getenv: func(string) string { return "" }, Grace: time.Millisecond}
	sessC := connectBatchResolver(t, resC)
	if out, failed := use(t, sessC, "claim", map[string]any{"execution": regC.ExecutionID, "kind": "exact", "path": "conflict.go"}); failed {
		t.Fatal(out)
	}

	// s-a tries batch [free.go, conflict.go] -> 409 conflict and free.go stays unclaimed.
	refused, failed := use(t, sessA, "claim", map[string]any{
		"execution": regA.ExecutionID,
		"claims": []map[string]any{
			{"kind": "exact", "path": "free.go"},
			{"kind": "exact", "path": "conflict.go"},
		},
	})
	if !failed || refused["error"].(map[string]any)["code"] != "conflict" {
		t.Fatalf("expected conflict, got %v", refused)
	}

	// s-a claims free.go + frontend/src/x.ts in one batch, replays with returned key, then releases individually.
	args := map[string]any{
		"execution": regA.ExecutionID,
		"claims": []map[string]any{
			{"kind": "exact", "path": "free.go"},
			{"kind": "prefix", "path": "frontend/src/"},
		},
	}
	granted, failed := use(t, sessA, "claim", args)
	if failed {
		t.Fatalf("batch grant failed: %v", granted)
	}
	claims := granted["claims"].([]any)
	if len(claims) != 2 {
		t.Fatalf("got %d claims, want 2: %v", len(claims), granted)
	}
	args["key"] = granted["key"]
	replayed, failed := use(t, sessA, "claim", args)
	if failed || fmt.Sprint(replayed["claims"]) != fmt.Sprint(granted["claims"]) {
		t.Fatalf("replay mismatch: %v vs %v (failed=%v)", replayed, granted, failed)
	}
	first := claims[0].(map[string]any)
	if relOut, relFailed := use(t, sessA, "release", map[string]any{
		"execution": regA.ExecutionID,
		"fence":     first["fence"],
		"token":     first["token"],
	}); relFailed {
		t.Fatalf("release failed: %v", relOut)
	}
}
