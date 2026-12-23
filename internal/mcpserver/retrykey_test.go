package mcpserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/store"
)

// at fixes the clock derivedKey reads for the rest of the test.
func at(t *testing.T, when time.Time) {
	t.Helper()
	old := now
	now = func() time.Time { return when }
	t.Cleanup(func() { now = old })
}

// A send whose response is lost, as when the hub committed it but the connection dropped, is
// retried by the model with the same arguments and no key. The retry must carry the same key,
// so the hub returns the first send instead of making a second one (gap review A9).
func TestARetryAfterALostResponseReusesTheKey(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	at(t, start)
	var mu sync.Mutex
	var keys []string
	lose := true
	f := &fakeHub{reply: `{"message_id":"ms_1"}`}
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			mu.Lock()
			drop := lose
			lose = false
			mu.Unlock()
			f.ServeHTTP(w, r)
			// Recorded before the answer can reach the caller: once the connection drops, the
			// caller retries, and the test reads keys as soon as the retry returns.
			mu.Lock()
			keys = append(keys, f.last(t).body["key"].(string))
			mu.Unlock()
			if drop {
				// The hub has the message, but the caller never hears so.
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		f.ServeHTTP(w, r)
	})
	session := connectHandler(t, hub)
	args := map[string]any{"to": []string{"a"}, "subject": "s", "body": "b"}
	if _, failed := use(t, session, "send", args); !failed {
		t.Fatal("the lost response was reported as a success")
	}
	at(t, start.Add(time.Minute))
	out, failed := use(t, session, "send", args)
	if failed {
		t.Fatal(out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] != keys[1] || out["key"] != keys[0] || !strings.HasPrefix(keys[0], "derived:") {
		t.Fatalf("keys %v, returned %v: a retry must reuse the first key", keys, out["key"])
	}
}

// The same message sent on purpose eleven minutes later is a new send, not a retry.
func TestAnIdenticalSendInALaterWindowGetsANewKey(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	f := &fakeHub{reply: `{}`}
	session := connect(t, f)
	args := map[string]any{"to": []string{"a"}, "body": "ping"}
	at(t, start)
	first, _ := use(t, session, "send", args)
	at(t, start.Add(11*time.Minute))
	second, _ := use(t, session, "send", args)
	if first["key"] == second["key"] {
		t.Fatalf("an identical send eleven minutes later reused key %v", first["key"])
	}
}

// Different arguments get different keys, and a key the caller passes wins. A claim keeps a
// fresh key: the same claim after a release within the window must be a new claim, not the
// released one replayed from the hub's cache.
func TestDerivedKeysFollowTheArgumentsAndAnExplicitKeyWins(t *testing.T) {
	at(t, time.Unix(1_800_000_000, 0))
	f := &fakeHub{reply: `{}`}
	session := connect(t, f)
	a, _ := use(t, session, "send", map[string]any{"to": []string{"a"}, "body": "one"})
	b, _ := use(t, session, "send", map[string]any{"to": []string{"a"}, "body": "two"})
	mine, _ := use(t, session, "send", map[string]any{"to": []string{"a"}, "body": "one", "key": "mine"})
	c1, _ := use(t, session, "claim", map[string]any{"kind": "exact", "path": "p"})
	c2, _ := use(t, session, "claim", map[string]any{"kind": "exact", "path": "p"})
	c3, _ := use(t, session, "claim", map[string]any{"kind": "exact", "path": "q"})
	if a["key"] == b["key"] || mine["key"] != "mine" || c1["key"] == c2["key"] || c1["key"] == c3["key"] || strings.HasPrefix(c1["key"].(string), "derived:") {
		t.Fatalf("send %v %v %v, claim %v %v %v", a["key"], b["key"], mine["key"], c1["key"], c2["key"], c3["key"])
	}
}

// A derived key belongs to the session. Its next generation makes the same key, and another
// session that sends the same words makes its own. When a hub does not name the session, the
// Execution and generation decide.
func TestADerivedKeyBelongsToTheSession(t *testing.T) {
	at(t, time.Unix(1_800_000_000, 0))
	key := func(generation int, session string) any {
		t.Helper()
		bind := fmt.Sprintf(`{"execution_id":"ex","generation":%d,"repository_id":"rp"%s}`, generation, session)
		out, failed := use(t, connect(t, &fakeHub{reply: `{}`, bind: bind}), "send", map[string]any{"to": []string{"a"}, "body": "b"})
		if failed {
			t.Fatal(out)
		}
		return out["key"]
	}
	named, other := `,"session_id":"s"`, `,"session_id":"other"`
	first := key(1, named)
	if next := key(2, named); next != first {
		t.Errorf("the session's next generation made the key %v, the first made %v", next, first)
	}
	if key(1, other) == first {
		t.Errorf("another session made the same key %v", first)
	}
	if key(1, "") == key(2, "") {
		t.Error("two generations without a known session made the same key")
	}
}

// Claim, release, then the same claim again within the window must be a new claim. A key
// derived from the arguments would make the hub replay the released claim from its cache, which
// then fails as no longer live, so every claim without a key gets a fresh one.
func TestClaimReleaseClaimUsesAFreshKeyEachTime(t *testing.T) {
	at(t, time.Unix(1_800_000_000, 0))
	f := &fakeHub{reply: `{"fence":7,"token":"tok"}`}
	session := connect(t, f)
	first, _ := use(t, session, "claim", map[string]any{"kind": "exact", "path": "p"})
	use(t, session, "release", map[string]any{"fence": 7, "token": "tok"})
	second, _ := use(t, session, "claim", map[string]any{"kind": "exact", "path": "p"})
	if first["key"] == second["key"] {
		t.Fatalf("the claim after the release reused key %v", first["key"])
	}
}

// An outage that loses the answer to a send can also outlast the session's lease, so the retry
// comes from the session's next generation. The recipient still gets one message, whether the
// retry brings the key that the error named or none, and the sender learns its ID.
func TestARetryAfterTheSessionLostItsLeaseDoesNotSendAgain(t *testing.T) {
	for _, brings := range []string{"no key", "the key from the error"} {
		t.Run(brings, func(t *testing.T) {
			clock := &batchTestClock{wall: time.Unix(1_800_000_000, 0), tick: 1000}
			at(t, clock.Now())
			s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			call := func(operation string, r store.Request) map[string]any {
				t.Helper()
				out, err := s.Call(t.Context(), operation, r)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			register := func(client, session, worktree string) (store.Request, string) {
				t.Helper()
				out := call("sessions", store.Request{Client: client, Host: "h", SessionID: session, Cwd: worktree, Worktree: worktree, RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"})
				return store.Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}, out["agent"].(map[string]any)["name"].(string)
			}
			sender, _ := register("claude", "s", "/sender")
			recipient, to := register("codex", "r", "/recipient")

			h := hub.New(s, "token", []string{"iris.test"})
			var lost atomic.Bool
			session, _ := lostSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Host = "iris.test"
				if r.URL.Path == "/v1/messages" && !lost.Swap(true) {
					h.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler) // The hub has the message, but the caller never hears so.
				}
				h.ServeHTTP(w, r)
			}), "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})
			args := map[string]any{"to": []string{to}, "subject": "s", "body": "b"}
			out, failed := use(t, session, "send", args)
			if !failed {
				t.Fatalf("the lost answer was reported as a success: %v", out)
			}
			if brings == "the key from the error" {
				args["key"] = out["error"].(map[string]any)["details"].(map[string]any)["key"]
			}

			// A heartbeat of iris mcp makes the lease a minute long, and the outage lasts two.
			call("heartbeat", store.Request{ExecutionID: sender.ExecutionID, Generation: sender.Generation, Source: "shim"})
			clock.advance(2 * time.Minute)
			at(t, clock.Now())
			if next, _ := register("claude", "s", "/sender"); next.Generation != sender.Generation+1 {
				t.Fatalf("the session came back as generation %d after %d", next.Generation, sender.Generation)
			}

			out, failed = use(t, session, "send", args)
			if failed {
				t.Fatalf("the retry was refused: %v", out)
			}
			got := call("inbox", recipient)["deliveries"].([]map[string]any)
			if len(got) != 1 || out["message_id"] != got[0]["message_id"] {
				t.Fatalf("the recipient has %d copies, and the retry answered %v", len(got), out)
			}
		})
	}
}
