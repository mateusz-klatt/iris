package watch

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A stalled snapshot must end the connection while leaving the monitor free
// to retry from its last position. Observe the actual request deadline without
// making every run of the suite wait for it.
func TestResetSnapshotHasItsOwnDeadline(t *testing.T) {
	h := startHub(t)
	reader, _ := h.session(t, "reader")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var snapshot context.Context
	client := &hubclient.Client{Config: testConfig{h.url}, HTTP: &http.Client{Transport: adoptionRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/events" && req.URL.Query().Has("stream") {
			snapshot = req.Context()
			if deadline, ok := snapshot.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
				t.Errorf("reset snapshot deadline %v, want at most five seconds", deadline)
			}
			return nil, context.DeadlineExceeded
		}
		return http.DefaultTransport.RoundTrip(req)
	})}}
	cursor, stream := int64(17), "before-restore"
	r := Runner{Resolver: &binding.Resolver{Hub: client}, acked: cursor, ackedStream: stream}
	out := &lines{}
	err := r.connect(ctx, binding.Bound{ExecutionID: reader}, &cursor, &stream, &Coalescer{Output: out})
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || snapshot == nil || snapshot.Err() == nil {
		t.Fatalf("snapshot did not time out independently: %v, parent %v, snapshot %v", err, ctx.Err(), snapshot)
	}
	if cursor != 17 || stream != "before-restore" || r.acked != cursor || r.ackedStream != stream || out.String() != "" {
		t.Fatalf("failed snapshot changed position or output: %s/%d, saved %s/%d, %q", stream, cursor, r.ackedStream, r.acked, out.String())
	}
}

// A restore between the two requests can change the stream or rewind it.
// Neither snapshot can be combined with the old socket's frames.
func TestResetCannotUseASnapshotFromAnotherLog(t *testing.T) {
	for _, frame := range []string{
		`{"kind":"reset","stream":"old","cursor":2}`,
		`{"kind":"reset","stream":"s","cursor":10}`,
	} {
		t.Run(frame, func(t *testing.T) {
			server := failingSaves(t, []string{frame}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			r := Runner{
				Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{server.URL}}},
				acked:    1, ackedStream: "prior", mailThrough: 3,
			}
			out := &lines{}
			cursor, stream := int64(1), "prior"
			err := r.connect(ctx, binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: out})
			if err == nil || !strings.Contains(err.Error(), "reset and snapshot") || cursor != 1 || stream != "prior" ||
				r.acked != cursor || r.ackedStream != stream || r.mailThrough != 3 || out.String() != "" {
				t.Fatalf("mismatched reset: error %v, position %s/%d, output %q", err, stream, cursor, out.String())
			}
		})
	}
}

// The hub sends a reset for the first message. Free the claim and send the
// second message after the reset but before the snapshot. Only the two
// messages are in its count. A third, later message must get its own line.
func TestResetKeepsClaimsBetweenFrameAndSnapshot(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(map[bool]string{false: "path", true: "resource after reconnect"}[drop], func(t *testing.T) {
			h := startHub(t)
			register := func(id string) (string, int64) {
				row := h.call(t, "sessions", store.Request{Client: "claude", Host: "host", SessionID: id, Cwd: "/repo", Worktree: "/repo"})
				return row["execution_id"].(string), row["generation"].(int64)
			}
			holder, generation := register("holder")
			waiter, waiterGen := register("waiter")
			name := h.agentName(t, waiter)
			send := func(key string) {
				h.call(t, "messages", store.Request{ExecutionID: holder, Generation: generation, Key: key, To: []string{name}, Body: key})
			}
			if drop {
				h.call(t, "claim_resource", store.Request{ExecutionID: holder, Generation: generation, Resource: "machine", New: true, Key: "hold"})
				_, err := h.store.Call(t.Context(), "claim_resource", store.Request{ExecutionID: waiter, Generation: waiterGen, Resource: "machine", Key: "wait"})
				var refusal *store.Error
				if !errors.As(err, &refusal) || refusal.Code != "conflict" {
					t.Fatalf("resource was not refused: %v", err)
				}
			} else {
				h.call(t, "touch", store.Request{ExecutionID: holder, Generation: generation, ToolCallID: "hold", Paths: []string{"a.go"}})
				if refusal := h.call(t, "touch", store.Request{ExecutionID: waiter, Generation: waiterGen, ToolCallID: "wait", Paths: []string{"a.go"}}); refusal["action"] != "deny" {
					t.Fatal(refusal)
				}
			}
			send("before")
			first := h.call(t, "events", store.Request{ExecutionID: waiter})["high_water"].(int64)
			clock := &testClock{at: time.Unix(1_800_000_000, 0)}
			var snapshots, sockets int
			var attempts []int64
			client := &hubclient.Client{Config: testConfig{h.url}, HTTP: &http.Client{Transport: adoptionRoundTrip(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				switch {
				case req.URL.Path == "/v1/watch":
					sockets++
				case req.URL.Path == "/v1/events" && q.Has("stream"):
					snapshots++
					h.call(t, "release", store.Request{ExecutionID: holder, Generation: generation, All: true})
					send("during")
				case req.URL.Path == "/v1/events" && q.Get("consumer_id") == "iris-watch":
					after, err := strconv.ParseInt(q.Get("after"), 10, 64)
					if err != nil {
						t.Fatal(err)
					}
					attempts = append(attempts, after)
					if len(attempts) == 1 {
						// Any repeat of the snapshot's mail would now print.
						clock.Add(time.Minute)
						send("after")
						if drop {
							return nil, errors.New("connection dropped before the first save")
						}
					}
				}
				return http.DefaultTransport.RoundTrip(req)
			})}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			out := &lines{}
			r := Runner{
				Resolver: &binding.Resolver{Hub: client, Client: "claude", Host: "host", Getenv: func(key string) string {
					if key == "IRIS_EXECUTION" {
						return waiter
					}
					return ""
				}},
				Backoff: time.Millisecond, Now: clock.Now, Output: out,
				checkpointed: func(cursor int64) {
					if cursor >= first+3 {
						cancel()
					}
				},
			}
			if err := r.Run(ctx); err != nil {
				t.Fatal(err)
			}
			const want = "Iris: 2 new messages. Use the inbox tool.\n" +
				"Iris: a claim you were refused is free now. Use the claims tool.\n" +
				"Iris: 1 new message. Use the inbox tool.\n"
			// A timer tick on reconnect can retry the failed save before any replay.
			attempts = slices.Compact(attempts)
			if snapshots != 1 || drop && sockets < 2 || r.acked != first+3 ||
				!slices.Equal(attempts, []int64{first, first + 1, first + 2, first + 3}) || out.String() != want {
				t.Fatalf("%d snapshots, %d connections, saves %v, lines %q", snapshots, sockets, attempts, out.String())
			}
		})
	}
}
