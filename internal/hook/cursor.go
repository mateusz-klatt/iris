package hook

import (
	"encoding/json"
	"strings"
)

type cursorAdapter struct{}

func (cursorAdapter) Decode(eventName string, payload []byte) (Event, error) {
	var p struct {
		ConversationID string          `json:"conversation_id"`
		SessionID      string          `json:"session_id"`
		HookEventName  string          `json:"hook_event_name"`
		CWD            string          `json:"cwd"`
		WorkspaceRoots []string        `json:"workspace_roots"`
		ToolName       string          `json:"tool_name"`
		ToolInput      json.RawMessage `json:"tool_input"`
		ToolUseID      string          `json:"tool_use_id"`
		Command        string          `json:"command"`
		FilePath       string          `json:"file_path"`
		MCPServer      string          `json:"mcp_server_name"`
		LoopCount      int             `json:"loop_count"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return Event{}, err
	}
	spec := compact(eventName)
	if spec == "" {
		spec = compact(p.HookEventName)
	}
	ev := Event{
		Client:            ClientCursor,
		Kind:              kindFrom(spec, ""),
		SessionID:         first(p.SessionID, p.ConversationID),
		ConversationID:    p.ConversationID,
		NamespaceVerified: p.ConversationID != "" && (p.SessionID == "" || p.SessionID == p.ConversationID),
		CWD:               p.CWD,
		Workspaces:        p.WorkspaceRoots,
		ToolCallID:        p.ToolUseID,
		LoopCount:         p.LoopCount,
	}
	if ev.CWD == "" && len(p.WorkspaceRoots) > 0 {
		ev.CWD = p.WorkspaceRoots[0]
	}
	switch spec {
	case "beforeshellexecution", "aftershellexecution":
		ev.ToolName = "Shell"
		ev.ToolClass = ClassShell
		ev.Command = p.Command
	case "beforereadfile":
		ev.ToolName = "Read"
		ev.ToolClass = ClassRead
		if p.FilePath != "" {
			ev.Paths = []string{p.FilePath}
		}
	case "afterfileedit":
		ev.ToolName = "edit"
		ev.ToolClass = ClassEdit
		if p.FilePath != "" {
			ev.Paths = []string{p.FilePath}
		}
	case "beforemcpexecution", "aftermcpexecution":
		ev.ToolName = p.ToolName
		ev.ToolClass = ClassMCP
	default:
		if p.ToolName != "" {
			applyTool(&ev, p.ToolName, p.ToolInput, p.MCPServer != "")
		}
	}
	if ev.SessionID == "" {
		return Event{}, errNoSession
	}
	if strings.HasPrefix(ev.CWD, "/") && !strings.HasPrefix(ev.CWD, "//") {
		// Windows captures rebased onto a POSIX workspace can keep the Windows
		// separator immediately after the workspace path. Preserve the legacy
		// claim for that form and keep backslashes inside POSIX names literal.
		prefix := ev.CWD + `\`
		fixPath := func(path string) string {
			if suffix, ok := strings.CutPrefix(path, prefix); ok {
				return strings.TrimSuffix(ev.CWD, "/") + "/" + suffix
			}
			return path
		}
		for i, path := range ev.Paths {
			ev.Paths[i] = fixPath(path)
		}
		ev.RenameFrom = fixPath(ev.RenameFrom)
		ev.RenameTo = fixPath(ev.RenameTo)
	}
	return ev, nil
}

func (cursorAdapter) Encode(ev Event, d Decision) Output {
	return encodeCursor(ev, d)
}
