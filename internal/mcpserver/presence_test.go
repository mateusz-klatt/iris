package mcpserver

import (
	"context"
	"encoding/json"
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

func TestAnotherAgentsLabelNeverReachesAnMCPResult(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(db, "token", []string{srv.Listener.Addr().String()})
	srv.Start()
	t.Cleanup(srv.Close)

	const secret = "ZebraLabel557"
	repoA, repoB := t.TempDir(), t.TempDir()
	ctx := context.Background()
	hc := &hubclient.Client{Config: config{srv.URL}}
	register := func(sessionID, repo string) hubclient.SessionResponse {
		t.Helper()
		sess, err := hc.RegisterSession(ctx, hubclient.SessionRequest{
			Client: "claude", SessionID: sessionID, Host: "host", CWD: repo, Worktree: repo,
			RemoteURL: "https://example.invalid/team/iris.git", RootCommit: "root", Source: "hook",
		})
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	first, second := register("presence-a", repoA), register("presence-b", repoB)
	open := func(execution, repo string) *mcp.ClientSession {
		t.Helper()
		resolver := &binding.Resolver{
			Hub: hc, Client: "claude", Host: "host", CWD: repo,
			Getenv: func(key string) string {
				if key == "IRIS_EXECUTION" {
					return execution
				}
				return ""
			},
		}
		serverSide, clientSide := mcp.NewInMemoryTransports()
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
	owner, other := open(first.ExecutionID, repoA), open(second.ExecutionID, repoB)
	saved, failed := use(t, owner, "set_agent_presence", map[string]any{"label": secret, "tone": "bell"})
	raw, _ := json.Marshal(saved)
	if failed || saved["saved"] != true || strings.Contains(string(raw), secret) {
		t.Fatalf("tool result: %s failed=%v", raw, failed)
	}
	sent, failed := use(t, owner, "send", map[string]any{"to": []string{second.Agent.Name}, "body": "hello", "key": "presence-mcp"})
	if failed {
		t.Fatal(sent)
	}
	messageID, _ := sent["message_id"].(string)
	for _, probe := range []struct {
		session *mcp.ClientSession
		tool    string
		args    map[string]any
	}{
		{other, "peers", nil},
		{other, "peers", map[string]any{"all": true}},
		{other, "inbox", nil},
		{other, "history", nil},
		{other, "thread", map[string]any{"thread_id": messageID}},
		{other, "read", map[string]any{"message_id": messageID}},
		{other, "claims", nil},
		{other, "whoami", nil},
		{owner, "whoami", nil},
	} {
		out, failed := use(t, probe.session, probe.tool, probe.args)
		encoded, _ := json.Marshal(out)
		if failed || strings.Contains(string(encoded), secret) {
			t.Fatalf("%s contained the label or failed: %s", probe.tool, encoded)
		}
	}
}

func TestPresenceOmissionAndClearingReachTheHubAsThemselves(t *testing.T) {
	f := &fakeHub{reply: `{"saved":true}`}
	out, failed := use(t, connect(t, f), "set_agent_presence", map[string]any{"label": ""})
	f.mu.Lock()
	calls := append([]seen(nil), f.calls...)
	f.mu.Unlock()
	var call seen
	for _, item := range calls {
		if item.path == "/v1/agents/presence" {
			call = item
		}
	}
	_, toneSent := call.body["tone"]
	if failed || out["saved"] != true || call.path != "/v1/agents/presence" || call.body["label"] != "" || toneSent {
		t.Fatalf("clear: %v %v", call, out)
	}
	if strings.Contains(f.reply, "Zebra") {
		t.Fatal(out)
	}
}
