//go:build compat

package store

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

const messageScopeCompatHandoverEnv = "IRIS_COMPAT_MESSAGE_SCOPE_HANDOVER"

type messageScopeCompatHandover struct {
	Database     string
	WallMS       int64
	Before       string
	Acknowledged string
	Pending      string
	Forgotten    string
}

// TestCompatMessageScopeDriver uses v1.9.4's store to create a database and then
// returns to it after the current store has migrated it.
func TestCompatMessageScopeDriver(t *testing.T) {
	file := os.Getenv(messageScopeCompatHandoverEnv)
	if file == "" {
		t.Skip("invoked by TestCompatMessageScopeAcrossV194Rollback")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var h messageScopeCompatHandover
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	s, err := Open(h.Database, &fakeClock{wall: time.UnixMilli(h.WallMS)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	if h.Before == "" {
		assertMessageScopeCompatSchema(t, s, 51)
		sender, _ := messageScopeCompatPeer(t, s, "origin", 0)
		_, recipient := messageScopeCompatPeer(t, s, "recipient", 0)
		h.Before = call(t, s, "messages", sendTo(sender, "before", "before migration", agentName(recipient)))["message_id"].(string)
	} else {
		assertMessageScopeCompatSchema(t, s, 52)
		sender, _ := messageScopeCompatPeer(t, s, "origin", 1)
		recipient, info := messageScopeCompatPeer(t, s, "recipient", 1)
		ackOnly(t, s, recipient)
		h.Acknowledged = call(t, s, "messages", sendTo(sender, "done", "acknowledged on v1.9.4", agentName(info)))["message_id"].(string)
		ackOnly(t, s, recipient)
		h.Pending = call(t, s, "messages", sendTo(sender, "queue", "queued on v1.9.4", agentName(info)))["message_id"].(string)
		call(t, s, "claim", claimRequest(sender, "claim-work", "work.txt", "exact"))

		forgotten, forgottenInfo := messageScopeCompatPeer(t, s, "forgotten", 0)
		h.Forgotten = call(t, s, "messages", sendTo(forgotten, "discard", "disposable note", agentName(info)))["message_id"].(string)
		call(t, s, "end", forgotten)
		call(t, s, "forget", Request{RepositoryID: forgottenInfo["repository_id"].(string)})
		sweep(t, s)
	}
	raw, err = json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func messageScopeCompatPeer(t *testing.T, s *Store, name string, generation int64) (Request, map[string]any) {
	t.Helper()
	path := "/repo/" + name
	info := call(t, s, "sessions", Request{
		Client: "claude", Host: "compat", SessionID: name, Generation: generation,
		Cwd: path, Worktree: path, RootCommit: name, Source: "hook",
	})
	return Request{ExecutionID: info["execution_id"].(string), Generation: info["generation"].(int64)}, info
}

func assertMessageScopeCompatSchema(t *testing.T, s *Store, want int) {
	t.Helper()
	if got := rowCount(t, s, "PRAGMA user_version"); got != want {
		t.Fatalf("schema = %d, want %d", got, want)
	}
}
