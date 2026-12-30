package hook

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Real Claude Code and Codex sessions made the same edit three times: twice in one turn and once
// after the conversation was resumed. Each call carries its own ID, so a retry key the hub has
// already seen is the same call again, not a second identical edit (#464). Codex also ran one patch
// twice through its shell tool.
func TestRepeatedEditsCarryTheirOwnCallID(t *testing.T) {
	// A single conversation can contain direct edits, shell commands and the patches they run.
	// Retry keys must stay distinct across those groups too.
	keys := map[string]string{}
	for _, tc := range []struct {
		client Client
		files  []string
	}{
		{ClientClaude, []string{"claude/PreToolUse-write-repeat-1-2.1.346.json", "claude/PreToolUse-write-repeat-2-2.1.346.json", "claude/PreToolUse-write-repeat-3-2.1.346.json"}},
		{ClientClaude, []string{"claude/PreToolUse-write-repeat-1-2.1.357.json", "claude/PreToolUse-write-repeat-2-2.1.357.json", "claude/PreToolUse-write-repeat-3-2.1.357.json"}},
		{ClientClaude, []string{"claude/PreToolUse-write-repeat-1-2.1.358.json", "claude/PreToolUse-write-repeat-2-2.1.358.json", "claude/PreToolUse-write-repeat-3-2.1.358.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-repeat-1-0.177.3.json", "codex/PreToolUse-apply_patch-repeat-2-0.177.3.json", "codex/PreToolUse-apply_patch-repeat-3-0.177.3.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-shell-1-0.177.3.json", "codex/PreToolUse-apply_patch-shell-2-0.177.3.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-repeat-1-0.180.0.json", "codex/PreToolUse-apply_patch-repeat-2-0.180.0.json", "codex/PreToolUse-apply_patch-repeat-3-0.180.0.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-shell-1-0.180.0.json", "codex/PreToolUse-apply_patch-shell-2-0.180.0.json"}},
		{ClientCodex, []string{"codex/PreToolUse-bash-patch-1-0.180.0.json", "codex/PreToolUse-bash-patch-2-0.180.0.json"}},
	} {
		var first Event
		var firstInput any
		for i, file := range tc.files {
			payload, err := os.ReadFile("testdata/" + file)
			if err != nil {
				t.Fatal(err)
			}
			ev, err := Decode(tc.client, "PreToolUse", payload)
			if err != nil {
				t.Fatal(err)
			}
			var raw map[string]any
			if err = json.Unmarshal(payload, &raw); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first, firstInput = ev, raw["tool_input"]
			}
			if ev.ConversationID != first.ConversationID || firstInput == nil || !reflect.DeepEqual(raw["tool_input"], firstInput) {
				t.Fatalf("%s is not the same edit in the same conversation", file)
			}
			if !ownCallID(ev) {
				t.Errorf("%s: the call ID %s is not recognised", file, ev.ToolCallID)
			}
			key := namespaceToolCallID(ev)
			if prev, ok := keys[key]; ok {
				t.Errorf("%s and %s share a retry key", prev, file)
			}
			keys[key] = file
		}
	}
}

// Only Codex's parent_tool_use_id means anything here. In another client's payload, or with another
// type, it must not stop the decoding and with it the claim check.
func TestAnUnexpectedParentCallDoesNotStopDecoding(t *testing.T) {
	for client, parent := range map[Client]string{ClientCodex: `{"id":1}`, ClientGrok: `7`, ClientKimi: `"exec-1"`} {
		ev, err := Decode(client, "PreToolUse", []byte(`{"session_id":"s","tool_name":"Write","tool_use_id":"t","parent_tool_use_id":`+parent+`,"tool_input":{"file_path":"a.go"}}`))
		if err != nil || len(ev.Paths) != 1 || ev.ParentCallID != "" {
			t.Errorf("%s: %+v, %v", client, ev, err)
		}
	}
}
