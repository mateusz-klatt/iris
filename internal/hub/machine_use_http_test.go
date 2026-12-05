package hub

import (
	"net/http"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestMachineObservationsThroughHTTP(t *testing.T) {
	h, _ := machineHTTPTestHub(t)
	const owner, legacyName, boundName, logicalHost = "local-owner", "legacy-client", "bound-client", "desk"
	legacy := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens", map[string]string{"host": legacyName}, http.StatusOK)["token"].(string)
	bound := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens/host", map[string]string{"name": boundName, "host_id": logicalHost}, http.StatusOK)["token"].(string)
	const observationRoute = "/v1/tokens/" + legacyName + "/observation-host"
	assignment := map[string]string{"host_id": logicalHost}
	machineHTTPTestRequest(t, h, legacy, http.MethodPut, observationRoute, assignment, http.StatusForbidden)
	machineHTTPTestRequest(t, h, owner, http.MethodPut, observationRoute, map[string]string{}, http.StatusBadRequest)
	machineHTTPTestRequest(t, h, owner, http.MethodPut, "/v1/tokens/missing/observation-host", assignment, http.StatusNotFound)
	machineHTTPTestRequest(t, h, owner, http.MethodPut, observationRoute, assignment, http.StatusOK)

	inventory := func() map[string]map[string]any {
		t.Helper()
		out := machineHTTPTestRequest(t, h, owner, http.MethodGet, "/v1/tokens", nil, http.StatusOK)
		if out["host_token_mode"] != "compatibility" {
			t.Fatalf("unexpected token mode %v", out["host_token_mode"])
		}
		tokens := map[string]map[string]any{}
		for _, v := range out["tokens"].([]any) {
			token := v.(map[string]any)
			tokens[token["name"].(string)] = token
		}
		return tokens
	}
	check := store.Request{Host: "other-workstation", Client: "codex", SessionID: "unregistered"}
	machineHTTPTestRequest(t, h, legacy, http.MethodPost, "/v1/bind", check, http.StatusConflict)
	use := inventory()[legacyName]
	if use["last_machine_use_ms"] != nil || use["observed_mismatch_ms"] == nil {
		t.Fatalf("refused operation did not retain the non-authoritative observation: %v", use)
	}
	machineHTTPTestRequest(t, h, legacy, http.MethodGet, "/v1/agents", nil, http.StatusOK)
	use = inventory()[legacyName]
	if use["last_machine_use_ms"] == nil {
		t.Fatalf("successful compatibility operation not recorded: %v", use)
	}

	machineHTTPTestRequest(t, h, bound, http.MethodGet, "/v1/inbox?execution_id=ex_missing", nil, http.StatusUnauthorized)
	if use := inventory()[boundName]; use["denied_mismatch_ms"] != nil {
		t.Fatalf("scope refusal recorded an explicit host mismatch: %v", use)
	}
	machineHTTPTestRequest(t, h, bound, http.MethodGet, "/v1/hooks/seen?host=other-workstation", nil, http.StatusUnauthorized)
	use = inventory()[boundName]
	if use["denied_mismatch_ms"] == nil || use["last_machine_use_ms"] != nil {
		t.Fatalf("unexpected bound mismatch diagnostics: %v", use)
	}
	probe := machineHTTPTestRequest(t, h, bound, http.MethodGet, "/v1/token-scope?host="+logicalHost, nil, http.StatusOK)
	if len(probe) != 2 || probe["last_mismatch_ms"] != use["denied_mismatch_ms"] {
		t.Fatalf("scope probe exposed an unexpected projection: %v", probe)
	}
	machineHTTPTestRequest(t, h, owner, http.MethodPut, observationRoute, map[string]any{"host_id": nil}, http.StatusOK)
	if use := inventory()[legacyName]; use["observed_mismatch_ms"] != nil || use["observation_host_id"] != nil {
		t.Fatalf("clearing observation kept former state: %v", use)
	}
}
