package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPersonMailIsItsOwnFrameAfterTheFirstSnapshot(t *testing.T) {
	h, s := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, _ := routeConsoleAccount(t, h, "Mail operator", "operator")
	a := register(t, s, 1)
	msg := authority(a)
	msg["key"], msg["to"] = "already", []string{"human"}
	msg["body"] = "waiting"
	request(t, s, "POST", "/v1/messages", msg, 200)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http")+"/v1/ui/watch", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {s.URL}, "Cookie": {cookie.String()}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	first := readUIFrame(t, ctx, ws)
	if len(first) != 2 || first["kind"] != "changed" {
		t.Fatalf("connecting announced mail that was already waiting: %v", first)
	}

	msg["key"] = "arrived"
	request(t, s, "POST", "/v1/messages", msg, 200)
	person := readUIFrame(t, ctx, ws)
	visible := readUIFrame(t, ctx, ws)
	changed := readUIFrame(t, ctx, ws)
	if len(person) != 2 || person["kind"] != "person_mail" || person["cursor"] == nil {
		t.Fatalf("person mail frame: %v", person)
	}
	if len(visible) != 2 || visible["kind"] != "visible_mail" || visible["cursor"] == nil {
		t.Fatalf("visible mail frame: %v", visible)
	}
	if len(changed) != 2 || changed["kind"] != "changed" || changed["cursor"] == person["cursor"] || changed["cursor"] == visible["cursor"] {
		t.Fatalf("revision frame after mail: %v", changed)
	}

	claim := authority(a)
	claim["key"], claim["kind"], claim["path"] = "desk", "exact", "notes.md"
	request(t, s, "POST", "/v1/claims", claim, 200)
	follow := readUIFrame(t, ctx, ws)
	if len(follow) != 2 || follow["kind"] != "changed" || follow["cursor"] == changed["cursor"] {
		t.Fatalf("a claim announced itself as mail: %v", follow)
	}
}

func TestVisibleMailFrameIsNotPersonMail(t *testing.T) {
	h, s := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, _ := routeConsoleAccount(t, h, "Fleet operator", "operator")
	a := register(t, s, 1)
	b := register(t, s, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http")+"/v1/ui/watch", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {s.URL}, "Cookie": {cookie.String()}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	first := readUIFrame(t, ctx, ws)
	if len(first) != 2 || first["kind"] != "changed" {
		t.Fatalf("connecting announced mail: %v", first)
	}

	msg := authority(a)
	msg["key"] = "between-agents"
	msg["to"] = []string{b["agent"].(map[string]any)["name"].(string)}
	msg["body"] = "not for the person"
	request(t, s, "POST", "/v1/messages", msg, 200)
	visible := readUIFrame(t, ctx, ws)
	changed := readUIFrame(t, ctx, ws)
	if len(visible) != 2 || visible["kind"] != "visible_mail" || visible["cursor"] == nil {
		t.Fatalf("agent mail frame: %v", visible)
	}
	if len(changed) != 2 || changed["kind"] != "changed" || changed["cursor"] == visible["cursor"] {
		t.Fatalf("revision frame after agent mail: %v", changed)
	}
}

func readUIFrame(t *testing.T, ctx context.Context, ws *websocket.Conn) map[string]any {
	t.Helper()
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err = json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	return frame
}
