package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestHTTPSessionsEndAndSupersedeProcessRoutes(t *testing.T) {
	clock := newLockedClock(time.Unix(1800000000, 0))
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	srv := startMixedHub(s)
	t.Cleanup(srv.Close)

	doRaw := func(token string, raw []byte, cookies []*http.Cookie, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/sessions/end", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for _, ck := range cookies {
			req.AddCookie(ck)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != want {
			t.Fatalf("status=%d want=%d", res.StatusCode, want)
		}
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Mint a host-bound token for "host".
	hostToken, err := s.AddHostToken(t.Context(), "bound-host", "host")
	if err != nil {
		t.Fatal(err)
	}

	// Authentication and authorization fences on POST /v1/sessions/end.
	validBody := []byte(`{"client":"kimi","host":"host","session_id":"missing","generation":0}`)
	doRaw("", validBody, nil, http.StatusUnauthorized)
	doRaw("wrong-token", validBody, nil, http.StatusUnauthorized)
	doRaw("", validBody, []*http.Cookie{{Name: consoleCookieName, Value: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}}, http.StatusUnauthorized)
	doRaw(hostToken, []byte(`{"client":"human","host":"host","session_id":"h1","generation":0}`), nil, http.StatusForbidden)
	doRaw(hostToken, []byte(`{"client":"kimi","host":"other-host","session_id":"h1","generation":0}`), nil, http.StatusUnauthorized)
	doRaw(hostToken, []byte(`{"client":"kimi","host":"bad:host","session_id":"h1","generation":0}`), nil, http.StatusBadRequest)
	doRaw(hostToken, []byte(`{"client":"kimi","host":"\uD800","session_id":"h1","generation":0}`), nil, http.StatusBadRequest)

	// End-to-end hubclient SupersedeProcess + EndSession flow over HTTP.
	client := &hubclient.Client{Config: mixedHubConfig{url: srv.URL, token: hostToken}}

	noop, err := client.EndSession(t.Context(), hubclient.SessionEndRequest{
		Client: "kimi", Host: "host", SessionID: "never-seen", Generation: 0,
	})
	if err != nil || noop.Ended || noop.ExecutionID != "" || noop.Generation != 0 {
		t.Fatalf("expected ended:false no-op, got %+v, %v", noop, err)
	}

	first, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{
		Client: "kimi", Host: "host", SessionID: "clear-1",
		CWD: "/repo/w", Worktree: "/repo/w", Branch: "main", Source: "hook",
		ClientPID: 551, ClientPIDStartMS: 9551, SingleSession: true, SupersedeProcess: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	second, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{
		Client: "kimi", Host: "host", SessionID: "clear-2",
		CWD: "/repo/w", Worktree: "/repo/w", Branch: "main", Source: "hook",
		ClientPID: 551, ClientPIDStartMS: 9551, SingleSession: true, SupersedeProcess: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Agent.ID != first.Agent.ID || second.ExecutionID == first.ExecutionID {
		t.Fatalf("HTTP supersession did not preserve Agent across /clear: first=%+v second=%+v", first, second)
	}

	// Late end of clear-1 replays idempotently with actual ended generation 1.
	lateEnd, err := client.EndSession(t.Context(), hubclient.SessionEndRequest{
		Client: "kimi", Host: "host", SessionID: "clear-1", Generation: 0,
	})
	if err != nil || !lateEnd.Ended || lateEnd.ExecutionID != first.ExecutionID || lateEnd.Generation != 1 {
		t.Fatalf("late EndSession replay: %+v, %v", lateEnd, err)
	}

	// Active clear-2 ends atomically via EndSession and returns its generation.
	activeEnd, err := client.EndSession(t.Context(), hubclient.SessionEndRequest{
		Client: "kimi", Host: "host", SessionID: "clear-2", Generation: second.Generation,
	})
	if err != nil || !activeEnd.Ended || activeEnd.ExecutionID != second.ExecutionID || activeEnd.Generation != second.Generation {
		t.Fatalf("active EndSession: %+v, %v", activeEnd, err)
	}
}
