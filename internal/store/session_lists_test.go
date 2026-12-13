package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSessionListBudget(t *testing.T) {
	// Each escaped string is nearly 192 KiB on the wire, though it is only 32 KiB in Go.
	large := strings.Repeat("<", 32<<10)
	inactive := map[string]any{"name": "first-by-name", "state": "lost", "branch": large}
	active := map[string]any{"name": "second-by-name", "state": "active", "branch": large}
	first := map[string]any{"holder": "other", "path": large, "fence": 1}
	own := map[string]any{"holder": "caller", "path": large, "fence": 2}
	last := map[string]any{"holder": "other", "path": "file", "fence": 3}
	peers := []map[string]any{inactive, active}
	claims := []map[string]any{first, own, last}
	out := map[string]any{}
	addSessionLists(out, "caller", peers, claims)
	want := map[string]any{
		"peers": []map[string]any{active}, "claims": []map[string]any{own, last},
		"peers_omitted": 1, "claims_omitted": 1,
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatal("expected own claims first, active peers next and inactive peers last, with omission counts")
	}
	peerJSON, _ := json.Marshal(out["peers"])
	claimJSON, _ := json.Marshal(out["claims"])
	if len(peerJSON)+len(claimJSON) > sessionListBudget {
		t.Fatal("escaped lists exceeded their combined budget")
	}

	t.Run("small lists retain order and exact JSON", func(t *testing.T) {
		peers := []map[string]any{{"name": "a", "state": "lost"}, {"name": "b", "state": "active"}}
		claims := []map[string]any{{"holder": "other", "fence": 1}, {"holder": "caller", "fence": 2}}
		out := map[string]any{}
		addSessionLists(out, "caller", peers, claims)
		got, _ := json.Marshal(out)
		want, _ := json.Marshal(map[string]any{"peers": peers, "claims": claims})
		if string(got) != string(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("both arrays fit at the exact byte limit", func(t *testing.T) {
		peer := map[string]any{"name": "peer", "state": "active"}
		claim := map[string]any{"holder": "caller", "path": ""}
		peers, claims := []map[string]any{peer}, []map[string]any{claim}
		peerJSON, _ := json.Marshal(peers)
		claimJSON, _ := json.Marshal(claims)
		claim["path"] = strings.Repeat("a", sessionListBudget-len(peerJSON)-len(claimJSON))
		out := map[string]any{}
		addSessionLists(out, "caller", peers, claims)
		if !reflect.DeepEqual(out, map[string]any{"peers": peers, "claims": claims}) {
			t.Fatal("an unused comma must not displace a row that fits")
		}
	})

	t.Run("oversized rows leave empty arrays for old clients", func(t *testing.T) {
		out := map[string]any{}
		addSessionLists(out, "caller", nil, []map[string]any{{"holder": "caller", "path": strings.Repeat(large, 3)}})
		got, _ := json.Marshal(out)
		if string(got) != `{"claims":[],"claims_omitted":1,"peers":[]}` {
			t.Fatalf("unexpected empty arrays: %s", got)
		}
	})
}

func TestLeanRegistrationKeepsIdentityAndAttention(t *testing.T) {
	s, _, _ := testStore(t)
	request := Request{Client: "codex", Host: "host", SessionID: "lean", Cwd: "/repo", Worktree: "/repo", Source: "hook", OmitSessionLists: true}
	first := call(t, s, "sessions", request)
	request.OmitSessionLists = false
	full := call(t, s, "sessions", request)
	request.OmitSessionLists = true
	lean := call(t, s, "sessions", request)
	if full["peers"] == nil || full["claims"] == nil {
		t.Fatal("by default the legacy arrays must remain present, including an empty claims array")
	}
	delete(full, "peers")
	delete(full, "claims")
	// Each committed registration appends a changed event.
	for _, reply := range []map[string]any{full, lean} {
		delete(reply["attention"].(map[string]any), "high_water")
	}
	if _, ok := first["peers"]; ok || first["claims"] != nil || first["attention"] == nil || first["execution_id"] != lean["execution_id"] || !reflect.DeepEqual(full, lean) {
		t.Fatalf("lean registration affected registration or reply metadata: %v", lean)
	}
}
