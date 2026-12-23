package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestReceiptDescriptionExplainsCurrentReachabilityAndItsLimits(t *testing.T) {
	session := connect(t, &fakeHub{})
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "receipts" {
			continue
		}
		for _, meaning := range []string{
			"pending or inflight",
			"unreachable=true",
			"no active Execution now",
			"cannot predict whether a reply will come",
			"mail stays queued",
			"if the agent returns",
			"Acked or handled deliveries never show it",
			"Human recipients never show it",
			"console can read their mail without a live Execution",
			"duplicate_of marks a copy that a mailbox handover settled",
			"Count the two as one recipient",
			"a repository that the member can't read is left out, so the list can be empty",
		} {
			if !strings.Contains(tool.Description, meaning) {
				t.Fatalf("receipts description does not explain %q: %s", meaning, tool.Description)
			}
		}
		return
	}
	t.Fatal("receipts tool was not listed")
}

func TestReceiptsPreserveEachRecipientsReachabilityWithoutChangingStates(t *testing.T) {
	reply := `{"message_id":"ms_1","recipients":[{"recipient":"lost","repository_id":"rp","state":"pending","at":null,"unreachable":true},{"recipient":"gone","repository_id":"rp","state":"inflight","at":null,"unreachable":true},{"recipient":"live","repository_id":"rp","state":"pending","at":null},{"recipient":"accepted","repository_id":"rp","state":"acked","at":"2027-01-15T08:00:01Z"},{"recipient":"finished","repository_id":"rp","state":"handled","at":"2027-01-15T08:01:01Z"}]}`
	f := &fakeHub{reply: reply}
	out, failed := use(t, connect(t, f), "receipts", map[string]any{"message_id": "ms_1"})
	var want map[string]any
	if err := json.Unmarshal([]byte(reply), &want); err != nil {
		t.Fatal(err)
	}
	if failed || !reflect.DeepEqual(out, want) {
		t.Fatalf("receipt result changed: got %v (failed=%v), want %v", out, failed, want)
	}
	if got := f.last(t); got.method != "GET" || got.path != "/v1/messages/ms_1/status?execution_id=ex" {
		t.Fatalf("receipt request: %s %s", got.method, got.path)
	}
}

// Once the MCP server has the fetch's response it posts the receipt, naming each delivery at
// the attempt the fetch gave it, so the hub quiets the mail; a fetch that returned nothing
// needs none (ADR 010).
func TestAFetchIsFollowedByItsReceipt(t *testing.T) {
	f := &fakeHub{reply: `{"deliveries":[{"id":"dl_1","attempt":2,"sender":"a","subject":"s","body":"b"},{"id":"dl_2","attempt":1,"sender":"a","subject":"s","body":"b"}]}`}
	if out, failed := use(t, connect(t, f), "inbox", nil); failed {
		t.Fatal(out)
	}
	got := f.last(t)
	if got.method != "POST" || got.path != "/v1/inbox/receipt" || got.body["generation"] != float64(3) {
		t.Fatalf("%s %s %v", got.method, got.path, got.body)
	}
	receipts, _ := got.body["receipts"].([]any)
	if len(receipts) != 2 || receipts[0].(map[string]any)["id"] != "dl_1" || receipts[0].(map[string]any)["attempt"] != float64(2) || receipts[1].(map[string]any)["id"] != "dl_2" {
		t.Fatalf("receipts %v", receipts)
	}
	empty := &fakeHub{reply: `{"deliveries":[]}`}
	if out, failed := use(t, connect(t, empty), "inbox", nil); failed {
		t.Fatal(out)
	}
	if last := empty.last(t); last.path != "/v1/inbox?execution_id=ex&receipt=1" {
		t.Fatalf("an empty fetch was followed by %s %s", last.method, last.path)
	}
}

// The reader's MCP server registers an Execution of its own, because no hook has run yet, and hands
// its mail to the hook's session once that is there. The sender's tool then follows the message in
// the session's mailbox: it says acked or handled for neither copy before the session does.
func TestReceiptsFollowASessionThroughItsHandover(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := hub.New(s, "token", []string{"iris.test"})
	wire := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "iris.test"
		h.ServeHTTP(w, r)
	})
	register := func(r store.Request) (execution, mailbox string) {
		t.Helper()
		out, err := s.Call(t.Context(), "sessions", r)
		if err != nil {
			t.Fatal(err)
		}
		return out["execution_id"].(string), out["agent"].(map[string]any)["name"].(string)
	}
	// The id in the server's environment isn't the one that the hook reports.
	reader, resolver := lostSession(t, wire, "claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "fallback"})
	resolver.Ancestor = func() (proc.Ancestor, error) { return proc.Ancestor{PID: 42, StartMS: 77}, nil }
	tool := func(name string, args map[string]any) map[string]any {
		t.Helper()
		out, failed := use(t, reader, name, args)
		if failed {
			t.Fatalf("%s: %v", name, out)
		}
		return out
	}
	stray := tool("whoami", nil)["agent"].(map[string]any)["name"].(string)
	session, mailbox := register(store.Request{Client: "claude", Host: resolver.Host, Cwd: resolver.CWD, SessionID: "real", Source: "hook", ClientPID: 42, ClientPIDStartMS: 77})
	from, _ := register(store.Request{Client: "codex", Host: resolver.Host, Cwd: resolver.CWD, SessionID: "sender", Source: "hook"})
	sender, _ := lostSession(t, wire, "codex", map[string]string{"IRIS_EXECUTION": from})
	sent, failed := use(t, sender, "send", map[string]any{"to": []string{stray, mailbox}, "subject": "both", "body": "b"})
	if failed || stray == mailbox {
		t.Fatalf("no message to two mailboxes, %s and %s: %v", stray, mailbox, sent)
	}

	ticks := 0
	resolver.Maintain(t.Context(), "shim", time.Millisecond, func() bool { ticks++; return ticks <= 3 }, func() {})
	if now := tool("whoami", nil)["execution_id"]; now != session {
		t.Fatalf("the MCP server works in %v, not in the session %s", now, session)
	}
	expect := func(state string) {
		t.Helper()
		out, failed := use(t, sender, "receipts", map[string]any{"message_id": sent["message_id"]})
		if failed {
			t.Fatal(out)
		}
		var got []string
		for _, r := range out["recipients"].([]any) {
			recipient := r.(map[string]any)
			got = append(got, fmt.Sprintf("%v: %v, duplicate of %v", recipient["recipient"], recipient["state"], recipient["duplicate_of"]))
		}
		if want := []string{stray + ": " + state + ", duplicate of " + mailbox, mailbox + ": " + state + ", duplicate of <nil>"}; !slices.Equal(got, want) {
			t.Fatalf("receipts says %q, want %q", got, want)
		}
	}
	expect("pending")
	mail := tool("inbox", nil)["deliveries"].([]any)
	if len(mail) != 1 {
		t.Fatalf("the session has %d deliveries, want 1", len(mail))
	}
	expect("inflight")
	delivery := mail[0].(map[string]any)
	tool("ack", map[string]any{"delivery_id": delivery["id"], "attempt": delivery["attempt"]})
	expect("acked")
	tool("ack", map[string]any{"delivery_id": delivery["id"], "handled": true})
	expect("handled")
}
