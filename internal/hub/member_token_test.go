package hub

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/store"
)

// memberHost is the host ID of the member's computer.
const memberHost = "h_0123456789abcdef"

// memberTokenHub is a hub with a member who may write to one repository, and the token of the member's
// computer (ADR 051).
func memberTokenHub(t *testing.T) (h *Hub, server *httptest.Server, member store.ConsoleAccount, token string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	server = httptest.NewUnstartedServer(nil)
	h = New(s, "local-owner", []string{"iris.test", server.Listener.Addr().String()})
	server.Config.Handler = h
	server.Start()
	t.Cleanup(server.Close)
	repo := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, "/v1/sessions", memberCheckout("office"), http.StatusOK)["repository_id"].(string)
	if member, err = s.CreateConsoleAccount(t.Context(), store.ConsoleAccountInput{Username: "Anna", PasswordHash: dummyConsoleHash, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if member, err = s.ReplaceConsoleAccess(t.Context(), member.ID, member.EditRevision, "member", false, []store.ConsoleGrant{{RepositoryID: repo, Mode: "rw"}}); err != nil {
		t.Fatal(err)
	}
	if token, err = s.AddHostToken(t.Context(), "ht_home", memberHost); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec("UPDATE HostToken SET owner_account_id=?,label='Laptop' WHERE name='ht_home'", member.ID); err != nil {
		t.Fatal(err)
	}
	return h, server, member, token
}

func memberCheckout(host string) store.Request {
	return store.Request{Host: host, Client: "claude", SessionID: "session", Source: "hook", Cwd: "/src/team", Worktree: "/src/team",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root"}
}

// The store refuses an operation that it has no rule for (memberOperations). A route that is added here
// needs one, or people's own computers can't use it.
func TestEveryMachineRouteHasARuleForAMembersToken(t *testing.T) {
	h, _, _, token := memberTokenHub(t)
	for route := range machineRoutes {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, "http://iris.test"+strings.Replace(path, "{id}", "none", 1), strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if answer := w.Body.String(); strings.Contains(answer, "authorize this operation") {
			t.Errorf("%s has no rule: %s", route, answer)
		}
	}
}

// Losing the repository ends the session there, and the stream that wakes it closes at once, whether
// it was opened with the token or with a ticket.
func TestAMembersStreamEndsWithTheGrant(t *testing.T) {
	for _, protocol := range []string{"iris.v1", "iris.wake"} {
		t.Run(protocol, func(t *testing.T) {
			h, server, member, token := memberTokenHub(t)
			session := machineHTTPTestRequest(t, h, token, http.MethodPost, "/v1/sessions", memberCheckout(memberHost), http.StatusOK)
			options := &websocket.DialOptions{Subprotocols: []string{protocol}}
			if protocol == "iris.v1" {
				options.HTTPHeader = http.Header{"Authorization": {"Bearer " + token}}
			} else {
				ticket := machineHTTPTestRequest(t, h, token, http.MethodPost, "/v1/wake-tickets", authority(session), http.StatusOK)
				options.Subprotocols = append(options.Subprotocols, ticket["protocols"].([]any)[1].(string))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, watchURL(server, session["execution_id"], 0), options)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.CloseNow() }()
			if _, err = h.store.ReplaceConsoleAccess(ctx, member.ID, member.EditRevision, "member", false, nil); err != nil {
				t.Fatal(err)
			}
			for err == nil {
				_, _, err = conn.Read(ctx)
			}
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("the stream did not close: %v", err)
			}
		})
	}
}
