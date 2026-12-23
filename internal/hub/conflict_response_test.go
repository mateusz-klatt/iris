package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestTouchRefusalSize(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			// Escaping matters. These eight rows would consume over 1 MiB on the wire.
			long := strings.Repeat("<", 32<<10)
			rows := make([]map[string]any, 8)
			for i := range rows {
				rows[i] = map[string]any{"path": fmt.Sprint(i), "claimed_path": long, "holder": "editor"}
			}
			out := map[string]any{"action": "deny", "message": "held", "conflicts": rows, "attention": map[string]any{"unread": 2.0}}
			raw, _ := json.Marshal(out)
			if len(raw) <= 1<<20 {
				t.Fatal("fixture must exceed the client limit")
			}
			if cached {
				out = nil
				if err := json.Unmarshal(raw, &out); err != nil {
					t.Fatal(err)
				}
			}
			h, server := setup(t)
			route, operation := "/v1/claims/touch", "touch"
			if cached {
				route, operation = "/v1/claims/touch/files", "touch_files"
			}
			h.call = func(_ context.Context, op string, _ store.Request) (map[string]any, error) {
				if op != operation {
					t.Errorf("unexpected operation %q", op)
				}
				return out, nil
			}
			response := request(t, server, http.MethodPost, route, map[string]any{}, http.StatusOK)
			raw, _ = json.Marshal(response)
			var reply struct {
				Action    string           `json:"action"`
				Message   string           `json:"message"`
				Conflicts []map[string]any `json:"conflicts"`
				Omitted   int              `json:"conflicts_omitted"`
				Attention map[string]any   `json:"attention"`
			}
			if err := json.Unmarshal(raw, &reply); err != nil || len(raw) >= 1<<20 || reply.Action != "deny" || reply.Message != "held" || !reflect.DeepEqual(reply.Conflicts, rows[:2]) || reply.Omitted != len(rows)-2 || reply.Attention["unread"] != 2.0 {
				t.Fatalf("got %d bytes, action %q, %d conflicts and %d omitted: %v", len(raw), reply.Action, len(reply.Conflicts), reply.Omitted, err)
			}
		})
	}
}

func TestTouchRefusalWithOversizedDiagnostic(t *testing.T) {
	long := "a" + strings.Repeat("界", 200<<10)
	row := map[string]any{"path": long, "claimed_path": "prefix", "fence": 3}
	out := map[string]any{"action": "ask", "message": long, "conflicts": []map[string]any{row}, "ignored": []string{long}, "unclaimed": []string{"short", long}}
	boundTouch(out)
	got := out["conflicts"].([]map[string]any)
	path, message := got[0]["path"].(string), out["message"].(string)
	if out["action"] != "ask" || !strings.HasSuffix(path, "…") || !utf8.ValidString(path) || path != message || got[0]["fence"] != 3 || got[0]["claimed_path"] != "prefix" || out["conflicts_omitted"] != nil {
		t.Fatal("the abbreviated reply must keep the decision and first conflict")
	}
	if !reflect.DeepEqual(out["ignored"], []string{}) || out["ignored_omitted"] != 1 || !reflect.DeepEqual(out["unclaimed"], []string{"short"}) || out["unclaimed_omitted"] != 1 {
		t.Fatal("a diagnostic that does not fit must be counted")
	}
}

// An edit that was allowed must reach the client as allowed, however long its lists are, both
// the first time and when the answer is replayed from the stored record.
func TestAllowedTouchFitsTheClientRead(t *testing.T) {
	long := strings.Repeat("<", 8<<10)
	lists := []string{"granted", "ignored", "unclaimed", "advisories"}
	for _, replayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("replayed=%t", replayed), func(t *testing.T) {
			rows := make([]map[string]any, 12)
			names := make([]string, len(rows))
			for i := range rows {
				rows[i], names[i] = map[string]any{"path": fmt.Sprint(i), "worktree": long}, long
			}
			out := map[string]any{"action": "allow", "message": "", "conflicts": []map[string]any{}, "granted": rows, "ignored": rows, "unclaimed": names, "advisories": rows}
			raw, _ := json.Marshal(out)
			if len(raw) <= 1<<20 {
				t.Fatal("fixture must exceed the client limit")
			}
			if replayed {
				out = nil
				if err := json.Unmarshal(raw, &out); err != nil {
					t.Fatal(err)
				}
			}
			h, server := setup(t)
			h.call = func(context.Context, string, store.Request) (map[string]any, error) { return out, nil }
			reply := request(t, server, http.MethodPost, "/v1/claims/touch/files", map[string]any{}, http.StatusOK)
			raw, _ = json.Marshal(reply)
			if len(raw) > 4*touchListBudget+1024 || reply["action"] != "allow" {
				t.Fatalf("answer takes %d bytes, action %v", len(raw), reply["action"])
			}
			for _, key := range lists {
				kept := reply[key].([]any)
				if len(kept) == 0 || float64(len(kept))+reply[key+"_omitted"].(float64) != float64(len(rows)) {
					t.Errorf("%s kept %d rows and counted %v more", key, len(kept), reply[key+"_omitted"])
				}
			}
		})
	}
}

// A message names paths that are already escaped onto one line. Where its limit falls inside such an
// escape, the cut leaves out all of it.
func TestALongConflictMessageIsCutBetweenCharacters(t *testing.T) {
	for lead := range 9 {
		start := strings.Repeat("a", 4096-len("…")-lead)
		want := start + "…"
		if lead > 6 { // an escape takes seven bytes on the wire
			want = start + `\u007f` + strings.Repeat("t", lead-7) + "…"
		}
		if got := boundConflictMessage(start + `\u007f` + strings.Repeat("t", 128<<10)); got != want {
			t.Errorf("%d bytes before the limit the message ends in %q, want %q", lead, got[len(got)-16:], want[len(want)-16:])
		}
	}
}
