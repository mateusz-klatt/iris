package hub

import (
	"net/http"
	"net/url"
	"testing"
)

func TestSessionEndReleasesDelegateAutoClaimsAndWakesTheWaiter(t *testing.T) {
	_, server := setup(t)
	parent, delegate, waiter := register(t, server, 1), register(t, server, 2), register(t, server, 3)
	repo := parent["repository_id"].(string)
	request(t, server, http.MethodPost, "/v1/admin/policy", map[string]any{
		"repository_id": repo, "claim_auto_scope": "worktree",
	}, http.StatusOK)
	const routes = "/v1/claims/delegates/"
	release := authority(parent)
	release["delegate_execution_id"] = delegate["execution_id"]
	invitation := request(t, server, http.MethodPost, routes+"invite", release, http.StatusOK)
	accept := authority(delegate)
	accept["token"] = invitation["invitation"]
	request(t, server, http.MethodPost, routes+"accept", accept, http.StatusOK)
	release["token"] = invitation["release_credential"]
	if got := request(t, server, http.MethodPost, routes+"release", release, http.StatusOK); got == nil || len(got) != 0 {
		t.Fatalf("live release must return an empty JSON object, got %v", got)
	}

	dirty := authority(delegate)
	dirty["tool_call_id"], dirty["paths"] = "edit", []string{"edited.go"}
	if got := request(t, server, http.MethodPost, "/v1/claims/touch", dirty, http.StatusOK); got["action"] != "allow" {
		t.Fatalf("delegate edit = %v", got)
	}
	wait := authority(waiter)
	wait["tool_call_id"], wait["paths"] = "first-attempt", []string{"edited.go"}
	if got := request(t, server, http.MethodPost, "/v1/claims/touch", wait, http.StatusOK); got["action"] != "deny" {
		t.Fatalf("delegate claim did not block the waiter: %v", got)
	}
	parentEdit := authority(parent)
	parentEdit["tool_call_id"], parentEdit["paths"] = "parent-edit", []string{"parent.go"}
	request(t, server, http.MethodPost, "/v1/claims/touch", parentEdit, http.StatusOK)

	end := "/v1/executions/" + url.PathEscape(delegate["execution_id"].(string)) + "/end"
	list := "/v1/claims?repository_id=" + url.QueryEscape(repo)
	request(t, server, http.MethodPost, end, map[string]any{"generation": 2}, http.StatusConflict)
	if live := request(t, server, http.MethodGet, list, nil, http.StatusOK)["claims"].([]any); len(live) != 2 {
		t.Fatalf("wrong generation changed the active claims: %v", live)
	}
	// Older hooks put the Execution ID only in the URL and send no delegation fields.
	legacyEnd := map[string]any{"generation": delegate["generation"]}
	if got := request(t, server, http.MethodPost, end, legacyEnd, http.StatusOK); got == nil || len(got) != 0 {
		t.Fatalf("legacy SessionEnd must return an empty JSON object, got %v", got)
	}
	stale := request(t, server, http.MethodPost, routes+"release", release, http.StatusForbidden)
	if detail, ok := stale["error"].(map[string]any); !ok || detail["code"] != "forbidden" {
		t.Fatalf("stale release did not return forbidden: %v", stale)
	}
	request(t, server, http.MethodPost, end, legacyEnd, http.StatusOK)
	if live := request(t, server, http.MethodGet, list, nil, http.StatusOK)["claims"].([]any); len(live) != 1 || live[0].(map[string]any)["path"] != "parent.go" {
		t.Fatalf("SessionEnd did not release only the ended delegate's claims: %v", live)
	}
	events := request(t, server, http.MethodGet, "/v1/events?execution_id="+url.QueryEscape(waiter["execution_id"].(string)), nil, http.StatusOK)["events"].([]any)
	wakes := 0
	for _, event := range events {
		if event.(map[string]any)["kind"] == "claim_available" {
			wakes++
		}
	}
	if wakes != 1 {
		t.Fatalf("SessionEnd wakes = %d, events = %v", wakes, events)
	}
	wait["tool_call_id"] = "new-edit"
	if got := request(t, server, http.MethodPost, "/v1/claims/touch", wait, http.StatusOK); got["action"] != "allow" {
		t.Fatalf("the new edit was blocked after SessionEnd: %v", got)
	}
}

func TestDelegateClaimsRoutesRequireConsentAndRejectForgedFields(t *testing.T) {
	_, server := setup(t)
	parent, delegate, bystander := register(t, server, 1), register(t, server, 2), register(t, server, 3)
	repo := parent["repository_id"].(string)
	request(t, server, http.MethodPost, "/v1/admin/policy", map[string]any{
		"repository_id": repo, "claim_auto_scope": "worktree",
	}, http.StatusOK)
	const routes = "/v1/claims/delegates/"
	invitation := authority(parent)
	invitation["delegate_execution_id"] = delegate["execution_id"]
	forged := authority(bystander)
	forged["delegate_execution_id"] = delegate["execution_id"]
	forged["parent_execution_id"] = parent["execution_id"]
	forged["callerAgentName"] = parent["agent"].(map[string]any)["name"]
	request(t, server, http.MethodPost, routes+"release", forged, http.StatusForbidden)
	fresh := request(t, server, http.MethodPost, routes+"invite", invitation, http.StatusOK)
	accept := authority(delegate)
	accept["token"] = fresh["invitation"]
	request(t, server, http.MethodPost, routes+"accept", accept, http.StatusOK)
	invitation["token"] = fresh["release_credential"]
	forged["token"] = fresh["release_credential"]
	request(t, server, http.MethodPost, routes+"release", forged, http.StatusForbidden)
	request(t, server, http.MethodPost, routes+"release", invitation, http.StatusOK)
}
