package hub

import (
	"encoding/json"

	"github.com/mateusz-klatt/iris/internal/budget"
)

// Leave space under the 1 MiB client limit for the decision, attention, and other details.
const conflictListBudget = 512 << 10

func boundTouchRefusal(out map[string]any) {
	switch out["action"] {
	case "deny", "ask", "warn":
	default:
		return
	}
	boundConflictList(out)
	out["message"] = boundConflictMessage(out["message"].(string))
	// Grouped touches can repeat checkout names in these diagnostics. They do not decide
	// the action. Keep them when they fit alongside the conflict list and message.
	if encodedSize(out["ignored"])+encodedSize(out["unclaimed"]) > 256<<10 {
		delete(out, "ignored")
		delete(out, "unclaimed")
	}
}

func boundConflictList(out map[string]any) {
	switch rows := out["conflicts"].(type) {
	case []map[string]any:
		keepConflictPrefix(out, rows)
	case []any: // a denied touch replayed from the JSON retry record
		keepConflictPrefix(out, rows)
	}
}

func keepConflictPrefix[T any](out map[string]any, rows []T) {
	remaining := conflictListBudget - len("[]")
	for i, row := range rows {
		remaining -= encodedSize(row) + 1
		if remaining >= 0 {
			continue
		}
		if i == 0 {
			// Even a single unusually long conflict must leave a usable description.
			first := map[string]any{}
			for key, value := range any(row).(map[string]any) {
				if s, ok := value.(string); ok {
					value = shortenConflictText(s)
				}
				first[key] = value
			}
			out["conflicts"] = []map[string]any{first}
			i = 1
		} else {
			out["conflicts"] = rows[:i]
		}
		if n := len(rows) - i; n > 0 {
			out["conflicts_omitted"] = n
		}
		return
	}
}

func boundConflictMessage(message string) string {
	if budget.Encoded(message) > 128<<10 {
		return shortenConflictText(message)
	}
	return message
}

func shortenConflictText(s string) string {
	const limit, mark = 4096, "…"
	if budget.Encoded(s) > limit {
		return budget.Cut(s, limit-budget.Encoded(mark)) + mark
	}
	return s
}

func encodedSize(value any) int {
	// Conflict replies and their stored replays contain only JSON values.
	data, _ := json.Marshal(value)
	return len(data)
}
