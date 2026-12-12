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
	for _, tc := range []struct {
		client Client
		files  []string
	}{
		{ClientClaude, []string{"claude/PreToolUse-write-repeat-1-2.1.346.json", "claude/PreToolUse-write-repeat-2-2.1.346.json", "claude/PreToolUse-write-repeat-3-2.1.346.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-repeat-1-0.177.3.json", "codex/PreToolUse-apply_patch-repeat-2-0.177.3.json", "codex/PreToolUse-apply_patch-repeat-3-0.177.3.json"}},
		{ClientCodex, []string{"codex/PreToolUse-apply_patch-shell-1-0.177.3.json", "codex/PreToolUse-apply_patch-shell-2-0.177.3.json"}},
	} {
		var first Event
		var firstInput any
		keys := map[string]bool{}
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
			keys[namespaceToolCallID(ev)] = true
		}
		if len(keys) != len(tc.files) {
			t.Errorf("%s: %d identical edits gave %d retry keys", tc.files[0], len(tc.files), len(keys))
		}
	}
}
