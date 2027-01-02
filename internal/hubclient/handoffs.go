package hubclient

import "context"

// The routes that local agents use for handoffs, and the lookup of the session that a read acts for
// (ADR 057). An older hub has none of them.
const (
	BindExistingPath  = "/v1/bind/existing"
	ListHandoffsPath  = "/v1/handoffs/list"
	ReadHandoffPath   = "/v1/handoffs/read"
	RecordHandoffPath = "/v1/handoffs/record"
)

// ExistingRequest names a session by the selectors of bind: its handle, its ID or its client process.
// It has none of bind's fields for succession and wakes, because this lookup changes nothing.
type ExistingRequest struct {
	Client           string `json:"client"`
	Host             string `json:"host"`
	Execution        string `json:"execution,omitempty"`
	SessionID        string `json:"session_id,omitempty"`
	ClientPID        int64  `json:"client_pid,omitempty"`
	ClientPIDStartMS int64  `json:"client_pid_start_ms,omitempty"`
}

// Existing is a live session that the hub already knew. SessionID is the client's own ID of it.
type Existing struct {
	ExecutionID  string `json:"execution_id"`
	Generation   int    `json:"generation"`
	RepositoryID string `json:"repository_id"`
	SessionID    string `json:"session_id"`
}

// BindExisting asks for a session without registering, renewing or recovering one.
func (c *Client) BindExisting(ctx context.Context, req ExistingRequest) (Existing, error) {
	var found Existing
	err := c.post(ctx, BindExistingPath, req, &found)
	return found, err
}
