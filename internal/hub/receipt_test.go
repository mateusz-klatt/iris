package hub

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// Over HTTP: a fetch with receipt=1 keeps its mail waiting until POST /v1/inbox/receipt says the
// response arrived, and the receipt does not acknowledge it (ADR 010).
func TestTheFetchReceiptRoutes(t *testing.T) {
	_, s := setup(t)
	a, b := register(t, s, 1), register(t, s, 2)
	send(t, s, a, b, "receipt")
	ex := b["execution_id"].(string)
	pending := func() float64 {
		return request(t, s, "GET", "/v1/events?execution_id="+ex, nil, 200)["pending"].(float64)
	}
	got := request(t, s, "GET", "/v1/inbox?receipt=1&execution_id="+ex, nil, 200)["deliveries"].([]any)
	if len(got) != 1 || pending() != 1 {
		t.Fatalf("fetched %v, pending %v", got, pending())
	}
	d := got[0].(map[string]any)
	request(t, s, "POST", "/v1/inbox/receipt", map[string]any{"execution_id": ex, "generation": b["generation"], "receipts": []any{map[string]any{"id": d["id"], "attempt": d["attempt"]}}}, 200)
	if pending() != 0 {
		t.Fatalf("a received fetch is still pending: %v", pending())
	}
	if again := request(t, s, "GET", fmt.Sprintf("/v1/inbox?execution_id=%s", ex), nil, 200)["deliveries"].([]any); len(again) != 1 {
		t.Fatalf("the receipt settled the delivery: %v", again)
	}
}

// The sender's HTTP receipt observes reachability without settling queued mail.
func TestMessageStatusReportsAnUnreachableRecipient(t *testing.T) {
	_, server := setup(t)
	sender, recipient := register(t, server, 1), register(t, server, 2)
	sent := send(t, server, sender, recipient, "waiting for consent")
	status := "/v1/messages/" + sent["message_id"].(string) + "/status?execution_id=" + sender["execution_id"].(string)
	request(t, server, "POST", "/v1/executions/"+recipient["execution_id"].(string)+"/end", map[string]any{"generation": recipient["generation"]}, 200)
	got := request(t, server, "GET", status, nil, 200)["recipients"].([]any)
	if len(got) != 1 {
		t.Fatal(got)
	}
	receipt := got[0].(map[string]any)
	if receipt["state"] != "pending" || receipt["at"] != nil || receipt["unreachable"] != true || receipt["body"] != nil {
		t.Fatal(receipt)
	}
	returned := register(t, server, 2)
	receipt = request(t, server, "GET", status, nil, 200)["recipients"].([]any)[0].(map[string]any)
	if _, flagged := receipt["unreachable"]; flagged || receipt["state"] != "pending" {
		t.Fatal("a returning recipient stayed unreachable", receipt)
	}
	deliveries := request(t, server, "GET", "/v1/inbox?execution_id="+returned["execution_id"].(string), nil, 200)["deliveries"].([]any)
	if len(deliveries) != 1 || deliveries[0].(map[string]any)["id"] != sent["deliveries"].([]any)[0].(map[string]any)["id"] {
		t.Fatal("observing reachability settled queued mail", deliveries)
	}
}

// Over HTTP: an MCP server ends its own Execution and hands its mail to the session's. Of a message
// that both have, the sender reads one state for the two copies, and which of them only follows.
func TestMessageStatusFollowsAHandover(t *testing.T) {
	_, server := setup(t)
	sender := register(t, server, 1)
	process := func(source, session string) map[string]any {
		return request(t, server, "POST", "/v1/sessions", map[string]any{"client": "claude", "session_id": session, "host": "host", "cwd": "/repo/w", "worktree": "/repo/w",
			"remote_url": "https://example.com/repo.git", "root_commit": "root", "source": source, "client_pid": 42, "client_pid_start_ms": 77}, 200)
	}
	fallback, hook := process("mcp", "mcp-42-77"), process("hook", "real")
	mail := authority(sender)
	mail["key"], mail["subject"], mail["body"], mail["to"] = "both", "s", "b", []string{"claude-host-w", "claude-host-w-2"}
	sent := request(t, server, "POST", "/v1/messages", mail, 200)
	request(t, server, "POST", "/v1/executions/"+fallback["execution_id"].(string)+"/end", map[string]any{"generation": fallback["generation"], "hand_over": hook["execution_id"]}, 200)

	expect := func(state string, at any) {
		t.Helper()
		got := request(t, server, "GET", "/v1/messages/"+sent["message_id"].(string)+"/status?execution_id="+sender["execution_id"].(string), nil, 200)["recipients"]
		if want := []any{
			map[string]any{"recipient": "claude-host-w", "repository_id": sender["repository_id"], "state": state, "at": at, "duplicate_of": "claude-host-w-2"},
			map[string]any{"recipient": "claude-host-w-2", "repository_id": sender["repository_id"], "state": state, "at": at},
		}; !reflect.DeepEqual(got, want) {
			t.Fatalf("the sender reads %v, want %v", got, want)
		}
	}
	expect("pending", nil)
	got := request(t, server, "GET", "/v1/inbox?execution_id="+hook["execution_id"].(string), nil, 200)["deliveries"].([]any)
	if len(got) != 1 {
		t.Fatalf("the session has %d deliveries, want 1", len(got))
	}
	expect("inflight", nil)
	read := authority(hook)
	read["attempt"], read["handled"] = got[0].(map[string]any)["attempt"], true
	request(t, server, "POST", "/v1/deliveries/"+got[0].(map[string]any)["id"].(string)+"/ack", read, 200)
	status := request(t, server, "GET", "/v1/messages/"+sent["message_id"].(string)+"/status?execution_id="+sender["execution_id"].(string), nil, 200)["recipients"].([]any)
	at := status[1].(map[string]any)["at"]
	if at == nil {
		t.Fatalf("the read copy has no time: %v", status)
	}
	expect("handled", at)
}

// The connector's receipts and thread give the settled copy the state of the one that stays, and the
// name of that one's recipient, which an agent's host chose, as untrusted data.
func TestConnectorMCPReceiptsFollowAHandover(t *testing.T) {
	h, file := connectorSetup(t)
	person := consoleAccount(t, h, "Person", "member")
	call := func(op string, r store.Request) map[string]any {
		t.Helper()
		out, err := h.store.Call(t.Context(), op, r)
		if err != nil {
			t.Fatal(op, err)
		}
		return out
	}
	sender := connectorSession(t, h, "handover")
	same := store.Request{Client: "claude", Host: "host", Cwd: "/repo/w", Worktree: "/repo/w", RemoteURL: "https://example.invalid/handover.git", RootCommit: "handover", ClientPID: 42, ClientPIDStartMS: 77}
	fallbackAt, hookAt := same, same
	fallbackAt.SessionID, fallbackAt.Source = "mcp-42-77", "mcp"
	hookAt.SessionID, hookAt.Source = "real", "hook"
	fallback, hook := call("sessions", fallbackAt), call("sessions", hookAt)
	sent := call("messages", store.Request{ExecutionID: sender["execution_id"].(string), Generation: sender["generation"].(int64),
		Key: "both", To: []string{"claude-host-w", "claude-host-w-2"}, Subject: "s", Body: "b"})
	call("end", store.Request{ExecutionID: fallback["execution_id"].(string), Generation: fallback["generation"].(int64), HandOver: hook["execution_id"].(string)})
	consoleDB(t, file, "INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES(?,?,'ro')", person.ID, sender["repository_id"])
	access, _, _, _ := connectorAccessToken(t, h, "Person")

	for _, tool := range []struct {
		name, recipient string
		arguments       map[string]any
	}{
		{"receipts", "recipient", map[string]any{"message_id": sent["message_id"]}},
		{"thread", "name", map[string]any{"thread_id": sent["thread_id"]}},
	} {
		out, text, result := mcpTool(t, h, access, tool.name, tool.arguments)
		if result["isError"] == true {
			t.Fatalf("%s: %s", tool.name, text)
		}
		if tool.name == "thread" {
			out = out["messages"].([]any)[0].(map[string]any)
		}
		var got []string
		for _, r := range out["recipients"].([]any) {
			recipient := r.(map[string]any)
			data := recipient["untrusted_data"].(map[string]any)
			got = append(got, fmt.Sprintf("%v: %v, duplicate of %v, %v", data[tool.recipient], recipient["state"], data["duplicate_of"], recipient["duplicate_of"]))
		}
		if want := []string{"claude-host-w: pending, duplicate of claude-host-w-2, <nil>", "claude-host-w-2: pending, duplicate of <nil>, <nil>"}; !slices.Equal(got, want) {
			t.Errorf("%s says %q, want %q", tool.name, got, want)
		}
	}
}
