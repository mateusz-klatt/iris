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
		if status["counts"] == nil || status["stream"] == nil {
			t.Fatalf("authenticated status lost its details: %v", status)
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
