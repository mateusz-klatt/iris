package hook

import (
	"bytes"
	"encoding/json"
	"strings"
)

func classifyTool(client Client, name string, mcp bool) (ToolClass, bool) {
	low := strings.ToLower(name)
	// Codex's Code Mode runs JavaScript through its built-in node_repl server, and that code can
	// write any file (measured: fs.appendFile on 0.167.0, with no apply_patch). Iris cannot read
	// what the code will write, so it is reconciled like a shell: detected, not prevented.
	// The name is matched for every client. Only Codex's built-in server is known to carry it,
	// and on any other client a tool of that name is just as able to write files.
	if low == "mcp__node_repl__js" {
		return ClassShell, false
	}
	if mcp || strings.HasPrefix(low, "mcp__") || strings.HasPrefix(low, "mcp:") {
		return ClassMCP, false
	}
	// Capture-backed aliases apply only to their own client. Elsewhere they stay unknown so doctor
	// still reports a custom tool or client drift.
	// Claude Code 2.1.339 and Codex 0.174.0 captures show these tools carrying questions
	// and answer options without writing to the workspace.
	if (client == ClientClaude && low == "askuserquestion") ||
		(client == ClientCodex && low == "request_user_input_async") {
		return ClassOther, false
	}
	if client == ClientAntigravity {
		switch low {
		// Antigravity 1.5.16's call_mcp_tool is its generic MCP dispatcher: the capture in
		// testdata/antigravity/pre_tool_use_call_mcp_tool.json carries ServerName and ToolName.
		case "call_mcp_tool":
			return ClassMCP, false
		// Antigravity 1.5.16's read_file capture has only a Path argument, decoded through the same
		// path keys as Claude Code's Read.
		case "read_file":
			return ClassRead, false
		// Captures show update_steps carrying plan state, search_web carrying a query, and
		// schedule configuring an in-process timer/cron without workspace writes.
		case "update_steps", "search_web", "schedule":
			return ClassOther, false
		}
		// Antigravity 1.6.4 exposes eager MCP tools as mcp_<server>_<tool>
		// (testdata/antigravity/pre_tool_use_mcp_iris_wait_for_attention.json).
		// mcp__* was already matched above, so rest never begins with "_".
		if rest, ok := strings.CutPrefix(low, "mcp_"); ok {
			if _, tool, ok := strings.Cut(rest, "_"); ok && tool != "" {
				return ClassMCP, false
			}
		}
	}
	if client == ClientKimi {
		switch low {
		// Kimi Code 2.7.3 captures show TodoList carrying plan state and FetchURL only a URL.
		// FetchURL's output_path belongs to tool_output, not to its input arguments.
		case "todolist", "fetchurl":
			return ClassOther, false
		}
	}
	if client == ClientGrok {
		switch low {
		case "read_file", "list_dir":
			return ClassRead, false
		case "search_tool":
			return ClassOther, false
		// Unified Grok Build 2.0.13 calls GetDynamicTools before an MCP tool's first use. Its input
		// names the server and tool, and its response is that tool's schema
		// (testdata/grok/unified-2.0/PreToolUse-GetDynamicTools.json), so it writes nothing.
		case "getdynamictools":
			return ClassOther, false
		// On Windows, unified Grok Build 2.0.13 called AwaitShell, whose input is only a wait
		// bound (testdata/grok/unified-2.0/windows/PreToolUse-AwaitShell.json) and whose result
		// reported only the time waited. It starts no command and writes nothing, so it stays off
		// the network like other waits. A command Grok ran in the background can still write after
		// its own PostToolUse; AwaitShell does not reconcile that, and the pre-commit guard remains
		// the checkpoint, as for Claude Code's Monitor.
		case "awaitshell":
			return ClassOther, false
		}
		// Grok uses server__tool for MCP dispatch, as shown by iris__send in
		// testdata/grok/PostToolUse-iris__send.json and the catalog in PostToolUse-search_tool.json.
		if server, tool, ok := strings.Cut(low, "__"); ok && server != "" && tool != "" {
			return ClassMCP, false
		}
	}
	switch low {
	case "write", "edit", "multiedit", "notebookedit", "apply_patch", "write_file", "edit_file",
		"search_replace", "hashline_edit", "delete", "delete_file", "move_file", "strreplace", "str_replace":
		return ClassEdit, false
	// Claude Code on Windows has a PowerShell tool beside Bash (measured on 2.1.319), and it
	// writes files as freely, so it is reconciled the same way: detected, not prevented.
	// Claude Code's Monitor runs a shell command in the background, as Bash does with
	// run_in_background, so it is reconciled like one. Reconciling it catches only what is
	// written before PostToolUse arrives, which for a background command is usually nothing:
	// measured on Claude Code 2.1.319, PostToolUse came 590 ms after launch with only the task
	// id, while the command ran on. A later write is not caught by it; the pre-commit guard
	// remains the checkpoint.
	case "bash", "powershell", "shell", "run_terminal_command", "run_command", "monitor":
		return ClassShell, false
	case "read", "view", "grep", "glob", "ls":
		return ClassRead, false
	case "toolsearch", "spawn_subagent", "task", "agent", "todowrite", "webfetch", "websearch", "skill":
		return ClassOther, false
	// CronCreate and CronDelete deliberately remain unknown: durable jobs write
	// .claude/scheduled_tasks.json.
	// Built-in tools that write no file. Codex names a namespaced tool by its namespace and name
	// run together: its rollouts record {"namespace":"clock","name":"sleep"}, and the hook sees
	// "clocksleep". The names are those iris hook logged as unknown on a real host
	// (hook-observed.log, Codex 0.167.0 and Claude Code 2.1.319/2.1.331). Claude Code's are backed
	// by captures in testdata/claude from 2.1.319 on Windows and 2.1.331 on Linux/WSL; Codex's are
	// not yet. A collaboration tool starts or messages a subagent, whose own tool calls pass
	// through its own hooks.
	case "clockcurr_time", "clocksleep", "webrun", "collaborationspawn_agent", "collaborationsend_message",
		"collaborationfollowup_task", "collaborationlist_agents", "collaborationwait_agent",
		"taskstop", "schedulewakeup", "pushnotification", "senduserfile":
		return ClassOther, false
	case "":
		return "", false
	default:
		return ClassOther, true
	}
}

func applyTool(ev *Event, name string, raw json.RawMessage, mcp bool) {
	ev.ToolName = name
	ev.ToolClass, ev.UnknownTool = classifyTool(ev.Client, name, mcp)
	m, str, isStr := parseRaw(raw)
	if isStr {
		if looksLikePatch(str) {
			ev.Paths, ev.RenameFrom, ev.RenameTo = parsePatch(str)
			return
		}
		if ev.ToolClass == ClassShell || ev.ToolClass == ClassOther {
			ev.Command = str
		}
		return
	}
	cmd := mapString(m, "command", "commandline", "cmd", "code")
	if looksLikePatch(cmd) && (ev.ToolClass == ClassEdit || strings.EqualFold(name, "apply_patch")) {
		ev.Paths, ev.RenameFrom, ev.RenameTo = parsePatch(cmd)
		return
	}
	if ev.ToolClass == ClassShell {
		ev.Command = cmd
		return
	}
	ev.Paths, ev.RenameFrom, ev.RenameTo = pathsFromMap(name, m)
	if ev.Client == ClientGrok && ev.ToolClass == ClassRead && strings.EqualFold(name, "list_dir") {
		ev.Paths = dedupe(append(ev.Paths, mapString(m, "target_directory")))
	}
}

func parseRaw(raw json.RawMessage) (map[string]any, string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, "", false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return nil, s, true
		}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		return m, "", false
	}
	return nil, "", false
}

func mapString(m map[string]any, keys ...string) string {
	if len(m) == 0 {
		return ""
	}
	lower := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		lower[strings.ToLower(k)] = s
	}
	for _, k := range keys {
		if s := lower[strings.ToLower(k)]; s != "" {
			return s
		}
	}
	return ""
}

func pathsFromMap(tool string, m map[string]any) (paths []string, from, to string) {
	if len(m) == 0 {
		return nil, "", ""
	}
	lower := make(map[string]string, len(m))
	for k, v := range m {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		lower[strings.ToLower(k)] = s
	}
	for _, k := range []string{"file_path", "filepath", "path", "target_file", "notebook_path"} {
		if s := lower[k]; s != "" {
			paths = append(paths, s)
		}
	}
	move := isMoveTool(tool) || lower["rename_from"] != "" || lower["rename_to"] != "" ||
		lower["source_path"] != "" || lower["destination_path"] != ""
	if move {
		for _, k := range []string{"rename_from", "source_path", "old_path", "source"} {
			if s := lower[k]; s != "" {
				from = s
				break
			}
		}
		for _, k := range []string{"rename_to", "destination_path", "new_path", "destination"} {
			if s := lower[k]; s != "" {
				to = s
				break
			}
		}
		if from != "" {
			paths = append(paths, from)
		}
		if to != "" {
			paths = append(paths, to)
		}
	}
	return dedupe(paths), from, to
}

func isMoveTool(tool string) bool {
	low := strings.ToLower(tool)
	return strings.Contains(low, "move") || strings.Contains(low, "rename")
}

func looksLikePatch(s string) bool {
	return strings.Contains(s, "*** Add File") || strings.Contains(s, "*** Update File") ||
		strings.Contains(s, "*** Delete File") || strings.Contains(s, "*** Move to") ||
		strings.Contains(s, "*** Begin Patch")
}

// parsePatch reads Codex and Copilot apply_patch text.
// Both ends of a move are returned. RenameFrom and RenameTo are set for one move.
// Codex accepts an indented file header, so one is read here too. After an update's header an
// indented line is context from the file being edited, and only an unindented one is a header.
func parsePatch(s string) (paths []string, from, to string) {
	var last string
	moves := 0
	updating := false
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if !updating {
			line = strings.TrimSpace(line)
		}
		op, rest, ok := cutPatchOp(line)
		if !ok {
			continue
		}
		switch op {
		case "move":
			if last != "" {
				moves++
				if moves == 1 {
					from, to = last, rest
				}
			}
			paths = append(paths, rest)
		default:
			paths = append(paths, rest)
			last = rest
			updating = op == "update"
		}
	}
	return dedupe(paths), from, to
}

func cutPatchOp(line string) (op, rest string, ok bool) {
	const prefix = "*** "
	if !strings.HasPrefix(line, prefix) {
		return "", "", false
	}
	body := strings.TrimSpace(line[len(prefix):])
	specs := []struct{ prefix, op string }{
		{"Add File:", "add"},
		{"Update File:", "update"},
		{"Delete File:", "delete"},
		{"Move to:", "move"},
	}
	for _, spec := range specs {
		if strings.HasPrefix(body, spec.prefix) {
			return spec.op, strings.TrimSpace(body[len(spec.prefix):]), true
		}
	}
	return "", "", false
}

func dedupe(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
