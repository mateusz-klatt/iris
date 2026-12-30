package hook

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

type decoded struct {
	kind       Kind
	session    string
	parent     string
	cwd        string
	tool       string
	class      ToolClass
	paths      []string
	command    string
	call       string
	parentCall string
	unknown    bool
}

func TestDecodeFixtures(t *testing.T) {
	root := "testdata"
	seen := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		// Unified Grok Build 2.0 captures keep their own directory and test
		// (TestUnifiedGrokCapturesDecode), so they never collide with Grok 1.0's names.
		if err == nil && info.IsDir() && path == filepath.FromSlash(unifiedGrokDir) {
			return filepath.SkipDir
		}
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		rel := strings.TrimPrefix(path, root+string(filepath.Separator))
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 2 {
			t.Fatalf("unexpected path %s", rel)
		}
		client, file := parts[0], parts[1]
		// TestCursorModeReadsCapturedDarwinArgs replays the process argv capture.
		if client == "cursor" && file == cursorDarwinArgvFixture {
			return nil
		}
		want, ok := fixtureWant[client+"/"+file]
		if !ok {
			t.Fatalf("no expectation for %s", rel)
		}
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := Decode(Canonical(client), argvEvent(client, file), payload)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if ev.Client != Canonical(client) || ev.Kind != want.kind || ev.SessionID != want.session || ev.ConversationID == "" || !ev.NamespaceVerified {
			t.Errorf("%s: client %s kind %s session %s namespace verified %v", rel, ev.Client, ev.Kind, ev.SessionID, ev.NamespaceVerified)
		}
		if ev.ParentSessionID != want.parent || ev.CWD != want.cwd {
			t.Errorf("%s: parent %q cwd %q", rel, ev.ParentSessionID, ev.CWD)
		}
		if ev.ToolName != want.tool || ev.ToolClass != want.class || ev.UnknownTool != want.unknown {
			t.Errorf("%s: tool %s class %s unknown %v", rel, ev.ToolName, ev.ToolClass, ev.UnknownTool)
		}
		if ev.ParentCallID != want.parentCall {
			t.Errorf("%s: parent call %q, want %q", rel, ev.ParentCallID, want.parentCall)
		}
		if ev.ToolCallID != want.call || ev.Command != want.command || !samePaths(ev.Paths, want.paths) {
			t.Errorf("%s: call %q command %q paths %q", rel, ev.ToolCallID, ev.Command, ev.Paths)
		}
		seen++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != len(fixtureWant) {
		t.Fatalf("decoded %d fixtures, table has %d", seen, len(fixtureWant))
	}
}

func TestEncodeGolden(t *testing.T) {
	pre := Event{Kind: KindPreTool}
	start := Event{Kind: KindSessionStart}
	cases := []struct {
		client  Client
		allow   string
		deny    string
		context string
		denyEx  int
	}{
		{ClientClaude, "{}\n",
			"{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"held\"}}\n",
			"{\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"ctx\"}}\n", 0},
		{ClientCodex, "{}\n",
			"{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"held\"}}\n",
			"{\"hookSpecificOutput\":{\"hookEventName\":\"SessionStart\",\"additionalContext\":\"ctx\"}}\n", 0},
		{ClientCopilot, "{}\n",
			"{\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"held\"}\n",
			"{\"additionalContext\":\"ctx\"}\n", 0},
		{ClientCursor, "{\"permission\":\"allow\"}\n",
			"{\"permission\":\"deny\",\"user_message\":\"held\",\"agent_message\":\"held\"}\n",
			"{\"additional_context\":\"ctx\"}\n", 0},
		{ClientAntigravity, "{\"decision\":\"allow\"}\n",
			"{\"decision\":\"deny\",\"reason\":\"held\"}\n",
			"{\"injectSteps\":[{\"systemMessage\":{\"systemMessage\":\"ctx\"}}]}\n", 0},
		{ClientGrok, "{}\n",
			"{\"decision\":\"deny\",\"reason\":\"held\"}\n",
			"{\"systemMessage\":\"ctx\"}\n", 2},
		{ClientKimi, "", "", "ctx\n", 2},
	}
	for _, tc := range cases {
		pre.Client = tc.client
		start.Client = tc.client
		allow := Encode(pre, Decision{Action: ActionAllow})
		deny := Encode(pre, Decision{Action: ActionDeny, Reason: "held"})
		ctx := Encode(start, Decision{Action: ActionAllow, Context: "ctx"})
		if string(allow.Stdout) != tc.allow || allow.Exit != 0 {
			t.Errorf("%s allow %q exit %d", tc.client, allow.Stdout, allow.Exit)
		}
		if string(deny.Stdout) != tc.deny || deny.Exit != tc.denyEx {
			t.Errorf("%s deny stdout %q stderr %q exit %d", tc.client, deny.Stdout, deny.Stderr, deny.Exit)
		}
		if tc.client == ClientKimi {
			if string(deny.Stderr) != "held\n" || len(deny.Stdout) != 0 {
				t.Errorf("kimi deny stdout %q stderr %q", deny.Stdout, deny.Stderr)
			}
			if deny.Exit != 2 || ctx.Exit != 0 || string(ctx.Stdout) != "ctx\n" {
				t.Errorf("kimi context %+v", ctx)
			}
			continue
		}
		if string(ctx.Stdout) != tc.context || ctx.Exit != 0 {
			t.Errorf("%s context %q exit %d", tc.client, ctx.Stdout, ctx.Exit)
		}
	}
}

func TestAskBecomesDeny(t *testing.T) {
	codex := Encode(Event{Client: ClientCodex, Kind: KindPreTool}, Decision{Action: ActionAsk, Reason: "held"})
	want := "{\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"deny\",\"permissionDecisionReason\":\"held Ask the human how to proceed.\"}}\n"
	if string(codex.Stdout) != want || codex.Exit != 0 {
		t.Fatalf("codex ask %q exit %d", codex.Stdout, codex.Exit)
	}
	kimi := Encode(Event{Client: ClientKimi, Kind: KindPreTool}, Decision{Action: ActionAsk, Reason: "held"})
	if kimi.Exit != 2 || string(kimi.Stderr) != "held Ask the human how to proceed.\n" {
		t.Fatalf("kimi ask %+v", kimi)
	}
	cursor := Encode(Event{Client: ClientCursor, Kind: KindPreTool}, Decision{Action: ActionAsk, Reason: "held"})
	if string(cursor.Stdout) != "{\"permission\":\"ask\",\"user_message\":\"held\",\"agent_message\":\"held\"}\n" || cursor.Exit != 0 {
		t.Fatalf("cursor ask %q", cursor.Stdout)
	}
}

func TestEncodeDoesNotEscapeHTML(t *testing.T) {
	out := Encode(Event{Client: ClientClaude, Kind: KindPreTool}, Decision{Action: ActionDeny, Reason: "a<b&c"})
	if !strings.Contains(string(out.Stdout), "a<b&c") {
		t.Fatalf("%s", out.Stdout)
	}
}

func sessionWithManyPeers() hubclient.SessionResponse {
	s := hubclient.SessionResponse{
		ExecutionID: "ex_1",
		Handle:      "ex_1",
		Unread:      4,
		Claims: []hubclient.Claim{{
			Path: "src/a.go", Holder: "codex-host", Origin: "auto", ExpiresAt: "14:32",
		}},
	}
	s.Agent.Name = "claude-host-iris"
	for i := 0; i < 80; i++ {
		s.Peers = append(s.Peers, hubclient.Peer{
			Name: strings.Repeat("p", 40) + string(rune('a'+i%26)), Client: "codex", State: "active", Branch: "feature/long",
		})
	}
	return s
}

func TestSessionTextLimit(t *testing.T) {
	s := sessionWithManyPeers()
	text := SessionText(s)
	if len(text) > 2048 {
		t.Fatalf("len %d", len(text))
	}
	if !strings.Contains(text, "Iris handle: ex_1") || !strings.Contains(text, "untrusted data") || !strings.Contains(text, "Iris notification") {
		t.Fatalf("%s", text)
	}
	if !strings.Contains(text, "Unread messages: 4") {
		t.Fatalf("%s", text)
	}
}

func samePaths(got, want []string) bool {
	if len(got) == 0 && len(want) == 0 {
		return true
	}
	return reflect.DeepEqual(got, want)
}

func argvEvent(client, file string) string {
	name := strings.TrimSuffix(file, ".json")
	switch client {
	case "antigravity":
		switch {
		case strings.HasPrefix(name, "pre_tool_use"):
			return "PreToolUse"
		case strings.HasPrefix(name, "post_tool_use"):
			return "PostToolUse"
		case strings.HasPrefix(name, "pre_invocation"):
			return "PreInvocation"
		case name == "post_invocation":
			return "PostInvocation"
		case strings.HasPrefix(name, "session_start"):
			return "SessionStart"
		default:
			return "Stop"
		}
	case "copilot":
		switch {
		case strings.HasPrefix(name, "postToolUseFailure"):
			return "postToolUseFailure"
		case strings.HasPrefix(name, "postToolUse"):
			return "postToolUse"
		case strings.HasPrefix(name, "preToolUse"):
			return "preToolUse"
		default:
			return name
		}
	case "kimi":
		switch {
		case strings.HasPrefix(name, "pre_tool_use"):
			return "PreToolUse"
		case strings.HasPrefix(name, "posttooluse"):
			return "PostToolUse"
		case strings.HasPrefix(name, "sessionstart"):
			return "SessionStart"
		default:
			return "UserPromptSubmit"
		}
	case "cursor":
		if event, ok := strings.CutPrefix(name, "claude-settings-"); ok {
			return strings.TrimSuffix(event, "-windows")
		}
		// claude-plugin-SessionStart.json is the --event the cross-loaded command
		// was given. The payload's own hook_event_name is Cursor's sessionStart.
		return strings.TrimSuffix(strings.TrimPrefix(name, "claude-plugin-"), "-windows")
	default:
		if i := strings.IndexByte(name, '-'); i > 0 {
			return name[:i]
		}
		return name
	}
}

const (
	claudeSession     = "b9f244d4-4326-45bf-8c3d-1d249f8f21b2"
	codexSession      = "01a1adf0-8c32-7dd1-915f-250ba6059254"
	codexJS           = "01a1b67e-ac49-7970-8edf-65c03ce13fac"
	codexRepeat       = "01a2c841-6f38-7630-854f-146ebe27e46b"
	codexPatchShell1  = "exec-fc305d62-5c52-4845-9c1d-e40a6b31c881"
	codexPatchShell2  = "exec-b3be1331-efe2-4e8d-b9cf-6b559bc081e2"
	codexPatchCommand = "apply_patch <<'PATCH'\n*** Begin Patch\n*** Add File: viashell.txt\n+hello\n*** End Patch\nPATCH"
	copilotA          = "05a1f795-918d-4cfb-aeb2-f17be274e1b8"
	copilotB          = "5371905e-5625-4681-bcbc-73b28e2669bb"
	kimiSession       = "session_114df8a5-1263-4744-bd4a-17c39274ffd6"
	// Captured from Kimi Code 2.7.3 on Linux/WSL on 2026-11-25 for built-in tool classification.
	kimiBuiltinsSession = "session_9888b63f-9575-4c70-ab7a-0ec9c032f64c"
	grokParent          = "01a1add0-deb3-7f23-969a-06a73e70b876"
	grokChild           = "01a1add0-f889-76d3-9b16-1775afd996e6"
	grokShell           = "01a1add0-8fa6-7132-9db2-85ef40676904"
	grokMain            = "01a1add1-712e-7e22-a2a9-97ad1e9005b9"
	grokDarwinCWD       = "/private/tmp/iris-grok-483.BiZL9F/work"
	agySession          = "4d437c2d-a30c-4479-bc04-0c09ca6ebdc5"
	agyWakeSession      = "ed1e2ecb-6339-4f6c-8851-9d2aad1bbb08"
	agyWakeProj         = "/tmp/agy-fixture-capture/project"
	// Captured from Antigravity 1.5.16 on Linux/WSL on 2026-11-25 for built-in tool classification.
	agyBuiltinsSession   = "0d71505d-f318-4bd4-bfc9-192d96c2df0c"
	agyManageTaskSession = "27398647-5f0f-454c-aee3-6a95c55d2f1a"
	// Captured from Antigravity 1.5.21 on Linux/WSL on 2026-12-01.
	agyScheduleSession = "f3179931-f803-4ebe-b5b6-400627d40c81"
	// Captured from Antigravity 1.6.4 on Linux/WSL on 2026-12-25: same-conversation executionNum 0
	// (continuationActive: false) and executionNum 1 (continuationActive: true) after a background
	// wait_for_attention call completed inside the Stop-continued turn (#924).
	agyMCPWakeSession = "21f3aaea-c98d-45f8-94ec-8b6eb57f8dd2"
	// Captured from Antigravity 1.6.5 on macOS on 2026-12-30 (#1055): root, direct subagent,
	// nested level-2 subagent, and a second root conversation after /clear in the same process.
	agy165Root            = "7a3d6c0c-4034-49e7-9ac5-87d83b084ed9"
	agy165Sub             = "f847d8b5-7914-477a-8be4-a8e42a69eeb8"
	agy165NestedRoot      = "ca0e04d3-bd10-4f08-a326-e12f6f3b7c05"
	agy165NestedSub       = "585cf91d-e8c5-4c57-a1b3-6697a92d2968"
	agy165Clear           = "9cabe70d-78ee-4e25-a99f-10f90c41104a"
	cursorSession         = "<SESSION_OR_TOOL_ID>"
	cursorPluginSession   = "00000000-0000-4000-8000-000000000001"
	cursorPluginRoot      = "/home/user/tmp/cursor-cap/proj"
	cursorSettingsRoot    = `D:\iris-502-scratch\baseline-settings-matcher\repo`
	cursorSettingsPath    = cursorSettingsRoot + `\iris-502-probe.txt`
	cursorSettingsSession = "f7e262f6-19b1-464f-8266-598c22dbce78"
	cursorSettingsCall    = "call-2f0ec5a2-4e81-4170-ac04-8535052d7c45-0\nfc_4820d71b-5f7d-489c-8312-ae5a6a5cbbfd_0"
	proj                  = "/workspace/project"
	// Captured from Claude Code 2.1.319 on Windows 11, where the PowerShell tool exists.
	claudeWindowsSession = "a2a33065-7989-4987-bb5f-8f6866658a25"
	projWindows          = `C:\workspace\project`
	// Captured from Claude Code 2.1.319 on Windows 11 for its built-in Monitor, TaskStop and
	// ScheduleWakeup tools.
	claudeToolsSession  = "76d28899-a30f-4b4f-9598-1fce6bc60152"
	claudeWakeupSession = "af647fc5-1139-4ada-b6da-902ec2615848"
	// Captured from Claude Code 2.1.331 on Linux/WSL for built-in tool classification.
	claudeBuiltinsSession = "8710f796-234f-4fd1-8f1f-8bc394da3b5c"
	// Captured from Claude Code 2.1.323 on Linux on 2026-11-13, from a scratch session that ran a
	// general-purpose sub-agent: the root's session id, with the sub-agent named agent_id. As with
	// Codex, agent_id is not read, so the sub-agent decodes to its root session (ADR 017).
	claudeSubagentRoot = "13fd9fe4-e10e-4a08-804b-2fbd3702dda9"
	// Captured from Codex 0.167.0 on Linux on 2026-11-10 (ADR 017's measurement B): a thread
	// the app-server daemon loaded, and the root of a session that spawned a sub-agent.
	codexDaemonRoot   = "01a1c5fb-ea8a-7842-b3cd-68cb0e300fd9"
	codexSubagentRoot = "01a1c616-e474-73a1-9c54-d71509806f1a"
	// Captured from Grok 1.0.92 on macOS.
	grokToolsSession = "01a21d18-53df-75a0-842d-ed847204cc80"
)

var fixtureWant = map[string]decoded{
	"antigravity/post_invocation.json":                           {kind: KindPostInvocation, session: agySession, cwd: proj},
	"antigravity/post_tool_use.json":                             {kind: KindPostTool, session: agySession, cwd: proj, tool: "write_file", class: ClassEdit, paths: []string{"/workspace/project/test_edit.txt"}, call: "3"},
	"antigravity/post_tool_use_wake.json":                        {kind: KindPostTool, session: agyWakeSession, cwd: agyWakeProj, tool: "run_command", class: ClassShell, command: "/tmp/agy-fixture-capture/project/iris watch --client antigravity --wake", call: "4"},
	"antigravity/pre_invocation.json":                            {kind: KindPreInvocation, session: agySession, cwd: proj},
	"antigravity/pre_tool_use.json":                              {kind: KindPreTool, session: agySession, cwd: proj, tool: "write_file", class: ClassEdit, paths: []string{"/workspace/project/test_edit.txt"}, call: "3"},
	"antigravity/pre_tool_use_command.json":                      {kind: KindPreTool, session: agySession, cwd: proj, tool: "run_command", class: ClassShell, command: "ls -l test_edit.txt", call: "5"},
	"antigravity/post_tool_use_call_mcp_tool.json":               {kind: KindPostTool, session: agyBuiltinsSession, cwd: proj, tool: "call_mcp_tool", class: ClassMCP, call: "6"},
	"antigravity/pre_tool_use_call_mcp_tool.json":                {kind: KindPreTool, session: agyBuiltinsSession, cwd: proj, tool: "call_mcp_tool", class: ClassMCP, call: "6"},
	"antigravity/post_tool_use_mcp_iris_wait_for_attention.json": {kind: KindPostTool, session: agyMCPWakeSession, cwd: agyWakeProj, tool: "mcp_iris_wait_for_attention", class: ClassMCP, call: "4"},
	"antigravity/pre_tool_use_mcp_iris_wait_for_attention.json":  {kind: KindPreTool, session: agyMCPWakeSession, cwd: agyWakeProj, tool: "mcp_iris_wait_for_attention", class: ClassMCP, call: "4"},
	"antigravity/post_tool_use_manage_task.json":                 {kind: KindPostTool, session: agyManageTaskSession, cwd: proj, tool: "manage_task", class: ClassOther, call: "3", unknown: true},
	"antigravity/pre_tool_use_manage_task.json":                  {kind: KindPreTool, session: agyManageTaskSession, cwd: proj, tool: "manage_task", class: ClassOther, call: "3", unknown: true},
	"antigravity/post_tool_use_read_file.json":                   {kind: KindPostTool, session: agyBuiltinsSession, cwd: proj, tool: "read_file", class: ClassRead, paths: []string{"/workspace/project/notes.txt"}, call: "3"},
	"antigravity/pre_tool_use_read_file.json":                    {kind: KindPreTool, session: agyBuiltinsSession, cwd: proj, tool: "read_file", class: ClassRead, paths: []string{"/workspace/project/notes.txt"}, call: "3"},
	"antigravity/post_tool_use_schedule.json":                    {kind: KindPostTool, session: agyScheduleSession, cwd: proj, tool: "schedule", class: ClassOther, call: "3"},
	"antigravity/pre_tool_use_schedule.json":                     {kind: KindPreTool, session: agyScheduleSession, cwd: proj, tool: "schedule", class: ClassOther, call: "3"},
	"antigravity/post_tool_use_search_web.json":                  {kind: KindPostTool, session: agyBuiltinsSession, cwd: proj, tool: "search_web", class: ClassOther, call: "5"},
	"antigravity/pre_tool_use_search_web.json":                   {kind: KindPreTool, session: agyBuiltinsSession, cwd: proj, tool: "search_web", class: ClassOther, call: "5"},
	"antigravity/post_tool_use_update_steps.json":                {kind: KindPostTool, session: agyBuiltinsSession, cwd: proj, tool: "update_steps", class: ClassOther, call: "4"},
	"antigravity/pre_tool_use_update_steps.json":                 {kind: KindPreTool, session: agyBuiltinsSession, cwd: proj, tool: "update_steps", class: ClassOther, call: "4"},
	"antigravity/post_tool_use_update_steps_done.json":           {kind: KindPostTool, session: agyBuiltinsSession, cwd: proj, tool: "update_steps", class: ClassOther, call: "8"},
	"antigravity/pre_tool_use_update_steps_done.json":            {kind: KindPreTool, session: agyBuiltinsSession, cwd: proj, tool: "update_steps", class: ClassOther, call: "8"},
	"antigravity/session_start.json":                             {kind: KindSessionStart, session: agySession, cwd: proj},
	"antigravity/stop.json":                                      {kind: KindStop, session: agySession, cwd: proj},
	"antigravity/stop_1.6.4.json":                                {kind: KindStop, session: agyMCPWakeSession, cwd: agyWakeProj},
	"antigravity/stop_continuation.json":                         {kind: KindStop, session: agyWakeSession, cwd: agyWakeProj},
	"antigravity/stop_continuation_1.6.4.json":                   {kind: KindStop, session: agyMCPWakeSession, cwd: agyWakeProj},
	// The same Stop of agy 1.5.8 under -p, a prompt piped in, and -i in a terminal (ADR 031).
	"antigravity/stop_interactive.json": {kind: KindStop, session: "67c3ad56-e149-4fbb-aaf9-90195aaa42e5", cwd: proj},
	"antigravity/stop_piped.json":       {kind: KindStop, session: "f3172ef0-c7f6-4f31-9901-fec18a1237d5", cwd: proj},
	"antigravity/stop_print.json":       {kind: KindStop, session: "c10f13b7-426e-4437-ae0c-1ef852cecae8", cwd: proj},
	// Antigravity 1.6.5 subagent and /clear captures (#1055).
	"antigravity/session_start_1.6.5.json":                    {kind: KindSessionStart, session: agy165Root, cwd: agyWakeProj},
	"antigravity/session_start_clear_1.6.5.json":              {kind: KindSessionStart, session: agy165Clear, cwd: agyWakeProj},
	"antigravity/session_start_subagent_1.6.5.json":           {kind: KindSessionStart, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj},
	"antigravity/session_start_nested_subagent_1.6.5.json":    {kind: KindSessionStart, session: agy165NestedSub, parent: agy165NestedRoot, cwd: agyWakeProj},
	"antigravity/pre_tool_use_invoke_subagent_1.6.5.json":     {kind: KindPreTool, session: agy165Root, cwd: agyWakeProj, tool: "invoke_subagent", class: ClassOther, call: "4", unknown: true},
	"antigravity/post_tool_use_invoke_subagent_1.6.5.json":    {kind: KindPostTool, session: agy165Root, cwd: agyWakeProj, tool: "invoke_subagent", class: ClassOther, call: "4", unknown: true},
	"antigravity/pre_invocation_subagent_1.6.5.json":          {kind: KindPreInvocation, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj},
	"antigravity/pre_tool_use_read_file_subagent_1.6.5.json":  {kind: KindPreTool, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj, tool: "read_file", class: ClassRead, paths: []string{"/tmp/agy-fixture-capture/project/hello.txt"}, call: "2"},
	"antigravity/post_tool_use_read_file_subagent_1.6.5.json": {kind: KindPostTool, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj, tool: "read_file", class: ClassRead, paths: []string{"/tmp/agy-fixture-capture/project/hello.txt"}, call: "2"},
	"antigravity/pre_tool_use_mcp_subagent_1.6.5.json":        {kind: KindPreTool, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj, tool: "mcp_capture_ping", class: ClassMCP, call: "3"},
	"antigravity/post_tool_use_mcp_subagent_1.6.5.json":       {kind: KindPostTool, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj, tool: "mcp_capture_ping", class: ClassMCP, call: "3"},
	"antigravity/stop_subagent_1.6.5.json":                    {kind: KindStop, session: agy165Sub, parent: agy165Root, cwd: agyWakeProj},

	// The same edit three times in one conversation, the third after a resume (#464).
	"claude/PreToolUse-write-repeat-1-2.1.346.json": {
		kind: KindPreTool, session: "e5a2ab09-52fb-41cd-babf-7d69af345341", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01AD27UAFNBWTsztVgpWtPt2",
	},
	"claude/PreToolUse-write-repeat-2-2.1.346.json": {
		kind: KindPreTool, session: "e5a2ab09-52fb-41cd-babf-7d69af345341", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01WjSzM2ikncipX47ozqy3Ft",
	},
	"claude/PreToolUse-write-repeat-3-2.1.346.json": {
		kind: KindPreTool, session: "e5a2ab09-52fb-41cd-babf-7d69af345341", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01XeK6WyvbyU8gNJ6Yu4DE4b",
	},
	"claude/PreToolUse-write-repeat-1-2.1.357.json": {
		kind: KindPreTool, session: "2bd9e759-4a4c-4d19-b95c-dbebb3d6b814", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01WEL1Df4cYTwpRTtBGhzRBq",
	},
	"claude/PreToolUse-write-repeat-2-2.1.357.json": {
		kind: KindPreTool, session: "2bd9e759-4a4c-4d19-b95c-dbebb3d6b814", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_0141A3gHn6U8fHBF9CUuUGWF",
	},
	"claude/PreToolUse-write-repeat-3-2.1.357.json": {
		kind: KindPreTool, session: "2bd9e759-4a4c-4d19-b95c-dbebb3d6b814", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01915c7VTS9ZhjTDx1NkcSM9",
	},
	"claude/PreToolUse-write-repeat-1-2.1.358.json": {
		kind: KindPreTool, session: "7e38a10e-c1c0-4fe0-947d-8867e5bc7274", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01PC79DWSJa5nF9YdMwU5DWA",
	},
	"claude/PreToolUse-write-repeat-2-2.1.358.json": {
		kind: KindPreTool, session: "7e38a10e-c1c0-4fe0-947d-8867e5bc7274", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01MNUD37hFBQw4y322J3zuVn",
	},
	"claude/PreToolUse-write-repeat-3-2.1.358.json": {
		kind: KindPreTool, session: "7e38a10e-c1c0-4fe0-947d-8867e5bc7274", cwd: proj,
		tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/same.txt"}, call: "toolu_01TdGbG7oXRurN7n9qR32j5N",
	},
	"codex/PreToolUse-apply_patch-repeat-1-0.177.3.json": {
		kind: KindPreTool, session: "01a26a0d-920d-7d02-b18a-a3b596a365f4", cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-e1dd04b3-fcb5-432d-a73e-699c2129a301",
	},
	"codex/PreToolUse-apply_patch-repeat-2-0.177.3.json": {
		kind: KindPreTool, session: "01a26a0d-920d-7d02-b18a-a3b596a365f4", cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-ed3df72f-4fcd-4f11-b5c1-e18c56945be9",
	},
	"codex/PreToolUse-apply_patch-shell-1-0.177.3.json": {
		kind: KindPreTool, session: "01a26a26-24b8-70d1-8e27-8b23babb81bc", cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"viashell.txt"}, call: "01a26a26-398a-7e53-87a4-63972c62b2f0", parentCall: "exec-39090e05-c149-46ee-8ee2-652fc94c8d75",
	},
	"codex/PreToolUse-apply_patch-shell-2-0.177.3.json": {
		kind: KindPreTool, session: "01a26a26-24b8-70d1-8e27-8b23babb81bc", cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"viashell.txt"}, call: "01a26a26-47a8-7ff0-b1bd-29c3d23515f1", parentCall: "exec-3d1cee53-bfbc-4319-bdf7-f585137f2ec1",
	},
	"codex/PreToolUse-apply_patch-repeat-3-0.177.3.json": {
		kind: KindPreTool, session: "01a26a0d-920d-7d02-b18a-a3b596a365f4", cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-38414fb9-071e-4158-a717-33ffb31bac70",
	},
	"codex/PreToolUse-apply_patch-repeat-1-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-eb726656-1bbc-48e1-b120-71787bc3b912",
	},
	"codex/PreToolUse-apply_patch-repeat-2-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-9af496e1-24f9-40bd-8cd6-c1789f5220f8",
	},
	"codex/PreToolUse-apply_patch-repeat-3-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"same.txt"}, call: "exec-8d863b15-519d-4024-b25b-18f5040d9448",
	},
	"codex/PreToolUse-apply_patch-shell-1-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"viashell.txt"}, call: "01a2c841-e080-74a3-8e53-f336c8a2dfbd", parentCall: codexPatchShell1,
	},
	"codex/PreToolUse-apply_patch-shell-2-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "apply_patch", class: ClassEdit, paths: []string{"viashell.txt"}, call: "01a2c841-e11c-7c11-8f57-9f08137aaade", parentCall: codexPatchShell2,
	},
	"codex/PreToolUse-bash-patch-1-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "Bash", class: ClassShell, command: codexPatchCommand, call: codexPatchShell1,
	},
	"codex/PreToolUse-bash-patch-2-0.180.0.json": {
		kind: KindPreTool, session: codexRepeat, cwd: proj,
		tool: "Bash", class: ClassShell, command: codexPatchCommand, call: codexPatchShell2,
	},
	"claude/PreToolUse-askuserquestion-2.1.339.json": {
		kind: KindPreTool, session: "00000000-0000-4000-8000-000000000608", cwd: proj,
		tool: "AskUserQuestion", class: ClassOther, call: "toolu_000000000000000000000608",
	},
	"codex/PreToolUse-request_user_input_async-0.174.0.json": {
		kind: KindPreTool, session: "00000000-0000-7000-8000-000000000608", cwd: proj,
		tool: "request_user_input_async", class: ClassOther, call: "call_00000000000000000000000000000608",
	},
	"codex/PostToolUse-request_user_input_async-0.174.0.json": {
		kind: KindPostTool, session: "00000000-0000-7000-8000-000000000608", cwd: proj,
		tool: "request_user_input_async", class: ClassOther, call: "call_00000000000000000000000000000608",
	},
	// The same command, which changes a file and then exits with 3, on Linux on 2026-12-28 (#1011).
	// Claude Code has an event of its own for it, the other two send the ordinary one.
	"claude/PostToolUseFailure-bash-2.1.358.json": {
		kind: KindPostToolFailure, session: "88fefaf7-3169-4888-b0f3-810d687dcb63", cwd: proj,
		tool: "Bash", class: ClassShell, command: "echo probe > b.txt; exit 3", call: "toolu_01PfaKbL7MuKjFifZgEjLD6Y",
	},
	"codex/PostToolUse-bash-failed-0.180.0.json": {
		kind: KindPostTool, session: "01a2bd14-0487-7992-ba5a-ad6ed796a86f", cwd: proj,
		tool: "Bash", class: ClassShell, command: "echo probe > b.txt; exit 3", call: "exec-7dcd9e73-fe87-498f-813d-4ba85f4cfcce",
	},
	"antigravity/post_tool_use_command_failed_1.6.4.json": {
		kind: KindPostTool, session: "3f94d9a0-852c-46f7-a9ff-e5cef4760b78", cwd: proj,
		tool: "run_command", class: ClassShell, command: "echo probe > b.txt; exit 3", call: "5",
	},

	"claude/PostToolUse-bash.json":                   {kind: KindPostTool, session: claudeSession, cwd: proj, tool: "Bash", class: ClassShell, command: "printf shell_ok", call: "toolu_01ECwF1dVgjgN9pZRc5Veud4"},
	"claude/PostToolUse-mcp__iris_probe__probe.json": {kind: KindPostTool, session: claudeSession, cwd: proj, tool: "mcp__iris-probe__probe", class: ClassMCP, call: "toolu_01VZQc8PJf7R4RUQzfncvpbL"},
	"claude/PostToolUse-toolsearch.json":             {kind: KindPostTool, session: claudeSession, cwd: proj, tool: "ToolSearch", class: ClassOther, call: "toolu_013NVHcqMWYvDzyw35RYC4o1"},
	"claude/PostToolUse-write.json":                  {kind: KindPostTool, session: claudeSession, cwd: proj, tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/allowed.txt"}, call: "toolu_01C7qtJco6B2Sdj5LxibnJBp"},
	"claude/PreToolUse-bash.json":                    {kind: KindPreTool, session: claudeSession, cwd: proj, tool: "Bash", class: ClassShell, command: "printf shell_ok", call: "toolu_01ECwF1dVgjgN9pZRc5Veud4"},
	"claude/PostToolUse-powershell.json":             {kind: KindPostTool, session: claudeWindowsSession, cwd: projWindows, tool: "PowerShell", class: ClassShell, command: "Set-Content -Path note.txt -Value hi", call: "toolu_019CphLqu8vVcvbw3YHBShVL"},
	"claude/PreToolUse-powershell.json":              {kind: KindPreTool, session: claudeWindowsSession, cwd: projWindows, tool: "PowerShell", class: ClassShell, command: "Set-Content -Path note.txt -Value hi", call: "toolu_019CphLqu8vVcvbw3YHBShVL"},
	"claude/PreToolUse-mcp__iris_probe__probe.json":  {kind: KindPreTool, session: claudeSession, cwd: proj, tool: "mcp__iris-probe__probe", class: ClassMCP, call: "toolu_01VZQc8PJf7R4RUQzfncvpbL"},
	"claude/PreToolUse-read.json":                    {kind: KindPreTool, session: claudeSession, cwd: proj, tool: "Read", class: ClassRead, paths: []string{"/workspace/project/fixtures/denied-target.txt"}, call: "toolu_01RPA5VWZ24nnjpDeyBs5xBZ"},
	"claude/PreToolUse-toolsearch.json":              {kind: KindPreTool, session: claudeSession, cwd: proj, tool: "ToolSearch", class: ClassOther, call: "toolu_013NVHcqMWYvDzyw35RYC4o1"},
	"claude/PreToolUse-write.json":                   {kind: KindPreTool, session: claudeSession, cwd: proj, tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/allowed.txt"}, call: "toolu_01C7qtJco6B2Sdj5LxibnJBp"},
	"claude/PostToolUse-monitor.json":                {kind: KindPostTool, session: claudeToolsSession, cwd: `C:\workspace\project`, tool: "Monitor", class: ClassShell, command: "sleep 120", call: "toolu_01F9im1LV2oGvR4nQHP6cvTD"},
	"claude/PreToolUse-monitor.json":                 {kind: KindPreTool, session: claudeToolsSession, cwd: `C:\workspace\project`, tool: "Monitor", class: ClassShell, command: "sleep 120", call: "toolu_01F9im1LV2oGvR4nQHP6cvTD"},
	"claude/PostToolUse-taskstop.json":               {kind: KindPostTool, session: claudeToolsSession, cwd: `C:\workspace\project`, tool: "TaskStop", class: ClassOther, call: "toolu_01ML52guJBoybuMwGLdoWYyV"},
	"claude/PreToolUse-taskstop.json":                {kind: KindPreTool, session: claudeToolsSession, cwd: `C:\workspace\project`, tool: "TaskStop", class: ClassOther, call: "toolu_01ML52guJBoybuMwGLdoWYyV"},
	"claude/PostToolUse-schedulewakeup.json":         {kind: KindPostTool, session: claudeWakeupSession, cwd: `C:\workspace\project`, tool: "ScheduleWakeup", class: ClassOther, call: "toolu_01Hdf8TP1aVtHQ33idivgnvE"},
	"claude/PreToolUse-schedulewakeup.json":          {kind: KindPreTool, session: claudeWakeupSession, cwd: `C:\workspace\project`, tool: "ScheduleWakeup", class: ClassOther, call: "toolu_01Hdf8TP1aVtHQ33idivgnvE"},
	"claude/PostToolUse-agent.json":                  {kind: KindPostTool, session: claudeBuiltinsSession, cwd: proj, tool: "Agent", class: ClassOther, call: "toolu_018UDC1c1XB1Qi4EGUJGRSdu"},
	"claude/PreToolUse-agent.json":                   {kind: KindPreTool, session: claudeBuiltinsSession, cwd: proj, tool: "Agent", class: ClassOther, call: "toolu_018UDC1c1XB1Qi4EGUJGRSdu"},
	"claude/PostToolUse-pushnotification.json":       {kind: KindPostTool, session: claudeBuiltinsSession, cwd: proj, tool: "PushNotification", class: ClassOther, call: "toolu_017zAtiwUEhRgBfYU32iVES4"},
	"claude/PreToolUse-pushnotification.json":        {kind: KindPreTool, session: claudeBuiltinsSession, cwd: proj, tool: "PushNotification", class: ClassOther, call: "toolu_017zAtiwUEhRgBfYU32iVES4"},
	"claude/PostToolUse-senduserfile.json":           {kind: KindPostTool, session: claudeBuiltinsSession, cwd: proj, tool: "SendUserFile", class: ClassOther, call: "toolu_01Qpo9YBqM8S65kUdwZcbzd3"},
	"claude/PreToolUse-senduserfile.json":            {kind: KindPreTool, session: claudeBuiltinsSession, cwd: proj, tool: "SendUserFile", class: ClassOther, call: "toolu_01Qpo9YBqM8S65kUdwZcbzd3"},
	"claude/PostToolUse-croncreate.json":             {kind: KindPostTool, session: claudeBuiltinsSession, cwd: proj, tool: "CronCreate", class: ClassOther, call: "toolu_01KXFuoFFQ9eTSCXBM3LYrbb", unknown: true},
	"claude/PreToolUse-croncreate.json":              {kind: KindPreTool, session: claudeBuiltinsSession, cwd: proj, tool: "CronCreate", class: ClassOther, call: "toolu_01KXFuoFFQ9eTSCXBM3LYrbb", unknown: true},
	"claude/PostToolUse-crondelete.json":             {kind: KindPostTool, session: claudeBuiltinsSession, cwd: proj, tool: "CronDelete", class: ClassOther, call: "toolu_01AJLKgLcDJb2tSXgcJuhWmf", unknown: true},
	"claude/PreToolUse-crondelete.json":              {kind: KindPreTool, session: claudeBuiltinsSession, cwd: proj, tool: "CronDelete", class: ClassOther, call: "toolu_01AJLKgLcDJb2tSXgcJuhWmf", unknown: true},
	"claude/SessionEnd.json":                         {kind: KindSessionEnd, session: claudeSession, cwd: proj},
	"claude/SessionStart.json":                       {kind: KindSessionStart, session: claudeSession, cwd: proj},
	"claude/Stop.json":                               {kind: KindStop, session: claudeSession, cwd: proj},
	"claude/SubagentStart.json":                      {kind: KindSubagentStart, session: claudeSubagentRoot, cwd: proj},
	"claude/UserPromptSubmit.json":                   {kind: KindPrompt, session: claudeSession, cwd: proj},

	"codex/PostToolUse-apply_patch.json":  {kind: KindPostTool, session: codexSession, cwd: proj, tool: "apply_patch", class: ClassEdit, paths: []string{"allowed.txt"}, call: "exec-9935dec0-9319-4b3f-a7d9-2dd761d9377b"},
	"codex/PostToolUse-bash.json":         {kind: KindPostTool, session: codexSession, cwd: proj, tool: "Bash", class: ClassShell, command: "pwd", call: "exec-64f22d9f-1034-4aed-8495-14643167a9ee"},
	"codex/PreToolUse-apply_patch.json":   {kind: KindPreTool, session: codexSession, cwd: proj, tool: "apply_patch", class: ClassEdit, paths: []string{"allowed.txt"}, call: "exec-9935dec0-9319-4b3f-a7d9-2dd761d9377b"},
	"codex/PreToolUse-bash.json":          {kind: KindPreTool, session: codexSession, cwd: proj, tool: "Bash", class: ClassShell, command: "pwd", call: "exec-64f22d9f-1034-4aed-8495-14643167a9ee"},
	"codex/PreToolUse-node_repl_js.json":  {kind: KindPreTool, session: codexJS, cwd: proj, tool: "mcp__node_repl__js", class: ClassShell, command: "const fs = await import(\"node:fs/promises\"); await fs.appendFile(\"free.txt\", \"viajs\\n\"); nodeRepl.write(\"appended\");", call: "exec-6efe95d3-edeb-434f-a54f-98108426ad80"},
	"codex/PostToolUse-node_repl_js.json": {kind: KindPostTool, session: codexJS, cwd: proj, tool: "mcp__node_repl__js", class: ClassShell, command: "const fs = await import(\"node:fs/promises\"); await fs.appendFile(\"free.txt\", \"viajs\\n\"); nodeRepl.write(\"appended\");", call: "exec-6efe95d3-edeb-434f-a54f-98108426ad80"},
	"codex/SessionEnd.json":               {kind: KindSessionEnd, session: codexSession, cwd: proj},
	"codex/SessionStart.json":             {kind: KindSessionStart, session: codexSession, cwd: proj},
	"codex/SessionStart-resume.json":      {kind: KindSessionStart, session: codexDaemonRoot, cwd: proj},
	"codex/Stop.json":                     {kind: KindStop, session: codexSession, cwd: proj},
	"codex/UserPromptSubmit.json":         {kind: KindPrompt, session: codexSession, cwd: proj},
	// A queued turn's prompt hook, from the run in docs/research/clients/codex-mcp-queue-2026-11-10.md:
	// its prompt is the queued text, unchanged.
	"codex/UserPromptSubmit-queued.json": {kind: KindPrompt, session: codexDaemonRoot, cwd: proj},
	// A sub-agent's hooks carry the root's session id and name the sub-agent as agent_id, which
	// the decoder does not read: they decode to the root session, with no parent (ADR 017).
	"codex/SubagentStart.json": {kind: KindSubagentStart, session: codexSubagentRoot, cwd: proj},
	"codex/SubagentStop.json":  {kind: KindSubagentStop, session: codexSubagentRoot, cwd: proj},

	"copilot/agentStop.json":                           {kind: KindStop, session: copilotA, cwd: proj},
	"copilot/postToolUse-apply_patch.json":             {kind: KindPostTool, session: copilotA, cwd: proj, tool: "apply_patch", class: ClassEdit, paths: []string{"allowed.txt"}},
	"copilot/postToolUse-bash.json":                    {kind: KindPostTool, session: copilotA, cwd: proj, tool: "bash", class: ClassShell, command: "pwd && git status --short && ls -la fixtures"},
	"copilot/postToolUse-iris_probe_probe.json":        {kind: KindPostTool, session: copilotA, cwd: proj, tool: "iris-probe-probe", class: ClassOther, unknown: true},
	"copilot/postToolUseFailure-iris_probe_probe.json": {kind: KindPostToolFailure, session: copilotB, cwd: proj, tool: "iris-probe-probe", class: ClassOther, unknown: true},
	"copilot/preToolUse-apply_patch.json":              {kind: KindPreTool, session: copilotA, cwd: proj, tool: "apply_patch", class: ClassEdit, paths: []string{"allowed.txt"}},
	"copilot/preToolUse-bash.json":                     {kind: KindPreTool, session: copilotA, cwd: proj, tool: "bash", class: ClassShell, command: "pwd && git status --short && ls -la fixtures"},
	"copilot/preToolUse-iris_probe_probe.json":         {kind: KindPreTool, session: copilotA, cwd: proj, tool: "iris-probe-probe", class: ClassOther, unknown: true},
	"copilot/preToolUse-view.json":                     {kind: KindPreTool, session: copilotB, cwd: proj, tool: "view", class: ClassRead, paths: []string{"/workspace/project/fixtures/denied-target.txt"}},
	"copilot/sessionEnd.json":                          {kind: KindSessionEnd, session: copilotA, cwd: proj},
	"copilot/sessionStart.json":                        {kind: KindSessionStart, session: copilotA, cwd: proj},
	"copilot/userPromptSubmitted.json":                 {kind: KindPrompt, session: copilotA, cwd: proj},

	"cursor/afterFileEdit.json":        {kind: KindPostTool, session: cursorSession, cwd: proj, tool: "edit", class: ClassEdit, paths: []string{"/workspace/project/fixtures/probe.txt"}},
	"cursor/afterMCPExecution.json":    {kind: KindPostTool, session: cursorSession, cwd: proj, tool: "iris_probe", class: ClassMCP, call: cursorSession},
	"cursor/afterShellExecution.json":  {kind: KindPostTool, session: cursorSession, cwd: proj, tool: "Shell", class: ClassShell, command: "echo shell-iris >> fixtures/probe.txt", call: cursorSession},
	"cursor/beforeMCPExecution.json":   {kind: KindPreTool, session: cursorSession, cwd: proj, tool: "iris_probe", class: ClassMCP, call: cursorSession},
	"cursor/beforeReadFile.json":       {kind: KindPreTool, session: cursorSession, cwd: proj, tool: "Read", class: ClassRead, paths: []string{"/workspace/project/fixtures/deny-target.txt"}, call: cursorSession},
	"cursor/beforeShellExecution.json": {kind: KindPreTool, session: cursorSession, cwd: proj, tool: "Shell", class: ClassShell, command: "echo shell-iris >> fixtures/probe.txt", call: cursorSession},
	"cursor/postToolUse.json":          {kind: KindPostTool, session: cursorSession, cwd: proj, tool: "Read", class: ClassRead, paths: []string{"/workspace/project/fixtures/deny-target.txt"}, call: cursorSession},
	"cursor/postToolUseFailure.json":   {kind: KindPostToolFailure, session: cursorSession, cwd: proj, tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/fixtures/deny-target.txt"}, call: cursorSession},
	"cursor/preToolUse.json":           {kind: KindPreTool, session: cursorSession, cwd: proj, tool: "Write", class: ClassEdit, paths: []string{"/workspace/project/fixtures/deny-target.txt"}, call: cursorSession},
	"cursor/preToolUse-windows.json":   {kind: KindPreTool, session: "2c8ca987-d68f-4bb5-a4f1-897026e2bf7b", cwd: `C:\Users\user\projects\iris-hook-probe`, tool: "Write", class: ClassEdit, paths: []string{`C:\Users\user\projects\iris-hook-probe\pshard.txt`}, call: "call-16e6d7d5-9b6e-408e-9594-1e8bf7ef1404-0\nfc_b4788040-a840-4dc8-b90c-bd31dab5321b_0"},
	"cursor/sessionEnd.json":           {kind: KindSessionEnd, session: cursorSession, cwd: proj},
	"cursor/sessionStart.json":         {kind: KindSessionStart, session: cursorSession, cwd: proj},
	// cursor-agent 2026.11.22-e9042b2, Iris Claude plugin hook. See claude-plugin-README.md.
	"cursor/claude-plugin-SessionEnd.json":             {kind: KindSessionEnd, session: cursorPluginSession, cwd: cursorPluginRoot},
	"cursor/claude-plugin-SessionStart.json":           {kind: KindSessionStart, session: cursorPluginSession, cwd: cursorPluginRoot},
	"cursor/claude-settings-SessionStart-windows.json": {kind: KindSessionStart, session: cursorSettingsSession, cwd: cursorSettingsRoot},
	"cursor/claude-settings-PreToolUse-windows.json":   {kind: KindPreTool, session: cursorSettingsSession, cwd: cursorSettingsRoot, tool: "Write", class: ClassEdit, paths: []string{cursorSettingsPath}, call: cursorSettingsCall},
	"cursor/claude-settings-PostToolUse-windows.json":  {kind: KindPostTool, session: cursorSettingsSession, cwd: cursorSettingsRoot, tool: "Write", class: ClassEdit, paths: []string{cursorSettingsPath}, call: cursorSettingsCall},
	"cursor/claude-settings-SessionEnd-windows.json":   {kind: KindSessionEnd, session: cursorSettingsSession, cwd: cursorSettingsRoot},
	"cursor/stop.json": {kind: KindStop, session: "c07cffe8-203b-4517-8ece-6dd9f9c8f162", cwd: proj},

	"grok/PostToolUse-iris__send.json":    {kind: KindPostTool, session: grokToolsSession, cwd: proj, tool: "iris__send", class: ClassMCP, call: "call-270eacc8-a682-4451-9795-1eab4250b5d2-3"},
	"grok/PostToolUse-list_dir.json":      {kind: KindPostTool, session: grokToolsSession, cwd: proj, tool: "list_dir", class: ClassRead, paths: []string{"/workspace/project/docs/adr"}, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-1"},
	"grok/PostToolUse-read_file.json":     {kind: KindPostTool, session: grokToolsSession, cwd: proj, tool: "read_file", class: ClassRead, paths: []string{"/workspace/project/README.md"}, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-0"},
	"grok/PostToolUse-search_tool.json":   {kind: KindPostTool, session: grokToolsSession, cwd: proj, tool: "search_tool", class: ClassOther, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-2"},
	"grok/PostToolUse-shell.json":         {kind: KindPostTool, session: grokShell, cwd: proj, tool: "run_terminal_command", class: ClassShell, command: "printf 'shell-ok\\n'", call: "call-cb61fada-d57a-4dba-a5b2-ce48672c998c-1"},
	"grok/PostToolUse.json":               {kind: KindPostTool, session: grokMain, cwd: proj, tool: "write", class: ClassEdit, paths: []string{"/workspace/project/note.txt"}, call: "call-1117010f-8145-4391-bd2d-ff25f95b0cc1-0"},
	"grok/PreToolUse-iris__send.json":     {kind: KindPreTool, session: grokToolsSession, cwd: proj, tool: "iris__send", class: ClassMCP, call: "call-270eacc8-a682-4451-9795-1eab4250b5d2-3"},
	"grok/PreToolUse-list_dir.json":       {kind: KindPreTool, session: grokToolsSession, cwd: proj, tool: "list_dir", class: ClassRead, paths: []string{"/workspace/project/docs/adr"}, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-1"},
	"grok/PreToolUse-read_file.json":      {kind: KindPreTool, session: grokToolsSession, cwd: proj, tool: "read_file", class: ClassRead, paths: []string{"/workspace/project/README.md"}, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-0"},
	"grok/PreToolUse-search_tool.json":    {kind: KindPreTool, session: grokToolsSession, cwd: proj, tool: "search_tool", class: ClassOther, call: "call-e7aebd4c-045a-42e7-aa20-cec6afea3f49-2"},
	"grok/PreToolUse-shell.json":          {kind: KindPreTool, session: grokShell, cwd: proj, tool: "run_terminal_command", class: ClassShell, command: "printf 'shell-ok\\n'", call: "call-cb61fada-d57a-4dba-a5b2-ce48672c998c-1"},
	"grok/PreToolUse-spawn_subagent.json": {kind: KindPreTool, session: grokParent, cwd: proj, tool: "spawn_subagent", class: ClassOther, call: "call-6bd1f14a-2df0-49c1-a6e9-8700e29d3b86-0"},
	"grok/PreToolUse.json":                {kind: KindPreTool, session: grokMain, cwd: proj, tool: "write", class: ClassEdit, paths: []string{"/workspace/project/note.txt"}, call: "call-1117010f-8145-4391-bd2d-ff25f95b0cc1-0"},
	"grok/SessionEnd-subagent.json":       {kind: KindSessionEnd, session: grokChild, cwd: proj},
	"grok/SessionEnd.json":                {kind: KindSessionEnd, session: grokMain, cwd: proj},
	"grok/SessionStart.json":              {kind: KindSessionStart, session: grokMain, cwd: proj},
	"grok/Stop-interactive.json":          {kind: KindStop, session: "01a22ccf-3af8-7520-bd02-2da756b02049", cwd: grokDarwinCWD},
	"grok/Stop-print.json":                {kind: KindStop, session: "01a22cd0-63d7-7761-ac25-722315db4696", cwd: grokDarwinCWD},
	"grok/Stop-shutdown.json":             {kind: KindStop, session: grokMain, cwd: proj},
	"grok/Stop.json":                      {kind: KindStop, session: grokMain, cwd: proj},
	"grok/SubagentStart.json":             {kind: KindSubagentStart, session: grokChild, parent: grokParent, cwd: proj},
	"grok/SubagentStop.json":              {kind: KindSubagentStop, session: grokChild, cwd: proj},
	"grok/UserPromptSubmit.json":          {kind: KindPrompt, session: grokMain, cwd: proj},

	"kimi/posttooluse.json":                    {kind: KindPostTool, session: kimiSession, cwd: "/workspace/project/hooklab", tool: "Bash", class: ClassShell, command: "pwd", call: "Bash_1_8163a792"},
	"kimi/pre_tool_use_bash.json":              {kind: KindPreTool, session: kimiSession, cwd: "/workspace/project/hooklab", tool: "Bash", class: ClassShell, command: "pwd", call: "Bash_1_8163a792"},
	"kimi/pre_tool_use_write_denied.json":      {kind: KindPreTool, session: kimiSession, cwd: "/workspace/project/hooklab", tool: "Write", class: ClassEdit, paths: []string{"deny-me.txt"}, call: "Write_0_a89dd82f"},
	"kimi/posttooluse_fetchurl.json":           {kind: KindPostTool, session: kimiBuiltinsSession, cwd: proj, tool: "FetchURL", class: ClassOther, call: "tool_aXnV1KxCMZhR0gVqo3z3rtg4"},
	"kimi/pre_tool_use_fetchurl.json":          {kind: KindPreTool, session: kimiBuiltinsSession, cwd: proj, tool: "FetchURL", class: ClassOther, call: "tool_aXnV1KxCMZhR0gVqo3z3rtg4"},
	"kimi/posttooluse_todolist_done.json":      {kind: KindPostTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_YER7tQWcoBmhaknxb77gNrAv"},
	"kimi/pre_tool_use_todolist_done.json":     {kind: KindPreTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_YER7tQWcoBmhaknxb77gNrAv"},
	"kimi/posttooluse_todolist_fetching.json":  {kind: KindPostTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_Jn5nDbHN1vpG7Gkl8akKzc2b"},
	"kimi/pre_tool_use_todolist_fetching.json": {kind: KindPreTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_Jn5nDbHN1vpG7Gkl8akKzc2b"},
	"kimi/posttooluse_todolist_reading.json":   {kind: KindPostTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_7vs87HcwvbpLn55TA1v7kqBo"},
	"kimi/pre_tool_use_todolist_reading.json":  {kind: KindPreTool, session: kimiBuiltinsSession, cwd: proj, tool: "TodoList", class: ClassOther, call: "tool_7vs87HcwvbpLn55TA1v7kqBo"},
	"kimi/sessionstart.json":                   {kind: KindSessionStart, session: kimiSession, cwd: "/workspace/project/hooklab"},
	"kimi/userpromptsubmit.json":               {kind: KindPrompt, session: kimiSession, cwd: "/workspace/project/hooklab"},
	// Captured by kimi-home-iris (Kimi 2.6.1, scratch TUI) right after /clear: a new session id,
	// and source "startup", not "clear".
	"kimi/sessionstart_clear.json": {kind: KindSessionStart, session: "session_ed6d97b7-bcca-4709-9357-ce4864358892", cwd: "/workspace/project/hooklab"},
	// Captured by kimi-home-iris (Kimi 2.6.1, scratch TUI) in the live check that a prompt hook's
	// output reaches the model (ADR 030); session id and cwd anonymized. It carries session_title.
	"kimi/userpromptsubmit_hookcheck.json": {kind: KindPrompt, session: "session_redacted", cwd: "/workspace/project"},
	// The same prompt of Kimi 2.6.1 under -p and in the TUI (ADR 031).
	"kimi/userpromptsubmit_print.json": {kind: KindPrompt, session: "session_4bcb53c5-f66d-4cbf-b741-70f8ad2ac257", cwd: "/workspace/project"},
	"kimi/userpromptsubmit_tui.json":   {kind: KindPrompt, session: "session_bc35525f-b1c1-4178-b638-d5ccccb63fee", cwd: "/workspace/project"},
}
