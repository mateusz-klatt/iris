package hub

import (
	"context"
	"errors"
	"fmt"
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

func TestWakeWatchRefusedBearerLeavesTicketUnused(t *testing.T) {
	h, server := setup(t)
	ex := register(t, server, 1)
	issued := request(t, server, http.MethodPost, "/v1/wake-tickets", authority(ex), http.StatusOK)
	key := issued["protocols"].([]any)[1].(string)
	url := strings.Replace(issued["url"].(string), "ws://", "http://", 1)
	req, err := http.NewRequest(http.MethodGet, url+"&consumer_id=iris-watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer retired")
	req.Header.Set("Sec-WebSocket-Protocol", "iris.wake, "+key)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("credential refusal status = %d", resp.StatusCode)
	}
	h.mu.Lock()
	admission := h.tickets[key]
	monitor := h.monitors[ex["execution_id"].(string)]
	h.mu.Unlock()
	if admission.execution == "" || admission.used || monitor {
		t.Fatal("credential refusal changed ticket or monitor admission")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, issued["url"].(string), &websocket.DialOptions{Subprotocols: []string{"iris.wake", key}})
	if err != nil {
		t.Fatal("unused ticket could not open a watch", err)
	}
	_ = conn.CloseNow()
}

func TestWakeIssuerIsRecheckedBeforeTicketAdmission(t *testing.T) {
	h, server := setup(t)
	ex := register(t, server, 1)
	actor := store.Request{ExecutionID: ex["execution_id"].(string), ConsumerID: "iris-watch"}
	token, err := h.store.AddToken(t.Context(), "workstation")
	if err != nil {
		t.Fatal(err)
	}
	const key = "fixture-ticket"
	h.tickets[key] = ticket{principal: principal{name: "workstation", digest: tokenDigest(token)}, execution: actor.ExecutionID, generation: 1, expires: h.now().Add(time.Minute)}
	if _, err = h.store.RevokeToken(t.Context(), "workstation"); err != nil {
		t.Fatal(err)
	}
	// Admission must check the store even if revoke has not removed a cached ticket.
	r := httptest.NewRequest(http.MethodGet, "/v1/watch", nil)
	_, err = h.admitWatch(r, &actor, []string{"iris.wake", key})
	var refusal *store.Error
	if !errors.As(err, &refusal) || refusal.Code != "unauthorized" {
		t.Fatalf("revoked issuer admission = %v", err)
	}
	if h.tickets[key].used || h.monitors[actor.ExecutionID] {
		t.Fatal("revoked issuer changed ticket or monitor admission")
	}
}

func TestWakeTicketThatExpiresDuringValidationStaysUnused(t *testing.T) {
	h, server := setup(t)
	ex := register(t, server, 1)
	actor := store.Request{ExecutionID: ex["execution_id"].(string), ConsumerID: "iris-watch"}
	const key = "expiring-ticket"
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	expires := now.Add(time.Second)
	h.now = func() time.Time { return now }
	h.tickets[key] = ticket{principal: principal{name: ownerName}, execution: actor.ExecutionID, generation: 1, expires: expires}
	call := h.call
	h.call = func(ctx context.Context, operation string, r store.Request) (map[string]any, error) {
		out, err := call(ctx, operation, r)
		now = expires
		return out, err
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/watch", nil)
	_, err := h.admitWatch(r, &actor, []string{"iris.wake", key})
	if err != errWakeCredential || h.tickets[key].used || h.monitors[actor.ExecutionID] {
		t.Fatalf("expiry at admission consumed a ticket or reserved a monitor: %v", err)
	}
}

func TestWakeIssuanceRefusalKeepsTheCurrentTicket(t *testing.T) {
	h, server := setup(t)
	ex := register(t, server, 1)
	issued := request(t, server, http.MethodPost, "/v1/wake-tickets", authority(ex), http.StatusOK)
	current := issued["protocols"].([]any)[1].(string)
	token, err := h.store.AddToken(t.Context(), "workstation")
	if err != nil {
		t.Fatal(err)
	}
	// This principal was admitted by HTTP middleware before its credential was revoked.
	typed := context.WithValue(t.Context(), principalKey{}, principal{name: "workstation", digest: tokenDigest(token)})
	if _, err = h.store.RevokeToken(t.Context(), "workstation"); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"execution_id":%q,"generation":1}`, ex["execution_id"])
	r := httptest.NewRequestWithContext(typed, http.MethodPost, "/v1/wake-tickets", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.wakeTicket(w, r)
	if w.Code != http.StatusUnauthorized || len(h.tickets) != 1 || h.tickets[current].execution == "" {
		t.Fatalf("refusal changed ticket rotation (status %d)", w.Code)
	}
}

func TestWakeTicketGenerationReachesEachWatchOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, server := idleMemoryHub(t)
		ex := register(t, server, 1)
		issued := request(t, server, http.MethodPost, "/v1/wake-tickets", authority(ex), http.StatusOK)
		protocols := issued["protocols"].([]any)
		execution := ex["execution_id"].(string)
		var observed atomic.Uint32
		stages := map[string]uint32{"validate": 1, "monitor_cursor": 2, "events": 4}
		call := h.call
		h.call = func(ctx context.Context, operation string, r store.Request) (map[string]any, error) {
			if stage, ok := stages[operation]; ok {
				if r.ExecutionID != execution || r.Generation != 1 {
					t.Errorf("%s changed ticket scope to %q generation %d", operation, r.ExecutionID, r.Generation)
				}
				observed.Or(stage)
			}
			return call(ctx, operation, r)
		}
		socket := idleDial(t, server, issued["url"].(string)+"&consumer_id=iris-watch", nil, []string{protocols[0].(string), protocols[1].(string)})
		synctest.Wait()
		if seen := observed.Load(); seen != 7 {
			t.Fatalf("expected validation, cursor and event reads, got stages %03b", seen)
		}
		_, closed, err := socket.snapshot()
		if closed {
			t.Fatalf("current ticket watch closed: %v", err)
		}
		ctx := context.WithValue(t.Context(), principalKey{}, principal{name: ownerName})
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/watch", nil)
		_, err = h.admitWatch(r, &store.Request{ExecutionID: execution, Generation: 1, ConsumerID: "iris-watch"}, []string{"iris.v1"})
		var refusal *store.Error
		if !errors.As(err, &refusal) || refusal.Code != "conflict" {
			t.Fatalf("a second monitor was not refused: %v", err)
		}
	})
}

func TestMachineContextRejectsIncompleteIdentity(t *testing.T) {
	h, _ := setup(t)
	for _, p := range []principal{{}, {name: "workstation", digest: "invalid=="}} {
		_, err := h.call(p.machineContext(t.Context()), "agents", store.Request{})
		var refusal *store.Error
		if !errors.As(err, &refusal) || refusal.Code != "unauthorized" {
			t.Fatalf("incomplete credential reached discovery: %v", err)
		}
	}
}
