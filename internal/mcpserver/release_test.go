package mcpserver

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestReleaseToolSchemaExplainsFenceAllAndTokenContract(t *testing.T) {
	session := connect(t, &fakeHub{})
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "release" {
			continue
		}
		for _, want := range []string{"fence", "all=true", "token", "validates"} {
			if !strings.Contains(tool.Description, want) {
				t.Fatalf("release description missing %q: %s", want, tool.Description)
			}
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("unexpected release InputSchema type %T", tool.InputSchema)
		}
		props, _ := schema["properties"].(map[string]any)
		for field, fragment := range map[string]string{
			"fence": "Required unless all is true",
			"token": "cannot be used without fence",
			"all":   "all live claims",
		} {
			prop, _ := props[field].(map[string]any)
			desc, _ := prop["description"].(string)
			if !strings.Contains(desc, fragment) {
				t.Fatalf("release property %q description %q missing %q", field, desc, fragment)
			}
		}
		return
	}
	t.Fatal("release tool was not listed")
}

// Passing token alone or omitting fence without all=true is refused with bad_request before
// calling the hub, so even an older hub cannot answer with a misleading conflict ("unknown fence").
func TestReleaseWithoutFenceOrAllIsRefusedBeforeHub(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"token only", map[string]any{"token": "stream:1:7:ex"}},
		{"empty args", map[string]any{}},
		{"zero fence", map[string]any{"fence": 0, "token": "stream:1:7:ex"}},
		{"negative fence", map[string]any{"fence": -3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHub{reply: `{}`}
			out, failed := use(t, connect(t, f), "release", tc.args)
			e, _ := out["error"].(map[string]any)
			msg, _ := e["message"].(string)
			if !failed || e["code"] != "bad_request" || !strings.Contains(msg, "fence") || !strings.Contains(msg, "all=true") {
				t.Fatalf("%s: got %v (failed=%v), want bad_request", tc.name, out, failed)
			}
			if len(f.calls) != 0 {
				t.Fatalf("%s: hub should not have been called, got %+v", tc.name, f.calls)
			}
		})
	}
}

// End-to-end MCP release against a real hub and store: token-only is refused with bad_request
// while keeping the claim live, fence+token releases that claim, and all=true releases all claims.
func TestReleaseEndToEndWithHubAndStore(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(db, "token", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()

	repoDir := t.TempDir()
	ctx := context.Background()
	hc := &hubclient.Client{Config: config{srv.URL}}
	sess, err := hc.RegisterSession(ctx, hubclient.SessionRequest{
		Client: "antigravity", SessionID: "conv-522", Host: "host",
		CWD: repoDir, Worktree: repoDir, CommonDir: filepath.Join(repoDir, ".git"),
		RemoteURL: "https://example.invalid/team/iris.git", RootCommit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Branch: "main", Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &binding.Resolver{
		Hub: hc, Client: "antigravity", Host: "host", CWD: repoDir,
		Getenv: func(k string) string {
			if k == "IRIS_EXECUTION" {
				return sess.ExecutionID
			}
			return ""
		},
	}

	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := New(resolver).Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	claimed, failed := use(t, client, "claim", map[string]any{"kind": "exact", "path": "a.go"})
	if failed {
		t.Fatalf("claim failed: %v", claimed)
	}
	fence := claimed["fence"]
	token := claimed["token"]

	// Token-only release fails with bad_request and leaves the claim intact.
	rejected, failed := use(t, client, "release", map[string]any{"token": token})
	if !failed || rejected["error"].(map[string]any)["code"] != "bad_request" {
		t.Fatalf("token-only release: got %v (failed=%v)", rejected, failed)
	}
	listed, failed := use(t, client, "claims", nil)
	if failed || len(listed["claims"].([]any)) != 1 {
		t.Fatalf("claim did not survive token-only release: %v (failed=%v)", listed, failed)
	}

	// Releasing with fence + token succeeds and clears the claim.
	if out, failed := use(t, client, "release", map[string]any{"fence": fence, "token": token}); failed {
		t.Fatalf("fence+token release failed: %v", out)
	}
	listed, failed = use(t, client, "claims", nil)
	if failed || len(listed["claims"].([]any)) != 0 {
		t.Fatalf("expected 0 claims after fence+token release: %v (failed=%v)", listed, failed)
	}

	// Claim again and release with all=true (fence and token are ignored when all=true).
	if out, failed := use(t, client, "claim", map[string]any{"kind": "exact", "path": "b.go"}); failed {
		t.Fatalf("second claim failed: %v", out)
	}
	if out, failed := use(t, client, "release", map[string]any{"all": true, "fence": 999999, "token": "ignored-token"}); failed {
		t.Fatalf("all=true release failed: %v", out)
	}
	listed, failed = use(t, client, "claims", nil)
	if failed || len(listed["claims"].([]any)) != 0 {
		t.Fatalf("expected 0 claims after all=true release: %v (failed=%v)", listed, failed)
	}
}
