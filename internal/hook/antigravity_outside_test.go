package hook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func decodeAntigravitySystemMessage(t *testing.T, out Output) string {
	t.Helper()
	if out.Exit != 0 || len(out.Stderr) != 0 {
		t.Fatalf("unexpected hook exit %d stderr %q stdout %q", out.Exit, out.Stderr, out.Stdout)
	}
	var body struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(out.Stdout, &body); err != nil {
		t.Fatalf("decode Antigravity output %q: %v", out.Stdout, err)
	}
	if len(body.InjectSteps) != 1 {
		t.Fatalf("expected 1 injected step, got %d in %q", len(body.InjectSteps), out.Stdout)
	}
	return body.InjectSteps[0].SystemMessage.SystemMessage
}

// Antigravity hooks launched outside a workspace carry an empty or omitted workspacePaths array.
// Registration on the outside route supplies the validated hook process directory as metadata only:
// even when that process directory is inside a real git checkout, outside classification is
// preserved, SessionStart and PreInvocation inject context, edits and shell commands take no
// claims, and no repository identity is created for the checkout.
func TestAntigravityEmptyOrMissingWorkspaceRegistersOutsideAndNeverClaims(t *testing.T) {
	cases := []struct {
		name              string
		workspaceFragment string
		sessionID         string
		useDefaultGetwd   bool
	}{
		{
			name:              "empty workspacePaths in git process dir",
			workspaceFragment: `,"workspacePaths":[]`,
			sessionID:         "agy-empty-ws",
		},
		{
			name:              "missing workspacePaths in git process dir",
			workspaceFragment: "",
			sessionID:         "agy-missing-ws",
		},
		{
			name:              "blank workspacePaths entry with default os.Getwd",
			workspaceFragment: `,"workspacePaths":[""]`,
			sessionID:         "agy-blank-ws",
			useDefaultGetwd:   true,
		},
		{
			name:              "whitespace workspacePaths entry in git process dir",
			workspaceFragment: `,"workspacePaths":["  "]`,
			sessionID:         "agy-space-ws",
		},
		{
			name:              "relative workspacePaths entries in git process dir",
			workspaceFragment: `,"workspacePaths":["relative/dir","."]`,
			sessionID:         "agy-rel-ws",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			procGitRepo := gitRepo(t)
			wantCWD := filepath.Clean(procGitRepo)
			if tc.useDefaultGetwd {
				var err error
				wantCWD, err = os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				wantCWD = filepath.Clean(wantCWD)
			}

			database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = database.Close() }()

			var mu sync.Mutex
			var routes []string
			var outsideReqs []hubclient.SessionRequest
			var handler http.Handler
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				routes = append(routes, req.URL.Path)
				mu.Unlock()
				handler.ServeHTTP(w, req)
			}))
			handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
			server.Start()
			defer server.Close()

			const host = "agy-outside-host"
			token := tokenFile(t)
			env := map[string]string{"IRIS_TOKEN_FILE": token, "IRIS_HUB_URL": server.URL}
			getenv := func(key string) string { return env[key] }
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}

			recordingHub := &recordingOutsideHub{
				Client: client,
				onOutside: func(req hubclient.SessionRequest) {
					mu.Lock()
					outsideReqs = append(outsideReqs, req)
					mu.Unlock()
				},
			}

			runner := Runner{
				ClientName: "antigravity",
				Getenv:     getenv,
				Hub:        recordingHub,
				Host:       func() string { return host },
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				Find: func(dir string) (gitinfo.Repo, error) {
					t.Errorf("unexpected repository discovery for %q when workspacePaths has no path", dir)
					return gitinfo.Find(dir)
				},
				Status: func(ctx context.Context, dir string, scope gitinfo.Scope, attempt *gitinfo.Attempt) (map[string]string, error) {
					t.Errorf("unexpected git status in %q when workspacePaths has no path", dir)
					return gitinfo.StatusScope(ctx, dir, scope, attempt)
				},
				ShellDeadline: time.Hour,
				after:         never,
				logAfter:      never,
				lockClock:     stands,
			}
			if !tc.useDefaultGetwd {
				// Return an uncleaned valid absolute path pointing inside a real git repo to verify
				// cleaning and outside preservation.
				runner.Getwd = func() (string, error) {
					return procGitRepo + string(filepath.Separator) + ".", nil
				}
			}

			run := func(event, payload string) Output {
				t.Helper()
				r := runner
				r.EventName = event
				r.Stdin = strings.NewReader(payload)
				return r.Run()
			}

			base := `{"conversationId":` + quote(tc.sessionID) + tc.workspaceFragment

			// 1. SessionStart registers outside git and injects Antigravity context without pre-commit hint.
			startOut := run("SessionStart", base+`}`)
			startMsg := decodeAntigravitySystemMessage(t, startOut)
			if !strings.Contains(startMsg, "Iris handle: ex_") || strings.Contains(startMsg, "pre-commit") {
				t.Fatalf("unexpected SessionStart context: %q", startMsg)
			}

			ctx := context.Background()
			bound, err := client.Bind(ctx, hubclient.BindRequest{Client: "antigravity", Host: host, SessionID: tc.sessionID})
			if err != nil || !bound.OutsideGit || !bound.HookSeen.Value || bound.ExecutionID == "" {
				t.Fatalf("expected outside hook-backed binding, got %+v err %v", bound, err)
			}
			if !strings.Contains(startMsg, "Iris handle: "+bound.ExecutionID) {
				t.Fatalf("SessionStart context %q missing execution %q", startMsg, bound.ExecutionID)
			}

			// Send unread mail from a peer in the same outside context so PreInvocation injects attention.
			peerDir := t.TempDir()
			peer, err := client.RegisterOutsideSession(ctx, hubclient.SessionRequest{
				Client: "claude", SessionID: "peer-" + tc.sessionID, Host: host, CWD: peerDir, Source: "hook",
			})
			if err != nil {
				t.Fatalf("register peer: %v", err)
			}
			if _, err := database.Call(ctx, "messages", store.Request{
				ExecutionID: peer.ExecutionID,
				Generation:  int64(peer.Generation),
				Key:         "mail-" + tc.sessionID,
				To:          []string{bound.Agent.Name},
				Subject:     "ping",
				Body:        "hello outside",
			}); err != nil {
				t.Fatalf("send peer mail: %v", err)
			}

			// 2. PreInvocation renews outside git and injects unread mail notification.
			preInvOut := run("PreInvocation", base+`}`)
			preInvMsg := decodeAntigravitySystemMessage(t, preInvOut)
			if !strings.Contains(preInvMsg, "1 unread message") {
				t.Fatalf("expected PreInvocation unread attention, got %q", preInvMsg)
			}

			// 3. PreToolUse edit targeting a file inside the real git repo makes no hub call and takes no claim.
			editPath := filepath.Join(procGitRepo, "inside.go")
			editPayload := base + `,"stepIdx":1,"toolCall":{"name":"write_file","args":{"Path":` + quote(editPath) + `,"Content":"package p\n"}}}`
			editOut := run("PreToolUse", editPayload)
			assertAllow(t, ClientAntigravity, editOut)

			// 4. Shell PreToolUse / PostToolUse makes no hub call and takes no claim.
			shellPayload := base + `,"stepIdx":2,"toolCall":{"name":"run_command","args":{"CommandLine":"echo hi"}}}`
			assertAllow(t, ClientAntigravity, run("PreToolUse", shellPayload))
			if postShell := run("PostToolUse", shellPayload); postShell.Exit != 0 || string(postShell.Stdout) != "{}\n" {
				t.Fatalf("PostToolUse shell: exit %d stdout %q", postShell.Exit, postShell.Stdout)
			}

			// 5. SessionEnd registers outside and ends the execution cleanly.
			if endOut := run("SessionEnd", base+`}`); endOut.Exit != 0 || string(endOut.Stdout) != "{}\n" {
				t.Fatalf("SessionEnd: exit %d stdout %q", endOut.Exit, endOut.Stdout)
			}

			// Verify hub state: only the outside host context exists, zero claims, and every hook
			// outside request sent only validated CWD with empty checkout fields.
			view, err := database.Call(ctx, "ui_overview", store.Request{})
			if err != nil {
				t.Fatal(err)
			}
			repos := view["repositories"].([]map[string]any)
			if len(repos) != 1 || repos[0]["id"] != bound.RepositoryID || repos[0]["kind"] != "outside" ||
				repos[0]["host"] != host || repos[0]["name"] != "outside git on "+host ||
				!slices.Equal(repos[0]["aliases"].([]string), []string{"outside:" + host}) {
				t.Fatalf("expected only outside host context, got %+v", repos)
			}
			if claims := view["claims"].([]map[string]any); len(claims) != 0 {
				t.Fatalf("expected zero claims, got %+v", claims)
			}

			mu.Lock()
			gotReqs := slices.Clone(outsideReqs)
			gotRoutes := slices.Clone(routes)
			mu.Unlock()

			// Three hook registrations (SessionStart, PreInvocation, SessionEnd) should have hit outside.
			if len(gotReqs) != 3 {
				t.Fatalf("expected 3 outside hook requests, got %d (%+v)", len(gotReqs), gotReqs)
			}
			for i, req := range gotReqs {
				if req.CWD != wantCWD {
					t.Fatalf("outside request %d CWD = %q, want %q", i, req.CWD, wantCWD)
				}
				if req.Worktree != "" || req.WorktreeID != "" || req.CommonDir != "" || req.RemoteURL != "" || req.RootCommit != "" || req.Branch != "" {
					t.Fatalf("outside request %d leaked checkout fields: %+v", i, req)
				}
			}

			const outsideRoute = "/v1/sessions/outside"
			wantRoutes := []string{
				outsideRoute, // SessionStart
				"/v1/bind",   // test Bind check
				outsideRoute, // test peer registration
				outsideRoute, // PreInvocation
				outsideRoute, // SessionEnd registration
				"/v1/executions/" + bound.ExecutionID + "/end",
			}
			if !slices.Equal(gotRoutes, wantRoutes) {
				t.Fatalf("hub routes = %v, want %v", gotRoutes, wantRoutes)
			}

			if failures, err := ReadRecentFailures(token, 20); err != nil || len(failures) != 0 {
				t.Fatalf("unexpected hook failures: %+v, %v", failures, err)
			}
		})
	}
}

// When workspacePaths contains a non-empty entry (even after a leading blank entry), Antigravity
// uses that workspace path and never falls back to the hook process directory.
func TestAntigravityPrefersWorkspacePathOverProcessDir(t *testing.T) {
	wsDir := t.TempDir()
	getenv := failureEnv(t)
	var got hubclient.SessionRequest
	var called int
	h := &captureOutsideHub{onOutside: func(req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
		called++
		got = req
		return hubclient.SessionResponse{ExecutionID: "ex_ws", Generation: 1, OutsideGit: true, Agent: hubclient.Agent{Name: "antigravity-host-ws"}}, nil
	}}
	out := (Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader(`{"conversationId":"agy-ws","workspacePaths":["",` + quote(wsDir) + `]}`),
		Getenv:     getenv,
		Hub:        h,
		Find:       notRepo,
		Getwd: func() (string, error) {
			t.Error("Getwd should not be called when workspacePaths provides a path")
			return "", errors.New("unexpected getwd")
		},
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	msg := decodeAntigravitySystemMessage(t, out)
	if !strings.Contains(msg, "antigravity-host-ws") || called != 1 || got.CWD != wsDir {
		t.Fatalf("called=%d cwd=%q want %q msg=%q", called, got.CWD, wsDir, msg)
	}
}

// iris doctor's canary outside a workspace still makes no hub request and never calls Getwd.
func TestAntigravityCanaryWithEmptyWorkspaceReachesNoHub(t *testing.T) {
	called := 0
	out := (Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader(`{"conversationId":"` + CanarySession + `","workspacePaths":[]}`),
		Getenv:     failureEnv(t),
		Hub: &captureOutsideHub{onOutside: func(hubclient.SessionRequest) (hubclient.SessionResponse, error) {
			called++
			return hubclient.SessionResponse{}, nil
		}},
		Find: notRepo,
		Getwd: func() (string, error) {
			t.Error("Getwd should not be called for doctor canary")
			return "", errors.New("unexpected getwd")
		},
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if out.Exit != 0 || string(out.Stdout) != "{}\n" || called != 0 {
		t.Fatalf("canary output exit=%d stdout=%q called=%d", out.Exit, out.Stdout, called)
	}
}

// Real failures reading or validating the hook process directory, or hub failures on the outside
// route, preserve D3 fail-open behavior (valid Antigravity allow output, exit 0, logged failure).
func TestAntigravityOutsideProcessDirAndHubErrorsFailOpen(t *testing.T) {
	fileDir := t.TempDir()
	regularFile := filepath.Join(fileDir, "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(fileDir, "does-not-exist")
	_, missingStatErr := os.Stat(missingDir)
	var missingErrno syscall.Errno
	if !errors.As(missingStatErr, &missingErrno) {
		t.Fatalf("expected os.Stat(%q) to wrap a syscall.Errno, got %v", missingDir, missingStatErr)
	}

	cases := []struct {
		name        string
		getwd       func() (string, error)
		hubErr      error
		wantHubCall int
		wantErr     string
	}{
		{
			name:        "getwd error fails open",
			getwd:       func() (string, error) { return "", errors.New("secret /private/path") },
			wantHubCall: 0,
			wantErr:     "dependency failure (*errors.errorString)",
		},
		{
			name:        "relative process dir rejected and fails open",
			getwd:       func() (string, error) { return filepath.Join("relative", "dir"), nil },
			wantHubCall: 0,
			wantErr:     "hook process directory is not an absolute directory",
		},
		{
			name:        "empty process dir rejected and fails open",
			getwd:       func() (string, error) { return "", nil },
			wantHubCall: 0,
			wantErr:     "hook process directory is not an absolute directory",
		},
		{
			name:        "missing process dir fails open",
			getwd:       func() (string, error) { return missingDir, nil },
			wantHubCall: 0,
			wantErr:     missingErrno.Error(),
		},
		{
			name:        "non-directory process path fails open",
			getwd:       func() (string, error) { return regularFile, nil },
			wantHubCall: 0,
			wantErr:     "hook process directory is not an absolute directory",
		},
		{
			name:        "hub error on outside route fails open",
			getwd:       func() (string, error) { return fileDir, nil },
			hubErr:      &hubclient.Error{Code: "bad_request", Message: "rejected"},
			wantHubCall: 1,
			wantErr:     "hub request failed: bad_request",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			hubCalls := 0
			h := &captureOutsideHub{onOutside: func(hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				hubCalls++
				return hubclient.SessionResponse{}, tc.hubErr
			}}
			out := (Runner{
				ClientName: "antigravity",
				EventName:  "SessionStart",
				Stdin:      strings.NewReader(`{"conversationId":"agy-err","workspacePaths":[]}`),
				Getenv:     getenv,
				Hub:        h,
				Find:       notRepo,
				Getwd:      tc.getwd,
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}).Run()
			assertAllow(t, ClientAntigravity, out)
			if hubCalls != tc.wantHubCall {
				t.Fatalf("hub calls = %d, want %d", hubCalls, tc.wantHubCall)
			}
			failures, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10)
			if err != nil || len(failures) != 1 {
				t.Fatalf("failures = %+v, err = %v; want 1 failure", failures, err)
			}
			if failures[0].Stage != "session" || failures[0].Client != "antigravity" {
				t.Fatalf("unexpected failure metadata: %+v", failures[0])
			}
			if failures[0].Error != tc.wantErr {
				t.Fatalf("failure error = %q, want %q", failures[0].Error, tc.wantErr)
			}
			if strings.Contains(failures[0].Error, missingDir) || strings.Contains(failures[0].Error, "/private/path") {
				t.Fatalf("failure leaked path details: %q", failures[0].Error)
			}
		})
	}

	// PreInvocation also fails open cleanly when Getwd fails.
	getenv := failureEnv(t)
	out := (Runner{
		ClientName: "antigravity",
		EventName:  "PreInvocation",
		Stdin:      strings.NewReader(`{"conversationId":"agy-preinv-err","workspacePaths":[]}`),
		Getenv:     getenv,
		Hub: &captureOutsideHub{onOutside: func(hubclient.SessionRequest) (hubclient.SessionResponse, error) {
			t.Error("unexpected hub call")
			return hubclient.SessionResponse{}, nil
		}},
		Find:      notRepo,
		Getwd:     func() (string, error) { return "", errors.New("secret /private/path") },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	assertAllow(t, ClientAntigravity, out)
	if failures, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 1 || failures[0].Error != "dependency failure (*errors.errorString)" {
		t.Fatalf("PreInvocation failures = %+v, err = %v", failures, err)
	}
}

type recordingOutsideHub struct {
	*hubclient.Client
	onOutside func(hubclient.SessionRequest)
}

func (h *recordingOutsideHub) RegisterOutsideSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	if h.onOutside != nil {
		h.onOutside(req)
	}
	return h.Client.RegisterOutsideSession(ctx, req)
}

type captureOutsideHub struct {
	onOutside func(hubclient.SessionRequest) (hubclient.SessionResponse, error)
}

func (h *captureOutsideHub) RegisterSession(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return hubclient.SessionResponse{}, errors.New("unexpected git session registration")
}

func (h *captureOutsideHub) RegisterOutsideSession(_ context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return h.onOutside(req)
}

func (h *captureOutsideHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{}, errors.New("unexpected touch")
}

func (h *captureOutsideHub) EndExecution(context.Context, string, int) error {
	return errors.New("unexpected end")
}
