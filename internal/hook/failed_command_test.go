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

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

const failedCommandRemote = "https://example.com/team/failed.git"

// failedCommand replays the capture of a command that wrote b.txt and then failed, in a real
// checkout and against a real hub.
type failedCommand struct {
	t       *testing.T
	client  Client
	raw     []byte
	fired   string // the event that the client sent for it
	session string
	root    string
	getenv  func(string) string
	hub     *hubclient.Client
}

func newFailedCommand(t *testing.T, client Client, fixture string) *failedCommand {
	t.Helper()
	root := t.TempDir()
	for _, args := range [][]string{{"init", "--initial-branch=main", root}, {"-C", root, "remote", "add", "origin", failedCommandRemote}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	t.Cleanup(server.Close)
	token := tokenFile(t)
	getenv := func(key string) string {
		switch key {
		case "IRIS_TOKEN_FILE":
			return token
		case "IRIS_HUB_URL":
			return server.URL
		}
		return ""
	}
	raw, err := os.ReadFile(filepath.Join("testdata", string(client), fixture))
	if err != nil {
		t.Fatal(err)
	}
	fired := argvEvent(string(client), fixture)
	captured, err := Decode(client, fired, raw)
	if err != nil {
		t.Fatal(err)
	}
	var payload any
	if err = json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(rewriteCapturedPaths(payload, captured.CWD, filepath.ToSlash(root))); err != nil {
		t.Fatal(err)
	}
	return &failedCommand{
		t: t, client: client, raw: raw, fired: fired, session: captured.SessionID, root: root, getenv: getenv,
		hub: &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}},
	}
}

// run fires one event for the command and wants the hook to do its work without a failure. No
// deadline is under test here, so none applies.
func (f *failedCommand) run(event string) Output {
	f.t.Helper()
	out := Runner{
		ClientName: string(f.client), EventName: event, Stdin: bytes.NewReader(f.raw), Getenv: f.getenv, Hub: f.hub,
		Host:          func() string { return "testhost" },
		Ancestor:      func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		ShellDeadline: time.Hour, after: never, logAfter: never, lockClock: stands,
	}.Run()
	failures, err := ReadRecentFailures(f.getenv("IRIS_TOKEN_FILE"), 10)
	if err != nil || len(failures) != 0 || out.Exit != 0 {
		f.t.Fatalf("%s: exit %d, stdout %s, stderr %s, failures %+v, log error %v", event, out.Exit, out.Stdout, out.Stderr, failures, err)
	}
	return out
}

// write does what the captured command did before it failed.
func (f *failedCommand) write() {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("probe\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// claims lists what the hub holds in the session's repository, and names the session's agent.
func (f *failedCommand) claims() ([]hubclient.Claim, string) {
	f.t.Helper()
	ctx := context.Background()
	bound, err := f.hub.Bind(ctx, hubclient.BindRequest{Client: string(f.client), Host: "testhost", SessionID: f.session})
	if err != nil {
		f.t.Fatal(err)
	}
	var list struct{ Claims []hubclient.Claim }
	if err = f.hub.Do(ctx, "GET", "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &list); err != nil {
		f.t.Fatal(err)
	}
	return list.Claims, bound.Agent.Name
}

// A command that changes a file and then fails has done work like any other, so its session holds
// the file afterwards (#1011). Each capture runs under the event that its client fired: Claude Code
// has one of its own for a failure, Codex and Antigravity send the ordinary one. A client that
// fired both would still get one claim.
func TestTheFilesOfAFailedCommandAreClaimedOnce(t *testing.T) {
	for client, fixture := range map[Client]string{
		ClientClaude:      "PostToolUseFailure-bash-2.1.358.json",
		ClientCodex:       "PostToolUse-bash-failed-0.180.0.json",
		ClientAntigravity: "post_tool_use_command_failed_1.6.4.json",
	} {
		t.Run(string(client), func(t *testing.T) {
			f := newFailedCommand(t, client, fixture)
			f.run("PreToolUse")
			if held, _ := f.claims(); len(held) != 0 {
				t.Fatalf("claims before the command: %+v", held)
			}
			f.write()
			f.run(f.fired)
			held, agent := f.claims()
			if len(held) != 1 || held[0].Path != "b.txt" || held[0].Origin != "auto" || held[0].Holder != agent {
				t.Fatalf("claims after the failed command: %+v, want b.txt held by %s", held, agent)
			}
			for _, event := range []string{"PostToolUse", "PostToolUseFailure"} {
				f.run(event)
				if again, _ := f.claims(); len(again) != 1 || again[0].Fence != held[0].Fence {
					t.Fatalf("a second event for the same command changed the claims from %+v to %+v", held, again)
				}
			}
		})
	}
}

// Claude Code shows the model a hook's context only under the name of the event that it fired. So
// the warning about a file that someone else holds has to name the failure event.
func TestAFailedCommandOnAHeldFileIsReportedUnderItsOwnEvent(t *testing.T) {
	f := newFailedCommand(t, ClientClaude, "PostToolUseFailure-bash-2.1.358.json")
	ctx := context.Background()
	holder, err := f.hub.RegisterSession(ctx, hubclient.SessionRequest{Client: "codex", SessionID: "holder", Host: "testhost", CWD: "/other", Worktree: "/other", RemoteURL: failedCommandRemote, Source: "hook"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.hub.Do(ctx, "POST", "/v1/claims", map[string]any{"execution_id": holder.ExecutionID, "generation": holder.Generation, "key": "hold", "kind": "exact", "path": "b.txt"}, nil); err != nil {
		t.Fatal(err)
	}
	f.run("PreToolUse")
	f.write()
	var answer hookOut
	if err = json.Unmarshal(f.run(f.fired).Stdout, &answer); err != nil {
		t.Fatal(err)
	}
	said := answer.HookSpecificOutput
	if said.HookEventName != "PostToolUseFailure" || !strings.Contains(said.AdditionalContext, "Shell edit detected") || !strings.Contains(said.AdditionalContext, "b.txt") {
		t.Fatalf("the failed write to a held file was not reported: %+v", said)
	}
	if held, _ := f.claims(); len(held) != 1 || held[0].Holder != holder.Agent.Name {
		t.Fatalf("claims after the failed command: %+v, want only the holder's", held)
	}
}
