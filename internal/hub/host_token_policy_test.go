package hub

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestEnforcedStoreServesBoundClientsAndOwnerAdministration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := s.AddToken(t.Context(), "legacy-client")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRestoredWithHostTokens(t.Context(), path, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	const owner, host = "local-owner", "workstation"
	h := New(s, owner, []string{"iris.test"})
	status := machineHTTPTestRequest(t, h, owner, http.MethodGet, "/v1/status", nil, http.StatusOK)
	if size, _ := status["database_bytes"].(float64); status["counts"] == nil || size <= 0 {
		t.Fatalf("owner could not read authenticated status: %v", status)
	}
	status = machineHTTPTestRequest(t, h, legacy, http.MethodGet, "/v1/status", nil, http.StatusOK)
	if len(status) != 1 || status["status"] != "ok" {
		t.Fatalf("revoked legacy credential received detailed status: %v", status)
	}
	for _, path := range []string{"/v1/agents", "/v1/token-scope?host=" + host} {
		denied := machineHTTPTestRequest(t, h, owner, http.MethodGet, path, nil, http.StatusUnauthorized)
		if reason := denied["error"].(map[string]any)["details"].(map[string]any)["reason"]; reason != "host_binding_required" {
			t.Fatalf("unexpected owner coordination response %v", denied)
		}
	}
	machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens", map[string]string{"host": "legacy-new"}, http.StatusBadRequest)
	issued := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens/host", map[string]string{"name": "client", "host_id": host}, http.StatusOK)
	token := issued["token"].(string)
	request := store.Request{Host: host, Client: "codex", Cwd: "/repo", Worktree: "/repo", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "test-session", Source: "hook"}
	registered := machineHTTPTestRequest(t, h, token, http.MethodPost, "/v1/sessions", request, http.StatusOK)
	machineHTTPTestRequest(t, h, token, http.MethodGet, "/v1/inbox?execution_id="+registered["execution_id"].(string), nil, http.StatusOK)
	machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/admin/contact", map[string]any{"repository_id": registered["repository_id"]}, http.StatusOK)
	inventory := machineHTTPTestRequest(t, h, owner, http.MethodGet, "/v1/tokens", nil, http.StatusOK)
	if inventory["host_token_mode"] != "enforced" || inventory["legacy_owner_last_machine_use_ms"] != nil {
		t.Fatalf("unexpected enforced inventory %v", inventory)
	}
}
