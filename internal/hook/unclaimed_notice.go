package hook

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/mateusz-klatt/iris/internal/budget"
	"github.com/mateusz-klatt/iris/internal/display"
)

const (
	// maxNoticePaths and maxNoticeNameBytes bound the whole notice, whatever an edit names.
	maxNoticePaths     = 3
	maxNoticeNameBytes = 160
)

// unclaimedNotice tells the model which paths of an allowed edit Iris could not check or claim
// (#752). It is information, never a decision. A path outside the worktree is left out: agents
// write scratch files there all the time, so only the log has those. It is empty for a client not
// measured to show an allowed hook's context to the model.
func unclaimedNotice(c Client, skipped map[string]string) string {
	if !carriesToolContext(c) {
		return ""
	}
	var raw []string
	for p, reason := range skipped {
		if reason == UnusableEditPath {
			raw = append(raw, p)
		}
	}
	if len(raw) == 0 {
		return ""
	}
	slices.Sort(raw)
	names := make([]string, 0, maxNoticePaths)
	for _, p := range raw[:min(len(raw), maxNoticePaths)] {
		names = append(names, noticeName(p))
	}
	list := strings.Join(names, ", ")
	if rest := len(raw) - len(names); rest > 0 {
		list += fmt.Sprintf(" and %d more", rest)
	}
	return "Iris allows this edit, but could not check or claim these paths of it, because it cannot tell which files they name: " + list + ". Other sessions are not warned about them."
}

// noticeName writes one path as a JSON string, which also escapes <, > and &, so a file name cannot
// pass for a second entry, a line of its own or the end of a client's reminder tag. The name is not
// redacted: it goes only to the model that wrote it, and "c:notes@2x.md" must stay recognizable.
func noticeName(path string) string {
	const mark = "…"
	name := display.Inline(path)
	if budget.Encoded(name) > maxNoticeNameBytes {
		name = budget.Cut(name, maxNoticeNameBytes-budget.Encoded(mark)) + mark
	}
	quoted, _ := json.Marshal(name) // a string is always JSON encodable
	return string(quoted)
}

// withNotice adds notice after what an allowed edit already says. A refusal or a question keeps
// only its own reason.
func withNotice(d Decision, notice string) Decision {
	if notice == "" {
		return d
	}
	switch d.Action {
	case ActionAllow:
		d.Context = strings.TrimSpace(d.Context + "\n" + notice)
	case ActionWarn:
		d.Reason = strings.TrimSpace(d.Reason + "\n" + notice)
	}
	return d
}
