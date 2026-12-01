package watch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A replacement found by the poll that lands on the grace deadline is still silent: the gap is
// announced only when that poll finds no replacement either.
func TestWatchSilentlyFollowsAQuickReplacementAndAnnouncesWaitingMail(t *testing.T) {
	for _, found := range []time.Duration{59 * time.Second, replacementGrace + time.Second} {
		t.Run(found.String(), func(t *testing.T) { silentReplacement(t, found) })
	}
}

func silentReplacement(t *testing.T, found time.Duration) {
	h := newObservedWatchHub(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	call := (realHub{h.store, h.server.URL}).call
	reg := store.Request{Client: "claude", Host: "host", SessionID: "s", Cwd: "/repo", Source: "hook"}
	old := call(t, "sessions", reg)
	first := store.Request{ExecutionID: old["execution_id"].(string), Generation: 1, Source: "watch"}
	call(t, "heartbeat", first)
	sender := call(t, "sessions", store.Request{Client: "codex", Host: "host", SessionID: "sender", Cwd: "/repo", Source: "hook"})
	send := func(key string) {
		call(t, "messages", store.Request{
			ExecutionID: sender["execution_id"].(string), Generation: 1, Key: key, Body: key,
			To: []string{old["agent"].(map[string]any)["name"].(string)},
		})
	}
	send("before loss")
	resolver := sessionResolver(h.server.URL)
	resolver.HeartbeatSource = "watch"
	output := &lines{}
	const attention = "Iris: 1 new message. Use the inbox tool.\n"
	var firstCursor, nextCursor int64
	var next store.Request
	runner := Runner{
		Resolver: resolver, Output: output, Now: h.clock.Now,
		checkpointed: func(cursor int64) {
			if firstCursor != 0 {
				nextCursor = cursor
				cancel()
				return
			}
			firstCursor = cursor
			mail := call(t, "inbox", first)["deliveries"].([]map[string]any)
			if len(mail) != 1 || mail[0]["body"] != "before loss" {
				t.Fatalf("unexpected inbox before the loss: %v", mail)
			}
			ack := first
			ack.Key, ack.Attempt = mail[0]["id"].(string), 1
			call(t, "ack", ack)
			h.clock.Advance(59 * time.Second)
			call(t, "expire", store.Request{})
			h.clock.Advance(2 * time.Second)
			call(t, "expire", store.Request{})
		},
		after: func(time.Duration) <-chan time.Time {
			if resolver.Lost() {
				if got := output.String(); got != attention || next.ExecutionID != "" {
					t.Fatalf("unexpected output while waiting for replacement: %q", got)
				}
				send("in the gap")
				h.clock.Advance(found)
				replacement := call(t, "sessions", reg)
				next = store.Request{ExecutionID: replacement["execution_id"].(string), Generation: replacement["generation"].(int64)}
				if next.ExecutionID == first.ExecutionID || next.Generation != 2 {
					t.Fatalf("hook did not replace the expired Execution: %+v", next)
				}
			}
			return backoffReady(h.clock.Now())
		},
	}
	if err := runner.Run(ctx); err != nil || nextCursor <= firstCursor || output.String() != attention+attention {
		t.Fatalf("replacement output %q, cursors %d -> %d, error %v", output.String(), firstCursor, nextCursor, err)
	}
	if saved := call(t, "monitor_cursor", next); saved["cursor"] != nextCursor {
		t.Fatalf("attention was not saved on the replacement: %v", saved)
	}
	if mail := call(t, "inbox", next)["deliveries"].([]map[string]any); len(mail) != 1 || mail[0]["body"] != "in the gap" {
		t.Fatalf("attention did not announce the gap's waiting mail: %v", mail)
	}
}

func backoffReady(now time.Time) <-chan time.Time {
	ready := make(chan time.Time, 1)
	ready <- now
	return ready
}

// scriptedLossHub binds to ex1 until its heartbeat is lost, then offers ex1 again for a few
// binds, which the monitor must refuse and so announce the gap, and then ex2. The stream
// always refuses, so the monitor keeps going round its loop.
type scriptedLossHub struct {
	mu      sync.Mutex
	lost    bool
	refused int
}

func (h *scriptedLossHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case r.URL.Path == "/v1/bind":
		ex := "ex1"
		if h.lost {
			if h.refused++; h.refused > 3 {
				ex = "ex2"
			}
		}
		_, _ = w.Write([]byte(`{"execution_id":"` + ex + `","generation":1,"repository_id":"r","agent":{"name":"claude-host"}}`))
	case strings.HasSuffix(r.URL.Path, "/ex1/heartbeat"):
		h.lost = true
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"lost","message":"gone"}}`))
	case strings.HasSuffix(r.URL.Path, "/heartbeat"):
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

func sessionResolver(url string) *binding.Resolver {
	return &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url}}, Client: "claude", Host: "host", CWD: "/repo",
		Getenv: func(k string) string {
			if k == "CLAUDE_CODE_SESSION_ID" {
				return "s"
			}
			return ""
		}, Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }}
}

// A gap the monitor announced is closed by saying notifications resumed, once, on the new
// Execution; a resumption line it cannot print ends it like any line it cannot print.
func TestAnAnnouncedGapEndsWithResumed(t *testing.T) {
	for _, resume := range []bool{true, false} {
		name := "working output"
		if !resume {
			name = "output fails at resumption"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(&scriptedLossHub{})
			defer srv.Close()
			resolver := sessionResolver(srv.URL)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			output := &lines{}
			runner := Runner{Resolver: resolver, Output: output}
			if !resume {
				runner.Output = &failAfter{ok: 1}
			}
			const stopped = "Iris: notifications stopped: the hub no longer has this session's generation; they resume once the session is back.\n"
			const resumed = "Iris: notifications resumed.\n"
			now := time.Unix(1_800_000_000, 0)
			runner.Now = func() time.Time { return now }
			step := 0
			runner.after = func(delay time.Duration) <-chan time.Time {
				if resume {
					want := []string{"", "", "", stopped, stopped + resumed}
					if step >= len(want) || output.String() != want[step] {
						t.Fatalf("try %d: unexpected output %q", step, output.String())
					}
				}
				switch step {
				case 1:
					if !resolver.Lost() {
						t.Fatal("the heartbeat did not confirm the loss")
					}
					now = now.Add(59 * time.Second)
				case 2:
					if delay != time.Second {
						t.Fatalf("backoff %s would miss the replacement deadline", delay)
					}
					now = now.Add(time.Second)
				case 4:
					cancel()
				}
				step++
				return backoffReady(now)
			}
			err := runner.Run(ctx)
			if resume {
				if err != nil || step != 5 {
					t.Fatalf("a resumed monitor ended after %d tries with %v", step, err)
				}
			} else if !errors.As(err, new(outputError)) || step != 4 {
				t.Fatalf("a resumption it could not print: %v after %d tries", err, step)
			}
		})
	}
}

// A loss the monitor had not yet seen when its caller ends it is said then, once.
func TestALossNotYetSeenIsSaidAtTheEnd(t *testing.T) {
	srv := httptest.NewServer(&scriptedLossHub{})
	defer srv.Close()
	resolver := sessionResolver(srv.URL)
	if _, err := resolver.Resolve(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := resolver.Heartbeat(ctx, "watch"); !binding.IsCode(err, "lost") {
		t.Fatalf("the heartbeat never found the loss: %v", err)
	}
	cancel()
	output := &lines{}
	if err := (&Runner{Resolver: resolver, Output: output}).Run(ctx); !errors.Is(err, ErrLost) || strings.Count(output.String(), "Iris: notifications stopped: ") != 1 {
		t.Fatalf("err %v, output %q", err, output.String())
	} // Said to an output that is gone, it ends with that failure rather than as cleanly lost.
	if err := (&Runner{Resolver: resolver, Output: &failAfter{}}).Run(ctx); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("a stop line it could not print: %v", err)
	}
}

// failAfter accepts ok writes, then fails every one.
type failAfter struct {
	mu sync.Mutex
	ok int
}

func (f *failAfter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ok == 0 {
		return 0, errors.New("the client is gone")
	}
	f.ok--
	return len(p), nil
}
