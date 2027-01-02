package mcpserver

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/untrusted"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// handoffReads are the tools that only read handoffs, each with its route. They find their session
// through ReadCall, so that reading never binds one and never waits for the hub's writer (ADR 057).
var handoffReads = map[string]string{
	"list_handoffs": hubclient.ListHandoffsPath,
	"read_handoff":  hubclient.ReadHandoffPath,
}

// unknownHandoffArgument finds the first argument of a handoff tool's call that the tool doesn't have. Its
// name can be empty too. Without this check, a misspelt valid_at would read what applies now, and the
// answer would not say so. For any other tool it finds none.
func unknownHandoffArgument(tool string, arguments json.RawMessage, known map[string]any) (string, bool) {
	if handoffReads[tool] == "" && tool != "record_handoff" {
		return "", false
	}
	var given map[string]json.RawMessage
	_ = json.Unmarshal(arguments, &given) // decoded before, so it is an object
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if known[name] == nil {
			return name, true
		}
	}
	return "", false
}

// bindFirst answers a read without a live session. It is fixed text, so the answer needs neither the
// hub nor the succession setting that the ordinary advice for a lost session depends on.
const bindFirst = "Iris has no live session for this call, and reading a handoff doesn't bind one. Call whoami, then try again."

// handoffBody holds what the caller has set and nothing else. The hub refuses a field that the
// operation doesn't take.
func handoffBody(b binding.Bound, in Input) map[string]any {
	body := map[string]any{"execution_id": b.ExecutionID, "generation": b.Generation}
	for field, value := range map[string]string{
		"before": in.Before, "task": in.Task, "note_id": in.NoteID, "valid_at": in.ValidAt, "recorded_at": in.RecordedAt,
		"stream": in.Stream, "creation_generation": in.CreationGeneration, "text": in.Text, "source_commit": in.SourceCommit,
	} {
		if value != "" {
			body[field] = value
		}
	}
	if in.ExpectedHead != 0 {
		body["expected_head"] = in.ExpectedHead
	}
	return body
}

func readHandoffs(ctx context.Context, resolver *binding.Resolver, path string, in Input, session, thread string) *mcp.CallToolResult {
	b, err := resolver.ReadCall(ctx, in.Execution, session, thread)
	var out map[string]any
	if err == nil {
		err = resolver.Hub.Do(ctx, http.MethodPost, path, handoffBody(b, in), &out)
	}
	if err == nil {
		raw := noticeResult(out, untrusted.NoteNotice)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}, StructuredContent: raw}
	}
	if binding.SessionGone(err) {
		err = &hubclient.Error{Code: "lost", Message: bindFirst, Details: map[string]any{}}
	}
	return errorResult(typedError(olderHubHandoffs(err)), "")
}

// olderHubHandoffs gives the answer of a hub that doesn't know handoffs the code of one where they are
// turned off, because it means the same to the caller. Any other error stays.
func olderHubHandoffs(err error) error {
	if !hubclient.OlderHub(err) {
		return err
	}
	return &hubclient.Error{
		Code:    "notes_off",
		Message: "this hub is older and keeps no handoffs. Mail and claims work as before",
		Details: map[string]any{},
	}
}
