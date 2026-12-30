package hook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// TestAntigravitySubagentDecodeAndSessionRequest covers synthetic edge cases alongside
// TestAntigravitySubagentCapturedFixtures, which replays the redacted agy 1.6.5 captures
// stored under testdata/antigravity/.

func TestAntigravitySubagentDecodeAndSessionRequest(t *testing.T) {
	anc := proc.Ancestor{PID: 4242, StartMS: 999, Name: "agy"}
	repo := gitinfo.Repo{Worktree: "/repo/w", RootCommit: "abc", Branch: "main"}
	r := Runner{
		Ancestor: func() (proc.Ancestor, error) { return anc, nil },
		Host:     func() string { return "test-host" },
	}

	cases := []struct {
		name          string
		payload       string
		wantParent    string
		wantSingle    bool
		wantSupersede bool
	}{
		{
			name:          "top-level with matching rootConversationId",
			payload:       `{"hookEventName":"SessionStart","conversationId":"conv-main","rootConversationId":"conv-main","workspacePaths":["/repo/w"]}`,
			wantParent:    "",
			wantSingle:    true,
			wantSupersede: true,
		},
		{
			name:          "legacy payload without rootConversationId",
			payload:       `{"hookEventName":"SessionStart","conversationId":"conv-main","workspacePaths":["/repo/w"]}`,
			wantParent:    "",
			wantSingle:    true,
			wantSupersede: true,
		},
		{
			name:          "direct subagent",
			payload:       `{"hookEventName":"SessionStart","conversationId":"conv-sub-1","rootConversationId":"conv-main","workspacePaths":["/repo/w"]}`,
			wantParent:    "conv-main",
			wantSingle:    true,
			wantSupersede: false,
		},
		{
			name:          "nested subagent keeps root parent",
			payload:       `{"hookEventName":"SessionStart","conversationId":"conv-sub-2","rootConversationId":"conv-main","workspacePaths":["/repo/w"]}`,
			wantParent:    "conv-main",
			wantSingle:    true,
			wantSupersede: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := Decode(ClientAntigravity, "SessionStart", []byte(tc.payload))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.ParentSessionID != tc.wantParent {
				t.Fatalf("ParentSessionID = %q, want %q", ev.ParentSessionID, tc.wantParent)
			}
			req, err := r.sessionReq(ev, repo)
			if err != nil {
				t.Fatalf("sessionReq: %v", err)
			}
			if req.ParentSessionID != tc.wantParent || req.SingleSession != tc.wantSingle || req.SupersedeProcess != tc.wantSupersede {
				t.Fatalf("sessionReq = parent:%q single:%t supersede:%t, want parent:%q single:%t supersede:%t",
					req.ParentSessionID, req.SingleSession, req.SupersedeProcess,
					tc.wantParent, tc.wantSingle, tc.wantSupersede)
			}
		})
	}
}

func TestAntigravitySubagentEventsLeaveHelperStateAlone(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	anc := proc.Ancestor{PID: 4242, StartMS: 999, Name: "agy"}
	r := Runner{
		ClientName: "antigravity",
		Getenv:     getenv,
		Ancestor:   func() (proc.Ancestor, error) { return anc, nil },
		Host:       func() string { return "test-host" },
		IrisPath:   func() string { return "/usr/local/bin/iris" },
		GOOS:       "linux",
		Deadline:   time.Second,
	}.withHubProfile()

	rootStart := Event{Client: ClientAntigravity, Kind: KindSessionStart, SessionID: "conv-main", ConversationID: "conv-main"}
	r.antigravityHook(t.Context(), rootStart, func(string) {})

	for _, ev := range []Event{
		{Client: ClientAntigravity, Kind: KindSessionStart, SessionID: "conv-sub-1", ConversationID: "conv-sub-1", ParentSessionID: "conv-main"},
		{Client: ClientAntigravity, Kind: KindPreInvocation, SessionID: "conv-sub-1", ConversationID: "conv-sub-1", ParentSessionID: "conv-main"},
		{Client: ClientAntigravity, Kind: KindStop, SessionID: "conv-sub-1", ConversationID: "conv-sub-1", ParentSessionID: "conv-main",
			AgyStop: &AgyStop{FullyIdle: true, TerminationReason: "NO_TOOL_CALL", ExecutionNum: 0}},
	} {
		if out, asked := r.antigravityHook(t.Context(), ev, func(string) { t.Fatalf("unexpected note for subagent event %s", ev.Kind) }); asked || len(out.Stdout) != 0 {
			t.Fatalf("subagent %s unexpectedly changed wake output: asked=%t stdout=%s", ev.Kind, asked, out.Stdout)
		}
	}

	dir := filepath.Join(configDir, antigravityHelperDirName)
	st, ok := readAntigravityProcFile(antigravityProcFile(dir, anc.PID, anc.StartMS))
	if !ok {
		t.Fatal("missing main agy helper state file")
	}
	if st.CurrentSessionID != "conv-main" || len(st.SupersededSessionIDs) != 0 || st.Helper != nil {
		t.Fatalf("subagent mutated main helper state: %+v", st)
	}
}

type lostReasonHub struct {
	err error
}

func (h lostReasonHub) RegisterSession(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return hubclient.SessionResponse{}, h.err
}
func (h lostReasonHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{}, h.err
}
func (lostReasonHub) EndExecution(context.Context, string, int) error { return nil }
func (h lostReasonHub) Reconcile(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
	return hubclient.CheckResponse{}, h.err
}
func (h lostReasonHub) ReconcileSession(context.Context, hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	return hubclient.ShellResponse{}, h.err
}

func TestLostRefusalMessagesDistinguishSupersededProcessFromRecovery(t *testing.T) {
	supersededErr := &hubclient.Error{
		Code:    "lost",
		Message: "a newer session is active on this client process",
		Details: json.RawMessage(`{"reason":"superseded_process","highest_generation":1}`),
	}
	recoveryErr := &hubclient.Error{
		Code:    "lost",
		Message: "recovery requires the prior session generation",
		Details: json.RawMessage(`{"highest_generation":1}`),
	}

	cases := []struct {
		name      string
		event     string
		payload   string
		hubErr    error
		wantField string
		wantText  string
	}{
		{
			name:      "pre shell superseded",
			event:     "PreToolUse",
			payload:   `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    supersededErr,
			wantField: "permissionDecisionReason",
			wantText:  shellSuperseded,
		},
		{
			name:      "pre shell recovery unchanged",
			event:     "PreToolUse",
			payload:   `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    recoveryErr,
			wantField: "permissionDecisionReason",
			wantText:  shellRefused,
		},
		{
			name:      "post shell superseded",
			event:     "PostToolUse",
			payload:   `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    supersededErr,
			wantField: "additionalContext",
			wantText:  shellSupersededWarn,
		},
		{
			name:      "post shell recovery unchanged",
			event:     "PostToolUse",
			payload:   `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    recoveryErr,
			wantField: "additionalContext",
			wantText:  shellRecovering,
		},
		{
			name:      "pre edit superseded",
			event:     "PreToolUse",
			payload:   `{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":"%s/a.go"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    supersededErr,
			wantField: "permissionDecisionReason",
			wantText:  supersededProcessRefused,
		},
		{
			name:      "pre edit recovery unchanged",
			event:     "PreToolUse",
			payload:   `{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":"%s/a.go"},"session_id":"s1","cwd":"%s"}`,
			hubErr:    recoveryErr,
			wantField: "permissionDecisionReason",
			wantText:  recovering,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			token := filepath.Join(dir, "token")
			if err := os.WriteFile(token, []byte("tok\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			root := filepath.ToSlash(t.TempDir())
			body := strings.ReplaceAll(tc.payload, "%s", root)
			r := Runner{
				ClientName: "claude",
				EventName:  tc.event,
				Stdin:      strings.NewReader(body),
				Getenv: func(k string) string {
					if k == "IRIS_TOKEN_FILE" {
						return token
					}
					return ""
				},
				Find: func(string) (gitinfo.Repo, error) {
					return gitinfo.Repo{Worktree: root, RootCommit: "abc", Branch: "main"}, nil
				},
				Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return map[string]string{}, nil
				},
				Host:          func() string { return "test-host" },
				Hub:           lostReasonHub{err: tc.hubErr},
				ShellDeadline: time.Second,
				Deadline:      time.Second,
			}
			out := r.Run()
			var envelope struct {
				HookSpecificOutput map[string]any `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal(out.Stdout, &envelope); err != nil {
				t.Fatalf("decode stdout %s: %v", out.Stdout, err)
			}
			got, _ := envelope.HookSpecificOutput[tc.wantField].(string)
			if got != tc.wantText {
				t.Fatalf("%s = %q, want %q (stdout=%s)", tc.wantField, got, tc.wantText, out.Stdout)
			}
		})
	}
}

func TestAntigravityMissingOrForeignParentFailsOpen(t *testing.T) {
	parentErr := &hubclient.Error{
		Code:    "bad_request",
		Message: "parent session is not active in this repository",
	}
	for _, tc := range []struct {
		name    string
		event   string
		payload string
	}{
		{
			name:    "pre invocation allows",
			event:   "PreInvocation",
			payload: `{"hookEventName":"PreInvocation","conversationId":"conv-sub","rootConversationId":"conv-missing","workspacePaths":["%s"]}`,
		},
		{
			name:    "pre shell allows",
			event:   "PreToolUse",
			payload: `{"hookEventName":"PreToolUse","conversationId":"conv-sub","rootConversationId":"conv-missing","workspacePaths":["%s"],"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			token := filepath.Join(dir, "token")
			if err := os.WriteFile(token, []byte("tok\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			root := filepath.ToSlash(t.TempDir())
			r := Runner{
				ClientName: "antigravity",
				EventName:  tc.event,
				Stdin:      strings.NewReader(strings.ReplaceAll(tc.payload, "%s", root)),
				Getenv: func(k string) string {
					if k == "IRIS_TOKEN_FILE" {
						return token
					}
					return ""
				},
				Find: func(string) (gitinfo.Repo, error) {
					return gitinfo.Repo{Worktree: root, RootCommit: "abc", Branch: "main"}, nil
				},
				Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return map[string]string{}, nil
				},
				Host:          func() string { return "test-host" },
				Hub:           lostReasonHub{err: parentErr},
				ShellDeadline: time.Second,
				Deadline:      time.Second,
			}
			assertAllow(t, ClientAntigravity, r.Run())
		})
	}
}

type countedSupersededHub struct {
	err       error
	reconcile int
	register  int
	scoped    int
}

func (h *countedSupersededHub) RegisterSession(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	h.register++
	return hubclient.SessionResponse{}, h.err
}
func (h *countedSupersededHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{}, h.err
}
func (*countedSupersededHub) EndExecution(context.Context, string, int) error { return nil }
func (h *countedSupersededHub) Reconcile(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
	h.register++
	return hubclient.CheckResponse{}, h.err
}
func (h *countedSupersededHub) ReconcileSession(context.Context, hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	h.reconcile++
	return hubclient.ShellResponse{}, h.err
}
func (h *countedSupersededHub) ReconcileScoped(context.Context, hubclient.ScopedRequest) (hubclient.CheckResponse, error) {
	h.register++
	return hubclient.CheckResponse{}, h.err
}
func (h *countedSupersededHub) ReconcileScopedSession(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error) {
	h.scoped++
	return hubclient.ShellResponse{}, h.err
}

func TestSupersededProcessStopsFallbackRepairAndRetry(t *testing.T) {
	supersededErr := &hubclient.Error{
		Code:    "lost",
		Message: "a newer session is active on this client process",
		Details: json.RawMessage(`{"reason":"superseded_process","highest_generation":1}`),
	}
	wrongCodeErr := &hubclient.Error{
		Code:    "bad_request",
		Message: "not lost",
		Details: json.RawMessage(`{"reason":"superseded_process"}`),
	}
	genericLostErr := &hubclient.Error{
		Code:    "lost",
		Message: "session generation no longer exists",
		Details: json.RawMessage(`{"highest_generation":2}`),
	}
	if !isSupersededProcess(supersededErr) || isSupersededProcess(wrongCodeErr) || isSupersededProcess(genericLostErr) {
		t.Fatalf("isSupersededProcess failed code+reason check")
	}

	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.ToSlash(t.TempDir())
	repo := gitinfo.Repo{Worktree: root, RootCommit: "abc", Branch: "main"}
	ev := Event{Client: ClientAntigravity, Kind: KindPreTool, ToolClass: ClassShell, SessionID: "conv-old", CWD: root}

	// 1. shellFull must not fall back to RegisterSession on typed superseded_process.
	fullHub := &countedSupersededHub{err: supersededErr}
	r := Runner{
		ClientName: "antigravity",
		EventName:  "PreToolUse",
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return token
			}
			return ""
		},
		Find: func(string) (gitinfo.Repo, error) { return repo, nil },
		Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
			return map[string]string{}, nil
		},
		Host:          func() string { return "test-host" },
		Hub:           fullHub,
		ShellDeadline: time.Second,
		Deadline:      time.Second,
	}.withHubProfile()
	state := &runState{}
	run := &shellRun{aside: make(chan func(), 3)}
	_, _, err := r.shellFull(t.Context(), fullHub, ev, repo, state, run, shellCall{attempt: r.newRegistrationAttempt(t.Context(), state, ev, "shell session")})
	if !isSupersededProcess(err) || fullHub.reconcile != 1 || fullHub.register != 0 {
		t.Fatalf("shellFull err=%v reconcile=%d register=%d; want 1 reconcile and 0 fallback RPCs", err, fullHub.reconcile, fullHub.register)
	}

	// 2. shellReduced (breaker.go) must not issue a repair RegisterSession on typed superseded_process.
	scopedHub := &countedSupersededHub{err: supersededErr}
	repo.GitDir = filepath.Join(root, ".git")
	r.Hub = scopedHub
	sm, _ := r.scopeMemory()
	sm.SetCapable(r.hubURL(), true)
	r.IndexID = func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{Size: 1}, nil }
	r.Gitlinks = func(context.Context, string) ([]string, error) { return []string{"sub"}, nil }
	_, _, err = r.shellReduced(t.Context(), scopedHub, scopedHub, ev, repo, state, run, shellCall{attempt: r.newRegistrationAttempt(t.Context(), state, ev, "shell session")})
	if !isSupersededProcess(err) || scopedHub.scoped != 1 || scopedHub.register != 0 {
		t.Fatalf("shellReduced err=%v scoped=%d register=%d; want 1 scoped and 0 repair RPCs", err, scopedHub.scoped, scopedHub.register)
	}

	// 3. admitReply must not retry typed superseded_process, while generic positive-gen lost still retries.
	a := r.newRegistrationAttempt(t.Context(), state, ev, "session")
	a.sentGen = 1
	retry, outErr := a.admitReply(t.Context(), hubclient.SessionResponse{}, supersededErr, false, true)
	if retry || !isSupersededProcess(outErr) {
		t.Fatalf("admitReply superseded_process = retry:%t err:%v; want retry=false", retry, outErr)
	}
	retry, outErr = a.admitReply(t.Context(), hubclient.SessionResponse{}, genericLostErr, false, true)
	if !retry || outErr != genericLostErr {
		t.Fatalf("admitReply generic lost = retry:%t err:%v; want retry=true", retry, outErr)
	}
}

func TestAntigravitySubagentCapturedFixtures(t *testing.T) {
	const (
		rootID   = "7a3d6c0c-4034-49e7-9ac5-87d83b084ed9"
		subID    = "f847d8b5-7914-477a-8be4-a8e42a69eeb8"
		nestedID = "585cf91d-e8c5-4c57-a1b3-6697a92d2968"
		nestRoot = "ca0e04d3-bd10-4f08-a326-e12f6f3b7c05"
		clearID  = "9cabe70d-78ee-4e25-a99f-10f90c41104a"
	)
	anc := proc.Ancestor{PID: 4242, StartMS: 999, Name: "agy"}
	repo := gitinfo.Repo{Worktree: "/tmp/agy-fixture-capture/project", RootCommit: "abc", Branch: "main"}
	configDir, _, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	r := Runner{
		ClientName: "antigravity",
		Getenv:     getenv,
		Ancestor:   func() (proc.Ancestor, error) { return anc, nil },
		Host:       func() string { return "test-host" },
		IrisPath:   func() string { return "/usr/local/bin/iris" },
		GOOS:       "linux",
		Deadline:   time.Second,
	}.withHubProfile()

	// Seed root helper state so replayed subagent captures prove they leave it untouched.
	rootRaw, err := os.ReadFile(filepath.Join("testdata", "antigravity", "session_start_1.6.5.json"))
	if err != nil {
		t.Fatal(err)
	}
	rootEv, err := Decode(ClientAntigravity, "SessionStart", rootRaw)
	if err != nil {
		t.Fatalf("Decode root SessionStart: %v", err)
	}
	r.antigravityHook(t.Context(), rootEv, func(string) {})

	for _, tc := range []struct {
		file          string
		event         string
		wantKind      Kind
		wantSession   string
		wantParent    string
		wantSupersede bool
		checkReq      bool
	}{
		{"session_start_1.6.5.json", "SessionStart", KindSessionStart, rootID, "", true, true},
		{"session_start_clear_1.6.5.json", "SessionStart", KindSessionStart, clearID, "", true, true},
		{"session_start_subagent_1.6.5.json", "SessionStart", KindSessionStart, subID, rootID, false, true},
		{"session_start_nested_subagent_1.6.5.json", "SessionStart", KindSessionStart, nestedID, nestRoot, false, true},
		{"pre_tool_use_invoke_subagent_1.6.5.json", "PreToolUse", KindPreTool, rootID, "", false, false},
		{"post_tool_use_invoke_subagent_1.6.5.json", "PostToolUse", KindPostTool, rootID, "", false, false},
		{"pre_invocation_subagent_1.6.5.json", "PreInvocation", KindPreInvocation, subID, rootID, false, false},
		{"pre_tool_use_read_file_subagent_1.6.5.json", "PreToolUse", KindPreTool, subID, rootID, false, false},
		{"post_tool_use_read_file_subagent_1.6.5.json", "PostToolUse", KindPostTool, subID, rootID, false, false},
		{"pre_tool_use_mcp_subagent_1.6.5.json", "PreToolUse", KindPreTool, subID, rootID, false, false},
		{"post_tool_use_mcp_subagent_1.6.5.json", "PostToolUse", KindPostTool, subID, rootID, false, false},
		{"stop_subagent_1.6.5.json", "Stop", KindStop, subID, rootID, false, false},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "antigravity", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			ev, err := Decode(ClientAntigravity, tc.event, raw)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if ev.Kind != tc.wantKind || ev.SessionID != tc.wantSession || ev.ParentSessionID != tc.wantParent {
				t.Fatalf("decoded = kind:%s session:%q parent:%q, want kind:%s session:%q parent:%q",
					ev.Kind, ev.SessionID, ev.ParentSessionID, tc.wantKind, tc.wantSession, tc.wantParent)
			}
			if tc.checkReq {
				req, err := r.sessionReq(ev, repo)
				if err != nil {
					t.Fatalf("sessionReq: %v", err)
				}
				if req.ParentSessionID != tc.wantParent || !req.SingleSession || req.SupersedeProcess != tc.wantSupersede {
					t.Fatalf("sessionReq = parent:%q single:%t supersede:%t, want parent:%q single:true supersede:%t",
						req.ParentSessionID, req.SingleSession, req.SupersedeProcess, tc.wantParent, tc.wantSupersede)
				}
			}
			if tc.wantParent != "" {
				if out, asked := r.antigravityHook(t.Context(), ev, func(string) { t.Fatalf("unexpected note for subagent %s", tc.file) }); asked || len(out.Stdout) != 0 {
					t.Fatalf("subagent %s mutated wake output: asked=%t stdout=%s", tc.file, asked, out.Stdout)
				}
			}
		})
	}

	st, ok := readAntigravityProcFile(antigravityProcFile(filepath.Join(configDir, antigravityHelperDirName), anc.PID, anc.StartMS))
	if !ok || st.CurrentSessionID != rootID || len(st.SupersededSessionIDs) != 0 || st.Helper != nil {
		t.Fatalf("replayed subagent captures mutated root helper state: ok=%t st=%+v", ok, st)
	}
}
