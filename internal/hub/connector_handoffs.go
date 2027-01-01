package hub

import (
	"context"

	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	handoffListOperation   = "handoffs/list"
	handoffReadOperation   = "handoffs/read"
	handoffRecordOperation = "handoffs/record"
)

type connectorHandoffListInput struct {
	RepositoryID string `json:"repository_id"`
	Before       string `json:"before,omitempty"`
}

type connectorHandoffReadInput struct {
	RepositoryID string `json:"repository_id"`
	Task         string `json:"task,omitempty"`
	NoteID       string `json:"note_id,omitempty"`
	ValidAt      string `json:"valid_at,omitempty"`
	RecordedAt   string `json:"recorded_at,omitempty"`
}

type connectorHandoffRecordInput struct {
	RepositoryID       string `json:"repository_id"`
	Stream             string `json:"stream"`
	Text               string `json:"text"`
	SourceCommit       string `json:"source_commit,omitempty"`
	Task               string `json:"task,omitempty"`
	CreationGeneration string `json:"creation_generation,omitempty"`
	NoteID             string `json:"note_id,omitempty"`
	ExpectedHead       int64  `json:"expected_head,omitempty"`
}

// The catalogue depends on deployment switches, and each call supplies one repository.
// Store.Notes checks the live grant and repository rights in the operation's transaction.
func (h *Hub) connectorHandoffTools(server *mcp.Server, required map[string][]string) {
	repository := boundedString("The required repository ID.", 128)
	task := boundedString("The exact handoff task key.", 64)
	noteID := boundedString("The note ID returned by list_handoffs or read_handoff.", 128)
	asOf := boundedString("A UTC RFC 3339 timestamp with up to three fractional digits.", 32)
	readMeta := connectorToolMeta(store.ConnectorScopeRead, store.ConnectorScopeHandoffsRead)

	required["list_handoffs"] = []string{"repository_id"}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_handoffs",
		Description: "List up to 16 handoff task keys, authors and times in one repository. Start here when resuming work. Use read_handoff to get a note's text, and pass next as before to continue the list.",
		InputSchema: connectorSchema(map[string]any{"repository_id": repository, "before": beforeProperty}, required["list_handoffs"]...),
		Annotations: connectorReads,
		Meta:        readMeta,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in connectorHandoffListInput) (*mcp.CallToolResult, any, error) {
		return h.connectorHandoffCall(ctx, handoffListOperation, store.NoteRequest{RepositoryID: in.RepositoryID, Before: in.Before}), nil, nil
	})

	required["read_handoff"] = []string{"repository_id"}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "read_handoff",
		Description: "Read one handoff by task or note_id. Omit the times for the current view. valid_at asks when the note applied and recorded_at asks what was known then. Before resuming, verify the commit, claims and state of the work.",
		InputSchema: connectorSchema(map[string]any{
			"repository_id": repository, "task": task, "note_id": noteID, "valid_at": asOf, "recorded_at": asOf,
		}, required["read_handoff"]...),
		Annotations: connectorReads,
		Meta:        readMeta,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in connectorHandoffReadInput) (*mcp.CallToolResult, any, error) {
		return h.connectorHandoffCall(ctx, handoffReadOperation, store.NoteRequest{
			RepositoryID: in.RepositoryID, Task: in.Task, NoteID: in.NoteID, ValidAt: in.ValidAt, RecordedAt: in.RecordedAt,
		}), nil, nil
	})

	if !h.connectorHandoffUpdates {
		return
	}
	required["record_handoff"] = []string{"repository_id", "stream", "text"}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "record_handoff",
		Description: "Leave a handoff for a task with the current commit, test results, local-only work and open steps. Create with task and creation_generation from list_handoffs, or update with note_id and expected_head from read_handoff. Always pass stream. Read again after a conflict. Everyone with repository handoff access can read the note. Keep secrets, raw output and transcripts out.",
		InputSchema: connectorSchema(map[string]any{
			"repository_id":       repository,
			"task":                task,
			"note_id":             noteID,
			"stream":              boundedString("The stream returned by list_handoffs or read_handoff.", 128),
			"creation_generation": boundedString("The creation generation returned by list_handoffs.", 128),
			"expected_head":       map[string]any{"type": "integer", "minimum": 1, "description": "The head_sequence returned by read_handoff."},
			"text":                map[string]any{"type": "string", "minLength": 1, "description": "Handoff text, at most 4,096 UTF-8 bytes."},
			"source_commit":       boundedString("An optional full 40- or 64-digit lowercase hexadecimal commit ID.", 64),
		}, required["record_handoff"]...),
		Annotations: connectorSends,
		Meta:        connectorToolMeta(store.ConnectorScopeRead, store.ConnectorScopeHandoffsRead, store.ConnectorScopeHandoffsUpdate),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in connectorHandoffRecordInput) (*mcp.CallToolResult, any, error) {
		return h.connectorHandoffCall(ctx, handoffRecordOperation, store.NoteRequest{
			RepositoryID: in.RepositoryID, Task: in.Task, NoteID: in.NoteID, Stream: in.Stream, ExpectedHead: in.ExpectedHead,
			CreationGeneration: in.CreationGeneration, Text: in.Text, SourceCommit: in.SourceCommit,
		}), nil, nil
	})
}

func (h *Hub) connectorHandoffCall(ctx context.Context, operation string, r store.NoteRequest) *mcp.CallToolResult {
	return h.runConnectorTool(ctx, operation, func(ctx context.Context) (map[string]any, error) {
		return h.store.Notes(ctx, operation, r)
	})
}
