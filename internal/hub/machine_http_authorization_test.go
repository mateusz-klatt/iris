package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func machineHTTPTestHub(t *testing.T) (*Hub, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return New(s, "local-owner", []string{"iris.test"}), path
}

func machineHTTPTestRequest(t *testing.T, h *Hub, token, method, path string, body any, status int) map[string]any {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), method, "http://iris.test"+path, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got status %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMachineHTTPAuthorization(t *testing.T) {
	t.Run("status rechecks credential", func(t *testing.T) {
		h, _ := machineHTTPTestHub(t)
		const name = "status-client"
		token, err := h.store.AddToken(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		status := machineHTTPTestRequest(t, h, token, http.MethodGet, "/v1/status", nil, http.StatusOK)
		// A legacy named token learns the hub's identity, not how much mail others have sent.
		assertIdentityOnlyStatus(t, status)
		owner := machineHTTPTestRequest(t, h, "local-owner", http.MethodGet, "/v1/status", nil, http.StatusOK)
		if owner["stream"] != status["stream"] || owner["counts"] == nil || owner["database_bytes"] == nil {
			t.Fatalf("owner status: %v", owner)
		}

		call := h.call
		checked := false
		h.call = func(ctx context.Context, operation string, r store.Request) (map[string]any, error) {
			// The middleware accepted the credential. Revoke it before the store reads status.
			if _, err := h.store.RevokeToken(ctx, name); err != nil {
				t.Fatal(err)
			}
			checked = true
			return call(ctx, operation, r)
		}
		status = machineHTTPTestRequest(t, h, token, http.MethodGet, "/v1/status", nil, http.StatusOK)
		if !checked || len(status) != 1 || status["status"] != "ok" {
			t.Fatalf("want availability only after revocation, got %v (reached store: %t)", status, checked)
		}
	})

	t.Run("compatibility honors host binding", func(t *testing.T) {
		h, path := machineHTTPTestHub(t)
		const name, host = "workstation-client", "workstation"
		mint := map[string]string{"name": name, "host_id": host}
		credential := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, "/v1/tokens/host", mint, http.StatusOK)
		token, _ := credential["token"].(string)
		if token == "" || credential["name"] != name || credential["host_id"] != host {
			t.Fatal("issuance did not confirm the requested host")
		}
		machineHTTPTestRequest(t, h, token, http.MethodPost, "/v1/tokens/host", mint, http.StatusForbidden)
		machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, "/v1/tokens/host", mint, http.StatusConflict)
		malformed := httptest.NewRequest(http.MethodPost, "http://iris.test/v1/tokens/host", bytes.NewBufferString(`{"name":"bad-encoding","host_id":"host\ud800"}`))
		malformed.Header.Set("Authorization", "Bearer local-owner")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, malformed)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid host encoding returned %d", w.Code)
		}
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()

		registration := store.Request{
			Host: host, Client: "codex", SessionID: "local-session", Source: "hook",
			Cwd: "/repo", Worktree: "/repo", RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		}
		out := machineHTTPTestRequest(t, h, token, http.MethodPost, "/v1/sessions", registration, http.StatusOK)
		if id, _ := out["execution_id"].(string); id == "" || out["session_id"] != registration.SessionID {
			t.Fatalf("unexpected local session: %v", out)
		}

		report := store.Request{Host: host, CheckedAt: "2026-12-03T08:00:00Z", Clients: []map[string]any{{"client": "codex", "status": "ok"}}}
		machineHTTPTestRequest(t, h, token, http.MethodPut, "/v1/ui/doctor", report, http.StatusOK)
		report.Host = ""
		out = machineHTTPTestRequest(t, h, token, http.MethodPut, "/v1/ui/doctor", report, http.StatusBadRequest)
		domain, _ := out["error"].(map[string]any)
		if domain["code"] != "bad_request" || domain["message"] != "A valid host ID is required." {
			t.Fatalf("unexpected missing-host diagnosis: %v", out)
		}
		var reports, own int
		if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*), COUNT(CASE WHEN host=? THEN 1 END) FROM HostReport", host).Scan(&reports, &own); err != nil {
			t.Fatal(err)
		}
		if reports != 1 || own != 1 {
			t.Fatalf("want one report for the bound host, got %d local and %d total", own, reports)
		}
	})
}

func TestMachineTokenScopeThroughHTTP(t *testing.T) {
	h, path := machineHTTPTestHub(t)
	const owner, name, host = "local-owner", "scope-client", "workstation"
	bound := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens/host", map[string]string{"name": name, "host_id": host}, http.StatusOK)["token"].(string)
	legacy := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens", map[string]string{"host": "legacy-client"}, http.StatusOK)["token"].(string)
	r := store.Request{Host: host, Client: "codex", SessionID: "scope-session", Source: "hook", Cwd: "/repo", Worktree: "/repo", RemoteURL: "https://example.com/team/project.git", RootCommit: "root"}
	session := machineHTTPTestRequest(t, h, bound, http.MethodPost, "/v1/sessions", r, http.StatusOK)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(t.Context(), "UPDATE Execution SET deadline_tick_ms=-1 WHERE id=?", session["execution_id"]); err != nil {
		t.Fatal(err)
	}
	const probe = "/v1/token-scope?host="
	for _, c := range []struct{ token, scope string }{{bound, "bound"}, {legacy, "legacy"}, {owner, "legacy"}} {
		out := machineHTTPTestRequest(t, h, c.token, http.MethodGet, probe+host, nil, http.StatusOK)
		if len(out) != 1 || out["scope"] != c.scope {
			t.Fatalf("expected %s scope without credential details, got %v", c.scope, out)
		}
	}
	machineHTTPTestRequest(t, h, bound, http.MethodHead, probe+host, nil, http.StatusOK)
	machineHTTPTestRequest(t, h, bound, http.MethodGet, probe, nil, http.StatusBadRequest)
	wrongHost := machineHTTPTestRequest(t, h, bound, http.MethodGet, probe+"another-workstation", nil, http.StatusUnauthorized)
	domain := wrongHost["error"].(map[string]any)
	if details, ok := domain["details"].(map[string]any); !ok || details["reason"] != "host_mismatch" {
		t.Fatalf("unexpected scope refusal %v", wrongHost)
	}
	if _, err = h.store.RevokeToken(t.Context(), "legacy-client"); err != nil {
		t.Fatal(err)
	}
	for _, credential := range []string{legacy, "unknown-token"} {
		out := machineHTTPTestRequest(t, h, credential, http.MethodGet, probe, nil, http.StatusUnauthorized)
		domain := out["error"].(map[string]any)
		if domain["message"] != "invalid or revoked bearer token" {
			t.Fatalf("unexpected generic credential refusal %v", out)
		}
	}
	var requests int
	if err = db.QueryRowContext(t.Context(), "SELECT requests FROM HostToken WHERE name=?", name).Scan(&requests); err != nil || requests != 1 {
		t.Fatalf("probe changed the request counter after registration: requests=%d error=%v", requests, err)
	}
	var state string
	if err = db.QueryRowContext(t.Context(), "SELECT state FROM Execution WHERE id=?", session["execution_id"]).Scan(&state); err != nil || state != "active" {
		t.Fatalf("probe expired a session: state=%q error=%v", state, err)
	}
}

func TestBoundBodyHostRequiresValidJSONEncoding(t *testing.T) {
	h, _ := machineHTTPTestHub(t)
	const owner = "local-owner"
	bound := machineHTTPTestRequest(t, h, owner, http.MethodPost, "/v1/tokens/host", map[string]string{
		"name": "unicode-client", "host_id": "workstation\ufffd",
	}, http.StatusOK)["token"].(string)
	for _, c := range []struct {
		credential, hostField string
		status                int
	}{
		{bound, `"workstation\ufffd","host":null`, http.StatusOK},
		{bound, `"workstation\ud800"`, http.StatusBadRequest},
		{owner, `"workstation\ud800"`, http.StatusOK},
		{bound, `{}`, http.StatusBadRequest},
	} {
		body := bytes.NewBufferString(`{"host":` + c.hostField + `,"clients":[{"client":"codex","status":"ok"}]}`)
		r := httptest.NewRequest(http.MethodPut, "http://iris.test/v1/ui/doctor", body)
		r.Header.Set("Authorization", "Bearer "+c.credential)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.status {
			t.Fatalf("host encoding %s returned %d, want %d: %s", c.hostField, w.Code, c.status, w.Body)
		}
	}
}

// assertIdentityOnlyStatus requires exactly the fields a token that is not the owner's gets:
// which hub and which start, and no figure that another account's mail changes (issue #665).
func assertIdentityOnlyStatus(t *testing.T, status map[string]any) {
	t.Helper()
	if len(status) != 3 || status["version"] == nil || status["stream"] == nil || status["boot_epoch"] == nil {
		t.Fatalf("status for a token that is not the owner's: %v", status)
	}
}

func TestHostBoundStatusInEnforcedModeNamesOnlyTheHub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.MarkRestoredWithHostTokens(t.Context(), path, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	h := New(s, "local-owner", []string{"iris.test"})
	issued := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, "/v1/tokens/host", map[string]string{"name": "client", "host_id": "workstation"}, http.StatusOK)
	inventory := machineHTTPTestRequest(t, h, "local-owner", http.MethodGet, "/v1/tokens", nil, http.StatusOK)
	if inventory["host_token_mode"] != "enforced" {
		t.Fatalf("the hub is not enforcing host-bound tokens: %v", inventory)
	}
	assertIdentityOnlyStatus(t, machineHTTPTestRequest(t, h, issued["token"].(string), http.MethodGet, "/v1/status", nil, http.StatusOK))
}
