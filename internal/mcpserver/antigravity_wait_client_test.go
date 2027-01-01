package mcpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// quietWaitHub has no news for anybody. It says when a wait has reached it: with the open stream, or with the
// first request if the hub is down and refuses them all.
func quietWaitHub(t *testing.T, down bool) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	reached := make(chan struct{}, 1)
	tell := func() {
		select {
		case reached <- struct{}{}:
		default:
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			tell()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/v1/events":
			_, _ = w.Write([]byte(`{"stream":"st","high_water":1,"attention":{"unread":0,"available":0,"high_water":1,"identity":null}}`))
		case "/v1/watch":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"iris.v1"}})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			tell()
			<-c.CloseRead(r.Context()).Done()
		default:
			_, _ = w.Write([]byte(`{"execution_id":"ex","generation":1,"repository_id":"rp"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, reached
}

func waitForArrival(t *testing.T, reached <-chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the wait never asked the hub")
	}
}

// A wait can last for hours. It ends soon after the last process that could read its answer, also while the hub is
// down, and it goes on as long as agy and the parent of the server are there.
func TestAWaitEndsWithTheProcessThatAskedForIt(t *testing.T) {
	agy := proc.Ancestor{PID: 400, StartMS: 4000, Name: "agy"}
	running := func() (proc.Snapshot, bool) { return proc.Snapshot{PID: agy.PID, StartMS: agy.StartMS}, true }
	for name, test := range map[string]struct {
		seen   bool                         // whether the wait found agy's process when it began
		agy    func() (proc.Snapshot, bool) // what its number stands for in the end
		parent bool                         // whether the server's parent is there in the end
	}{
		"agy has exited and its launcher has not":  {true, func() (proc.Snapshot, bool) { return proc.Snapshot{}, false }, true},
		"another process has the number of agy":    {true, func() (proc.Snapshot, bool) { return proc.Snapshot{PID: agy.PID, StartMS: 9000}, true }, true},
		"the launcher has exited and agy has not":  {true, running, false},
		"the parent has exited, agy was not found": {false, running, false},
	} {
		for hub, down := range map[string]bool{"the hub serves": false, "the hub is down": true} {
			t.Run(name+", "+hub, func(t *testing.T) {
				srv, reached := quietWaitHub(t, down)
				configDir := t.TempDir()
				if err := os.WriteFile(hook.AntigravityWakePath(configDir), []byte("mcp\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var ended atomic.Bool
				resolver := testResolver(srv.URL, srv.Client())
				resolver.ParentAlive = func() bool { return test.parent || !ended.Load() }
				const check = 5 * time.Millisecond
				session := connectWithOptions(t, resolver, WithAntigravityWait(AntigravityWaitConfig{
					ConfigDir: configDir, CheckInterval: check, BackoffBase: check, BackoffMax: check,
					SelfPID: func() int { return 500 },
					Ancestor: func() (proc.Ancestor, error) {
						if !test.seen {
							return proc.Ancestor{}, errors.New("no process could be read")
						}
						return agy, nil
					},
					Lookup: func(pid int) (proc.Snapshot, bool) {
						if pid == agy.PID && ended.Load() {
							return test.agy()
						}
						return proc.Snapshot{PID: pid, StartMS: int64(pid) * 10}, true
					},
				}))
				answer := make(chan *mcp.CallToolResult, 1)
				go func() {
					result, _ := waitCall(t.Context(), session, map[string]any{}, "conv")
					answer <- result
				}()
				waitForArrival(t, reached)
				select {
				case early := <-answer:
					t.Fatalf("the wait ended while everybody was there: %+v", early)
				case <-time.After(20 * check):
				}

				ended.Store(true)
				select {
				case result := <-answer:
					if got := decodeToolJSON(t, result); got["stopped"] != true {
						t.Fatalf("the wait ended with %v, want stopped", got)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the wait goes on although nobody can read its answer")
				}
			})
		}
	}
}

// The MCP server of a client that is gone ends too, even if a wait is running and another process still holds the
// pipe to its standard input.
func TestTheServerDoesNotStayForAWaitThatNobodyReads(t *testing.T) {
	srv, reached := quietWaitHub(t, false)
	var ended atomic.Bool
	resolver := testResolver(srv.URL, srv.Client())
	resolver.ParentAlive = func() bool { return !ended.Load() }
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = New(resolver, WithAntigravityWait(AntigravityWaitConfig{CheckInterval: 5 * time.Millisecond})).Run(ctx, &mcp.IOTransport{Reader: toServer, Writer: fromServer})
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "agy", Version: "1"}, nil).Connect(t.Context(), &mcp.IOTransport{Reader: toClient, Writer: fromClient}, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = waitCall(t.Context(), session, map[string]any{}, "conv") }()
	waitForArrival(t, reached)

	// The server notices that its parent is gone and stops. Nobody closes its standard input.
	ended.Store(true)
	stop()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Error("the server stays for the wait")
	}
	_ = fromClient.Close()
	_ = fromServer.Close()
	<-stopped
}
