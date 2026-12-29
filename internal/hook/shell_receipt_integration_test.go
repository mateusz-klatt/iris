package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestShellReceiptClaimsThroughEveryReconcileRoute(t *testing.T) {
	const (
		full     = "/v1/shell/reconcile"
		reduced  = "/v1/shell/scoped"
		register = "/v1/sessions"
	)
	type request struct {
		path, kind string
		generation int
		execution  bool
	}
	for _, tt := range []struct {
		name           string
		reduced, split bool
		succession     bool
		missingProof   bool
		staleProof     bool
		want           []request
	}{
		{
			name:       "one-call full",
			succession: true,
			want:       []request{{full, "before", 0, false}, {full, "after", 1, false}},
		},
		{
			name:  "two-call full when the hub refuses combined requests",
			split: true,
			want: []request{
				{full, "before", 0, false}, {register, "", 0, false}, {full, "before", 1, true},
				{full, "after", 1, false}, {register, "", 1, false}, {full, "after", 1, true},
			},
		},
		{
			name:    "one-call reduced",
			reduced: true,
			want:    []request{{reduced, "before", 0, false}, {reduced, "after", 1, false}},
		},
		{
			name:       "two-call reduced with unknown capability",
			reduced:    true,
			split:      true,
			succession: true,
			want: []request{
				{register, "", 0, false}, {reduced, "before", 1, true},
				{register, "", 1, false}, {reduced, "after", 1, true},
			},
		},
		{
			name:         "full receipt without local generation",
			missingProof: true,
			want:         []request{{full, "before", 0, false}, {register, "", 0, false}, {full, "after", 1, true}},
		},
		{
			name:         "reduced receipt without local generation",
			reduced:      true,
			missingProof: true,
			want:         []request{{reduced, "before", 0, false}, {register, "", 0, false}, {reduced, "after", 1, true}},
		},
		{
			name:       "full receipt newer than local generation",
			staleProof: true,
			want:       []request{{full, "before", 0, false}, {register, "", 1, false}, {register, "", 0, false}, {full, "after", 2, true}},
		},
		{
			name:       "reduced receipt newer than local generation",
			reduced:    true,
			staleProof: true,
			want:       []request{{reduced, "before", 0, false}, {register, "", 1, false}, {register, "", 0, false}, {reduced, "after", 2, true}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, client, hubURL := realScope(t)
			memory := newFileMemory(t)
			const session, host = "receipt-session", "testhost"
			now := time.Now()
			if tt.staleProof {
				first, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{
					Client: "claude", SessionID: session, Host: host, CWD: root, Worktree: root, RemoteURL: scopeRemote,
				})
				if err != nil || first.Generation != 1 {
					t.Fatalf("seed generation one: %+v, %v", first, err)
				}
				if err := client.EndExecution(t.Context(), first.ExecutionID, first.Generation); err != nil {
					t.Fatal(err)
				}
			}
			if tt.reduced {
				repo, err := gitinfo.Find(root)
				if err != nil {
					t.Fatal(err)
				}
				setTestBreaker(t, memory, worktreeKey(repo), breaker{
					V: 1, Worktree: repo.Worktree, Scope: scopeReduced,
					NextFullMS: now.Add(time.Minute).UnixMilli(), CooldownMS: time.Minute.Milliseconds(),
				})
				if !tt.split {
					memory.SetCapable(hubURL, true)
				}
			}

			// Let the real hub handle every request except the combined full requests
			// in the legacy case. Confirm both how each hook identifies the session
			// and that the after snapshot asks the hub for a comparison.
			var sent []request
			transport := hubclient.HTTPClient().Transport
			client.HTTP = &http.Client{Transport: restoreTransport(func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path
				switch path {
				case full, reduced, register:
					body, err := req.GetBody()
					if err != nil {
						return nil, err
					}
					defer func() { _ = body.Close() }()
					var fields struct {
						hubclient.ReconcileRequest
						SuccessionProof bool `json:"succession_proof"`
					}
					if err := json.NewDecoder(body).Decode(&fields); err != nil {
						return nil, err
					}
					execution := fields.ExecutionID != ""
					sent = append(sent, request{path, fields.Kind, fields.Generation, execution})
					if !execution && fields.SuccessionProof != tt.succession {
						return nil, fmt.Errorf("succession proof flag for %s = %v, want %v", path, fields.SuccessionProof, tt.succession)
					}
					if path == full && tt.split && !execution {
						_ = req.Body.Close()
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"bad_request","message":"execution id required"}}`)),
						}, nil
					}
				}
				return transport.RoundTrip(req)
			})}

			env := successionProfile(t, failureEnv(t), tt.succession)
			scans := 0
			run := func(event string) {
				t.Helper()
				body := fmt.Sprintf(`{"session_id":%q,"cwd":%s,"tool_name":"Bash","tool_use_id":"receipt-call","tool_input":{"command":"write command.txt"}}`, session, quote(root))
				finished := make(chan struct{})
				r := Runner{
					ClientName: "claude", EventName: event, Stdin: strings.NewReader(body),
					Getenv: func(key string) string {
						if key == "IRIS_HUB_URL" {
							return hubURL
						}
						return env(key)
					},
					Hub: client, Memory: memory, Host: func() string { return host },
					Now:      func() time.Time { return now },
					Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
					Status: func(ctx context.Context, root string, scope gitinfo.Scope, attempt *gitinfo.Attempt) (map[string]string, error) {
						scans++
						return gitinfo.StatusScope(ctx, root, scope, attempt)
					},
					ShellDeadline: time.Hour, shellTimeout: handTimeout, after: never, logAfter: never,
					shellFinished: finished,
				}
				assertAllow(t, ClientClaude, r.Run())
				<-finished
			}
			run("PreToolUse")
			if tt.missingProof {
				// Leave the receipt in place and simulate lost publication of the
				// generation. Succession is off, so there is no exact record.
				if err := os.Remove(memory.name("claude", session)); err != nil {
					t.Fatal(err)
				}
			}
			if tt.staleProof {
				// Leave the generation-two receipt in place as if the old proof
				// file survived the optional write.
				if err := os.WriteFile(memory.name("claude", session), []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "command.txt"), []byte("written by the shell\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.reduced && tt.split {
				// The first registration filled the cache. Lose the hint to exercise
				// the separate registration and comparison on the after hook as well.
				memory.SetCapable(hubURL, false)
			}
			run("PostToolUse")
			if scans != 2 {
				t.Fatalf("got %d status scans, want one per hook", scans)
			}
			if !slices.Equal(sent, tt.want) {
				t.Fatalf("requests %+v, want %+v", sent, tt.want)
			}

			bound, err := client.Bind(t.Context(), hubclient.BindRequest{Client: "claude", Host: host, SessionID: session})
			if err != nil {
				t.Fatal(err)
			}
			var list struct{ Claims []hubclient.Claim }
			if err = client.Do(t.Context(), "GET", "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &list); err != nil {
				t.Fatal(err)
			}
			if got := list.Claims; len(got) != 1 || got[0].Path != "command.txt" || got[0].Origin != "auto" {
				t.Fatalf("the command should claim only its edit: %+v", got)
			}
		})
	}
}

func TestShellWithoutReceiptOnlySetsBaseline(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		withCallID   bool
		cancelBefore func(*Runner, <-chan struct{})
		failure      string
		receiptLoss  bool
	}{
		{
			name: "before runs out of its shell budget",
			cancelBefore: func(r *Runner, _ <-chan struct{}) {
				r.Status = func(ctx context.Context, _ string, _ gitinfo.Scope, _ *gitinfo.Attempt) (map[string]string, error) {
					passDeadline(ctx)
					return nil, ctx.Err()
				}
			},
			failure: shellOverBudget,
		},
		{
			name:       "before is stopped before it can submit a snapshot",
			withCallID: true,
			cancelBefore: func(r *Runner, returned <-chan struct{}) {
				killed := make(chan time.Time)
				r.after = func(time.Duration) <-chan time.Time { return killed }
				r.Status = func(ctx context.Context, _ string, _ gitinfo.Scope, _ *gitinfo.Attempt) (map[string]string, error) {
					close(killed)
					<-returned
					return nil, ctx.Err()
				}
			},
			failure: failureText(context.DeadlineExceeded),
		},
		{name: "before cannot save the receipt", withCallID: true, failure: shellReceiptWriteFailed, receiptLoss: true},
		{name: "after cannot decode the receipt it took", withCallID: true, failure: shellReceiptReadFailed, receiptLoss: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runHookGit(t, root, "init", "-q")
			runHookGit(t, root, "config", "user.name", "Test")
			runHookGit(t, root, "config", "user.email", "test@example.invalid")
			runHookGit(t, root, "remote", "add", "origin", "https://example.invalid/team/receipt.git")
			write("editor.txt", "original\n")
			runHookGit(t, root, "add", "--", "editor.txt")
			runHookGit(t, root, "commit", "-qm", "initial")

			database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.Close() })
			server := httptest.NewUnstartedServer(nil)
			server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
			server.Start()
			t.Cleanup(server.Close)
			client := &hubclient.Client{Config: hubURL(server.URL)}
			env := failureEnv(t)

			const sessionID, host = "receipt-session", "testhost"
			run := func(event, callID string, setup func(*Runner, <-chan struct{})) {
				t.Helper()
				if !scenario.withCallID {
					callID = ""
				}
				body := fmt.Sprintf(`{"session_id":%s,"cwd":%s,"tool_name":"Bash","tool_use_id":%s,"tool_input":{"command":"shell step"}}`, quote(sessionID), quote(root), quote(callID))
				finished := make(chan struct{})
				r := Runner{
					ClientName:    "claude",
					EventName:     event,
					Stdin:         strings.NewReader(body),
					Getenv:        env,
					Hub:           client,
					Host:          func() string { return host },
					Ancestor:      func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
					ShellDeadline: time.Hour,
					shellTimeout:  handTimeout,
					after:         never,
					logAfter:      never,
					lockClock:     stands,
					shellFinished: finished,
				}
				returned := make(chan struct{})
				if setup != nil {
					setup(&r, returned)
				}
				out := r.Run()
				close(returned)
				assertAllow(t, ClientClaude, out)
				<-finished
			}
			claims := func() []hubclient.Claim {
				t.Helper()
				bound, err := client.Bind(t.Context(), hubclient.BindRequest{Client: "claude", Host: host, SessionID: sessionID})
				if err != nil {
					t.Fatal(err)
				}
				var list struct{ Claims []hubclient.Claim }
				if err = client.Do(t.Context(), "GET", "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &list); err != nil {
					t.Fatal(err)
				}
				return list.Claims
			}

			run("PostToolUse", "without-before", nil)
			run("PreToolUse", "first", nil)
			run("PostToolUse", "first", nil)
			write("editor.txt", "changed outside the shell\n")
			memory := (Runner{Getenv: env}).withHubProfile().memory().(fileMemory)
			callID := namespaceToolCallID(Event{
				Client:            ClientClaude,
				ConversationID:    sessionID,
				ToolCallID:        "missed",
				NamespaceVerified: true,
			})
			receiptPath := memory.shellWitnessPath(ClientClaude, sessionID, digest(callID))
			if scenario.failure == shellReceiptWriteFailed {
				publish := publishSessionFile
				t.Cleanup(func() { publishSessionFile = publish })
				publishSessionFile = func(from, to string, deadline time.Time, required bool, now func() time.Time, pause func(time.Duration)) error {
					if to == receiptPath {
						return os.ErrPermission
					}
					return publish(from, to, deadline, required, now, pause)
				}
			}
			run("PreToolUse", "missed", scenario.cancelBefore)
			if scenario.failure == shellReceiptReadFailed {
				if _, err := os.Stat(receiptPath); err != nil {
					t.Fatalf("pre hook did not save its receipt: %v", err)
				}
				if err := os.WriteFile(receiptPath, []byte("{broken"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.receiptLoss {
				write("unclaimed.txt", "written by the shell after its baseline\n")
			}
			run("PostToolUse", "missed", nil)
			if got := claims(); len(got) != 0 {
				t.Fatalf("a post hook without its receipt should only set the baseline: %+v", got)
			}

			// A post hook that only set a baseline left no receipt for a repeated event.
			write("other-editor.txt", "also outside the shell\n")
			run("PostToolUse", "missed", nil)
			if got := claims(); len(got) != 0 {
				t.Fatalf("a repeated post hook claimed another editor change: %+v", got)
			}

			run("PreToolUse", "write", nil)
			write("command.txt", "written by the shell\n")
			run("PostToolUseFailure", "write", nil)
			if got := claims(); len(got) != 1 || got[0].Path != "command.txt" || got[0].Origin != "auto" {
				t.Fatalf("the next command should claim only its own edit: %+v", got)
			}

			run("PreToolUse", "commit", nil)
			runHookGit(t, root, "add", "--", "command.txt")
			runHookGit(t, root, "commit", "-qm", "shell edit", "--", "command.txt")
			run("PostToolUse", "commit", nil)
			if got := claims(); len(got) != 0 {
				t.Fatalf("the committed path should have been released: %+v", got)
			}
			failures, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10)
			if err != nil || len(failures) != 1 || failures[0].Error != scenario.failure || failures[0].ShellReceiptLost() != scenario.receiptLoss {
				t.Fatalf("want one failure, %q: %+v, %v", scenario.failure, failures, err)
			}
		})
	}
}
