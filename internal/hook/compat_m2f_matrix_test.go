//go:build compat

package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

type compatM2fMode struct {
	name, session   string
	old, on, toggle bool
}

// TestCompatM2fLiveMatrix starts each hub implementation from its own
// SQLite database. Every mode runs ordinary hooks, shim, watch and Kimi wake
// against that database. The same M2 resolver is used before and after the
// owner disables succession.
func TestCompatM2fLiveMatrix(t *testing.T) {
	// The historical hooks run as children of this controlled Claude process.
	// The in-process runners start here, so their real walk would skip it.
	ancestor, runHere := compattest.RunUnderParent(t, "claude", compatGoEnv())
	if !runHere {
		return
	}
	hookAncestor := func() (proc.Ancestor, error) { return proc.Ancestor(ancestor), nil }
	root := compatRepoRoot(t)
	ref := compatHistoricalRefs["v0.1.15"]
	old := compatBuildBinary(t, root, ref)
	current := compatBuildCurrentBinary(t)
	oldWake := compatBuildWakeDriver(t, root, ref)
	currentWake := compatBuildWakeDriver(t, root, compatHistoricalRef{Name: "current"})
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"v0.1.15", "stage1a", "m1", "stage1b"} {
		t.Run(name, func(t *testing.T) {
			bin := current
			switch name {
			case "v0.1.15":
				bin = old
			case "stage1a", "m1":
				bin = compatBuildBinary(t, root, compatHistoricalRefs[name])
			}
			dir := t.TempDir()
			hub := startLiveCompatHubAt(t, bin, dir)
			repo := t.TempDir()
			if out, err := exec.Command("git", "-C", repo, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
				t.Fatalf("init matrix repository: %v\n%s", err, out)
			}
			seed := compatClient(compatHookEnv(t, hub), nil)
			const kimiSession = "d3e89731-e098-43d0-b1e8-f45c84f09f06"
			kimi := compatSeedProcess(t, hub, "kimi", host, repo, kimiSession, ancestor)
			const watchSession = "m2f-watch"
			watched, err := seed.RegisterSession(t.Context(), hubclient.SessionRequest{
				Client: shimClient, Host: host, SessionID: watchSession, Source: "hook", CWD: repo, Worktree: repo,
			})
			if err != nil || watched.ExecutionID == "" || watched.Generation != 1 {
				t.Fatalf("register watch session: %+v, %v", watched, err)
			}
			var legacyHooks, legacyShim []compatExchange
			for _, mode := range []compatM2fMode{
				{name: "actual v0.1.15", session: "m2f-parity", old: true},
				{name: "M2 OFF", session: "m2f-parity"},
				{name: "M2 ON", session: "m2f-on", on: true},
				{name: "M2 toggled OFF", session: "m2f-toggle", on: true, toggle: true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					var (
						trace   *compatTrace
						cfgDir  string
						runHook compatM2fRun
						reg     hubclient.SessionResponse
					)
					getenv := func(key string) string {
						switch key {
						case "IRIS_HUB_URL":
							return trace.url
						case "IRIS_TOKEN_FILE":
							return filepath.Join(cfgDir, "hub.token")
						case "CLAUDE_CODE_SESSION_ID":
							return mode.session
						default:
							return ""
						}
					}
					evidenceTime := time.Now()
					var sessions *Sessions
					var cfg hubclient.Resolved
					// Each attempt starts with an empty configuration directory, because a late hook may
					// have saved the generation that the next one then sends.
					compattest.InTime(t, func() (late string) {
						trace = newCompatTrace(t, hub)
						cfgDir = compatWakeConfig(t, hub, trace.url, mode.on)
						sessions = NewTestSessions(getenv("IRIS_TOKEN_FILE"), func() time.Time { return evidenceTime }, nil)
						cfg = (hubclient.EnvConfig{Getenv: getenv}).Load()
						runHook = compatM2fHook(t, mode, old, repo, cfgDir, host, hookAncestor, getenv, sessions, cfg, trace)
						reg, late = compatM2fHooks(t, name, mode, repo, host, seed, sessions, runHook, trace)
						return late
					})
					hooks := trace.snapshot()
					assertReplayRegistrationParent(t, "matrix SessionStart", hooks[:1], ancestor)
					start := len(hooks)

					if mode.on {
						resolver := &binding.Resolver{
							Hub: compatClient(getenv, nil), Client: shimClient, Host: host, CWD: repo, Getenv: getenv,
							Ancestor: hookAncestor,
							Recall:   sessions.RecallBindingGeneration, Evidence: sessions,
							SuccessionEnabled: cfg.SuccessionEnabledContext, ParentAlive: func() bool { return true },
						}
						sessions.SetPublicationGuards(cfg.SuccessionEnabledContext, resolver.ParentAlive)
						compatM2fOptedShim(t, mode, name, dir, repo, cfg, sessions, resolver, reg, trace, runHook)
					} else {
						shimBin := current
						if mode.old {
							shimBin = old
						}
						compatClaudeWhoami(t, shimBin, repo, cfgDir, trace.url, mode.session, reg)
						shim := trace.snapshot()[start:]
						assertCompatNoSucceed(t, shim)
						if mode.old {
							legacyHooks, legacyShim = hooks, shim
						} else if name == "v0.1.15" {
							compatM2fSameTraffic(t, "hooks", legacyHooks, hooks)
							compatM2fSameTraffic(t, "shim", legacyShim, shim)
						}
					}
					watchBin, wakeBin := current, currentWake
					if mode.old {
						watchBin, wakeBin = old, oldWake
					}
					compatM2fWatch(t, watchBin, repo, cfgDir, watchSession, watched.ExecutionID, trace)
					compatM2fWake(t, mode, wakeBin, cfgDir, repo, kimiSession, kimi.ExecutionID, trace)
				})
			}
		})
	}
}

// compatM2fRun runs the hook for an event with this input. late describes a hook that reached one of its
// own time limits, which only the real one of v0.1.15 has here.
type compatM2fRun func(event, input string, h Hub) (out Output, late string)

func compatM2fHook(t *testing.T, mode compatM2fMode, old, repo, cfgDir, host string, ancestor func() (proc.Ancestor, error),
	getenv func(string) string, sessions *Sessions, cfg hubclient.Resolved, trace *compatTrace,
) compatM2fRun {
	t.Helper()
	return func(event, input string, h Hub) (Output, string) {
		if mode.old {
			offset := len(trace.settledSnapshot())
			var stdout, stderr bytes.Buffer
			cmd := compatClaudeCommand(t.Context(), old, repo, cfgDir, mode.session, "hook", "--client", shimClient, "--event", event)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(input), &stdout, &stderr
			run, err := compattest.RunHook(cmd, filepath.Join(cfgDir, "hub.token"))
			if err != nil {
				t.Fatalf("v0.1.15 %s: %v\n%s", event, err, &stderr)
			}
			out, late := Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, ""
			// Each of the two hooks sends one request.
			if sent := trace.settledSnapshot()[offset:]; run.Late(len(sent) != 1 || trace.clientCanceled(offset)) {
				late = fmt.Sprintf("the %s hook of v0.1.15 ran for %v, sent %+v and logged %q", event, run.Took, sent, run.Logged)
			}
			return out, late
		}
		if h == nil {
			h = compatClient(getenv, nil)
		}
		findAncestor := ancestor
		if mode.on && event == "PreToolUse" {
			// Give the shell fixture no process tuple so the shim's session
			// remains eligible for exact succession.
			findAncestor = func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }
		}
		return Runner{
			ClientName: shimClient, EventName: event, Stdin: strings.NewReader(input), Hub: h,
			Memory: sessions.memory, Getenv: getenv, Host: func() string { return host },
			Ancestor: findAncestor,
			shellTimeout: func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
				return context.WithCancel(ctx)
			},
			after: never, logAfter: never,
		}.Run(), ""
	}
}

func compatM2fHooks(t *testing.T, name string, mode compatM2fMode, repo, host string,
	seed *hubclient.Client, sessions *Sessions, run compatM2fRun, trace *compatTrace,
) (reg hubclient.SessionResponse, late string) {
	t.Helper()
	input := fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"SessionStart"}`, mode.session, repo)
	out, late := run("SessionStart", input, nil)
	if late != "" {
		return reg, late
	}
	if out.Exit != 0 || !strings.Contains(string(out.Stdout), "Iris handle:") {
		t.Fatalf("ordinary hook registration: exit=%d out=%s stderr=%s", out.Exit, out.Stdout, out.Stderr)
	}
	bound, err := seed.Bind(t.Context(), hubclient.BindRequest{Client: shimClient, Host: host, SessionID: mode.session})
	if err != nil || bound.ExecutionID == "" || bound.Generation != 1 {
		t.Fatalf("ordinary hook did not establish G1: %+v, %v", bound, err)
	}
	combined := mode.session + "-shell"
	input = fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"echo ok"}}`, combined, repo)
	if out, late = run("PreToolUse", input, nil); late != "" {
		return reg, late
	}
	assertAllow(t, ClientClaude, out)
	got := trace.snapshot()
	if len(got) != 2 || got[0].uri != "/v1/sessions" || got[0].status != http.StatusOK ||
		got[1].uri != "/v1/shell/reconcile" || got[1].status != http.StatusOK {
		t.Fatalf("ordinary and combined hooks: %+v", got)
	}

	wantGen := 1
	wantRejection := name == "m1" && !mode.old
	if wantRejection {
		wantGen = 0
	}
	if gen := sessions.memory.Recall(shimClient, combined); gen != wantGen {
		t.Fatalf("combined registration remembered G%d, want G%d", gen, wantGen)
	}
	record, present := m2cReadExact(t, sessions.memory, shimClient, combined)
	wantExact := name == "stage1b" && mode.on
	if present != wantExact || present && (record.Generation != 1 || record.Origin != sessionproof.OriginHook) {
		t.Fatalf("combined registration exact record = %+v, present=%t, want present=%t", record, present, wantExact)
	}
	failures, err := ReadRecentFailures(sessions.tokenPath, 10)
	if err != nil || wantRejection && (len(failures) != 1 || failures[0].Stage != "shell session" || failures[0].Degraded()) ||
		!wantRejection && len(failures) != 0 {
		t.Fatalf("combined registration failures = %+v, %v, want strict rejection=%t", failures, err, wantRejection)
	}
	if wantRejection {
		splitClient := compatClient(func(key string) string {
			switch key {
			case "IRIS_HUB_URL":
				return trace.url
			case "IRIS_TOKEN_FILE":
				return sessions.tokenPath
			default:
				return ""
			}
		}, nil)
		out, _ = run("PreToolUse", input, compatSplitWrapper{c: splitClient})
		assertAllow(t, ClientClaude, out)
		got = trace.snapshot()[2:]
		if len(got) != 2 || got[0].uri != "/v1/sessions" || got[0].status != http.StatusOK ||
			got[1].uri != "/v1/shell/reconcile" || got[1].status != http.StatusOK || sessions.memory.Recall(shimClient, combined) != 1 {
			t.Fatalf("M1 split registration and reconcile: %+v", got)
		}
	}
	return hubclient.SessionResponse{ExecutionID: bound.ExecutionID, Generation: bound.Generation}, ""
}

func compatM2fOptedShim(t *testing.T, mode compatM2fMode, name, hubDir, repo string, cfg hubclient.Resolved,
	sessions *Sessions, resolver *binding.Resolver, reg hubclient.SessionResponse, trace *compatTrace, runHook compatM2fRun,
) {
	t.Helper()
	// Resolver and hook keep the same configuration path when the owner writes
	// a new setting. Give the configuration reads a caller-owned watchdog.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	first := len(trace.snapshot())
	bound, err := resolver.Resolve(ctx, "")
	if err != nil || bound.Rung != 2 || bound.ExecutionID != reg.ExecutionID || bound.Generation != reg.Generation {
		t.Fatalf("opted Rung-2 lookup: %+v, %v", bound, err)
	}
	if err := resolver.Heartbeat(ctx, "shim"); err != nil {
		t.Fatalf("opted heartbeat: %v", err)
	}
	heartbeat := "/v1/executions/" + reg.ExecutionID + "/heartbeat"
	got := trace.snapshot()[first:]
	if len(got) != 2 || got[0].uri != "/v1/bind" || got[0].status != http.StatusOK || !strings.Contains(got[0].body, `"succession_proof":true`) ||
		got[1] != (compatExchange{http.MethodPost, heartbeat, `{"generation":1,"source":"shim","succession_proof":true}`, http.StatusOK}) {
		t.Fatalf("opted lookup and heartbeat: %+v", got)
	}

	db := filepath.Join(hubDir, "iris.db")
	if mode.toggle {
		off := false
		if err := hubclient.UpdateConfig(cfg.ConfigFile, hubclient.FileConfig{Hub: trace.url, SessionSuccession: &off}); err != nil {
			t.Fatal(err)
		}
		// A damaged record would veto ON. The same Resolver renews in OFF mode
		// without consulting its contents, and preserves the legacy wire body.
		const damaged = "damaged execution proof\n"
		proof := executionPath(sessions.memory.name(shimClient, mode.session))
		if err := os.WriteFile(proof, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		start := len(trace.snapshot())
		if err := resolver.Heartbeat(ctx, "shim"); err != nil {
			t.Fatalf("heartbeat after disabling succession: %v", err)
		}
		got = trace.snapshot()[start:]
		want := []compatExchange{{http.MethodPost, heartbeat, `{"generation":1,"source":"shim"}`, http.StatusOK}}
		compatM2fSameTraffic(t, "first heartbeat after disabling succession", want, got)
		input := fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"SessionStart"}`, mode.session, repo)
		out, _ := runHook("SessionStart", input, nil)
		if out.Exit != 0 || !strings.Contains(string(out.Stdout), "Iris handle:") {
			t.Fatalf("hook after disabling succession: %+v", out)
		}
		if raw, err := os.ReadFile(proof); err != nil || string(raw) != damaged {
			t.Fatalf("OFF touched exact proof: %q, %v", raw, err)
		}
		before := compatExecutionIDs(t, db)
		compatForceLeaseDue(t, db, reg.ExecutionID)
		start = len(trace.snapshot())
		if err := resolver.Heartbeat(ctx, "shim"); !binding.IsCode(err, "lost") {
			t.Fatalf("expired OFF heartbeat: %v", err)
		}
		want[0].status = http.StatusConflict
		compatM2fSameTraffic(t, "expired heartbeat after disabling succession", want, trace.snapshot()[start:])
		if after := compatExecutionIDs(t, db); !slices.Equal(after, before) {
			t.Fatalf("disabling succession allocated a successor: before %v, after %v", before, after)
		}
		return
	}

	// Older hubs return an unclassified hook reply, so seed the exact record
	// that would survive a downgrade with this same Execution.
	if _, ok := m2cReadExact(t, sessions.memory, shimClient, mode.session); !ok {
		m2cWriteExact(t, sessions.memory, shimClient, mode.session, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: reg.Generation, ExecutionID: reg.ExecutionID,
		})
	}
	before := compatExecutionIDs(t, db)
	compatForceLeaseDue(t, db, reg.ExecutionID)
	first = len(trace.snapshot())
	err = resolver.Heartbeat(ctx, "shim")
	got = trace.snapshot()[first:]
	successor := name == "m1" || name == "stage1b"
	wantStatus := http.StatusNotFound
	if successor {
		wantStatus = http.StatusOK
	}
	if len(got) != 2 || got[0].uri != heartbeat || got[0].status != http.StatusConflict ||
		got[1].method != http.MethodPost || got[1].uri != "/v1/sessions/succeed/exact" || got[1].status != wantStatus {
		t.Fatalf("expired shim heartbeat and exact route: %+v, heartbeat error: %v", got, err)
	}
	var req hubclient.SucceedRequest
	if e := json.Unmarshal([]byte(got[1].body), &req); e != nil || req.PriorExecutionID != reg.ExecutionID ||
		req.PriorGeneration != reg.Generation || req.SessionID != mode.session || req.ClientPID <= 0 || req.ClientPIDStartMS <= 0 {
		t.Fatalf("exact request lacks preceding pair or process tuple: %+v, %v", req, e)
	}
	after := compatExecutionIDs(t, db)
	if !successor {
		if !binding.IsCode(err, "lost") || hubclient.OlderHub(err) || !slices.Equal(after, before) {
			t.Fatalf("older hub after missing exact route: %v, executions %v (before %v)", err, after, before)
		}
		return
	}
	rec, _ := m2cReadExact(t, sessions.memory, shimClient, mode.session)
	if err != nil || rec.Generation != 2 || rec.Origin != sessionproof.OriginShim || rec.PriorExecutionID != reg.ExecutionID ||
		rec.PriorGeneration != reg.Generation || rec.ExecutionID == reg.ExecutionID {
		t.Fatalf("successor exact record = %+v, heartbeat error = %v", rec, err)
	}
	wantIDs := append(slices.Clone(before), rec.ExecutionID)
	slices.Sort(wantIDs)
	if !slices.Equal(after, wantIDs) {
		t.Fatalf("found executions %v, want %v", after, wantIDs)
	}
	replay, err := resolver.Hub.Succeed(ctx, req)
	if ids := compatExecutionIDs(t, db); err != nil || replay.ExecutionID != rec.ExecutionID || replay.Generation != rec.Generation || !slices.Equal(ids, after) {
		t.Fatalf("replay = %+v, %v, executions %v, want %s G%d and %v", replay, err, ids, rec.ExecutionID, rec.Generation, after)
	}
}

func compatM2fWake(t *testing.T, mode compatM2fMode, wakeBin, dir, repo, kimiSession, execution string, trace *compatTrace) {
	t.Helper()
	// Kimi's process/session lookup uses a hook-bound generation which is
	// independent of the shim's lease expiration and exact succession.
	proof := executionPath(NewSessions(filepath.Join(dir, "hub.token")).memory.name("kimi", kimiSession))
	if !mode.on || mode.toggle {
		if err := os.WriteFile(proof, []byte("damaged execution proof\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := len(trace.snapshot())
	worker := compatStartWakeDriver(t, wakeBin, dir, repo, "kimi", kimiSession)
	got := trace.wait(t, func(got []compatExchange) bool {
		return slices.ContainsFunc(got[start:], func(req compatExchange) bool {
			return req.method == http.MethodGet && strings.HasPrefix(req.uri, "/v1/watch?") &&
				strings.Contains(req.uri, "execution_id="+execution) && req.status == http.StatusSwitchingProtocols
		})
	})[start:]
	worker.stop(t)
	lookup := slices.IndexFunc(got, func(req compatExchange) bool {
		return req.method == http.MethodPost && req.uri == "/v1/bind" && strings.Contains(req.body, `"client":"kimi"`)
	})
	if lookup < 0 || got[lookup].status != http.StatusOK ||
		strings.Contains(got[lookup].body, `"succession_proof":true`) != (mode.on && !mode.toggle) {
		t.Fatalf("Kimi wake lookup: %+v", got)
	}
	assertCompatNoSucceed(t, got)
}

func compatM2fWatch(t *testing.T, bin, repo, dir, session, execution string, trace *compatTrace) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := compatClaudeCommand(ctx, bin, repo, dir, session, "watch", "--client", shimClient)
	start := len(trace.snapshot())
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	trace.wait(t, func(got []compatExchange) bool {
		return slices.ContainsFunc(got[start:], func(req compatExchange) bool {
			return req.method == http.MethodGet && strings.HasPrefix(req.uri, "/v1/watch?") &&
				strings.Contains(req.uri, "execution_id="+execution) && req.status == http.StatusSwitchingProtocols
		})
	})
}

func compatM2fSameTraffic(t *testing.T, surface string, want, got []compatExchange) {
	t.Helper()
	for i := 0; i < max(len(want), len(got)); i++ {
		if i >= len(got) {
			t.Fatalf("%s request %d missing: want %+v", surface, i+1, want[i])
		}
		if i >= len(want) {
			t.Fatalf("%s request %d unexpected: %+v", surface, i+1, got[i])
		}
		if got[i] != want[i] {
			t.Fatalf("%s request %d differs\nwant %+v\n got %+v", surface, i+1, want[i], got[i])
		}
	}
}
