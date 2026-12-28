package mcpserver

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// Sessions that share nothing but the computer agree on it through the tool and a real hub: two
// projects, a subagent, and a session outside git (ADR 056).
func TestSharedResourcesEndToEndWithRealHub(t *testing.T) {
	clock := &batchTestClock{wall: time.Unix(1800000000, 0), tick: 1000}
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()
	c := &hubclient.Client{Config: batchHubConfig{url: srv.URL, token: "secret"}}

	register := func(session, parent, project string) hubclient.SessionResponse {
		t.Helper()
		request := hubclient.SessionRequest{
			Client: "codex", Host: "home", SessionID: session, ParentSessionID: parent, CWD: "/work/" + project,
			Source: "hook", SuccessionProof: true,
		}
		send := c.RegisterOutsideSession
		if project != "" {
			send = c.RegisterSession
			request.Worktree, request.RemoteURL, request.RootCommit, request.Branch = request.CWD, "https://example.com/"+project+".git", project, "main"
		}
		registered, err := send(t.Context(), request)
		if err != nil {
			t.Fatal(session, err)
		}
		return registered
	}
	owner := register("s-owner", "", "one")
	helper := register("s-helper", "s-owner", "one")
	other := register("s-other", "", "two")
	outside := register("s-outside", "", "")
	if len(owner.Resources) != 0 {
		t.Fatalf("a hub without names listed %v", owner.Resources)
	}

	tools := connectBatchResolver(t, &binding.Resolver{Hub: c, Client: "codex", Host: "home", CWD: t.TempDir(), Getenv: func(string) string { return "" }, Grace: time.Millisecond})
	ask := func(who hubclient.SessionResponse, tool string, args map[string]any) map[string]any {
		t.Helper()
		all := map[string]any{"execution": who.ExecutionID}
		for name, value := range args {
			all[name] = value
		}
		out, _ := use(t, tools, tool, all)
		return out
	}
	refused := func(who hubclient.SessionResponse, args map[string]any, code string) map[string]any {
		t.Helper()
		failure, _ := ask(who, "claim", args)["error"].(map[string]any)
		if failure["code"] != code {
			t.Fatalf("claim %v: %v, want %s", args, failure, code)
		}
		return failure["details"].(map[string]any)["hub_details"].(map[string]any)
	}
	at := func(d time.Duration) string { return clock.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	heavy := map[string]any{"resource": "home/heavy"}

	// A name with a typing error grants nothing, and only new makes one.
	if details := refused(owner, heavy, "unknown_resource"); fmt.Sprint(details["known"]) != "[]" {
		t.Fatalf("known names: %v", details)
	}
	made := ask(owner, "claim", map[string]any{"resource": "home/heavy", "new": true})
	if made["new"] != true || made["resource"] != "home/heavy" || made["expires_at"] != at(time.Hour) || made["fence"] == nil {
		t.Fatalf("the first claim: %v", made)
	}
	if details := refused(other, map[string]any{"resource": "home/heavi"}, "unknown_resource"); fmt.Sprint(details["known"]) != "[home/heavy]" {
		t.Fatalf("known names: %v", details)
	}

	// The subagent works under its parent's claim. The others are refused and wait.
	if covered := ask(helper, "claim", heavy); covered["covered_by"] != owner.Agent.Name || covered["fence"] != nil || covered["token"] != nil {
		t.Fatalf("the subagent: %v", covered)
	}
	for _, who := range []hubclient.SessionResponse{other, outside} {
		if details := refused(who, heavy, "conflict"); details["holder"] != owner.Agent.Name || details["host"] != "home" || details["expires_at"] != at(time.Hour) {
			t.Fatalf("the refusal: %v", details)
		}
	}
	held := map[string]any{"resource": "home/heavy", "holder": owner.Agent.Name, "host": "home", "expires_at": at(time.Hour), "waiting": float64(2)}
	if listed := ask(other, "claims", nil); !reflect.DeepEqual(listed["resources"], []any{held}) || len(listed["claims"].([]any)) != 0 {
		t.Fatalf("another project's list: %v", listed)
	}

	// The same call again gives the holder more time and the same fence.
	clock.advance(10 * time.Minute)
	renewed := ask(owner, "claim", map[string]any{"resource": "home/heavy", "ttl_s": 7200})
	if renewed["renewed"] != true || renewed["fence"] != made["fence"] || renewed["expires_at"] != at(2*time.Hour) {
		t.Fatalf("the renewal: %v", renewed)
	}

	// A session that starts now is told who holds it.
	if late := register("s-late", "", "three"); !reflect.DeepEqual(late.Resources, []hubclient.Resource{{Name: "home/heavy", Holder: owner.Agent.Name, ExpiresAt: at(2 * time.Hour)}}) {
		t.Fatalf("a new session: %+v", late.Resources)
	}

	// The release wakes both that wait, and the first to ask gets it.
	if out := ask(owner, "release", map[string]any{"fence": made["fence"]}); out["error"] != nil {
		t.Fatalf("release: %v", out)
	}
	for _, waited := range []struct {
		session, project string
		freed            int
	}{{"s-other", "two", 1}, {"s-outside", "", 1}, {"s-late", "three", 0}} {
		if got := register(waited.session, "", waited.project).Attention.Available; got != waited.freed {
			t.Errorf("%s has %d freed claims, want %d", waited.session, got, waited.freed)
		}
	}
	if got := ask(outside, "claim", heavy); got["fence"] == nil || got["renewed"] != nil {
		t.Fatalf("the session outside git: %v", got)
	}
	refused(other, heavy, "conflict")
	if out := ask(outside, "release", map[string]any{"all": true}); out["error"] != nil {
		t.Fatalf("release all: %v", out)
	}
	if listed := ask(owner, "claims", nil); !reflect.DeepEqual(listed["resources"], []any{map[string]any{"resource": "home/heavy"}}) {
		t.Fatalf("the list after all releases: %v", listed)
	}
}
