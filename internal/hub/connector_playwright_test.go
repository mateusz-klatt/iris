//go:build playwright

package hub

import (
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/store"
)

// TestServeConnectorPlaywright hosts a disposable hub for web/e2e/connect.spec.ts.
// The browser uses its real OAuth routes, console session and consent API.
func TestServeConnectorPlaywright(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	h := New(s, "", nil)
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	h.console = newConsoleAuth(key)
	h.SetUI(http.FileServer(http.Dir("web/dist")))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Model the loopback proxy's HTTPS assertion.
		r.Header.Set("X-Forwarded-Proto", "https")
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	if err := h.SetPublicURL("https://" + server.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	h.EnableConnectorSend()
	h.EnableConnectorPeople()
	h.EnableConnectorHandoffs(true)
	h.EnableConnectorSelfRegister()
	if err := h.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	client, _ := addConnectorClient(t, h, connectorCallback, "")
	passwordHash, err := consoleauth.CreatePassword(consoleTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	person, err := s.CreateConsoleAccount(t.Context(), store.ConsoleAccountInput{
		Username: "person", DisplayName: "A person", PasswordHash: passwordHash, Role: "member", UILocale: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enough repositories to push the page's buttons out of view if their list were open.
	grants := []store.ConsoleGrant{}
	for i := range 30 {
		worktree := fmt.Sprintf("/project-%d", i)
		registered, err := s.Call(t.Context(), "sessions", store.Request{
			Client: "codex", Host: "browser-fixture", SessionID: fmt.Sprintf("connect-%d", i), Cwd: worktree, Worktree: worktree, Source: "hook",
		})
		if err != nil {
			t.Fatal(err)
		}
		grants = append(grants, store.ConsoleGrant{RepositoryID: registered["repository_id"].(string), Mode: "ro"})
	}
	_, err = s.ReplaceConsoleAccess(t.Context(), person.ID, person.EditRevision, person.Role, false, grants)
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	fmt.Printf("IRIS_CONNECT %s %s\n", server.URL, client.ID)
	// Playwright closes the pipe when the browser test finishes.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}
