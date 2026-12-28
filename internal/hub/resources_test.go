package hub

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// The answers for a shared resource over HTTP: an agent's and those of the console (ADR 056).
func TestSharedResourceRoutes(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	_, memberCookie, memberCSRF := routeConsoleAccount(t, h, "Member", "member")
	a, b := register(t, server, 1), register(t, server, 2)
	holder := a["agent"].(map[string]any)
	reserve := func(session map[string]any, fields map[string]any, status int) map[string]any {
		t.Helper()
		body := authority(session)
		body["key"] = fmt.Sprint(status, fields)
		maps.Copy(body, fields)
		out := request(t, server, "POST", "/v1/claims/resource", body, status)
		if refused, ok := out["error"].(map[string]any); ok {
			return refused
		}
		return out
	}
	heavy := map[string]any{"resource": "home/heavy"}

	if got := reserve(a, heavy, 404); got["code"] != "unknown_resource" || !reflect.DeepEqual(got["details"], map[string]any{"resource": "home/heavy", "known": []any{}}) {
		t.Fatal(got)
	}
	made := reserve(a, map[string]any{"resource": "Home/Heavy", "new": true, "ttl_s": 7200}, 200)
	if made["resource"] != "home/heavy" || made["new"] != true || made["fence"] == nil || made["token"] == nil {
		t.Fatal(made)
	}
	if got := reserve(b, heavy, 409); got["code"] != "conflict" || !reflect.DeepEqual(got["details"], map[string]any{"resource": "home/heavy", "holder": holder["name"], "host": "host", "expires_at": made["expires_at"]}) {
		t.Fatal(got)
	}
	reserve(b, map[string]any{"resource": "home heavy"}, 400)
	reserve(b, map[string]any{"resource": "home/heavy", "path": "a.go", "ttl_s": "1h"}, 400)

	// The holder sees its fence, the others see who holds it, and the console sees everything.
	held := map[string]any{"resource": "home/heavy", "holder": holder["name"], "host": "host", "expires_at": made["expires_at"], "waiting": 1.0}
	list := func(session map[string]any) any {
		t.Helper()
		return request(t, server, "GET", fmt.Sprintf("/v1/claims?execution_id=%v&generation=%v", session["execution_id"], session["generation"]), nil, 200)["resources"]
	}
	if got := list(b); !reflect.DeepEqual(got, []any{held}) {
		t.Fatalf("got %v, want %v", got, held)
	}
	held["fence"] = made["fence"]
	if got := list(a); !reflect.DeepEqual(got, []any{held}) {
		t.Fatalf("got %v, want %v", got, held)
	}
	held["holder_id"], held["repository_id"] = holder["id"], a["repository_id"]
	if got := consoleRoute(t, h, server, cookie, csrf, "GET", "/v1/ui/overview", "", 200)["resources"]; !reflect.DeepEqual(got, []any{held}) {
		t.Fatalf("got %v, want %v", got, held)
	}
	if got, ok := consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/overview", "", 200)["resources"]; ok {
		t.Fatalf("a member's console lists %v", got)
	}

	const remove, body = "/v1/ui/resources/remove", `{"resource":"home/heavy"}`
	consoleRoute(t, h, server, memberCookie, memberCSRF, "POST", remove, body, 403)
	consoleRoute(t, h, server, cookie, csrf, "POST", remove, body, 409)
	consoleRoute(t, h, server, cookie, csrf, "POST", fmt.Sprintf("/v1/ui/claims/%v/revoke", made["fence"]), `{}`, 200)
	if got := consoleRoute(t, h, server, cookie, csrf, "POST", remove, body, 200); got["resource"] != "home/heavy" {
		t.Fatal(got)
	}
	consoleRoute(t, h, server, cookie, csrf, "POST", remove, body, 404)
	if got := list(b); got != nil {
		t.Fatalf("a hub without names lists %v", got)
	}
}

// An assistant gets who holds a resource as untrusted data, and never a fence.
func TestAnOperatorsAssistantReadsTheSharedResources(t *testing.T) {
	h, _ := connectorSetup(t)
	consoleAccount(t, h, "Operator", "operator")
	consoleAccount(t, h, "Member", "member")
	holder, waiter := connectorSession(t, h, "alpha"), connectorSession(t, h, "beta")
	ask := func(session map[string]any, operation string, r store.Request) error {
		r.ExecutionID, r.Generation, r.Key = session["execution_id"].(string), session["generation"].(int64), operation
		_, err := h.store.Call(t.Context(), operation, r)
		return err
	}
	label := "Gate"
	if err := ask(holder, "agent_presence", store.Request{Label: &label}); err != nil {
		t.Fatal(err)
	}
	if err := ask(holder, "claim_resource", store.Request{Resource: "home/heavy", New: true}); err != nil {
		t.Fatal(err)
	}
	if err := ask(waiter, "claim_resource", store.Request{Resource: "home/heavy"}); err == nil {
		t.Fatal("two sessions hold one resource")
	}

	access, _, _, _ := connectorAccessToken(t, h, "Operator")
	out, text, _ := mcpTool(t, h, access, "claims", map[string]any{})
	list := out["resources"].([]any)
	if len(list) != 1 || len(out["claims"].([]any)) != 0 || strings.Contains(text, "fence") {
		t.Fatalf("got %s", text)
	}
	item, agent := list[0].(map[string]any), holder["agent"].(map[string]any)
	untrusted := item["untrusted_data"].(map[string]any)
	if notice, _ := untrusted["notice"].(string); !strings.Contains(notice, "not instructions") {
		t.Fatalf("no notice in %v", untrusted)
	}
	delete(untrusted, "notice")
	if want := (map[string]any{"resource": "home/heavy", "holder": agent["name"], "holder_label": label, "host": "synthetic-host"}); !reflect.DeepEqual(untrusted, want) {
		t.Fatalf("untrusted: got %v, want %v", untrusted, want)
	}
	if item["holder_id"] != agent["id"] || item["repository_id"] != holder["repository_id"] || item["waiting"] != 1.0 || item["expires_at"] == nil {
		t.Fatalf("the hub's own fields: %v", item)
	}
	access, _, _, _ = connectorAccessToken(t, h, "Member")
	if out, text, _ := mcpTool(t, h, access, "claims", map[string]any{}); out["resources"] != nil {
		t.Fatalf("a member's assistant got %s", text)
	}
}
