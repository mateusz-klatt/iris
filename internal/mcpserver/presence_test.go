package mcpserver

import (
	"context"
	"encoding/json"
	"github.com/mateusz-klatt/iris/internal/tone"
	"net/http/httptest"
	"path/filepath"
	"slices"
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

func TestSetAgentPresenceExposesValidTonesOnlyInItsSchemaAndValidationError(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(db, "token", []string{srv.Listener.Addr().String()})
	srv.Start()
	t.Cleanup(srv.Close)

	repo := t.TempDir()
	ctx := context.Background()
	hc := &hubclient.Client{Config: config{srv.URL}}
	sess, err := hc.RegisterSession(ctx, hubclient.SessionRequest{
		Client: "claude", SessionID: "presence-tones", Host: "host", CWD: repo, Worktree: repo,
		RemoteURL: "https://example.invalid/team/iris.git", RootCommit: "root", Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	resolver := &binding.Resolver{
		Hub: hc, Client: "claude", Host: "host", CWD: repo,
		Getenv: func(key string) string {
			if key == "IRIS_EXECUTION" {
				return sess.ExecutionID
			}
			return ""
		},
	}
	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := New(resolver).Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	wantTones := tone.Names()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var presenceSchema map[string]any
	for _, tool := range list.Tools {
		rawSchema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name == "set_agent_presence" {
			if err := json.Unmarshal(rawSchema, &presenceSchema); err != nil {
				t.Fatal(err)
			}
			continue
		}
		// No other MCP tool schema or description may expose label or tone.
		var decoded struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(rawSchema, &decoded); err != nil {
			t.Fatal(err)
		}
		if _, hasLabel := decoded.Properties["label"]; hasLabel {
			t.Fatalf("%s exposed label in input schema", tool.Name)
		}
		if _, hasTone := decoded.Properties["tone"]; hasTone {
			t.Fatalf("%s exposed tone in input schema", tool.Name)
		}
	}
	if presenceSchema == nil {
		t.Fatal("set_agent_presence missing from ListTools")
	}
	props := presenceSchema["properties"].(map[string]any)
	toneProp := props["tone"].(map[string]any)
	toneDesc, _ := toneProp["description"].(string)
	enumAny, _ := toneProp["enum"].([]any)
	enumValues := make([]string, 0, len(enumAny))
	for _, v := range enumAny {
		s, _ := v.(string)
		enumValues = append(enumValues, s)
	}
	for _, name := range wantTones {
		if !strings.Contains(toneDesc, name) {
			t.Fatalf("tone description %q missing %q", toneDesc, name)
		}
		var inEnum bool
		for _, item := range enumValues {
			if item == name {
				inEnum = true
			}
		}
		if !inEnum {
			t.Fatalf("tone enum %v missing %q", enumValues, name)
		}
	}
	var hasEmpty bool
	for _, item := range enumValues {
		if item == "" {
			hasEmpty = true
		}
	}
	if !hasEmpty || len(enumValues) != len(wantTones)+1 {
		t.Fatalf("tone enum must contain empty clear value plus %d tones, got %v", len(wantTones), enumValues)
	}
	if !slices.Equal(enumValues, append([]string{""}, wantTones...)) {
		t.Fatalf("tone enum order %v != %v", enumValues, append([]string{""}, wantTones...))
	}
	if !strings.Contains(toneDesc, strings.Join(wantTones, ", ")) {
		t.Fatalf("tone description %q does not preserve canonical order %v", toneDesc, wantTones)
	}

	// Store a secret label and valid tone first, then send an invalid tone:
	// the error lists all 12 valid tones without echoing the untrusted input or stored values.
	const secret = "ZebraLabel557"
	if out, failed := use(t, session, "set_agent_presence", map[string]any{"label": secret, "tone": "sparkle"}); failed {
		t.Fatal(out)
	}
	badInput := "UntrustedToneInput999"
	errOut, failed := use(t, session, "set_agent_presence", map[string]any{"tone": badInput})
	rawErr, _ := json.Marshal(errOut)
	if !failed {
		t.Fatalf("expected invalid tone to fail, got %s", rawErr)
	}
	if strings.Contains(string(rawErr), secret) || strings.Contains(string(rawErr), badInput) {
		t.Fatalf("validation error leaked stored label or echoed untrusted tone: %s", rawErr)
	}
	for _, name := range wantTones {
		if !strings.Contains(string(rawErr), name) {
			t.Fatalf("hub validation error %s missing tone %q", rawErr, name)
		}
	}
}
