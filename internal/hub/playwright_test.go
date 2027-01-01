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
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/store"
)

// servePlaywright hosts a disposable hub for one file of web/e2e. The browser uses the real routes
// and a real console session. setup fills the hub and returns the words that the browser test
// needs. They follow prefix and the hub's address on one line of the standard output.
func servePlaywright(t *testing.T, prefix string, setup func(*Hub, *store.Store) []string) {
	t.Helper()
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
	words := setup(h, s)
	server.StartTLS()
	fmt.Println(strings.Join(append([]string{prefix, server.URL}, words...), " "))
	// Playwright closes the pipe when the browser test finishes.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

// playwrightAccount adds an account with the password of the browser tests.
func playwrightAccount(t *testing.T, s *store.Store, username, displayName, role string, grants []store.ConsoleGrant) {
	t.Helper()
	passwordHash, err := consoleauth.CreatePassword(consoleTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	account, err := s.CreateConsoleAccount(t.Context(), store.ConsoleAccountInput{
		Username: username, DisplayName: displayName, PasswordHash: passwordHash, Role: role, UILocale: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceConsoleAccess(t.Context(), account.ID, account.EditRevision, role, false, grants); err != nil {
		t.Fatal(err)
	}
}

// playwrightRepository registers a repository with a session in this worktree and returns its ID.
func playwrightRepository(t *testing.T, s *store.Store, worktree string) string {
	t.Helper()
	registered, err := s.Call(t.Context(), "sessions", store.Request{
		Client: "codex", Host: "browser-fixture", SessionID: worktree[1:], Cwd: worktree, Worktree: worktree, Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	return registered["repository_id"].(string)
}
