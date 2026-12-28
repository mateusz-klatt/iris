package hub

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestStreamMaintenanceStopsWithItsLastSubscriberAndRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := idleMemoryHub(t)
		_, first := h.subscribeStreams()
		_, second := h.subscribeStreams()
		synctest.Wait()
		before := h.store.TransactionCount()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if delta := h.store.TransactionCount() - before; delta != 2 {
			t.Fatalf("two subscribers require one shared sweep: %d transactions", delta)
		}
		first()
		time.Sleep(time.Second)
		synctest.Wait()
		if delta := h.store.TransactionCount() - before; delta != 3 {
			t.Fatalf("one remaining subscriber lost maintenance: %d transactions", delta)
		}
		second()
		before = h.store.TransactionCount()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if h.store.TransactionCount() != before {
			t.Fatal("maintenance continued without a stream")
		}
		_, restarted := h.subscribeStreams()
		time.Sleep(time.Second)
		synctest.Wait()
		if delta := h.store.TransactionCount() - before; delta != 1 {
			t.Fatalf("restarted maintenance duplicated or missed its sweep: %d transactions", delta)
		}
		restarted()
	})
}

func TestMaintenanceFailureWakesStreamsToFailClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		var output bytes.Buffer
		h.Log = log.New(&output, "", 0)
		var unavailable atomic.Bool
		real := h.call
		h.call = func(ctx context.Context, op string, req store.Request) (map[string]any, error) {
			if unavailable.Load() && (op == "expire" || op == "events") {
				return nil, errors.New("synthetic store unavailable")
			}
			return real(ctx, op, req)
		}
		session := register(t, server, 1)
		socket := idleWatch(t, server, session["execution_id"], 0)
		synctest.Wait()
		unavailable.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, closed, err := socket.snapshot(); !closed || websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("unavailable store retained a stream: closed %v error %v", closed, err)
		}
		if !strings.Contains(output.String(), "stream maintenance failed: synthetic store unavailable") {
			t.Fatal("maintenance failure was not reported", output.String())
		}
	})
}

func TestCancelingLastStreamDoesNotReportAStoreFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := idleMemoryHub(t)
		var output bytes.Buffer
		h.Log = log.New(&output, "", 0)
		entered := make(chan struct{})
		h.call = func(ctx context.Context, op string, _ store.Request) (map[string]any, error) {
			if op != "expire" {
				t.Errorf("unexpected maintenance operation %s", op)
			}
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		_, release := h.subscribeStreams()
		<-entered
		release()
		if output.Len() != 0 {
			t.Fatal("normal stream shutdown was logged as a failure", output.String())
		}
	})
}

// watchedAgents registers n agents with a stream each. All of them have been looked at once.
func watchedAgents(t *testing.T, server *httptest.Server, n int) (sessions []map[string]any, sockets []*idleMemorySocket) {
	t.Helper()
	for i := range n {
		sessions = append(sessions, register(t, server, i+1))
	}
	for _, session := range sessions {
		sockets = append(sockets, idleWatch(t, server, session["execution_id"], 0))
	}
	beat(t, server, sessions[0])
	return sessions, sockets
}

// beat commits a change that concerns no stream, and lets the worker deal with it.
func beat(t *testing.T, server *httptest.Server, session map[string]any) {
	t.Helper()
	request(t, server, http.MethodPost, "/v1/executions/"+session["execution_id"].(string)+"/heartbeat", map[string]any{"generation": 1, "source": "watch"}, http.StatusOK)
	time.Sleep(2 * streamCoalesce)
	synctest.Wait()
}

func TestChangeWakesOnlyTheAgentsItConcerns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		sessions, sockets := watchedAgents(t, server, 5)
		calls := idleCountCalls(h)
		beat(t, server, sessions[0])
		if reads := calls.snapshot()[1]; reads != 0 {
			t.Errorf("a heartbeat made %d of %d streams read their events", reads, len(sockets))
		}
		send(t, server, sessions[0], sessions[3], "for the fourth")
		time.Sleep(2 * streamCoalesce)
		synctest.Wait()
		if reads := calls.snapshot()[1]; reads != 1 {
			t.Errorf("one message made streams read their events %d times", reads)
		}
		for i, socket := range sockets {
			frames, closed, err := socket.snapshot()
			if want := map[bool]int{true: 1}[i == 3]; closed || len(frames) != want {
				t.Errorf("stream %d has %v, closed %v, %v, want %d frames", i+1, frames, closed, err, want)
			}
		}
	})
}

// The worker has seen the first message but not the second one, which comes before the streams wait
// again. It is for another agent, whose stream only a second look can wake.
func TestChangeRightAfterTheLookIsNotMissed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		sessions, sockets := watchedAgents(t, server, 3)
		real := h.streamMarks
		var second atomic.Bool
		h.streamMarks = func(ctx context.Context, reads []store.StreamRead) ([]string, error) {
			marks, err := real(ctx, reads)
			if err == nil && second.CompareAndSwap(true, false) {
				err = wakeOrderMessage(ctx, h, sessions[0], sessions[2], "second")
			}
			return marks, err
		}
		second.Store(true)
		if err := wakeOrderMessage(t.Context(), h, sessions[0], sessions[1], "first"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * streamCoalesce)
		synctest.Wait()
		for i, want := range []int{0, 1, 1} {
			if frames, closed, err := sockets[i].snapshot(); second.Load() || closed || len(frames) != want {
				t.Errorf("stream %d has %v, closed %v, %v, want %d frames", i+1, frames, closed, err, want)
			}
		}
	})
}

// A look that takes long finds the lease of the first session over. The session gets credit for that
// stall, so its stream stays open. When its lease is really over, the look finds the same as before.
func TestStreamEndsAfterAnEarlierRefusalThatDidNotHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		sessions, sockets := watchedAgents(t, server, 2) // the first one's lease now lasts a minute
		real := h.streamMarks
		var refused atomic.Int64
		h.streamMarks = func(ctx context.Context, reads []store.StreamRead) ([]string, error) {
			if refused.Load() == 0 {
				time.Sleep(6 * time.Second)
			}
			marks, err := real(ctx, reads)
			for _, mark := range marks {
				if mark == "" {
					refused.Add(1)
				}
			}
			return marks, err
		}
		time.Sleep(57 * time.Second)
		request(t, server, http.MethodPost, "/v1/executions/"+sessions[1]["execution_id"].(string)+"/heartbeat", map[string]any{"generation": 1, "source": "watch"}, http.StatusOK)
		time.Sleep(8 * time.Second)
		synctest.Wait()
		if _, closed, err := sockets[0].snapshot(); refused.Load() != 1 || closed {
			t.Fatalf("%d refusals after the stall, closed %v, %v, want one and an open stream", refused.Load(), closed, err)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if _, closed, err := sockets[0].snapshot(); !closed || websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Errorf("a lost session kept its stream after %d refusals: closed %v, %v", refused.Load(), closed, err)
		}
		if _, closed, err := sockets[1].snapshot(); closed {
			t.Errorf("the other session's stream ended: %v", err)
		}
	})
}

// When the look fails, nobody knows which streams a change concerns. So each one reads for itself.
func TestFailedLookWakesEveryAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		sessions, sockets := watchedAgents(t, server, 3)
		var output bytes.Buffer
		h.Log = log.New(&output, "", 0)
		calls := idleCountCalls(h)
		h.streamMarks = func(context.Context, []store.StreamRead) ([]string, error) {
			return nil, errors.New("synthetic read failure")
		}
		send(t, server, sessions[0], sessions[1], "in spite of the failure")
		time.Sleep(2 * streamCoalesce)
		synctest.Wait()
		if reads := calls.snapshot()[1]; reads != int64(len(sockets)) {
			t.Errorf("%d of %d streams read after a failed look", reads, len(sockets))
		}
		if frames, closed, err := sockets[1].snapshot(); closed || len(frames) != 1 {
			t.Errorf("the message gave the frames %v, closed %v, %v", frames, closed, err)
		}
		if !strings.Contains(output.String(), "which streams a change concerns, so it wakes all of them: synthetic read failure") {
			t.Errorf("the log doesn't name the failure: %q", output.String())
		}
	})
}

func TestLookOfTheLastStreamEndsWithoutAReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		session := register(t, server, 1)
		var output bytes.Buffer
		h.Log = log.New(&output, "", 0)
		looking := make(chan struct{})
		h.streamMarks = func(ctx context.Context, _ []store.StreamRead) ([]string, error) {
			close(looking)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		wakes, release := h.subscribeStreams()
		_, leave := wakes.follow(store.StreamRead{Principal: store.Principal{Kind: store.OwnerPrincipal}, Execution: session["execution_id"].(string)})
		request(t, server, http.MethodPost, "/v1/executions/"+session["execution_id"].(string)+"/heartbeat", map[string]any{"generation": 1, "source": "watch"}, http.StatusOK)
		<-looking
		leave()
		release()
		if strings.Contains(output.String(), "concerns") {
			t.Errorf("the end of the last stream was logged as a failure: %q", output.String())
		}
	})
}
