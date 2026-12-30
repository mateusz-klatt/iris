package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectWithOptions(t *testing.T, resolver *binding.Resolver, opts ...Option) *mcp.ClientSession {
	t.Helper()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	server := New(resolver, opts...)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Run(ctx, serverSide)
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "antigravity-client", Version: "1.6.4"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = session.Close()
		<-done
	})
	return session
}

func waitCall(ctx context.Context, session *mcp.ClientSession, args map[string]any, convID string) (*mcp.CallToolResult, error) {
	req := &mcp.CallToolParams{Name: AntigravityWaitTool, Arguments: args}
	if convID != "" {
		req.Meta = mcp.Meta{"antigravity.google/conversation_id": convID}
	}
	return session.CallTool(ctx, req)
}

func decodeToolJSON(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content type %T", res.Content[0])
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(tc.Text), &out); err != nil {
		t.Fatalf("decode %q: %v", tc.Text, err)
	}
	return out
}

func testResolver(url string, httpClient *http.Client) *binding.Resolver {
	r := binding.New(&hubclient.Client{Config: config{url: url}, HTTP: httpClient}, "antigravity")
	r.Getenv = func(string) string { return "" }
	r.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 400, StartMS: 4000, Name: "agy"}, nil }
	return r
}

func TestAntigravityWaitToolOnlyExposedWhenConfiguredAndValidatesArgs(t *testing.T) {
	// Default server does not expose wait_for_attention.
	defaultSession := connect(t, &fakeHub{})
	tools, err := defaultSession.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == AntigravityWaitTool {
			t.Fatalf("default MCP server unexpectedly exposed %s", AntigravityWaitTool)
		}
	}

	// Configured server exposes read-only wait_for_attention and rejects invalid args.
	srv := httptest.NewServer(&fakeHub{})
	defer srv.Close()
	r := testResolver(srv.URL, srv.Client())
	session := connectWithOptions(t, r, WithAntigravityWait(AntigravityWaitConfig{}))
	tools, err = session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == AntigravityWaitTool {
			found = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatalf("unexpected annotations: %+v", tool.Annotations)
			}
		}
	}
	if !found {
		t.Fatalf("%s not registered", AntigravityWaitTool)
	}
	// Invalid argument JSON (schema rejects non-string execution, or call handler rejects invalid JSON).
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: AntigravityWaitTool, Arguments: json.RawMessage(`{"execution":123}`)})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("invalid arguments were accepted: res=%+v err=%v", res, err)
	}
}

func TestAntigravityWaitReturnsContentFreeAttentionAntiSpinAndToldSuppression(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(configDir, "hub.token")
	sessions := hook.NewSessions(tokenFile)

	var (
		mu       sync.Mutex
		unread   = 1
		avail    = 0
		cursor   = int64(5)
		highW    = int64(5)
		streamID = "st-1"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-1","generation":1,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-1","generation":1}`))
		case "/v1/events":
			mu.Lock()
			resp := map[string]any{
				"stream":     streamID,
				"high_water": highW,
				"attention": map[string]any{
					"unread":     unread,
					"available":  avail,
					"high_water": highW,
					"identity":   map[string]any{"stream": streamID, "cursor": cursor},
				},
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			<-req.Context().Done()
		}
	}))
	defer srv.Close()

	procs := map[int]proc.Snapshot{
		400: {PID: 400, StartMS: 4000},
		401: {PID: 401, StartMS: 4001},
		402: {PID: 402, StartMS: 4002},
		500: {PID: 500, StartMS: 5000},
	}
	r := testResolver(srv.URL, srv.Client())
	cfg := AntigravityWaitConfig{
		ConfigDir:     configDir,
		Ancestor:      r.Ancestor,
		Sessions:      sessions,
		Timeout:       5 * time.Second,
		CheckInterval: 20 * time.Millisecond,
		BackoffBase:   10 * time.Millisecond,
		BackoffMax:    40 * time.Millisecond,
		SelfPID:       func() int { return 500 },
		Lookup:        func(pid int) (proc.Snapshot, bool) { s, ok := procs[pid]; return s, ok },
	}
	session := connectWithOptions(t, r, WithAntigravityWait(cfg))

	// 1. Unread mail wakes immediately with content-free message.
	res, err := waitCall(t.Context(), session, map[string]any{}, "conv-1")
	if err != nil || res.IsError {
		t.Fatalf("first wait = %+v, %v", res, err)
	}
	got := decodeToolJSON(t, res)
	if got["attention"] != true || got["message"] != "Iris: new mail is waiting. Use the inbox tool." {
		t.Fatalf("unexpected unread result: %+v", got)
	}

	// 2. Newer freed claim wakes with claim-only message.
	mu.Lock()
	unread, avail, cursor, highW = 0, 1, 6, 6
	mu.Unlock()
	res, err = waitCall(t.Context(), session, map[string]any{}, "conv-1")
	if err != nil || res.IsError {
		t.Fatalf("claim wait = %+v, %v", res, err)
	}
	got = decodeToolJSON(t, res)
	if got["attention"] != true || got["message"] != "Iris: a freed claim is waiting. Use the claims tool." {
		t.Fatalf("unexpected claim result: %+v", got)
	}

	// 3. Both unread mail and freed claim wake with combined content-free message.
	mu.Lock()
	unread, avail, cursor, highW = 2, 1, 7, 7
	mu.Unlock()
	res, err = waitCall(t.Context(), session, map[string]any{}, "conv-1")
	if err != nil || res.IsError {
		t.Fatalf("both wait = %+v, %v", res, err)
	}
	got = decodeToolJSON(t, res)
	if got["attention"] != true || got["message"] != "Iris: new mail and a freed claim are waiting. Use the inbox and claims tools." {
		t.Fatalf("unexpected combined result: %+v", got)
	}

	// 4. Calling again without acking the same identity does NOT spin; it waits until timeout.
	// Use a dedicated waiter and agy process so the initial wake runs with a generous timeout and the
	// second call exercises the in-memory alreadyWoken guard with a short timeout.
	spinCfg := cfg
	spinCfg.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 401, StartMS: 4001, Name: "agy"}, nil }
	spinWaiter := newAntigravityWaiter(spinCfg)
	out, err := spinWaiter.Wait(t.Context(), testResolver(srv.URL, srv.Client()), "", mcp.Meta{"antigravity.google/conversation_id": "conv-spin"})
	if err != nil || out.(map[string]any)["attention"] != true {
		t.Fatalf("initial anti-spin wake = %+v, %v", out, err)
	}
	spinWaiter.cfg.Timeout = 250 * time.Millisecond
	out, err = spinWaiter.Wait(t.Context(), testResolver(srv.URL, srv.Client()), "", mcp.Meta{"antigravity.google/conversation_id": "conv-spin"})
	if err != nil {
		t.Fatalf("anti-spin wait error: %v", err)
	}
	got = out.(map[string]any)
	if got["attention"] != false || got["timed_out"] != true {
		t.Fatalf("expected timeout without spinning on same identity: %+v", got)
	}

	// 5. Hook told state suppresses already-told identity (conv-told) until a newer cursor arrives.
	hubForHook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(`{"execution_id":"ex-2","generation":1,"repository_id":"rp-1","attention":{"unread":1,"available":0,"high_water":10,"identity":{"stream":"st-1","cursor":10}}}`))
	}))
	defer hubForHook.Close()
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = (hook.Runner{
		ClientName: "antigravity",
		EventName:  "PreInvocation",
		Stdin:      strings.NewReader(`{"conversationId":"conv-told"}`),
		Hub:        &hubclient.Client{Config: config{url: hubForHook.URL}, HTTP: hubForHook.Client()},
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return tokenFile
			}
			return ""
		},
	}).WithTestTimeStopped().Run()
	if snap, err := sessions.Told("antigravity", "conv-told"); err != nil || !snap.Identity.Pending || snap.Identity.Cursor != 10 {
		t.Fatalf("expected hook told snapshot at cursor 10, got %+v, err=%v", snap, err)
	}

	// Assert Sessions.Told suppression directly (cursor 10 suppressed, cursor 11 wakes) so
	// behavior and coverage never race a short HTTP timeout on loaded CI runners.
	toldWaiter := newAntigravityWaiter(cfg)
	if msg, wake, retry := toldWaiter.checkAttention(
		t.Context(),
		0,
		hook.AntigravityWaiterOwner{SessionID: "conv-told"},
		"ex-2",
		waitAttentionRead{
			Stream:    "st-1",
			HighWater: 10,
			Attention: hubclient.Attention{Unread: 1, Identity: hubclient.Identity{Known: true, Pending: true, Stream: "st-1", Cursor: 10}},
		},
	); wake || retry || msg != "" {
		t.Fatalf("already-told cursor 10 = (%q, wake=%v, retry=%v), want suppressed", msg, wake, retry)
	}
	if msg, wake, retry := toldWaiter.checkAttention(
		t.Context(),
		0,
		hook.AntigravityWaiterOwner{SessionID: "conv-told"},
		"ex-2",
		waitAttentionRead{
			Stream:    "st-1",
			HighWater: 11,
			Attention: hubclient.Attention{Unread: 1, Identity: hubclient.Identity{Known: true, Pending: true, Stream: "st-1", Cursor: 11}},
		},
	); !wake || retry || msg != "Iris: new mail is waiting. Use the inbox tool." {
		t.Fatalf("newer cursor 11 = (%q, wake=%v, retry=%v), want wake", msg, wake, retry)
	}

	mu.Lock()
	unread, avail, cursor, highW = 1, 0, 10, 10
	mu.Unlock()
	toldCfg := cfg
	toldCfg.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 402, StartMS: 4002, Name: "agy"}, nil }
	toldCfg.Timeout = 400 * time.Millisecond
	toldSession := connectWithOptions(t, testResolver(srv.URL, srv.Client()), WithAntigravityWait(toldCfg))
	res, err = waitCall(t.Context(), toldSession, map[string]any{}, "conv-told")
	if err != nil || res.IsError {
		t.Fatalf("told-suppressed wait = %+v, %v", res, err)
	}
	got = decodeToolJSON(t, res)
	if got["attention"] != false || got["timed_out"] != true {
		t.Fatalf("already-told identity unexpectedly woke: %+v", got)
	}
}

func TestAntigravityWaitSurvivesShortHubRestartAndWakesOnWSFrame(t *testing.T) {
	var (
		mu         sync.Mutex
		hubDown    = true // start with a brief hub outage on ResolveCall / events
		failEvents = true
		wsCount    atomic.Int32
		hasMail    = false
		mailCursor = int64(1)
		frameCh    = make(chan string, 8)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		down := hubDown
		fEv := failEvents
		mail := hasMail
		cur := mailCursor
		mu.Unlock()
		switch req.URL.Path {
		case "/v1/bind":
			if down {
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				mu.Lock()
				hubDown = false
				mu.Unlock()
				return
			}
			_, _ = w.Write([]byte(`{"execution_id":"ex-restart","generation":2,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-restart","generation":2}`))
		case "/v1/events":
			if fEv {
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				mu.Lock()
				failEvents = false
				mu.Unlock()
				return
			}
			id := any(nil)
			unread := 0
			if mail {
				id = map[string]any{"stream": "st-r", "cursor": cur}
				unread = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-r",
				"high_water": cur,
				"attention": map[string]any{
					"unread":     unread,
					"available":  0,
					"high_water": cur,
					"identity":   id,
				},
			})
		case "/v1/watch":
			n := wsCount.Add(1)
			if n == 1 {
				// First WS dial hits a brief 503 during restart.
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				return
			}
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			if n == 2 {
				// Second WS drops mid-connection (simulating a hub restart) -> waiter must reconnect silently!
				_ = c.Write(req.Context(), websocket.MessageText, []byte(`{"stream":"st-r","cursor":2,"kind":"claim_released"}`))
				_ = c.Write(req.Context(), websocket.MessageText, []byte(`{"stream":"st-r","cursor":2,"kind":"reset"}`))
				return
			}
			if n == 3 {
				// Third WS sends bad JSON to verify silent reconnect on corrupted frame.
				_ = c.Write(req.Context(), websocket.MessageText, []byte(`{bad-json`))
				return
			}
			// Fourth WS stays open and pushes a real inbox_changed frame!
			for {
				select {
				case <-req.Context().Done():
					return
				case frame := <-frameCh:
					if err := c.Write(req.Context(), websocket.MessageText, []byte(frame)); err != nil {
						return
					}
				}
			}
		}
	}))
	defer srv.Close()

	// Advance fake clock after WS opens so backoff-reset branch is covered cleanly.
	var clockMu sync.Mutex
	curTime := time.Unix(1800000000, 0)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		curTime = curTime.Add(5 * time.Second)
		return curTime
	}

	r := testResolver(srv.URL, srv.Client())
	session := connectWithOptions(t, r, WithAntigravityWait(AntigravityWaitConfig{
		Timeout:       10 * time.Second,
		CheckInterval: 20 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
		Now:           nowFn,
	}))

	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := waitCall(t.Context(), session, map[string]any{}, "conv-restart")
		if err != nil {
			t.Errorf("waitCall error: %v", err)
			return
		}
		done <- res
	}()

	// Wait until the waiter has survived the initial 503s, reset, and bad-json drop and connected to WS #4.
	deadline := time.Now().Add(5 * time.Second)
	for wsCount.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if wsCount.Load() < 4 {
		t.Fatalf("waiter did not reconnect across simulated restart: wsCount=%d", wsCount.Load())
	}
	select {
	case early := <-done:
		t.Fatalf("waiter woke prematurely during hub restart: %+v", decodeToolJSON(t, early))
	default:
	}

	// Now real mail arrives!
	mu.Lock()
	hasMail = true
	mailCursor = 9
	mu.Unlock()
	frameCh <- `{"stream":"st-r","cursor":9,"kind":"inbox_changed"}`

	select {
	case res := <-done:
		got := decodeToolJSON(t, res)
		if got["attention"] != true || got["message"] != "Iris: new mail is waiting. Use the inbox tool." {
			t.Fatalf("unexpected wake after restart: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not wake when mail arrived after hub restart")
	}
}

func TestAntigravityWaitSupersedesInProcessGuardsCrossProcessAndStopsWhenDisabled(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsReady := make(chan struct{}, 10)
	var (
		mu      sync.Mutex
		hasMail bool
		frameCh = make(chan string, 4)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-s","generation":1,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-s","generation":1}`))
		case "/v1/events":
			mu.Lock()
			mail := hasMail
			mu.Unlock()
			id := any(nil)
			unread := 0
			if mail {
				id = map[string]any{"stream": "st-s", "cursor": 3}
				unread = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-s",
				"high_water": 3,
				"attention":  map[string]any{"unread": unread, "available": 0, "high_water": 3, "identity": id},
			})
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case wsReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-req.Context().Done():
					return
				case f := <-frameCh:
					_ = c.Write(req.Context(), websocket.MessageText, []byte(f))
				}
			}
		}
	}))
	defer srv.Close()

	procs := map[int]proc.Snapshot{
		400: {PID: 400, StartMS: 4000},
		501: {PID: 501, StartMS: 5001},
		502: {PID: 502, StartMS: 5002},
	}
	lookup := func(pid int) (proc.Snapshot, bool) { s, ok := procs[pid]; return s, ok }
	r1 := testResolver(srv.URL, srv.Client())
	cfg1 := AntigravityWaitConfig{
		ConfigDir:     configDir,
		Ancestor:      r1.Ancestor,
		Timeout:       10 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
		SelfPID:       func() int { return 501 },
		Lookup:        lookup,
	}
	session1 := connectWithOptions(t, r1, WithAntigravityWait(cfg1))

	// 1. Start wait #1 for conv-1.
	res1Ch := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := waitCall(t.Context(), session1, map[string]any{}, "conv-1")
		res1Ch <- res
	}()
	<-wsReady

	// 2. Second MCP process (simulating agy --server) calling wait_for_attention for conv-1 gets duplicate immediately.
	r2 := testResolver(srv.URL, srv.Client())
	cfg2 := cfg1
	cfg2.SelfPID = func() int { return 502 }
	session2 := connectWithOptions(t, r2, WithAntigravityWait(cfg2))
	dupRes, err := waitCall(t.Context(), session2, map[string]any{}, "conv-1")
	if err != nil || dupRes.IsError {
		t.Fatalf("duplicate wait = %+v, %v", dupRes, err)
	}
	if got := decodeToolJSON(t, dupRes); got["duplicate"] != true {
		t.Fatalf("second MCP process did not report duplicate: %+v", got)
	}

	// 3. Simulate /clear updating current_session_id to conv-2: mail arriving for conv-1 stays quiet!
	_ = (hook.Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader(`{"conversationId":"conv-2"}`),
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return filepath.Join(configDir, "hub.token")
			}
			return ""
		},
		Ancestor: r1.Ancestor,
	}).WithTestTimeStopped().Run()
	mu.Lock()
	hasMail = true
	mu.Unlock()
	frameCh <- `{"stream":"st-s","cursor":3,"kind":"inbox_changed"}`
	select {
	case early := <-res1Ch:
		t.Fatalf("superseded conv-1 waiter woke conv-2 while idle: %+v", decodeToolJSON(t, early))
	case <-time.After(60 * time.Millisecond):
	}

	// 4. Starting wait #2 for conv-2 on session1 (with empty meta -> falls back to ReadAntigravitySession!)
	// immediately supersedes wait #1 and absorbs its stopped result, while wait #2 wakes for conv-2!
	mu.Lock()
	hasMail = false
	mu.Unlock()
	res2Ch := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := waitCall(t.Context(), session1, map[string]any{}, "")
		res2Ch <- res
	}()
	select {
	case r1Res := <-res1Ch:
		if got := decodeToolJSON(t, r1Res); got["stopped"] != true {
			t.Fatalf("superseded wait #1 = %+v, want stopped=true", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait #1 was not superseded by wait #2")
	}
	<-wsReady

	// 5. Turning MCP wake off mid-wait stops wait #2 cleanly.
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case r2Res := <-res2Ch:
		if got := decodeToolJSON(t, r2Res); got["stopped"] != true {
			t.Fatalf("disabled wait #2 = %+v, want stopped=true", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait #2 did not stop when wake was disabled")
	}

	// 6. Calling wait while wake is already disabled returns stopped immediately.
	offRes, err := waitCall(t.Context(), session1, map[string]any{}, "conv-2")
	if err != nil || decodeToolJSON(t, offRes)["stopped"] != true {
		t.Fatalf("wait while disabled = %+v, %v", offRes, err)
	}
}

type errConfig struct {
	url string
	err error
}

func (c errConfig) HubURL() string         { return c.url }
func (c errConfig) Token() (string, error) { return "", c.err }

func TestAntigravityWaitErrorsTLSAndPermanentFailurePaths(t *testing.T) {
	// 1. dialWaitWS: invalid URL, token error, TLS wss://, 401 unauthorized, redirect refused.
	badURLHub := &hubclient.Client{Config: config{url: "http://example.com"}}
	if _, err := dialWaitWS(t.Context(), badURLHub, binding.Bound{ExecutionID: "e"}, 0, ""); err == nil {
		t.Fatal("non-loopback http URL succeeded")
	}
	badTokHub := &hubclient.Client{Config: errConfig{url: "http://127.0.0.1:7878", err: errors.New("no token")}}
	if _, err := dialWaitWS(t.Context(), badTokHub, binding.Bound{ExecutionID: "e"}, 0, ""); err == nil {
		t.Fatal("token error succeeded")
	}
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
		if err != nil {
			return
		}
		_ = c.Close(websocket.StatusNormalClosure, "ok")
	}))
	defer tlsSrv.Close()
	c, err := dialWaitWS(t.Context(), &hubclient.Client{Config: config{url: tlsSrv.URL}, HTTP: tlsSrv.Client()}, binding.Bound{ExecutionID: "e"}, 0, "")
	if err != nil {
		t.Fatalf("TLS wss dial failed: %v", err)
	}
	_ = c.CloseNow()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "http://127.0.0.1:1/", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, err := dialWaitWS(t.Context(), &hubclient.Client{Config: config{url: redirSrv.URL}, HTTP: redirSrv.Client()}, binding.Bound{ExecutionID: "e"}, 0, ""); err == nil {
		t.Fatal("redirect succeeded")
	}

	// 2. Permanent 401 unauthorized on /v1/bind, /v1/events, and /v1/watch returns error immediately.
	for _, stage := range []string{"bind", "events", "watch"} {
		t.Run("unauthorized_"+stage, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/v1/bind":
					if stage == "bind" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"execution_id":"ex","generation":1,"repository_id":"rp"}`))
				case "/v1/events":
					if stage == "events" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"stream":"st","high_water":1,"attention":{"unread":0,"available":0,"high_water":1,"identity":null}}`))
				case "/v1/watch":
					w.WriteHeader(http.StatusUnauthorized)
				}
			}))
			defer srv.Close()
			r := testResolver(srv.URL, srv.Client())
			session := connectWithOptions(t, r, WithAntigravityWait(AntigravityWaitConfig{Timeout: time.Second}))
			res, err := waitCall(t.Context(), session, map[string]any{}, "conv-u")
			if err != nil || !res.IsError {
				t.Fatalf("stage %s expected error result: %+v, %v", stage, res, err)
			}
		})
	}

	// 3. Persistent "lost" past RecoveryGrace returns error.
	lostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
	}))
	defer lostSrv.Close()
	rLost := testResolver(lostSrv.URL, lostSrv.Client())
	sessionLost := connectWithOptions(t, rLost, WithAntigravityWait(AntigravityWaitConfig{
		Timeout:       2 * time.Second,
		RecoveryGrace: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
	}))
	resLost, err := waitCall(t.Context(), sessionLost, map[string]any{}, "conv-l")
	if err != nil || !resLost.IsError {
		t.Fatalf("persistent lost expected error: %+v, %v", resLost, err)
	}

	// 4. Parent context cancellation during sleep or stream returns parent error cleanly.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	w := newAntigravityWaiter(AntigravityWaitConfig{
		Timeout:     time.Second,
		BackoffBase: time.Second,
	})
	parentCtx, parentCancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(25 * time.Millisecond)
		parentCancel()
	}()
	if _, err := w.Wait(parentCtx, testResolver(failSrv.URL, failSrv.Client()), "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancel = %v, want context.Canceled", err)
	}

	// 5. Already-cancelled context on entry and readAttention failure after WS frame + Rebound tick + Claim conflict.
	if _, err := w.Wait(parentCtx, testResolver(failSrv.URL, failSrv.Client()), "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled ctx = %v, want context.Canceled", err)
	}

	// WS frame triggers readAttention error while a second frame is guaranteed parked in the
	// reader goroutine's select, proving readCtx cancellation exits the reader cleanly on teardown.
	var evCalls atomic.Int32
	ev2Hit := make(chan struct{}, 1)
	ev2Release := make(chan struct{})
	wsErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-we","generation":1,"repository_id":"rp"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-we","generation":1}`))
		case "/v1/events":
			if evCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"stream":"st","high_water":1,"attention":{"unread":0,"available":0,"high_water":1,"identity":null}}`))
				return
			}
			select {
			case ev2Hit <- struct{}{}:
			default:
			}
			select {
			case <-ev2Release:
			case <-req.Context().Done():
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			_ = c.Write(req.Context(), websocket.MessageText, []byte(`{"stream":"st","cursor":2,"kind":"inbox_changed"}`))
			select {
			case <-ev2Hit:
			case <-req.Context().Done():
				return
			}
			// Main loop is parked in /v1/events #2, so frame #2 blocks on the unbuffered frames channel.
			_ = c.Write(req.Context(), websocket.MessageText, []byte(`{"stream":"st","cursor":3,"kind":"claim_released"}`))
			waitForReaderBlockedInSelect(t)
			close(ev2Release)
			<-req.Context().Done()
		}
	}))
	defer wsErrSrv.Close()
	p2Ctx, p2Cancel := context.WithCancel(t.Context())
	go func() {
		<-ev2Release
		time.Sleep(15 * time.Millisecond)
		p2Cancel()
	}()
	w2 := newAntigravityWaiter(AntigravityWaitConfig{Timeout: 5 * time.Second, BackoffBase: 500 * time.Millisecond})
	if _, err := w2.Wait(p2Ctx, testResolver(wsErrSrv.URL, wsErrSrv.Client()), "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-watch cancel = %v, want context.Canceled", err)
	}

	// Cancel during backoff sleep after a transient /v1/events failure.
	evDownHit := make(chan struct{}, 1)
	evDownSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/bind" {
			_, _ = w.Write([]byte(`{"execution_id":"ex-ed","generation":1,"repository_id":"rp"}`))
			return
		}
		select {
		case evDownHit <- struct{}{}:
		default:
		}
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer evDownSrv.Close()
	p3Ctx, p3Cancel := context.WithCancel(t.Context())
	go func() {
		<-evDownHit
		time.Sleep(15 * time.Millisecond)
		p3Cancel()
	}()
	w3 := newAntigravityWaiter(AntigravityWaitConfig{Timeout: 5 * time.Second, BackoffBase: 500 * time.Millisecond})
	if _, err := w3.Wait(p3Ctx, testResolver(evDownSrv.URL, evDownSrv.Client()), "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("events-backoff cancel = %v, want context.Canceled", err)
	}

	// Ticker detects resolver.Lost(), and wakeDisabled() immediately after watchStream drops exits without sleeping.
	var wsSeen atomic.Int32
	var hbLost atomic.Bool
	cfgDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(cfgDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tickSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/v1/bind":
			if wsSeen.Load() >= 1 {
				_, _ = w.Write([]byte(`{"execution_id":"ex-t2","generation":2,"repository_id":"rp"}`))
				return
			}
			_, _ = w.Write([]byte(`{"execution_id":"ex-t","generation":1,"repository_id":"rp"}`))
		case strings.HasSuffix(req.URL.Path, "/heartbeat"):
			if hbLost.Load() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"execution_id":"ex-t","generation":1}`))
		case req.URL.Path == "/v1/events":
			_, _ = w.Write([]byte(`{"stream":"st","high_water":1,"attention":{"unread":0,"available":0,"high_water":1,"identity":null}}`))
		case req.URL.Path == "/v1/watch":
			n := wsSeen.Add(1)
			if n == 2 {
				// Disable wake right as the WS dial fails so the post-watch wakeDisabled check runs without sleeping.
				_ = os.WriteFile(hook.AntigravityWakePath(cfgDir), []byte("off\n"), 0o600)
				http.Error(w, "restarting", http.StatusServiceUnavailable)
				return
			}
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			<-req.Context().Done()
		}
	}))
	defer tickSrv.Close()

	rTick := testResolver(tickSrv.URL, tickSrv.Client())
	wTick := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir:     cfgDir,
		Ancestor:      func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no anc") },
		Timeout:       2 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
	})
	go func() {
		for wsSeen.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		// Mark resolver lost via a 409 lost heartbeat so watchStream's ticker exits via resolver.Lost().
		hbLost.Store(true)
		_ = rTick.Heartbeat(t.Context(), "shim")
		hbLost.Store(false)
	}()
	outTick, err := wTick.Wait(t.Context(), rTick, "", nil)
	if err != nil || outTick.(map[string]any)["stopped"] != true {
		t.Fatalf("tick + post-watch stop = %+v, %v", outTick, err)
	}

	// checkAttention returns false when ClaimAntigravityWaitWake is refused (another live waiter owns conv).
	claimDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(claimDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherSnap := map[int]proc.Snapshot{777: {PID: 777, StartMS: 7770}}
	otherLookup := func(pid int) (proc.Snapshot, bool) { s, ok := otherSnap[pid]; return s, ok }
	if _, err := hook.PublishAntigravityWaiter(claimDir, hook.AntigravityWaiterOwner{
		MCPPID: 777, MCPStartMS: 7770, SessionID: "conv-c", WaitID: "other",
	}, otherLookup); err != nil {
		t.Fatal(err)
	}
	wClaim := newAntigravityWaiter(AntigravityWaitConfig{ConfigDir: claimDir, Lookup: otherLookup})
	if _, ok, retry := wClaim.checkAttention(
		t.Context(),
		0,
		hook.AntigravityWaiterOwner{MCPPID: 888, MCPStartMS: 8880, SessionID: "conv-c", WaitID: "mine"},
		"ex",
		waitAttentionRead{
			Stream:    "st",
			HighWater: 5,
			Attention: hubclient.Attention{Unread: 1, Identity: hubclient.Identity{Known: true, Pending: true, Stream: "st", Cursor: 5}},
		},
	); ok || retry {
		t.Fatalf("checkAttention = ok:%v retry:%v; want false, false when another live waiter owns conv", ok, retry)
	}
}

func TestAntigravityWaitRetriesAfterClaimErrorWithoutNewFrame(t *testing.T) {
	cfgDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(cfgDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snaps := map[int]proc.Snapshot{
		410: {PID: 410, StartMS: 4100},
		411: {PID: 411, StartMS: 4101},
		510: {PID: 510, StartMS: 5100},
	}
	lookup := func(pid int) (proc.Snapshot, bool) { s, ok := snaps[pid]; return s, ok }

	// 1. Mail arrives over WS; first ClaimAntigravityWaitWake fails (busy lock).
	// No second WS frame is sent. The next tick hits a transient /v1/events 503, reconnects,
	// or retries on tick when the lock clears, and still wakes the session.
	var (
		mu             sync.Mutex
		unread         = 0
		cursor         = int64(1)
		failNextEvents = false
		wsConnected    = make(chan struct{}, 4)
		frameCh        = make(chan string, 2)
		framesSent     atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-retry","generation":1,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-retry","generation":1}`))
		case "/v1/events":
			mu.Lock()
			fEv := failNextEvents
			failNextEvents = false
			u, cur := unread, cursor
			mu.Unlock()
			if fEv {
				http.Error(w, "transient", http.StatusServiceUnavailable)
				return
			}
			var id any
			if u > 0 {
				id = map[string]any{"stream": "st-retry", "cursor": cur}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-retry",
				"high_water": cur,
				"attention": map[string]any{
					"unread":     u,
					"available":  0,
					"high_water": cur,
					"identity":   id,
				},
			})
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case wsConnected <- struct{}{}:
			default:
			}
			for {
				select {
				case <-req.Context().Done():
					return
				case frame := <-frameCh:
					framesSent.Add(1)
					if err := c.Write(req.Context(), websocket.MessageText, []byte(frame)); err != nil {
						return
					}
				}
			}
		}
	}))
	defer srv.Close()

	origClaim := claimAntigravityWaitWake
	t.Cleanup(func() { claimAntigravityWaitWake = origClaim })

	// Subcase A: WS frame arrives, claim fails twice (keeping retryPending across a tick),
	// then succeeds on tick #2 with zero additional WS frames.
	var claimCalls atomic.Int32
	claimAntigravityWaitWake = func(ctx context.Context, configDir string, owner hook.AntigravityWaiterOwner, stream string, cur, hw int64, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if claimCalls.Add(1) <= 2 {
			return false, os.ErrDeadlineExceeded
		}
		return origClaim(ctx, configDir, owner, stream, cur, hw, l)
	}

	cfg := AntigravityWaitConfig{
		ConfigDir:     cfgDir,
		Ancestor:      func() (proc.Ancestor, error) { return proc.Ancestor{PID: 410, StartMS: 4100, Name: "agy"}, nil },
		Timeout:       5 * time.Second,
		CheckInterval: 20 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
		SelfPID:       func() int { return 510 },
		Lookup:        lookup,
	}
	session := connectWithOptions(t, testResolver(srv.URL, srv.Client()), WithAntigravityWait(cfg))
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := waitCall(t.Context(), session, map[string]any{}, "conv-retry-ws")
		if err != nil {
			t.Errorf("waitCall error: %v", err)
			return
		}
		done <- res
	}()

	<-wsConnected
	mu.Lock()
	unread, cursor = 1, 7
	mu.Unlock()
	frameCh <- `{"stream":"st-retry","cursor":7,"kind":"inbox_changed"}`

	select {
	case res := <-done:
		got := decodeToolJSON(t, res)
		if got["attention"] != true {
			t.Fatalf("expected wake after transient claim error, got %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter slept past transient claim error instead of retrying on tick")
	}
	if framesSent.Load() != 1 {
		t.Fatalf("framesSent = %d, want 1 (retry must not depend on a second WS frame)", framesSent.Load())
	}
	if claimCalls.Load() != 3 {
		t.Fatalf("claimCalls = %d, want 3 (2 errors + 1 successful retry)", claimCalls.Load())
	}

	// Subcase B: Initial pollAttention hits a claim error, then the first tick's /v1/events
	// read fails (returning aerr to reconnect cleanly), and on reconnect the claim succeeds.
	mu.Lock()
	unread, cursor = 1, 11
	failNextEvents = false
	mu.Unlock()
	claimCalls.Store(0)
	claimAntigravityWaitWake = func(ctx context.Context, configDir string, owner hook.AntigravityWaiterOwner, stream string, cur, hw int64, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if claimCalls.Add(1) == 1 {
			mu.Lock()
			failNextEvents = true
			mu.Unlock()
			return false, os.ErrDeadlineExceeded
		}
		return origClaim(ctx, configDir, owner, stream, cur, hw, l)
	}
	initCfg := cfg
	initCfg.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 411, StartMS: 4101, Name: "agy"}, nil }
	initSession := connectWithOptions(t, testResolver(srv.URL, srv.Client()), WithAntigravityWait(initCfg))
	res, err := waitCall(t.Context(), initSession, map[string]any{}, "conv-retry-init")
	if err != nil || res.IsError {
		t.Fatalf("initial-poll retry wait = %+v, %v", res, err)
	}
	if got := decodeToolJSON(t, res); got["attention"] != true {
		t.Fatalf("expected wake after initial-poll claim error + tick read error, got %+v", got)
	}
}

func TestAntigravityWaitSeparateRPCBudgetsOfflineLossAndSupersededLoss(t *testing.T) {
	// 1. Slow Heartbeat exhausting its own RPCTimeout does not starve ResolveCall on reconnect.
	var (
		hbCalls    atomic.Int32
		wsOpens    atomic.Int32
		mailOpen   atomic.Bool
		budgetDone = make(chan struct{})
	)
	budgetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-budget","generation":1,"repository_id":"rp-1"}`))
		case strings.HasSuffix(req.URL.Path, "/heartbeat"):
			hbCalls.Add(1)
			select {
			case <-budgetDone:
			case <-req.Context().Done():
			}
		case req.URL.Path == "/v1/events":
			var id any
			unread := 0
			if mailOpen.Load() {
				id = map[string]any{"stream": "st-b", "cursor": 4}
				unread = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-b",
				"high_water": 4,
				"attention":  map[string]any{"unread": unread, "available": 0, "high_water": 4, "identity": id},
			})
		case req.URL.Path == "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			if wsOpens.Add(1) == 1 {
				// Drop first WS immediately after setting mail so loop #2 runs Heartbeat + ResolveCall.
				mailOpen.Store(true)
				return
			}
			_, _, _ = c.Read(req.Context())
		}
	}))
	defer budgetSrv.Close()
	defer close(budgetDone)

	rBudget := testResolver(budgetSrv.URL, budgetSrv.Client())
	sessBudget := connectWithOptions(t, rBudget, WithAntigravityWait(AntigravityWaitConfig{
		Timeout:     2 * time.Second,
		RPCTimeout:  30 * time.Millisecond,
		BackoffBase: 5 * time.Millisecond,
		BackoffMax:  10 * time.Millisecond,
	}))
	resBudget, err := waitCall(t.Context(), sessBudget, map[string]any{}, "conv-budget")
	if err != nil || resBudget.IsError {
		t.Fatalf("separate RPC budgets failed: res=%+v err=%v", resBudget, err)
	}
	if got := decodeToolJSON(t, resBudget); got["attention"] != true || hbCalls.Load() == 0 {
		t.Fatalf("expected wake after stalled heartbeat: got=%+v hbCalls=%d", got, hbCalls.Load())
	}

	// 2. Unreachable hub / HTTP 503 after an earlier confirmed loss (*binding.LostError{Cause: 503})
	// does not consume RecoveryGrace while offline, and wakes once connectivity + hook rebind return.
	var (
		phaseMu   sync.Mutex
		phase     = "online-1" // "online-1" -> "lost-then-offline" -> "rebound-2"
		wsDropCh  = make(chan struct{})
		ws1Ready  = make(chan struct{}, 1)
		offline53 atomic.Int32
	)
	offlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		phaseMu.Lock()
		p := phase
		phaseMu.Unlock()
		switch {
		case req.URL.Path == "/v1/bind":
			switch p {
			case "online-1":
				_, _ = w.Write([]byte(`{"execution_id":"ex-off-1","generation":1,"repository_id":"rp-1"}`))
			case "lost-then-offline":
				offline53.Add(1)
				http.Error(w, "gateway unavailable", http.StatusServiceUnavailable)
			case "rebound-2":
				_, _ = w.Write([]byte(`{"execution_id":"ex-off-2","generation":2,"repository_id":"rp-1"}`))
			}
		case strings.HasSuffix(req.URL.Path, "/heartbeat"):
			if p != "online-1" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"expired"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"execution_id":"ex-off-1","generation":1}`))
		case req.URL.Path == "/v1/events":
			if p == "rebound-2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"stream":     "st-off",
					"high_water": 8,
					"attention":  map[string]any{"unread": 1, "available": 0, "high_water": 8, "identity": map[string]any{"stream": "st-off", "cursor": 8}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-off",
				"high_water": 1,
				"attention":  map[string]any{"unread": 0, "available": 0, "high_water": 1, "identity": nil},
			})
		case req.URL.Path == "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case ws1Ready <- struct{}{}:
			default:
			}
			select {
			case <-wsDropCh:
			case <-req.Context().Done():
			}
		}
	}))
	defer offlineSrv.Close()

	rOffline := testResolver(offlineSrv.URL, offlineSrv.Client())
	sessOffline := connectWithOptions(t, rOffline, WithAntigravityWait(AntigravityWaitConfig{
		Timeout:       3 * time.Second,
		RecoveryGrace: 15 * time.Millisecond,
		CheckInterval: 10 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
	}))
	offlineDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := waitCall(t.Context(), sessOffline, map[string]any{}, "conv-offline")
		offlineDone <- res
	}()
	<-ws1Ready

	// Confirm loss on Resolver, then keep hub returning 503 well past RecoveryGrace (15 ms).
	phaseMu.Lock()
	phase = "lost-then-offline"
	phaseMu.Unlock()
	_ = rOffline.Heartbeat(t.Context(), "shim")
	if !rOffline.Lost() {
		t.Fatal("expected resolver.Lost() == true before offline window")
	}
	close(wsDropCh)

	deadline := time.Now().Add(2 * time.Second)
	for offline53.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	select {
	case early := <-offlineDone:
		t.Fatalf("waiter aborted with lost while hub was 503 offline: %+v", early)
	default:
	}

	// Bring hub back with hook-registered generation 2 and unread mail -> wakes cleanly!
	phaseMu.Lock()
	phase = "rebound-2"
	phaseMu.Unlock()
	select {
	case res := <-offlineDone:
		if res == nil || res.IsError || decodeToolJSON(t, res)["attention"] != true {
			t.Fatalf("expected clean wake after offline outage + rebind, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not wake after hub recovered from offline loss")
	}

	// 3. Confirmed reachable-hub loss on a conversation superseded by /clear stays quiet past
	// RecoveryGrace instead of waking the new idle conversation, until superseded by a new wait.
	supDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(supDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var (
		supPhase  atomic.Int32 // 0: conv-old bound, 1: conv-old ended (lost/unbound), 2: conv-new bound
		supWSOpen = make(chan struct{}, 4)
		supWSDrop = make(chan struct{})
		unboundN  atomic.Int32
	)
	supSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := supPhase.Load()
		if p == 1 {
			if req.URL.Path == "/v1/bind" {
				unboundN.Add(1)
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"unbound","message":"ended on clear"}}`))
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"ended on clear"}}`))
			return
		}
		switch req.URL.Path {
		case "/v1/bind":
			if p == 2 {
				_, _ = w.Write([]byte(`{"execution_id":"ex-sup-2","generation":1,"repository_id":"rp-1"}`))
				return
			}
			_, _ = w.Write([]byte(`{"execution_id":"ex-sup-1","generation":1,"repository_id":"rp-1"}`))
		case "/v1/events":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream": "st-sup", "high_water": 1,
				"attention": map[string]any{"unread": 0, "available": 0, "high_water": 1, "identity": nil},
			})
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case supWSOpen <- struct{}{}:
			default:
			}
			if p == 2 {
				_, _, _ = c.Read(req.Context())
				return
			}
			select {
			case <-supWSDrop:
			case <-req.Context().Done():
			}
		}
	}))
	defer supSrv.Close()

	procs := map[int]proc.Snapshot{
		420: {PID: 420, StartMS: 4200},
		520: {PID: 520, StartMS: 5200},
	}
	rSup := testResolver(supSrv.URL, supSrv.Client())
	rSup.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 420, StartMS: 4200, Name: "agy"}, nil }
	sessSup := connectWithOptions(t, rSup, WithAntigravityWait(AntigravityWaitConfig{
		ConfigDir:     supDir,
		Ancestor:      rSup.Ancestor,
		Timeout:       3 * time.Second,
		RecoveryGrace: 15 * time.Millisecond,
		CheckInterval: 10 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    10 * time.Millisecond,
		SelfPID:       func() int { return 520 },
		Lookup:        func(pid int) (proc.Snapshot, bool) { s, ok := procs[pid]; return s, ok },
	}))
	oldWaitCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := waitCall(t.Context(), sessSup, map[string]any{}, "conv-old")
		oldWaitCh <- res
	}()
	<-supWSOpen

	// Simulate /clear switching to conv-new and ending conv-old's Execution on the hub.
	_ = (hook.Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader(`{"conversationId":"conv-new"}`),
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return filepath.Join(supDir, "hub.token")
			}
			return ""
		},
		Ancestor: rSup.Ancestor,
	}).WithTestTimeStopped().Run()
	supPhase.Store(1)
	_ = rSup.Heartbeat(t.Context(), "shim")
	close(supWSDrop)

	deadline = time.Now().Add(2 * time.Second)
	for unboundN.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(35 * time.Millisecond)
	select {
	case early := <-oldWaitCh:
		t.Fatalf("superseded waiter woke conv-new with lost error: %+v", early)
	default:
	}

	// Now conv-new starts its own wait (when hub binds conv-new), cleanly stopping conv-old's waiter.
	supPhase.Store(2)
	newWaitCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := waitCall(t.Context(), sessSup, map[string]any{}, "conv-new")
		newWaitCh <- res
	}()
	select {
	case oldRes := <-oldWaitCh:
		if oldRes == nil || oldRes.IsError || decodeToolJSON(t, oldRes)["stopped"] != true {
			t.Fatalf("expected stopped=true on superseded waiter, got %+v", oldRes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("new conversation wait did not stop superseded waiter")
	}
	<-supWSOpen
	_ = os.WriteFile(hook.AntigravityWakePath(supDir), []byte("off\n"), 0o600)
	<-newWaitCh
}

func TestAntigravityWaitIgnoresNonRootConversation(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	anc := proc.Ancestor{PID: 510, StartMS: 5100, Name: "agy"}
	lookup := func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case 510:
			return proc.Snapshot{PID: 510, StartMS: 5100}, true
		case 520:
			return proc.Snapshot{PID: 520, StartMS: 5200}, true
		default:
			return proc.Snapshot{}, false
		}
	}
	if already, err := hook.PublishAntigravityWaiter(configDir, hook.AntigravityWaiterOwner{
		AgyPID: 510, AgyStartMS: 5100, MCPPID: 520, MCPStartMS: 5200, SessionID: "conv-main", WaitID: "w-main",
	}, lookup); err != nil || already {
		t.Fatalf("seed root waiter = %v, %v", already, err)
	}

	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir: configDir,
		Ancestor:  func() (proc.Ancestor, error) { return anc, nil },
		Lookup:    lookup,
		SelfPID:   func() int { return 520 },
		Timeout:   time.Second,
	})
	rootCanceled := false
	w.activate(func() { rootCanceled = true }, hook.AntigravityWaiterOwner{})

	raw, err := w.Wait(t.Context(), nil, "", mcp.Meta{"antigravity.google/conversation_id": "conv-sub"})
	if err != nil {
		t.Fatalf("non-root Wait error: %v", err)
	}
	got, _ := raw.(map[string]any)
	if got["stopped"] != true || rootCanceled {
		t.Fatalf("non-root Wait = %+v, rootCanceled=%t", got, rootCanceled)
	}
	cur, _ := hook.ReadAntigravitySession(configDir, 510, 5100, lookup)
	if cur != "conv-main" {
		t.Fatalf("current session = %q, want conv-main", cur)
	}
	wNoAnc := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir: configDir,
		Ancestor:  func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no anc") },
	})
	if wNoAnc.isNonRoot(mcp.Meta{"antigravity.google/conversation_id": "conv-sub"}) {
		t.Fatal("unknown ancestor must not classify a conversation as non-root")
	}
}

func TestAntigravityWaitDoesNotCancelAcceptedReplacementAfterRootChange(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	anc := proc.Ancestor{PID: 530, StartMS: 5300, Name: "agy"}
	lookup := func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case 530:
			return proc.Snapshot{PID: 530, StartMS: 5300}, true
		case 540:
			return proc.Snapshot{PID: 540, StartMS: 5400}, true
		default:
			return proc.Snapshot{}, false
		}
	}
	tokenFile := filepath.Join(configDir, "hub.token")
	seedSession := func(convID string) {
		t.Helper()
		_ = (hook.Runner{
			ClientName: "antigravity",
			EventName:  "SessionStart",
			Stdin:      strings.NewReader(`{"conversationId":"` + convID + `"}`),
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return tokenFile
				}
				return ""
			},
			Ancestor: func() (proc.Ancestor, error) { return anc, nil },
		}).WithTestTimeStopped().Run()
	}

	wsReady := make(chan struct{}, 2)
	frameCh := make(chan string, 2)
	var hasMail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-order","generation":1,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-order","generation":1}`))
		case "/v1/events":
			var id any
			unread := 0
			if hasMail.Load() {
				id = map[string]any{"stream": "st-order", "cursor": 4}
				unread = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-order",
				"high_water": 4,
				"attention":  map[string]any{"unread": unread, "available": 0, "high_water": 4, "identity": id},
			})
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case wsReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-req.Context().Done():
					return
				case f := <-frameCh:
					_ = c.Write(req.Context(), websocket.MessageText, []byte(f))
				}
			}
		}
	}))
	defer srv.Close()

	waitSignal := func(ch <-chan struct{}, label string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", label)
		}
	}

	origPublish := publishAntigravityWaiter
	t.Cleanup(func() { publishAntigravityWaiter = origPublish })

	aEntered := make(chan struct{}, 1)
	aRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseA := func() { releaseOnce.Do(func() { close(aRelease) }) }
	t.Cleanup(releaseA)
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if owner.SessionID == "conv-a" {
			aEntered <- struct{}{}
			<-aRelease
		}
		return origPublish(dir, owner, l)
	}

	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir:     configDir,
		Ancestor:      func() (proc.Ancestor, error) { return anc, nil },
		Lookup:        lookup,
		SelfPID:       func() int { return 540 },
		Timeout:       5 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
	})
	seedSession("conv-a")

	// 1. A passes isNonRoot while conv-a is current, pauses before publish/replace,
	// /clear moves root to conv-b, and B starts after the root change while A is paused.
	// setupMu serializes B with A's locked rejection so A can never cancel B's accepted waiter.
	aDone := make(chan map[string]any, 1)
	go func() {
		raw, err := w.Wait(t.Context(), nil, "", mcp.Meta{"antigravity.google/conversation_id": "conv-a"})
		if err != nil {
			t.Errorf("wait A error: %v", err)
			return
		}
		aDone <- raw.(map[string]any)
	}()
	waitSignal(aEntered, "A entering publishAntigravityWaiter")
	seedSession("conv-b")
	r := testResolver(srv.URL, srv.Client())
	r.Ancestor = func() (proc.Ancestor, error) { return anc, nil }
	bStarted := make(chan struct{})
	bDone := make(chan map[string]any, 1)
	go func() {
		close(bStarted)
		raw, err := w.Wait(t.Context(), r, "", mcp.Meta{"antigravity.google/conversation_id": "conv-b"})
		if err != nil {
			t.Errorf("wait B error: %v", err)
			return
		}
		bDone <- raw.(map[string]any)
	}()
	waitSignal(bStarted, "B starting")
	releaseA()

	select {
	case aRes := <-aDone:
		if aRes["stopped"] != true {
			t.Fatalf("stale wait A = %+v, want stopped=true", aRes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale wait A did not finish")
	}
	waitSignal(wsReady, "B websocket ready")
	select {
	case early := <-bDone:
		t.Fatalf("accepted wait B was cancelled prematurely: %+v", early)
	default:
	}

	// Prove B stays active and receives new mail.
	hasMail.Store(true)
	frameCh <- `{"stream":"st-order","cursor":4,"kind":"inbox_changed"}`
	select {
	case bRes := <-bDone:
		if bRes["attention"] != true {
			t.Fatalf("wait B = %+v, want attention=true", bRes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accepted wait B did not wake on mail")
	}

	// 2. Directly prove A never invokes prevCancel when rejected after a root change (no B competing).
	seedSession("conv-a")
	aRelease = make(chan struct{})
	releaseOnce = sync.Once{}
	var prevCanceled atomic.Int32
	a2Done := make(chan map[string]any, 1)
	w.activate(func() { prevCanceled.Add(1) }, hook.AntigravityWaiterOwner{})
	go func() {
		raw, err := w.Wait(t.Context(), nil, "", mcp.Meta{"antigravity.google/conversation_id": "conv-a"})
		if err != nil {
			t.Errorf("wait A2 error: %v", err)
			return
		}
		a2Done <- raw.(map[string]any)
	}()
	waitSignal(aEntered, "A2 entering publishAntigravityWaiter")
	seedSession("conv-b")
	releaseA()
	select {
	case a2Res := <-a2Done:
		if a2Res["stopped"] != true {
			t.Fatalf("stale wait A2 = %+v, want stopped=true", a2Res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale wait A2 did not finish")
	}
	if prevCanceled.Load() != 0 {
		t.Fatalf("stale wait A2 cancelled prior waiter %d times, want 0", prevCanceled.Load())
	}
}

func TestAntigravityWaitQueuedCancellationPreservesIncumbent(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	anc := proc.Ancestor{PID: 550, StartMS: 5500, Name: "agy"}
	lookup := func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case 550:
			return proc.Snapshot{PID: 550, StartMS: 5500}, true
		case 560:
			return proc.Snapshot{PID: 560, StartMS: 5600}, true
		default:
			return proc.Snapshot{}, false
		}
	}
	wsReady := make(chan struct{}, 2)
	frameCh := make(chan string, 2)
	var hasMail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = w.Write([]byte(`{"execution_id":"ex-q","generation":1,"repository_id":"rp-1"}`))
		case "/v1/heartbeat":
			_, _ = w.Write([]byte(`{"execution_id":"ex-q","generation":1}`))
		case "/v1/events":
			var id any
			unread := 0
			if hasMail.Load() {
				id = map[string]any{"stream": "st-q", "cursor": 2}
				unread = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stream":     "st-q",
				"high_water": 2,
				"attention":  map[string]any{"unread": unread, "available": 0, "high_water": 2, "identity": id},
			})
		case "/v1/watch":
			c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			select {
			case wsReady <- struct{}{}:
			default:
			}
			for {
				select {
				case <-req.Context().Done():
					return
				case f := <-frameCh:
					_ = c.Write(req.Context(), websocket.MessageText, []byte(f))
				}
			}
		}
	}))
	defer srv.Close()

	origPublish := publishAntigravityWaiter
	t.Cleanup(func() { publishAntigravityWaiter = origPublish })
	var pubCount atomic.Int32
	var cancelOnPub context.CancelFunc
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, l func(int) (proc.Snapshot, bool)) (bool, error) {
		pubCount.Add(1)
		already, err := origPublish(dir, owner, l)
		if cancelOnPub != nil {
			cancelOnPub()
			cancelOnPub = nil
		}
		return already, err
	}

	newRes := func() *binding.Resolver {
		r := testResolver(srv.URL, srv.Client())
		r.Ancestor = func() (proc.Ancestor, error) { return anc, nil }
		return r
	}
	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir:     configDir,
		Ancestor:      func() (proc.Ancestor, error) { return anc, nil },
		Lookup:        lookup,
		SelfPID:       func() int { return 560 },
		Timeout:       5 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
	})

	aDone := make(chan map[string]any, 1)
	go func() {
		raw, err := w.Wait(t.Context(), newRes(), "", mcp.Meta{"antigravity.google/conversation_id": "conv-q"})
		if err != nil {
			t.Errorf("incumbent A error: %v", err)
			return
		}
		aDone <- raw.(map[string]any)
	}()
	select {
	case <-wsReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for incumbent A websocket")
	}

	ctxB, cancelB := context.WithCancel(t.Context())
	w.setupMu.Lock()
	bErrCh := make(chan error, 1)
	go func() {
		_, err := w.Wait(ctxB, newRes(), "", mcp.Meta{"antigravity.google/conversation_id": "conv-q"})
		bErrCh <- err
	}()
	cancelB()
	w.setupMu.Unlock()
	if err := <-bErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued canceled B err = %v, want context.Canceled", err)
	}
	if pubCount.Load() != 1 {
		t.Fatalf("queued canceled B published %d extra record(s), want 0", pubCount.Load()-1)
	}

	hasMail.Store(true)
	frameCh <- `{"stream":"st-q","cursor":2,"kind":"inbox_changed"}`
	select {
	case aRes := <-aDone:
		if aRes["attention"] != true {
			t.Fatalf("incumbent A = %+v, want attention=true", aRes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("incumbent A did not wake on mail")
	}

	// Cancellation arriving during publish must clear its waiter record and exit before activation without entering ResolveCall.
	ctxC, cancelC := context.WithCancel(t.Context())
	cancelOnPub = cancelC
	if _, err := w.Wait(ctxC, nil, "", mcp.Meta{"antigravity.google/conversation_id": "conv-q"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("post-publish canceled C err = %v, want context.Canceled", err)
	}
	if convC, ok := hook.ReadAntigravityConvState(configDir, "conv-q"); !ok || convC.Waiter != nil {
		t.Fatalf("conv-q after idle canceled C = %+v, ok=%v; want nil waiter", convC, ok)
	}
}

func TestAntigravityWaitCanceledOrFailedReplacementPreservesRunningWait(t *testing.T) {
	configDir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	anc := proc.Ancestor{PID: 570, StartMS: 5700, Name: "agy"}
	lookup := func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case 570:
			return proc.Snapshot{PID: 570, StartMS: 5700}, true
		case 580:
			return proc.Snapshot{PID: 580, StartMS: 5800}, true
		default:
			return proc.Snapshot{}, false
		}
	}

	newWatchServer := func() (*httptest.Server, chan struct{}, chan string, *atomic.Bool) {
		wsReady := make(chan struct{}, 2)
		frameCh := make(chan string, 2)
		var hasMail atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/v1/bind":
				_, _ = w.Write([]byte(`{"execution_id":"ex-inc","generation":1,"repository_id":"rp-1"}`))
			case "/v1/heartbeat":
				_, _ = w.Write([]byte(`{"execution_id":"ex-inc","generation":1}`))
			case "/v1/events":
				var id any
				unread := 0
				if hasMail.Load() {
					id = map[string]any{"stream": "st-inc", "cursor": 3}
					unread = 1
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"stream":     "st-inc",
					"high_water": 3,
					"attention":  map[string]any{"unread": unread, "available": 0, "high_water": 3, "identity": id},
				})
			case "/v1/watch":
				c, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
				if err != nil {
					return
				}
				defer func() { _ = c.CloseNow() }()
				wsCtx := c.CloseRead(req.Context())
				select {
				case wsReady <- struct{}{}:
				default:
				}
				for {
					select {
					case <-wsCtx.Done():
						return
					case f := <-frameCh:
						_ = c.Write(wsCtx, websocket.MessageText, []byte(f))
					}
				}
			}
		}))
		t.Cleanup(srv.Close)
		return srv, wsReady, frameCh, &hasMail
	}
	srv, wsReady, frameCh, hasMail := newWatchServer()

	origPublish := publishAntigravityWaiter
	t.Cleanup(func() { publishAntigravityWaiter = origPublish })
	origClaim := claimAntigravityWaitWake
	t.Cleanup(func() { claimAntigravityWaitWake = origClaim })

	var (
		claimCount    atomic.Int32
		claimedWaitMu sync.Mutex
		claimedWaitID string
	)
	claimAntigravityWaitWake = func(ctx context.Context, dir string, owner hook.AntigravityWaiterOwner, stream string, cur, hw int64, l func(int) (proc.Snapshot, bool)) (bool, error) {
		claimed, err := origClaim(ctx, dir, owner, stream, cur, hw, l)
		if err == nil && claimed {
			claimCount.Add(1)
			claimedWaitMu.Lock()
			claimedWaitID = owner.WaitID
			claimedWaitMu.Unlock()
		}
		return claimed, err
	}

	newRes := func() *binding.Resolver {
		r := testResolver(srv.URL, srv.Client())
		r.Ancestor = func() (proc.Ancestor, error) { return anc, nil }
		return r
	}
	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir:     configDir,
		Ancestor:      func() (proc.Ancestor, error) { return anc, nil },
		Lookup:        lookup,
		SelfPID:       func() int { return 580 },
		Timeout:       5 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
	})
	meta := mcp.Meta{"antigravity.google/conversation_id": "conv-inc"}

	aDone := make(chan map[string]any, 1)
	aErr := make(chan error, 1)
	go func() {
		raw, err := w.Wait(t.Context(), newRes(), "", meta)
		if err != nil {
			aErr <- err
			return
		}
		aDone <- raw.(map[string]any)
	}()
	select {
	case <-wsReady:
	case err := <-aErr:
		t.Fatalf("incumbent A failed before websocket ready: %v", err)
	case res := <-aDone:
		t.Fatalf("incumbent A exited before websocket ready: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for incumbent A websocket")
	}

	convBefore, ok := hook.ReadAntigravityConvState(configDir, "conv-inc")
	if !ok || convBefore.Waiter == nil || convBefore.Waiter.WaitID == "" {
		t.Fatalf("incumbent A conv state = %+v, ok=%v", convBefore, ok)
	}
	incumbentWaitID := convBefore.Waiter.WaitID

	// 1. Replacement B fails to publish: B returns the publish error, A stays active and owns conv-inc.
	pubErr := errors.New("proc rename failed")
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if owner.WaitID != incumbentWaitID {
			t.Errorf("failed-publish B used WaitID=%q, want reused incumbent %q", owner.WaitID, incumbentWaitID)
		}
		return false, pubErr
	}
	if _, err := w.Wait(t.Context(), nil, "", meta); !errors.Is(err, pubErr) {
		t.Fatalf("failed-publish B err = %v, want %v", err, pubErr)
	}
	select {
	case err := <-aErr:
		t.Fatalf("incumbent A failed after failed B: %v", err)
	case res := <-aDone:
		t.Fatalf("incumbent A stopped early after failed B: %+v", res)
	default:
	}
	convAfterFail, ok := hook.ReadAntigravityConvState(configDir, "conv-inc")
	if !ok || convAfterFail.Waiter == nil || convAfterFail.Waiter.WaitID != incumbentWaitID {
		t.Fatalf("conv-inc after failed B = %+v, ok=%v; want incumbent WaitID=%q", convAfterFail, ok, incumbentWaitID)
	}
	if helpers, err := hook.InspectAntigravityHelpers(configDir, lookup); err != nil || len(helpers) != 1 || helpers[0].WaiterStatus != "waiting" || helpers[0].WaiterPID != 580 {
		t.Fatalf("helpers after failed B = %+v, err=%v; want waiting PID 580", helpers, err)
	}

	// 2. Replacement C cancels during publish while an attention frame arrives for A mid-setup:
	// A waits for C to settle ownership, never drops the wake, and claims the event exactly once.
	ctxC, cancelC := context.WithCancel(t.Context())
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if owner.WaitID != incumbentWaitID {
			t.Errorf("mid-publish C used WaitID=%q, want reused incumbent %q", owner.WaitID, incumbentWaitID)
		}
		already, err := origPublish(dir, owner, l)
		hasMail.Store(true)
		frameCh <- `{"stream":"st-inc","cursor":3,"kind":"inbox_changed"}`
		waitForCheckAttentionBlocked(t)
		cancelC()
		return already, err
	}
	if _, err := w.Wait(ctxC, nil, "", meta); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-publish canceled C err = %v, want context.Canceled", err)
	}
	select {
	case err := <-aErr:
		t.Fatalf("incumbent A wake error: %v", err)
	case aRes := <-aDone:
		if aRes["attention"] != true {
			t.Fatalf("incumbent A = %+v, want attention=true", aRes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("incumbent A dropped wake arriving during canceled C setup")
	}
	if got := claimCount.Load(); got != 1 {
		t.Fatalf("claimCount = %d, want 1", got)
	}
	claimedWaitMu.Lock()
	gotWaitID := claimedWaitID
	claimedWaitMu.Unlock()
	if gotWaitID != incumbentWaitID {
		t.Fatalf("claimed WaitID = %q, want incumbent %q", gotWaitID, incumbentWaitID)
	}

	// 3. Accepted same-session replacement D while a wake arrives for incumbent A2 mid-setup:
	// replaced A2 must not steal the wake or clear D's shared WaitID; D claims it exactly once.
	srv2, wsReady2, frameCh2, hasMail2 := newWatchServer()
	newRes2 := func() *binding.Resolver {
		r := testResolver(srv2.URL, srv2.Client())
		r.Ancestor = func() (proc.Ancestor, error) { return anc, nil }
		return r
	}
	claimCount.Store(0)
	publishAntigravityWaiter = origPublish
	meta2 := mcp.Meta{"antigravity.google/conversation_id": "conv-inc2"}
	w2 := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir:     t.TempDir(),
		Ancestor:      func() (proc.Ancestor, error) { return anc, nil },
		Lookup:        lookup,
		SelfPID:       func() int { return 580 },
		Timeout:       5 * time.Second,
		CheckInterval: 15 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    20 * time.Millisecond,
	})
	if err := os.WriteFile(hook.AntigravityWakePath(w2.cfg.ConfigDir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a2Done := make(chan map[string]any, 1)
	a2Err := make(chan error, 1)
	go func() {
		raw, err := w2.Wait(t.Context(), newRes2(), "", meta2)
		if err != nil {
			a2Err <- err
			return
		}
		a2Done <- raw.(map[string]any)
	}()
	select {
	case <-wsReady2:
	case err := <-a2Err:
		t.Fatalf("incumbent A2 failed before websocket ready: %v", err)
	case res := <-a2Done:
		t.Fatalf("incumbent A2 exited before websocket ready: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for incumbent A2 websocket")
	}
	conv2Before, ok := hook.ReadAntigravityConvState(w2.cfg.ConfigDir, "conv-inc2")
	if !ok || conv2Before.Waiter == nil || conv2Before.Waiter.WaitID == "" {
		t.Fatalf("incumbent A2 conv state = %+v, ok=%v", conv2Before, ok)
	}
	incumbent2WaitID := conv2Before.Waiter.WaitID

	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, l func(int) (proc.Snapshot, bool)) (bool, error) {
		if owner.WaitID != incumbent2WaitID {
			t.Errorf("accepted replacement D used WaitID=%q, want reused incumbent %q", owner.WaitID, incumbent2WaitID)
		}
		already, err := origPublish(dir, owner, l)
		hasMail2.Store(true)
		frameCh2 <- `{"stream":"st-inc","cursor":3,"kind":"inbox_changed"}`
		waitForCheckAttentionBlocked(t)
		return already, err
	}
	rawD, err := w2.Wait(t.Context(), newRes2(), "", meta2)
	if err != nil {
		t.Fatalf("accepted replacement D error: %v", err)
	}
	dRes, _ := rawD.(map[string]any)
	if dRes["attention"] != true {
		t.Fatalf("accepted replacement D = %+v, want attention=true", dRes)
	}
	select {
	case err := <-a2Err:
		t.Fatalf("replaced A2 error: %v", err)
	case a2Res := <-a2Done:
		if a2Res["stopped"] != true {
			t.Fatalf("replaced A2 = %+v, want stopped=true", a2Res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replaced A2 did not stop")
	}
	if got := claimCount.Load(); got != 1 {
		t.Fatalf("accepted replacement claimCount = %d, want 1", got)
	}
	claimedWaitMu.Lock()
	gotWaitID2 := claimedWaitID
	claimedWaitMu.Unlock()
	if gotWaitID2 != incumbent2WaitID {
		t.Fatalf("accepted replacement claimed WaitID = %q, want %q", gotWaitID2, incumbent2WaitID)
	}
}

func TestAntigravityWaitReplacementPreservesReturningWake(t *testing.T) {
	t.Run("published incumbent", func(t *testing.T) {
		testAntigravityReturningWake(t, nil)
	})
	t.Run("initial publish failed", func(t *testing.T) {
		testAntigravityReturningWake(t, errors.New("initial waiter publication failed"))
	})
}

func testAntigravityReturningWake(t *testing.T, initialError error) {
	t.Helper()
	dir := t.TempDir()
	ancestor := proc.Ancestor{PID: 570, StartMS: 5700, Name: "agy"}
	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir: dir,
		Ancestor:  func() (proc.Ancestor, error) { return ancestor, nil },
		SelfPID:   func() int { return 580 },
		Lookup: func(pid int) (proc.Snapshot, bool) {
			return proc.Snapshot{PID: pid, StartMS: int64(pid) * 10}, true
		},
	})
	const convID = "conv-returning"
	meta := mcp.Meta{"antigravity.google/conversation_id": convID}
	origPublish := publishAntigravityWaiter
	t.Cleanup(func() { publishAntigravityWaiter = origPublish })
	if initialError != nil {
		publishAntigravityWaiter = func(string, hook.AntigravityWaiterOwner, func(int) (proc.Snapshot, bool)) (bool, error) {
			return false, initialError
		}
	}
	first, err := w.resolveOwner(meta, hook.AntigravityWaiterOwner{}, false)
	publishAntigravityWaiter = origPublish
	if !errors.Is(err, initialError) || first.owner.WaitID == "" || (first.published.WaitID == "") != (initialError != nil) {
		t.Fatalf("publish incumbent = (%+v, %v)", first.owner, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seq, _ := w.activate(cancel, first.published)
	read := waitAttentionRead{
		Stream: "stream", HighWater: 7,
		Attention: hubclient.Attention{
			Unread: 1, Identity: hubclient.Identity{Known: true, Pending: true, Stream: "stream", Cursor: 7},
		},
	}
	if _, woke, retry := w.checkAttention(ctx, seq, first.owner, "ex", read); !woke || retry {
		t.Fatalf("claim wake = (woke=%v, retry=%v)", woke, retry)
	}

	// Run the replacement exactly between the incumbent's wake claim and deferred cleanup.
	// If setup republishes the WaitID, simulate the replacement canceling after that write.
	replacementCtx, stopReplacement := context.WithCancel(t.Context())
	defer stopReplacement()
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
		already, err := origPublish(dir, owner, lookup)
		stopReplacement()
		return already, err
	}
	raw, err := w.Wait(replacementCtx, nil, "", meta)
	res, _ := raw.(map[string]any)
	if err != nil || res["duplicate"] != true {
		t.Errorf("replacement during return = (%+v, %v), want duplicate", raw, err)
	}
	publishAntigravityWaiter = origPublish
	if !w.deactivate(seq, first.published) {
		t.Fatal("the incumbent no longer owns cleanup")
	}
	first.cleanup()
	state, ok := hook.ReadAntigravityConvState(dir, convID)
	if !ok || state.Waiter == nil || state.Waiter.Status != "woken" || state.LastWokenCursor != 7 {
		t.Fatalf("Stop lost its wake marker after cleanup: %+v", state)
	}

	// The next wait can publish after the returning wait has finished.
	next, err := w.resolveOwner(meta, hook.AntigravityWaiterOwner{}, false)
	if err != nil || next.published.WaitID == "" || next.published.WaitID == first.published.WaitID {
		t.Fatalf("publish next wait = (%+v, %v)", next.owner, err)
	}
	next.cleanup()
}

func TestAntigravityWaitKeepsIncumbentWithoutVerifiedReplacement(t *testing.T) {
	owner := hook.AntigravityWaiterOwner{
		AgyPID: 570, AgyStartMS: 5700, MCPPID: 580, MCPStartMS: 5800,
		SessionID: "conv-incumbent", WaitID: "incumbent",
	}
	lookup := func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case owner.AgyPID:
			return proc.Snapshot{PID: pid, StartMS: owner.AgyStartMS}, true
		case owner.MCPPID:
			return proc.Snapshot{PID: pid, StartMS: owner.MCPStartMS}, true
		default:
			return proc.Snapshot{}, false
		}
	}
	origPublish := publishAntigravityWaiter
	for _, tt := range []struct {
		name        string
		meta        mcp.Meta
		hasAncestor bool
		hasSelf     bool
	}{
		{name: "unknown conversation", hasSelf: true},
		{name: "missing ancestor", meta: mcp.Meta{"antigravity.google/conversation_id": owner.SessionID}, hasSelf: true},
		{name: "missing MCP identity", meta: mcp.Meta{"antigravity.google/conversation_id": owner.SessionID}, hasAncestor: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if already, err := origPublish(dir, owner, lookup); err != nil || already {
				t.Fatalf("publish incumbent = (%v, %v)", already, err)
			}
			w := newAntigravityWaiter(AntigravityWaitConfig{
				ConfigDir: dir,
				Ancestor: func() (proc.Ancestor, error) {
					if !tt.hasAncestor {
						return proc.Ancestor{}, proc.ErrNotFound
					}
					return proc.Ancestor{PID: owner.AgyPID, StartMS: owner.AgyStartMS, Name: "agy"}, nil
				},
				SelfPID: func() int { return owner.MCPPID },
				Lookup: func(pid int) (proc.Snapshot, bool) {
					if pid == owner.MCPPID && !tt.hasSelf {
						return proc.Snapshot{}, false
					}
					return lookup(pid)
				},
			})
			incumbent, stopIncumbent := context.WithCancel(t.Context())
			defer stopIncumbent()
			seq, _ := w.activate(stopIncumbent, owner)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			t.Cleanup(func() { publishAntigravityWaiter = origPublish })
			publishAntigravityWaiter = func(dir string, candidate hook.AntigravityWaiterOwner, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
				t.Error("unverified replacement reached publication")
				already, err := origPublish(dir, candidate, lookup)
				cancel() // On a regression, exercise cancellation immediately after publication.
				return already, err
			}
			if !tt.hasSelf {
				// Without an incumbent, a wait can still use the conversation from metadata.
				res, err := w.resolveOwner(tt.meta, hook.AntigravityWaiterOwner{}, false)
				if err != nil || res.owner != (hook.AntigravityWaiterOwner{SessionID: owner.SessionID}) || res.published.WaitID != "" {
					t.Fatalf("idle waiter without MCP identity = (owner %+v, published %+v, %v)", res.owner, res.published, err)
				}
			}
			if _, err := w.Wait(ctx, nil, "", tt.meta); !errors.Is(err, errWaitOwnerUnverified) {
				t.Fatalf("unverified replacement error = %v", err)
			}
			if incumbent.Err() != nil || !w.isActive(seq) {
				t.Fatal("unverified replacement stopped the incumbent")
			}
			if conv, ok := hook.ReadAntigravityConvState(dir, owner.SessionID); !ok || conv.Waiter == nil || conv.Waiter.WaitID != owner.WaitID {
				t.Fatalf("unverified replacement changed the incumbent record: %+v", conv)
			}
			helpers, err := hook.InspectAntigravityHelpers(dir, lookup)
			if err != nil || len(helpers) != 1 || helpers[0].WaiterStatus != "waiting" || helpers[0].WaiterPID != owner.MCPPID {
				t.Fatalf("incumbent process record = %+v, %v", helpers, err)
			}
			read := waitAttentionRead{
				Stream:    "st",
				HighWater: 1,
				Attention: hubclient.Attention{Unread: 1, Identity: hubclient.Identity{Known: true, Pending: true, Stream: "st", Cursor: 1}},
			}
			if _, wake, retry := w.checkAttention(incumbent, seq, owner, "ex", read); !wake || retry {
				t.Fatalf("incumbent could not claim attention: wake=%v retry=%v", wake, retry)
			}
			if _, wake, retry := w.checkAttention(incumbent, seq, owner, "ex", read); wake || retry {
				t.Fatalf("incumbent claimed attention again or requested a retry: wake=%v retry=%v", wake, retry)
			}
		})
	}
}

func TestAntigravityWaitCancellationBeforeBinding(t *testing.T) {
	w := newAntigravityWaiter(AntigravityWaitConfig{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The previous wait is stopped after the replacement has been accepted.
	w.activate(cancel, hook.AntigravityWaiterOwner{})
	if _, err := w.Wait(ctx, nil, "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("replacement canceled before binding = %v", err)
	}
}

func TestAntigravityWaitBothCanceledDuringSetupPreservesAttention(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(hook.AntigravityWakePath(dir), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readStarted, mailArrived := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/bind":
			_, _ = rw.Write([]byte(`{"execution_id":"ex","generation":1,"repository_id":"rp"}`))
		case "/v1/events":
			if reads.Add(1) == 1 {
				close(readStarted)
				select {
				case <-mailArrived:
				case <-req.Context().Done():
					return
				}
			}
			_, _ = rw.Write([]byte(`{"stream":"st","high_water":1,"attention":{"unread":1,"high_water":1,"identity":{"stream":"st","cursor":1}}}`))
		default:
			http.NotFound(rw, req)
		}
	}))
	t.Cleanup(srv.Close)

	w := newAntigravityWaiter(AntigravityWaitConfig{
		ConfigDir: dir,
		SelfPID:   func() int { return 580 },
		Lookup:    func(pid int) (proc.Snapshot, bool) { return proc.Snapshot{PID: pid, StartMS: 5800}, true },
	})
	const convID = "conv-queued"
	meta := mcp.Meta{"antigravity.google/conversation_id": convID}
	origClaim := claimAntigravityWaitWake
	var claims atomic.Int32
	claimAntigravityWaitWake = func(ctx context.Context, dir string, owner hook.AntigravityWaiterOwner, stream string, cur, hw int64, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
		claims.Add(1)
		return origClaim(ctx, dir, owner, stream, cur, hw, lookup)
	}
	t.Cleanup(func() { claimAntigravityWaitWake = origClaim })
	origPublish := publishAntigravityWaiter
	t.Cleanup(func() { publishAntigravityWaiter = origPublish })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctxA, cancelA := context.WithCancel(ctx)
	var errA error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, errA = w.Wait(ctxA, testResolver(srv.URL, srv.Client()), "", meta)
	}()
	t.Cleanup(func() { cancelA(); <-done })
	select {
	case <-readStarted:
	case <-done:
		t.Fatalf("incumbent left before reading attention: %v", errA)
	case <-ctx.Done():
		t.Fatal("incumbent did not start reading attention")
	}

	ctxB, cancelB := context.WithCancel(ctx)
	defer cancelB()
	publishAntigravityWaiter = func(dir string, owner hook.AntigravityWaiterOwner, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
		// The replacement holds setupMu. Let the incumbent read the mail and queue for the lock.
		already, err := origPublish(dir, owner, lookup)
		close(mailArrived)
		waitForCheckAttentionBlocked(t)
		cancelA()
		cancelB()
		return already, err
	}
	if _, err := w.Wait(ctxB, nil, "", meta); !errors.Is(err, context.Canceled) {
		t.Fatalf("replacement wait error = %v, want context.Canceled", err)
	}
	select {
	case <-done:
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("incumbent wait error = %v, want context.Canceled", errA)
		}
	case <-ctx.Done():
		t.Fatal("canceled incumbent did not return")
	}
	if got := claims.Load(); got != 0 {
		t.Fatalf("canceled waits attempted %d wake claims", got)
	}
	if conv, ok := hook.ReadAntigravityConvState(dir, convID); !ok || conv.LastWokenCursor != 0 {
		t.Fatalf("canceled waiter advanced persisted attention: %+v", conv)
	}

	publishAntigravityWaiter = origPublish
	raw, err := w.Wait(ctx, testResolver(srv.URL, srv.Client()), "", meta)
	res, _ := raw.(map[string]any)
	if err != nil || res["attention"] != true || res["message"] != "Iris: new mail is waiting. Use the inbox tool." {
		t.Fatalf("third wait = %+v, %v, want mail announcement", raw, err)
	}
	if got := claims.Load(); got != 1 {
		t.Fatalf("third wait attempted %d wake claims, want one", got)
	}
}

func waitForCheckAttentionBlocked(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 1<<20)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			header, stack, _ := strings.Cut(g, "\n")
			if strings.Contains(header, "[sync.Mutex.Lock]") && strings.Contains(stack, "(*antigravityWaiter).checkAttention") {
				return
			}
		}
		runtime.Gosched()
	}
	t.Error("checkAttention goroutine did not block on setupMu")
}

func waitForReaderBlockedInSelect(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 1<<20)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			lines := strings.SplitN(g, "\n", 3)
			if len(lines) >= 2 && strings.Contains(lines[0], "[select]") && strings.Contains(lines[1], "(*antigravityWaiter).watchStream.func") {
				return
			}
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	t.Error("watchStream reader goroutine did not block in frame select before teardown")
}
