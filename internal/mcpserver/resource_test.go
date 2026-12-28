package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/untrusted"
)

// A shared resource is claimed by its name on a route of its own (ADR 056).
func TestTheClaimToolTakesASharedResource(t *testing.T) {
	f := &fakeHub{reply: `{"resource":"home/heavy","fence":7,"token":"t","expires_at":"2026-12-28T13:00:00Z"}`}
	s := connect(t, f)
	out, failed := use(t, s, "claim", map[string]any{"resource": "home/heavy", "ttl_s": 7200, "key": "k"})
	if failed || out["fence"] != float64(7) || out["resource"] != "home/heavy" || out["key"] != "k" {
		t.Fatalf("claim: %v, failed %v", out, failed)
	}
	got := f.last(t)
	want := map[string]any{"execution_id": "ex", "generation": float64(3), "resource": "home/heavy", "new": false, "ttl_s": float64(7200), "key": "k"}
	if got.method != "POST" || got.path != "/v1/claims/resource" || !reflect.DeepEqual(got.body, want) {
		t.Fatalf("request: %s %s %v", got.method, got.path, got.body)
	}

	// The same call again renews the claim, so each call needs a key of its own: a repeated key
	// would get the first answer again.
	first, _ := use(t, s, "claim", map[string]any{"resource": "home/heavy", "new": true})
	if f.last(t).body["new"] != true {
		t.Fatalf("a new name was not sent as one: %v", f.last(t).body)
	}
	second, _ := use(t, s, "claim", map[string]any{"resource": "home/heavy", "new": true})
	if first["key"] == "" || first["key"] == second["key"] {
		t.Fatalf("a renewal repeats the key: %v and %v", first["key"], second["key"])
	}
}

// A resource is no file, so a session outside git may claim one. Its path claims stay refused.
func TestASessionOutsideGitTakesASharedResource(t *testing.T) {
	f := &fakeHub{
		reply: `{"resource":"home/heavy","covered_by":"claude-home-iris","expires_at":"2026-12-28T13:00:00Z"}`,
		bind:  `{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":"/nowhere","outside_git":true}`,
	}
	out, failed := use(t, connect(t, f), "claim", map[string]any{"resource": "home/heavy"})
	if failed || out["covered_by"] != "claude-home-iris" || f.last(t).path != "/v1/claims/resource" {
		t.Fatalf("outside git: %v, failed %v", out, failed)
	}
}

// The claims tool passes on what the hub lists, the free resources too.
func TestTheClaimsToolListsSharedResources(t *testing.T) {
	f := &fakeHub{reply: `{"claims":[],"resources":[{"resource":"home/browser-9222"},{"resource":"home/heavy","holder":"codex-home","host":"home","expires_at":"2026-12-28T13:00:00Z","waiting":2}]}`}
	out, failed := use(t, connect(t, f), "claims", nil)
	want := []any{
		map[string]any{"resource": "home/browser-9222"},
		map[string]any{"resource": "home/heavy", "holder": "codex-home", "host": "home", "expires_at": "2026-12-28T13:00:00Z", "waiting": float64(2)},
	}
	if failed || !reflect.DeepEqual(out["resources"], want) || out["notice"] != untrusted.FleetNotice {
		t.Fatalf("claims: %v", out)
	}
}

func TestAResourceGoesWithoutAPath(t *testing.T) {
	f := &fakeHub{}
	s := connect(t, f)
	for _, args := range []map[string]any{
		{"resource": "home/heavy", "kind": "exact"},
		{"resource": "home/heavy", "path": "a.go"},
		{"resource": "home/heavy", "claims": []map[string]any{}},
		{"resource": "home/heavy", "repo_wide": true},
		{"new": true, "kind": "exact", "path": "a.go"},
	} {
		out, failed := use(t, s, "claim", args)
		if refused, _ := out["error"].(map[string]any); !failed || refused["code"] != "bad_request" || !strings.Contains(refused["message"].(string), "resource") {
			t.Errorf("%v: %v", args, out)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused call reached the hub: %v", f.calls)
	}
}

// An older hub has no such route. The answer says so, instead of an unknown API route.
func TestAnOlderHubHasNoSharedResources(t *testing.T) {
	f := &fakeHub{status: http.StatusNotFound, reply: `{"error":{"code":"not_found","message":"unknown API route"}}`}
	out, failed := use(t, connect(t, f), "claim", map[string]any{"resource": "home/heavy", "key": "k"})
	refused, _ := out["error"].(map[string]any)
	if !failed || refused["code"] != "unsupported" || !strings.Contains(refused["message"].(string), "older") || refused["details"].(map[string]any)["key"] != "k" {
		t.Fatalf("older hub: %v", out)
	}
}

// Holders and names come from other sessions, so a refusal that shows them begins with the notice.
func TestARefusedResourceLeadsWithTheNotice(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		reply  string
	}{
		"held":         {http.StatusConflict, `{"error":{"code":"conflict","message":"held","details":{"resource":"home/heavy","holder":"codex-home","host":"home","expires_at":"2026-12-28T13:00:00Z"}}}`},
		"unknown name": {http.StatusNotFound, `{"error":{"code":"unknown_resource","message":"unknown","details":{"resource":"home/heavi","known":["home/heavy"]}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(&fakeHub{status: tc.status, reply: tc.reply})
			t.Cleanup(srv.Close)
			res := wireClient(t, &binding.Resolver{
				Hub: &hubclient.Client{Config: config{srv.URL}}, Client: "claude", Host: "h", CWD: "/repo",
				Getenv: func(k string) string {
					if k == "IRIS_EXECUTION" {
						return "ex"
					}
					return ""
				},
			})("claim", map[string]any{"resource": "home/heavy"})
			got := assertLeadingFleetNotice(t, name, res, true)
			if got["notice"] != untrusted.FleetNotice {
				t.Fatalf("notice: %v", got)
			}
		})
	}
}

// What Iris can't do for a session that holds a resource is said where the session claims it.
func TestTheToolsDescribeSharedResources(t *testing.T) {
	tools, err := connect(t, &fakeHub{}).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, tool := range tools.Tools {
		said[tool.Name] = tool.Description
		schema, _ := tool.InputSchema.(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		for field, property := range properties {
			description, _ := property.(map[string]any)["description"].(string)
			said[tool.Name+"."+field] = description
		}
	}
	for where, wants := range map[string][]string{
		"claim":          {"shared resource"},
		"claim.resource": {"before the work starts", "before it expires", "release it when the work ends", "Stop the work if you lose it", "Iris stops nothing", "covered_by"},
		"claim.new":      {"typing error"},
		"claim.ttl_s":    {"3600", "14400"},
		"claim.key":      {"new request"},
		"claims":         {"resources"},
		"release.all":    {"resources"},
	} {
		for _, want := range wants {
			if !strings.Contains(said[where], want) {
				t.Errorf("%s lacks %q: %s", where, want, said[where])
			}
		}
	}
}
