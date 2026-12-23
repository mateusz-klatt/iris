package hub

import (
	"net/http"
	"net/url"
	"testing"
)

func TestAgentsPageRoute(t *testing.T) {
	_, s := setup(t)
	a, b := register(t, s, 1), register(t, s, 2)
	request(t, s, "POST", "/v1/executions/"+b["execution_id"].(string)+"/end", authority(b), http.StatusOK)
	name := func(who map[string]any) string { return who["agent"].(map[string]any)["name"].(string) }
	page := func(params url.Values, status int) map[string]any {
		t.Helper()
		params.Set("repository_id", a["repository_id"].(string))
		return request(t, s, "GET", "/v1/agents/page?"+params.Encode(), nil, status)
	}
	only := func(params url.Values, want string) map[string]any {
		t.Helper()
		out := page(params, http.StatusOK)
		if rows := out["agents"].([]any); len(rows) != 1 || rows[0].(map[string]any)["name"] != want {
			t.Fatalf("%v: %v, want only %s", params, out, want)
		}
		return out
	}
	only(url.Values{"state": {"live"}}, name(a))
	only(url.Values{"state": {"ended"}}, name(b))
	only(url.Values{"name": {name(b)}}, name(b))
	if rows := page(url.Values{"name_prefix": {name(a)[:3]}}, http.StatusOK)["agents"].([]any); len(rows) != 2 {
		t.Fatalf("prefix: %v", rows)
	}
	if rows := page(url.Values{"name_prefix": {"nobody"}}, http.StatusOK)["agents"].([]any); len(rows) != 0 {
		t.Fatalf("unknown prefix: %v", rows)
	}
	next := only(url.Values{"limit": {"1"}}, name(a))["next"].(string)
	if last := only(url.Values{"limit": {"1"}, "before": {next}}, name(b)); last["next"] != nil {
		t.Fatalf("a page after the last one: %v", last)
	}
	for _, bad := range []url.Values{{"state": {"active"}}, {"limit": {"-1"}}, {"before": {"x"}}, {"state": {"live"}, "before": {next}}} {
		if refused := page(bad, http.StatusBadRequest); refused["error"].(map[string]any)["code"] != "bad_request" {
			t.Fatalf("%v: %v", bad, refused)
		}
	}
}
