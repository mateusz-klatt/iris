package hook

import (
	"regexp"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// The call IDs that Claude Code and Codex CLI send for an edit, as their captures show them.
// Codex's is a UUID: exec- and version 4 for a tool call, bare version 7 for a patch that it
// takes out of a shell command.
var (
	claudeCallID = regexp.MustCompile(`^toolu_[0-9A-Za-z]{24}$`)
	codexCallID  = regexp.MustCompile(`^(exec-[0-9a-f]{8}-[0-9a-f]{4}-4|[0-9a-f]{8}-[0-9a-f]{4}-7)[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// ownCallID is whether ev's call ID belongs to this one tool call, so that no other call in the
// conversation can share it. Captures show it for Claude Code and Codex only: the same edit, made
// again in the same turn or after a resume, had a new ID each time. An ID of another shape may come
// from another client that runs these clients' hooks, or from a model provider that numbers its
// calls, so it proves nothing. Call it before namespaceToolCallID replaces the client's ID.
func ownCallID(ev Event) bool {
	if !ev.NamespaceVerified || !ev.CallIDVerified {
		return false
	}
	switch ev.Client {
	case ClientClaude:
		return claudeCallID.MatchString(ev.ToolCallID)
	case ClientCodex:
		return codexCallID.MatchString(ev.ToolCallID)
	default:
		return false
	}
}

// The refusals of an edit whose claim the hub denied outright. The model reads them, so each says
// that trying again is enough: a new call has a new ID, and its hook registers the session afresh.
const (
	claimLost = "Iris: the hub no longer recognises the claim behind this edit, for example because it just restarted or the claim expired. The edit was stopped rather than left unclaimed. Make the same edit again: a new try asks for a fresh claim. If it keeps being refused, tell the user to run `iris doctor`."
	keyReused = "Iris: the hub already has a different request under this edit's ID, so it did not claim the path. The edit was stopped rather than left unclaimed. Make the same edit again: a new try gets its own ID. If it keeps being refused, tell the user to run `iris doctor`."
)

// claimRefusal is the reason to deny an edit after the hub refused its claim, or empty when the
// failure says nothing about the claim and D3 allows the edit.
func claimRefusal(err error) string {
	switch {
	case hubclient.IsCode(err, "lost"):
		return claimLost
	case hubclient.IsCode(err, "key_reused"):
		return keyReused
	default:
		return ""
	}
}
