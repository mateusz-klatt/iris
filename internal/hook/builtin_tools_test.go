package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// The built-in tools covered by this test were once logged as unknown on a real host and are
// known now. Codex's names were logged on home-wsl on 2026-11-08 and are exactly as logged. Codex
// joins a tool's namespace and name: its rollouts record
// {"namespace":"collaboration","name":"spawn_agent"}, which the hook sees as
// "collaborationspawn_agent". Claude Code's names are backed by captures in testdata/claude from
// 2.1.319 on Windows and 2.1.331 on Linux/WSL, which the golden test decodes. Antigravity 1.5.16
// and Kimi Code 2.7.3 names are backed by Linux/WSL captures from 2026-11-25. Grok's captures are
// from 1.0.92 on macOS. The Codex clock, collaboration and web names here have no captures.
func TestBuiltinToolsAreKnown(t *testing.T) {
	for client, tools := range map[Client]map[string]ToolClass{
		ClientCodex: {
			"clockcurr_time":             ClassOther,
			"clocksleep":                 ClassOther,
			"webrun":                     ClassOther,
			"collaborationspawn_agent":   ClassOther,
			"collaborationsend_message":  ClassOther,
			"collaborationfollowup_task": ClassOther,
			"collaborationlist_agents":   ClassOther,
			"collaborationwait_agent":    ClassOther,
		},
		ClientClaude: {
			"Agent":            ClassOther,
			"PushNotification": ClassOther,
			"SendUserFile":     ClassOther,
			"TaskStop":         ClassOther,
			"ScheduleWakeup":   ClassOther,
			"Monitor":          ClassShell,
		},
		ClientAntigravity: {
			"read_file":                   ClassRead,
			"update_steps":                ClassOther,
			"search_web":                  ClassOther,
			"schedule":                    ClassOther,
			"call_mcp_tool":               ClassMCP,
			"mcp_iris_wait_for_attention": ClassMCP,
		},
		ClientKimi: {
			"TodoList": ClassOther,
			"FetchURL": ClassOther,
		},
		ClientGrok: {
			"read_file":          ClassRead,
			"list_dir":           ClassRead,
			"search_tool":        ClassOther,
			"iris__send":         ClassMCP,
			"iris__claim":        ClassMCP,
			"mcp__node_repl__js": ClassShell,
		},
	} {
		for name, want := range tools {
			t.Run(string(client)+"/"+name, func(t *testing.T) {
				class, unknown := classifyTool(client, name, false)
				if class != want || unknown {
					t.Errorf("%s: %s, unknown %v; want %s and known", name, class, unknown, want)
				}
			})
		}
	}
}

// The captured non-writing built-ins allow the event, touch no hub and add nothing to the
// observation log doctor reads. The golden expectations also require no extracted paths, including
// SendUserFile's files array.
func TestClaudeAndCodexBuiltinsAllowWithoutObservation(t *testing.T) {
	for _, fixture := range []string{
		"claude/PreToolUse-agent.json",
		"claude/PostToolUse-agent.json",
		"claude/PreToolUse-pushnotification.json",
		"claude/PostToolUse-pushnotification.json",
		"claude/PreToolUse-senduserfile.json",
		"claude/PostToolUse-senduserfile.json",
		"claude/PreToolUse-askuserquestion-2.1.339.json",
		"codex/PreToolUse-request_user_input_async-0.174.0.json",
		"codex/PostToolUse-request_user_input_async-0.174.0.json",
	} {
		t.Run(fixture, func(t *testing.T) {
			client, file, _ := strings.Cut(fixture, "/")
			event := argvEvent(client, file)
			payload, err := os.ReadFile(filepath.Join("testdata", fixture))
			if err != nil {
				t.Fatal(err)
			}
			env := failureEnv(t)
			calls := 0
			out := Runner{
				ClientName: client,
				EventName:  event,
				Stdin:      bytes.NewReader(payload),
				Getenv:     env,
				Find:       func(dir string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: dir}, nil },
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{Name: client}, nil },
				Hub:        &countingHub{fn: func() { calls++ }},
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}.Run()
			assertToolEventAllow(t, Canonical(client), event, out)
			if len(out.Stderr) != 0 || calls != 0 {
				t.Fatalf("stderr %q, hub calls %d", out.Stderr, calls)
			}
			observations, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
			if err != nil || len(observations) != 0 {
				t.Fatalf("observations %v: %v", observations, err)
			}
		})
	}
}

func TestQuestionToolNamesStayUnknownForOtherClients(t *testing.T) {
	for owner, tool := range map[Client]string{
		ClientClaude: "AskUserQuestion",
		ClientCodex:  "request_user_input_async",
	} {
		for _, client := range Clients {
			if client == owner {
				continue
			}
			class, unknown := classifyTool(client, tool, false)
			if class != ClassOther || !unknown {
				t.Errorf("%s/%s: class %q, unknown %v; want other and unknown", client, tool, class, unknown)
			}
		}
	}
}

func assertToolEventAllow(t *testing.T, client Client, eventName string, out Output) {
	t.Helper()
	want := Encode(Event{Client: client, Kind: kindFrom(eventName, "")}, Decision{Action: ActionAllow})
	if out.Exit != want.Exit || !bytes.Equal(out.Stdout, want.Stdout) {
		t.Fatalf("got stdout %q stderr %q exit %d; want stdout %q exit %d", out.Stdout, out.Stderr, out.Exit, want.Stdout, want.Exit)
	}
}

// The captured non-writing Antigravity and Kimi built-ins, including generic MCP dispatch, return
// the exact allow output without a hub call or an observation. Golden expectations cover paths.
func TestAntigravityAndKimiBuiltinsAllowWithoutObservation(t *testing.T) {
	for _, tc := range []struct {
		client    Client
		pre, post string
	}{
		{ClientAntigravity, "pre_tool_use_read_file", "post_tool_use_read_file"},
		{ClientAntigravity, "pre_tool_use_update_steps", "post_tool_use_update_steps"},
		{ClientAntigravity, "pre_tool_use_update_steps_done", "post_tool_use_update_steps_done"},
		{ClientAntigravity, "pre_tool_use_search_web", "post_tool_use_search_web"},
		{ClientAntigravity, "pre_tool_use_schedule", "post_tool_use_schedule"},
		{ClientAntigravity, "pre_tool_use_call_mcp_tool", "post_tool_use_call_mcp_tool"},
		{ClientAntigravity, "pre_tool_use_mcp_iris_wait_for_attention", "post_tool_use_mcp_iris_wait_for_attention"},
		{ClientKimi, "pre_tool_use_todolist_reading", "posttooluse_todolist_reading"},
		{ClientKimi, "pre_tool_use_todolist_fetching", "posttooluse_todolist_fetching"},
		{ClientKimi, "pre_tool_use_todolist_done", "posttooluse_todolist_done"},
		{ClientKimi, "pre_tool_use_fetchurl", "posttooluse_fetchurl"},
	} {
		for _, name := range []string{tc.pre, tc.post} {
			t.Run(string(tc.client)+"/"+name, func(t *testing.T) {
				client := string(tc.client)
				payload, err := os.ReadFile("testdata/" + client + "/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				env := failureEnv(t)
				calls := 0
				out := Runner{
					ClientName: client,
					EventName:  argvEvent(client, name+".json"),
					Stdin:      bytes.NewReader(payload),
					Getenv:     env,
					Hub:        &countingHub{fn: func() { calls++ }},
					after:      never,
					logAfter:   never,
					lockClock:  stands,
				}.Run()
				assertToolEventAllow(t, tc.client, argvEvent(client, name+".json"), out)
				if len(out.Stderr) != 0 || calls != 0 {
					t.Fatalf("stderr %q, hub calls %d", out.Stderr, calls)
				}
				observations, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
				if err != nil || len(observations) != 0 {
					t.Fatalf("observations %v: %v", observations, err)
				}
			})
		}
	}
}

func TestGrokToolsAllowWithoutObservation(t *testing.T) {
	for _, tool := range []string{"read_file", "list_dir", "search_tool", "iris__send"} {
		for _, event := range []string{"PreToolUse", "PostToolUse"} {
			name := event + "-" + tool
			t.Run(name, func(t *testing.T) {
				payload, err := os.ReadFile("testdata/grok/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				assertGrokToolAllows(t, event, payload)
			})
		}
	}
}

// AwaitShell only waits for a command Grok ran in the background, so both of its events allow
// without a hub call or an observation, like other waits.
func TestGrokAwaitShellStaysOffTheNetwork(t *testing.T) {
	for _, event := range []string{"PreToolUse", "PostToolUse"} {
		t.Run(event, func(t *testing.T) {
			payload, err := os.ReadFile("testdata/grok/unified-2.0/windows/" + event + "-AwaitShell.json")
			if err != nil {
				t.Fatal(err)
			}
			assertGrokToolAllows(t, event, payload)
		})
	}
}

// shellCountingHub also answers the shell reconcile calls, so a tool classified as a shell call
// reaches the hub and is counted instead of returning before any call.
type shellCountingHub struct{ countingHub }

func (c shellCountingHub) Reconcile(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
	c.fn()
	return hubclient.CheckResponse{}, context.Canceled
}

func (c shellCountingHub) ReconcileSession(context.Context, hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	c.fn()
	return hubclient.ShellResponse{}, context.Canceled
}

func assertGrokToolAllows(t *testing.T, event string, payload []byte) {
	t.Helper()
	env := failureEnv(t)
	calls, statuses, stderr := grokToolCalls(t, env, event, payload)
	if calls != 0 || statuses != 0 || len(stderr) != 0 {
		t.Fatalf("hub calls %d, git status runs %d, stderr %q", calls, statuses, stderr)
	}
	observations, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
	if err != nil || len(observations) != 0 {
		t.Fatalf("observations %v: %v", observations, err)
	}
}

// grokToolCalls runs one Grok hook event, requires it to allow, and counts the hub calls and git
// status runs it made, and returns what it wrote to stderr. The shell budget has no wall deadline,
// so a reconcile that runs finishes and writes its counts before Run returns.
func grokToolCalls(t *testing.T, env func(string) string, event string, payload []byte) (calls, statuses int, stderr []byte) {
	t.Helper()
	out := Runner{
		ClientName: "grok",
		EventName:  event,
		Stdin:      bytes.NewReader(payload),
		Getenv:     env,
		Hub:        shellCountingHub{countingHub{fn: func() { calls++ }}},
		Ancestor:   grokAncestor(123, 456, "grok"),
		Find: func(dir string) (gitinfo.Repo, error) {
			return gitinfo.Repo{Worktree: dir}, nil
		},
		Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
			statuses++
			return map[string]string{}, nil
		},
		ShellDeadline: time.Hour,
		shellTimeout:  noShellWallTimeout,
		after:         never,
		logAfter:      never,
		lockClock:     stands,
	}.Run()
	if string(out.Stdout) != "{}\n" || out.Exit != 0 {
		t.Fatalf("stdout %q, stderr %q, exit %d", out.Stdout, out.Stderr, out.Exit)
	}
	return calls, statuses, out.Stderr
}

// The double above is what makes the AwaitShell test meaningful: Grok's captured shell call does
// reach the hub and git through it, so a regression of AwaitShell to a shell call would be seen.
func TestGrokShellCallReachesTheCountingDoubles(t *testing.T) {
	payload, err := os.ReadFile("testdata/grok/unified-2.0/windows/PreToolUse-run_terminal_command.json")
	if err != nil {
		t.Fatal(err)
	}
	if calls, statuses, _ := grokToolCalls(t, failureEnv(t), "PreToolUse", payload); calls == 0 || statuses == 0 {
		t.Fatalf("hub calls %d, git status runs %d; the shell call reached neither", calls, statuses)
	}
}

func TestGrokDispatchedToolMatchesOrdinaryMCP(t *testing.T) {
	for _, event := range []string{"PreToolUse", "PostToolUse"} {
		t.Run(event, func(t *testing.T) {
			dispatched, err := os.ReadFile("testdata/grok/" + event + "-iris__send.json")
			if err != nil {
				t.Fatal(err)
			}
			ordinary := bytes.ReplaceAll(dispatched, []byte(`"iris__send"`), []byte(`"mcp__iris__send"`))
			for _, tc := range []struct {
				name    string
				payload []byte
			}{
				{"iris__send", dispatched},
				{"mcp__iris__send", ordinary},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ev, err := Decode(ClientGrok, event, tc.payload)
					if err != nil {
						t.Fatal(err)
					}
					if ev.ToolName != tc.name || ev.ToolClass != ClassMCP || ev.UnknownTool {
						t.Fatalf("name %q class %q unknown %v", ev.ToolName, ev.ToolClass, ev.UnknownTool)
					}
					assertGrokToolAllows(t, event, tc.payload)
				})
			}
		})
	}
}

func TestGrokIncompleteDispatchNamesStayUnknown(t *testing.T) {
	for _, name := range []string{"__send", "iris__"} {
		if class, unknown := classifyTool(ClientGrok, name, false); class != ClassOther || !unknown {
			t.Errorf("%s: class %q, unknown %v; want other and unknown", name, class, unknown)
		}
	}
}

func TestAntigravityIncompleteMCPNamesStayUnknown(t *testing.T) {
	for _, name := range []string{"mcp_", "mcp_iris", "mcp_iris_"} {
		if class, unknown := classifyTool(ClientAntigravity, name, false); class != ClassOther || !unknown {
			t.Errorf("%s: class %q, unknown %v; want other and unknown", name, class, unknown)
		}
	}
}

func TestTargetDirectoryIsScopedToGrokListDir(t *testing.T) {
	for _, tc := range []struct {
		client Client
		tool   string
	}{
		{ClientClaude, "list_dir"},
		{ClientGrok, "read_file"},
	} {
		t.Run(string(tc.client)+"/"+tc.tool, func(t *testing.T) {
			ev := Event{Client: tc.client}
			applyTool(&ev, tc.tool, json.RawMessage(`{"target_directory":"/workspace/project/docs/adr"}`), false)
			if len(ev.Paths) != 0 {
				t.Fatalf("paths %q; want none", ev.Paths)
			}
		})
	}
}

// Passive list and write-capable send_input alike stay unknown and off shell reconciliation and
// the network. The real capture is changed in memory only for send_input.
func TestAntigravityManageTaskStaysUnknownAndAllows(t *testing.T) {
	for _, name := range []string{"pre_tool_use_manage_task", "post_tool_use_manage_task"} {
		for _, action := range []string{"list", "send_input"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				payload, err := os.ReadFile("testdata/antigravity/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				if action == "send_input" {
					changed := bytes.Replace(payload, []byte(`"Action":"list"`), []byte(`"Action":"send_input"`), 1)
					if bytes.Equal(changed, payload) {
						t.Fatal("manage_task action was not replaced")
					}
					payload = changed
				}
				eventName := argvEvent("antigravity", name+".json")
				ev, err := Decode(ClientAntigravity, eventName, payload)
				if err != nil {
					t.Fatal(err)
				}
				if ev.ToolClass != ClassOther || !ev.UnknownTool || shellEvent(ev) {
					t.Fatalf("class %q, unknown %v, shell event %v", ev.ToolClass, ev.UnknownTool, shellEvent(ev))
				}
				env := failureEnv(t)
				calls := 0
				out := Runner{
					ClientName: "antigravity",
					EventName:  eventName,
					Stdin:      bytes.NewReader(payload),
					Getenv:     env,
					Hub:        &countingHub{fn: func() { calls++ }},
					after:      never,
					logAfter:   never,
					lockClock:  stands,
				}.Run()
				assertToolEventAllow(t, ClientAntigravity, eventName, out)
				if string(out.Stderr) != "iris: unknown tool manage_task\n" || calls != 0 {
					t.Fatalf("stderr %q, hub calls %d", out.Stderr, calls)
				}
				got := observedOnly(t, env("IRIS_TOKEN_FILE"))
				if !got.Observed() || got.Degraded() || got.Error != "unknown tool manage_task" || got.Client != "antigravity" {
					t.Fatalf("%+v", got)
				}
			})
		}
	}
}

func TestAntigravityCallMCPToolMatchesOrdinaryMCP(t *testing.T) {
	for _, tc := range []struct {
		name, server, tool string
	}{
		{"whoami", "iris", "whoami"},
		{"filesystem_write_file", "filesystem", "write_file"},
	} {
		for _, name := range []string{"pre_tool_use_call_mcp_tool", "post_tool_use_call_mcp_tool"} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				payload, err := os.ReadFile("testdata/antigravity/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(payload, []byte(`"ServerName":"iris"`)) ||
					!bytes.Contains(payload, []byte(`"ToolName":"whoami"`)) {
					t.Fatal("capture does not contain the original MCP server and tool")
				}
				dispatched := bytes.Replace(payload, []byte(`"ServerName":"iris"`), []byte(`"ServerName":"`+tc.server+`"`), 1)
				dispatched = bytes.Replace(dispatched, []byte(`"ToolName":"whoami"`), []byte(`"ToolName":"`+tc.tool+`"`), 1)
				ordinaryName := `"name":"mcp__` + tc.server + `__` + tc.tool + `"`
				ordinary := bytes.Replace(dispatched, []byte(`"name":"call_mcp_tool"`), []byte(ordinaryName), 1)
				if bytes.Equal(ordinary, dispatched) {
					t.Fatal("MCP tool name was not replaced")
				}
				eventName := argvEvent("antigravity", name+".json")
				gotEvent, err := Decode(ClientAntigravity, eventName, dispatched)
				if err != nil {
					t.Fatal(err)
				}
				wantEvent, err := Decode(ClientAntigravity, eventName, ordinary)
				if err != nil {
					t.Fatal(err)
				}
				if gotEvent.ToolClass != ClassMCP || gotEvent.UnknownTool ||
					gotEvent.ToolClass != wantEvent.ToolClass || gotEvent.UnknownTool != wantEvent.UnknownTool {
					t.Fatalf("dispatcher class %q unknown %v; ordinary MCP class %q unknown %v",
						gotEvent.ToolClass, gotEvent.UnknownTool, wantEvent.ToolClass, wantEvent.UnknownTool)
				}
				run := func(input []byte) (Output, int) {
					calls := 0
					env := failureEnv(t)
					out := Runner{
						ClientName: "antigravity",
						EventName:  eventName,
						Stdin:      bytes.NewReader(input),
						Getenv:     env,
						Hub:        &countingHub{fn: func() { calls++ }},
						after:      never,
						logAfter:   never,
						lockClock:  stands,
					}.Run()
					observations, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
					if err != nil || len(observations) != 0 {
						t.Fatalf("observations %v: %v", observations, err)
					}
					return out, calls
				}
				got, gotCalls := run(dispatched)
				want, wantCalls := run(ordinary)
				if got.Exit != want.Exit || !bytes.Equal(got.Stdout, want.Stdout) ||
					!bytes.Equal(got.Stderr, want.Stderr) || gotCalls != wantCalls {
					t.Fatalf("dispatcher %+v (%d calls); ordinary MCP %+v (%d calls)", got, gotCalls, want, wantCalls)
				}
				assertToolEventAllow(t, ClientAntigravity, eventName, got)
				if gotCalls != 0 {
					t.Fatalf("hub calls %d", gotCalls)
				}
			})
		}
	}
}

func TestCapturedToolNamesStayUnknownForOtherClients(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		owners []Client
	}{
		{"read_file", []Client{ClientAntigravity, ClientGrok}},
		{"update_steps", []Client{ClientAntigravity}},
		{"search_web", []Client{ClientAntigravity}},
		{"schedule", []Client{ClientAntigravity}},
		{"call_mcp_tool", []Client{ClientAntigravity}},
		{"mcp_iris_wait_for_attention", []Client{ClientAntigravity}},
		{"TodoList", []Client{ClientKimi}},
		{"FetchURL", []Client{ClientKimi}},
		{"list_dir", []Client{ClientGrok}},
		{"search_tool", []Client{ClientGrok}},
		{"iris__send", []Client{ClientGrok}},
		{"AwaitShell", []Client{ClientGrok}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			for _, client := range Clients {
				if slices.Contains(tc.owners, client) {
					continue
				}
				class, unknown := classifyTool(client, tc.tool, false)
				if class != ClassOther || !unknown {
					t.Errorf("%s: class %q, unknown %v; want other and unknown", client, class, unknown)
				}
			}

			payload := `{"session_id":"s1","cwd":"/workspace/project","hook_event_name":"PreToolUse","tool_name":"` + tc.tool + `","tool_input":{},"tool_use_id":"t1"}`
			env := failureEnv(t)
			calls := 0
			out := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      strings.NewReader(payload),
				Getenv:     env,
				Hub:        &countingHub{fn: func() { calls++ }},
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}.Run()
			assertAllow(t, ClientClaude, out)
			wantStderr := "iris: unknown tool " + tc.tool + "\n"
			if string(out.Stderr) != wantStderr || calls != 0 {
				t.Fatalf("stderr %q, hub calls %d; want stderr %q", out.Stderr, calls, wantStderr)
			}
			got := observedOnly(t, env("IRIS_TOKEN_FILE"))
			if !got.Observed() || got.Degraded() || got.Error != "unknown tool "+tc.tool || got.Client != "claude" {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// The cron captures cover session-only jobs. Durable jobs write .claude/scheduled_tasks.json, so
// both tools stay unknown and observed while the hook still allows.
func TestClaudeCronToolsStayUnknownAndAllow(t *testing.T) {
	for _, tc := range []struct {
		file string
		tool string
	}{
		{"croncreate", "CronCreate"},
		{"crondelete", "CronDelete"},
	} {
		for _, event := range []string{"PreToolUse", "PostToolUse"} {
			name := event + "-" + tc.file
			t.Run(name, func(t *testing.T) {
				payload, err := os.ReadFile("testdata/claude/" + name + ".json")
				if err != nil {
					t.Fatal(err)
				}
				env := failureEnv(t)
				calls := 0
				out := Runner{
					ClientName: "claude",
					EventName:  event,
					Stdin:      strings.NewReader(string(payload)),
					Getenv:     env,
					Hub:        &countingHub{fn: func() { calls++ }},
					after:      never,
					logAfter:   never,
					lockClock:  stands,
				}.Run()
				assertAllow(t, ClientClaude, out)
				wantStderr := "iris: unknown tool " + tc.tool + "\n"
				if string(out.Stderr) != wantStderr || calls != 0 {
					t.Fatalf("stderr %q, hub calls %d; want stderr %q", out.Stderr, calls, wantStderr)
				}
				got := observedOnly(t, env("IRIS_TOKEN_FILE"))
				if !got.Observed() || got.Degraded() || got.Error != "unknown tool "+tc.tool || got.Client != "claude" {
					t.Fatalf("%+v", got)
				}
			})
		}
	}
}

// Monitor runs a shell command in the background, so its command is read and reconciled as a
// shell's, never taken as paths. That reconciliation sees only what is written before
// PostToolUse, which for a background command is usually nothing.
func TestMonitorIsReconciledLikeAShell(t *testing.T) {
	var ev Event
	applyTool(&ev, "Monitor", json.RawMessage(`{"command":"tail -f build.log > copy.log","description":"build","timeout_ms":60000}`), false)
	if ev.ToolClass != ClassShell || ev.Command != "tail -f build.log > copy.log" || len(ev.Paths) != 0 || ev.UnknownTool {
		t.Fatalf("%+v", ev)
	}
}

// A name that only resembles one of them stays unknown, so it is still reported.
func TestANearNameStaysUnknown(t *testing.T) {
	for _, name := range []string{"clock_curr_time", "collaboration.spawn_agent", "webrunner"} {
		if class, unknown := classifyTool(ClientCodex, name, false); class != ClassOther || !unknown {
			t.Errorf("%s: %s, unknown %v", name, class, unknown)
		}
	}
}

func TestUnknownToolLineRedactsAndBoundsName(t *testing.T) {
	for _, tc := range []struct{ name, tool, want string }{
		{"URL", "https://user:s3cret@x.example/", "https://x.example/"},
		{"long URL", "https://user:" + strings.Repeat("s", 128) + "@x.example/\n\x1b" + strings.Repeat("a", 4096),
			"https://x.example/??" + strings.Repeat("a", 44)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool, err := json.Marshal(tc.tool)
			if err != nil {
				t.Fatal(err)
			}
			payload := `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":` + string(tool) + `,"tool_input":{},"tool_use_id":"t1"}`
			env := failureEnv(t)
			out := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      strings.NewReader(payload),
				Getenv:     env,
				Hub:        &countingHub{fn: func() {}},
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}.Run()
			assertAllow(t, ClientClaude, out)
			if want := "iris: unknown tool " + tc.want + "\n"; string(out.Stderr) != want {
				t.Fatalf("stderr %q, want %q", out.Stderr, want)
			}
			// The log that doctor reads gets the same redacted, bounded name.
			if got := observedOnly(t, env("IRIS_TOKEN_FILE")); got.Error != "unknown tool "+tc.want {
				t.Fatalf("observed %q, want %q", got.Error, "unknown tool "+tc.want)
			}
		})
	}
}
