package hub

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/mateusz-klatt/iris/internal/untrusted"
)

func TestConnectorHandoffMCPRealStore(t *testing.T) {
	clock := newLockedClock(time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour))
	h, file := connectorSetupClock(t, clock, func(h *Hub) { h.EnableConnectorHandoffs(true) })
	if _, err := h.store.EnableNotes(t.Context(), store.NoteLimits{}); err != nil {
		t.Fatal(err)
	}
	const (
		username = "Member"
		display  = "<release reviewer>"
		task     = "issue-1053"
		body     = "<compatibility checked>\nAwaiting review."
	)
	member := consoleAccount(t, h, username, "member")
	repo := connectorSession(t, h, "connector-handoff")["repository_id"].(string)
	consoleDB(t, file, "INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES(?,?,'rw')", member.ID, repo)
	consoleDB(t, file, "UPDATE ConsoleAccount SET display_name=? WHERE id=?", display, member.ID)
	writer := connectorApproveTokens(t, h, username, connectorHandoffScopes,
		`,"allow_handoffs_read":true,"allow_handoffs_update":true`)["access_token"].(string)
	reader := connectorApproveTokens(t, h, username, connectorHandoffScopes,
		`,"allow_handoffs_read":true`)["access_token"].(string)

	call := func(token, tool string, args map[string]any) map[string]any {
		t.Helper()
		out, text, result := mcpTool(t, h, token, tool, args)
		if result["isError"] == true || out["notice"] != untrusted.NoteNotice {
			t.Fatalf("%s returned %s", tool, text)
		}
		var model map[string]any
		if err := json.Unmarshal([]byte(text), &model); err != nil || !reflect.DeepEqual(model, out) {
			t.Fatalf("%s text and structured results disagree: %s (%v)", tool, text, err)
		}
		return out
	}

	empty := call(writer, "list_handoffs", map[string]any{"repository_id": repo})
	stream, _ := empty["stream"].(string)
	generation, _ := empty["creation_generation"].(string)
	emptyItems, _ := empty["handoffs"].([]any)
	if stream == "" || generation == "" || empty["can_record"] != true || emptyItems == nil || len(emptyItems) != 0 {
		t.Fatalf("writable empty scope = %v", empty)
	}

	source := strings.Repeat("a", 40)
	created := call(writer, "record_handoff", map[string]any{
		"repository_id": repo, "task": task, "creation_generation": generation,
		"stream": stream, "text": body, "source_commit": source,
	})
	noteID, _ := created["note_id"].(string)
	nextGeneration, _ := created["creation_generation"].(string)
	recorded, _ := created["recorded_at"].(string)
	if noteID == "" || recorded == "" || created["stream"] != stream ||
		created["head_sequence"] != float64(1) || nextGeneration == "" || nextGeneration == generation {
		t.Fatalf("recorded handoff = %v", created)
	}

	page := call(reader, "list_handoffs", map[string]any{"repository_id": repo})
	items, _ := page["handoffs"].([]any)
	if len(items) != 1 || page["stream"] != stream || page["can_record"] != false || page["creation_generation"] != nil {
		t.Fatalf("read-only handoff page = %v", page)
	}
	item := items[0].(map[string]any)
	wantData := map[string]any{"task": task, "author_name": display, "connector": "Claude", "source_commit": source}
	if item["note_id"] != noteID || item["state"] != "fact" || item["bytes"] != float64(len(body)) ||
		!reflect.DeepEqual(item["untrusted_data"], wantData) || item["task"] != nil || item["text"] != nil {
		t.Fatalf("listed handoff = %v", item)
	}
	continued := call(reader, "list_handoffs", map[string]any{"repository_id": repo, "before": noteID})
	continuedItems, _ := continued["handoffs"].([]any)
	if continuedItems == nil || len(continuedItems) != 0 {
		t.Fatalf("list after the only handoff = %v", continued)
	}

	_, text, refusal := mcpTool(t, h, reader, "record_handoff", map[string]any{
		"repository_id": repo, "note_id": noteID, "expected_head": 1,
		"stream": stream, "text": "replacement",
	})
	meta, _ := refusal["_meta"].(map[string]any)
	challenge, _ := meta["mcp/www_authenticate"].([]any)
	if refusal["isError"] != true || !strings.Contains(text, `"code":"insufficient_scope"`) ||
		len(challenge) != 1 || !strings.Contains(challenge[0].(string), `scope="`+connectorHandoffScopes+`"`) {
		t.Fatalf("record with read-only grant = %s (%v)", text, meta)
	}

	read := call(reader, "read_handoff", map[string]any{
		"repository_id": repo, "note_id": noteID,
		"valid_at": recorded, "recorded_at": recorded,
	})
	version, _ := read["version"].(map[string]any)
	wantAuthor := map[string]any{"kind": "assistant", "account_id": member.ID}
	wantData["text"] = body
	if read["note_id"] != noteID || read["head_sequence"] != float64(1) || read["can_record"] != false ||
		read["valid_at"] != recorded || read["recorded_at"] != recorded || !reflect.DeepEqual(version["author"], wantAuthor) ||
		!reflect.DeepEqual(read["untrusted_data"], wantData) || read["text"] != nil || read["source_commit"] != nil {
		t.Fatalf("read handoff = %v", read)
	}

	const replacement = "Release reviewed."
	clock.Advance(time.Minute)
	updatedAt := clock.Now().Format("2006-01-02T15:04:05.000Z")
	update := map[string]any{
		"repository_id": repo, "note_id": noteID, "expected_head": read["head_sequence"],
		"stream": stream, "text": replacement,
	}
	updated := call(writer, "record_handoff", update)
	if updated["note_id"] != noteID || updated["stream"] != stream || updated["head_sequence"] != float64(2) ||
		updated["recorded_at"] != updatedAt || updated["creation_generation"] != nil {
		t.Fatalf("updated handoff = %v", updated)
	}
	_, text, refusal = mcpTool(t, h, writer, "record_handoff", update)
	var conflict struct {
		Error struct {
			Code    string
			Details map[string]any
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &conflict); err != nil || refusal["isError"] != true || conflict.Error.Code != "conflict" ||
		conflict.Error.Details["note_id"] != noteID || conflict.Error.Details["head_sequence"] != float64(2) {
		t.Fatalf("stale update = %s (%v)", text, err)
	}

	for _, query := range []struct {
		validAt, recordedAt, body string
		sequence                  float64
	}{
		{updatedAt, updatedAt, replacement, 2},
		{recorded, updatedAt, body, 1},
		{updatedAt, recorded, body, 1},
	} {
		asOf := call(reader, "read_handoff", map[string]any{
			"repository_id": repo, "note_id": noteID, "valid_at": query.validAt, "recorded_at": query.recordedAt,
		})
		version, _ := asOf["version"].(map[string]any)
		data, _ := asOf["untrusted_data"].(map[string]any)
		if asOf["valid_at"] != query.validAt || asOf["recorded_at"] != query.recordedAt ||
			asOf["head_sequence"] != float64(2) || version["sequence"] != query.sequence || data["text"] != query.body {
			t.Fatalf("handoff at valid=%s recorded=%s = %v", query.validAt, query.recordedAt, asOf)
		}
	}
}
