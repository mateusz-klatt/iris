package hub

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPeopleRoutesSendListAndMarkRead(t *testing.T) {
	h, s := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	olga, cookie, csrf := routeConsoleAccount(t, h, "Olga", "operator")
	_, otherCookie, otherCSRF := routeConsoleAccount(t, h, "Nobody", "member")
	a := register(t, s, 1)
	repo, agent := a["repository_id"].(string), a["agent"].(map[string]any)["id"].(string)

	want := map[string]any{"people": []any{map[string]any{"id": olga.ID, "username": "Olga", "display_name": ""}}}
	if out := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/people?repository_id="+repo, "", 200); !reflect.DeepEqual(out, want) {
		t.Fatalf("people: %v", out)
	}
	consoleRoute(t, h, s, otherCookie, otherCSRF, "GET", "/v1/ui/people?repository_id="+repo, "", 404)
	consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/people", "", 400)

	body := fmt.Sprintf(`{"key":"k","repository_id":%q,"agents":[%q],"people":[%q],"subject":"s","body":"hello"}`, repo, agent, olga.ID)
	// A field this hub does not know may be half of the message, so nothing is sent.
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", strings.Replace(body, `"subject"`, `"attachments":[],"subject"`, 1), 400)
	consoleRoute(t, h, s, otherCookie, otherCSRF, "POST", "/v1/ui/mail", body, 403)
	consoleRoute(t, h, s, cookie, "wrong", "POST", "/v1/ui/mail", body, 403)
	sent := consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", body, 200)
	if !reflect.DeepEqual(sent["people"], want["people"]) || len(sent["deliveries"].([]any)) != 1 || sent["to_you"] == nil {
		t.Fatalf("sent: %v", sent)
	}
	if again := consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", body, 200); !reflect.DeepEqual(again, sent) {
		t.Fatalf("retry: %v", again)
	}
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", strings.Replace(body, olga.ID, "ca_missing", 1), 409)
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", `{"key":"fresh","repository_id":"`+repo+`","people":["ca_missing"],"body":"x"}`, 404)

	overview := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/overview", "", 200)
	if overview["unread_to_you"] != float64(1) || overview["newest_to_you"].(map[string]any)["id"] != sent["message_id"] {
		t.Fatalf("overview: %v", overview)
	}
	thread, message := sent["thread_id"].(string), sent["message_id"].(string)
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/messages", fmt.Sprintf(`{"key":"agents","to":[%q],"body":"not to Olga"}`, agent), 200)
	if all := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/threads", "", 200)["threads"].([]any); len(all) != 2 {
		t.Fatalf("threads: %v", all)
	}
	wantToYou := map[string]any{"count": 1.0, "unread": 1.0, "messages": []any{map[string]any{"message_id": message, "read_at": nil}}}
	if mine := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/threads?to_you=1", "", 200)["threads"].([]any); len(mine) != 1 || !reflect.DeepEqual(mine[0].(map[string]any)["to_you"], wantToYou) {
		t.Fatalf("threads to Olga: %v", mine)
	}
	unread := func(want int) {
		t.Helper()
		if rows := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/threads?unread=1", "", 200)["threads"].([]any); len(rows) != want {
			t.Fatalf("unread threads: %v, want %d", rows, want)
		}
	}
	unread(1)
	path, shown := "/v1/ui/threads/"+thread+"/read-to-you", `{"message_ids":["`+message+`"]}`
	for _, body := range []string{`{}`, `{"message_ids":[]}`, `{"message_ids":["` + strings.Repeat(`x","`, 100) + `x"]}`, `{"last_message_id":"` + message + `"}`} {
		consoleRoute(t, h, s, cookie, csrf, "POST", path, body, 400)
	}
	consoleRoute(t, h, s, cookie, csrf, "POST", path+"/"+message, shown, 404)
	for _, probe := range []string{`{"message_ids":["ms_missing"]}`, `{"message_ids":["ms_missing"],"repository_id":"` + repo + `"}`} {
		if out := consoleRoute(t, h, s, cookie, csrf, "POST", path, probe, 200); !reflect.DeepEqual(out, map[string]any{"read": 0.0}) {
			t.Fatalf("an unknown message: %v", out)
		}
	}
	if out := consoleRoute(t, h, s, otherCookie, otherCSRF, "POST", path, shown, 200); !reflect.DeepEqual(out, map[string]any{"read": 0.0}) {
		t.Fatalf("someone else's message: %v", out)
	}
	// The shared mail's action, which an older tab still sends, leaves it unread.
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read/"+message, `{"repository_id":""}`, 200)
	if out := consoleRoute(t, h, s, cookie, csrf, "POST", path, `{"message_ids":["`+message+`","ms_missing"],"repository_id":"`+repo+`"}`, 200); out["read"] != float64(1) {
		t.Fatalf("marked: %v", out)
	}
	if overview = consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/overview", "", 200); overview["unread_to_you"] != float64(0) || overview["newest_to_you"] != nil {
		t.Fatalf("overview after reading: %v", overview)
	}
	unread(0)
}

func TestMailToAPersonIsAFrameForThatPersonAlone(t *testing.T) {
	h, s := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	olga, cookie, csrf := routeConsoleAccount(t, h, "Olga", "operator")
	_, otherCookie, _ := routeConsoleAccount(t, h, "Oskar", "operator")
	a := register(t, s, 1)
	send := func(key string) map[string]any {
		return consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/mail", fmt.Sprintf(`{"key":%q,"repository_id":%q,"people":[%q],"body":"hello"}`, key, a["repository_id"], olga.ID), 200)
	}
	send("waiting")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dial := func(c *http.Cookie) *websocket.Conn {
		ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http")+"/v1/ui/watch", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {s.URL}, "Cookie": {c.String()}}})
		if err != nil {
			t.Fatal(err)
		}
		if first := readUIFrame(t, ctx, ws); first["kind"] != "changed" {
			t.Fatalf("connecting announced mail that was already waiting: %v", first)
		}
		return ws
	}
	named, other := dial(cookie), dial(otherCookie)
	defer func() { _, _ = named.CloseNow(), other.CloseNow() }()
	kinds := func(ws *websocket.Conn, n int) []any {
		var out []any
		for range n {
			frame := readUIFrame(t, ctx, ws)
			if len(frame) != 2 || frame["cursor"] == nil {
				t.Fatalf("a frame carries more than a counter: %v", frame)
			}
			out = append(out, frame["kind"])
		}
		return out
	}
	sent := send("arrived")
	if got := kinds(named, 3); !reflect.DeepEqual(got, []any{"mail_to_you", "visible_mail", "changed"}) {
		t.Fatalf("the person named: %v", got)
	}
	if got := kinds(other, 2); !reflect.DeepEqual(got, []any{"visible_mail", "changed"}) {
		t.Fatalf("another reader: %v", got)
	}
	// Marking it read refreshes the person's tabs and announces nothing.
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/threads/"+sent["thread_id"].(string)+"/read-to-you", `{"message_ids":["`+sent["message_id"].(string)+`"]}`, 200)
	if got := kinds(named, 1); !reflect.DeepEqual(got, []any{"changed"}) {
		t.Fatalf("a read mark: %v", got)
	}
}
