package hub

import (
	"encoding/json"

	"github.com/mateusz-klatt/iris/internal/budget"
	"github.com/mateusz-klatt/iris/internal/display"
)

// Leave space under the 1 MiB client limit for the decision, attention, and other details.
const conflictListBudget = 512 << 10

// touchListBudget is the most each list that does not decide a touch encodes to.
const touchListBudget = 64 << 10

// boundTouch bounds the answer to a touch, allowed or refused. The stored retry record keeps
// every row, so a retry still checks every grant.
func boundTouch(out map[string]any) {
	boundConflictList(out)
	out["message"] = boundConflictMessage(out["message"].(string))
	for _, key := range []string{"granted", "ignored", "unclaimed", "advisories"} {
		switch rows := out[key].(type) {
		case []string:
			keepListPrefix(out, key, rows)
		case []map[string]any:
			keepListPrefix(out, key, rows)
		case []any: // an answer replayed from the JSON retry record
			keepListPrefix(out, key, rows)
		}
	}
}

// keepListPrefix keeps the first rows that fit and counts the rest in <key>_omitted.
func keepListPrefix[T any](out map[string]any, key string, rows []T) {
	remaining := touchListBudget - len("[]")
	for i, row := range rows {
		if remaining -= encodedSize(row) + 1; remaining < 0 {
			out[key], out[key+"_omitted"] = rows[:i], len(rows)-i
			return
		}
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

// shortenConflictText cuts a value of a conflict, or a whole message. A message names paths and
// sessions that are already escaped onto one line, so the cut doesn't split such an escape either.
func shortenConflictText(s string) string {
	const limit, mark = 4096, "…"
	if budget.Encoded(s) > limit {
		return display.Cut(s, len(budget.Cut(s, limit-budget.Encoded(mark)))) + mark
	}
	return s
}

func encodedSize(value any) int {
	// Conflict replies and their stored replays contain only JSON values.
	data, _ := json.Marshal(value)
	return len(data)
}
