package hook

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestTouchGenerationThrottlesTimeUpdates(t *testing.T) {
	m := newFileMemory(t)
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	m.Remember("claude", "s", 3)
	path := m.name("claude", "s")

	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"recent past", now.Add(-time.Hour)},
		{"recent future", now.Add(time.Hour)},
	} {
		t.Run("RecallGeneration keeps "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(path, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			if gen, err := m.RecallGeneration("claude", "s"); err != nil || gen != 3 {
				t.Fatalf("RecallGeneration = (G%d, %v), want (G3, nil)", gen, err)
			}
			if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(tc.ts) {
				t.Fatalf("mtime changed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), tc.ts, err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"2 days old", now.Add(-48 * time.Hour)},
		{"25 hours in future", now.Add(25 * time.Hour)},
	} {
		t.Run("RecallGeneration refreshes "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(path, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			if gen, err := m.RecallGeneration("claude", "s"); err != nil || gen != 3 {
				t.Fatalf("RecallGeneration = (G%d, %v), want (G3, nil)", gen, err)
			}
			if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(now) {
				t.Fatalf("mtime not refreshed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), now, err)
			}
		})
	}

	t.Run("inspectEvidenceWithTouch and retainGeneration apply the same day window", func(t *testing.T) {
		recent := now.Add(-time.Hour)
		if err := os.Chtimes(path, recent, recent); err != nil {
			t.Fatal(err)
		}
		if snap, err := m.inspectEvidenceWithTouch("claude", "s", time.Time{}, false, false, true); err != nil || snap.Generation != 3 {
			t.Fatalf("inspectEvidenceWithTouch = (%+v, %v)", snap, err)
		}
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(recent) {
			t.Fatalf("inspectEvidenceWithTouch changed recent mtime: got %v, want %v (err=%v)", info.ModTime(), recent, err)
		}
		m.retainGeneration("claude", "s", 3)
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(recent) {
			t.Fatalf("retainGeneration changed recent mtime: got %v, want %v (err=%v)", info.ModTime(), recent, err)
		}

		old := now.Add(-48 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		if snap, err := m.inspectEvidenceWithTouch("claude", "s", time.Time{}, false, false, true); err != nil || snap.Generation != 3 {
			t.Fatalf("inspectEvidenceWithTouch(old) = (%+v, %v)", snap, err)
		}
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(now) {
			t.Fatalf("inspectEvidenceWithTouch did not refresh 2-day-old mtime: got %v, want %v (err=%v)", info.ModTime(), now, err)
		}

		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		m.retainGeneration("claude", "s", 3)
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(now) {
			t.Fatalf("retainGeneration did not refresh 2-day-old mtime: got %v, want %v (err=%v)", info.ModTime(), now, err)
		}
	})
}

type shellRevisionHub struct {
	scriptHub
	onReconcile func(hubclient.ShellSessionRequest) (hubclient.ShellResponse, error)
	onRegister  func(hubclient.SessionRequest) (hubclient.SessionResponse, error)
}

func (h shellRevisionHub) Reconcile(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
	return hubclient.CheckResponse{}, nil
}

func (h shellRevisionHub) ReconcileSession(_ context.Context, req hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	if h.onReconcile != nil {
		return h.onReconcile(req)
	}
	return hubclient.ShellResponse{Session: hubclient.SessionResponse{ExecutionID: "ex", Generation: 1}}, nil
}

func (h shellRevisionHub) RegisterSession(_ context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	if h.onRegister != nil {
		return h.onRegister(req)
	}
	return hubclient.SessionResponse{ExecutionID: "ex", Generation: 1}, nil
}

func TestToldRevisionSkippedWhereUnusedAndKeptWhereUsed(t *testing.T) {
	root := gitRepo(t)
	countLockOpens := func(t *testing.T, lockPath string) *atomic.Int64 {
		t.Helper()
		var opens atomic.Int64
		orig := openSessionsLock
		t.Cleanup(func() { openSessionsLock = orig })
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if path == lockPath {
				opens.Add(1)
			}
			return orig(path, flags, perm)
		}
		return &opens
	}
	noStatus := func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
		return map[string]string{}, nil
	}
	fixedRepo := func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil }

	t.Run("shell events without tool attention context never take the lock for toldRevision", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			client  Client
			event   string
			payload string
		}{
			{
				name: "claude PostToolUseFailure", client: ClientClaude, event: "PostToolUseFailure",
				payload: `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"false"}}`,
			},
			{
				name: "codex PostToolUseFailure", client: ClientCodex, event: "PostToolUseFailure",
				payload: `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"false"}}`,
			},
			{
				name: "copilot postToolUse", client: ClientCopilot, event: "postToolUse",
				payload: `{"sessionId":"s","cwd":` + quote(root) + `,"toolName":"bash","toolArgs":{"command":"echo hi"}}`,
			},
			{
				name: "cursor afterShellExecution", client: ClientCursor, event: "afterShellExecution",
				payload: `{"conversation_id":"s","session_id":"s","cwd":` + quote(root) + `,"command":"echo hi"}`,
			},
			{
				name: "antigravity post_tool_use", client: ClientAntigravity, event: "post_tool_use",
				payload: `{"conversationId":"s","workspacePaths":[` + quote(root) + `],"toolCall":{"name":"run_command","args":{"CommandLine":"echo hi"}}}`,
			},
			{
				name: "grok PostToolUse", client: ClientGrok, event: "PostToolUse",
				payload: `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"echo hi"}}`,
			},
			{
				name: "kimi PostToolUse", client: ClientKimi, event: "PostToolUse",
				payload: `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Shell","tool_input":{"command":"echo hi"}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ev, err := Decode(tc.client, tc.event, []byte(tc.payload))
				if err != nil || !shellEvent(ev) {
					t.Fatalf("payload did not decode to a shell event: ev=%+v err=%v", ev, err)
				}
				m := newFileMemory(t)
				opens := countLockOpens(t, filepath.Join(m.dir, sessionsLock))
				var opensBeforeHub int64 = -1
				hub := shellRevisionHub{
					onReconcile: func(hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
						opensBeforeHub = opens.Load()
						return hubclient.ShellResponse{
							Session:       hubclient.SessionResponse{ExecutionID: "ex", Generation: 0},
							CheckResponse: hubclient.CheckResponse{Attention: ptr(pending(10, 1, 0))},
						}, nil
					},
				}
				r := Runner{
					ClientName:    string(tc.client),
					EventName:     tc.event,
					Stdin:         strings.NewReader(tc.payload),
					Hub:           hub,
					Memory:        m,
					Getenv:        failureEnv(t),
					Find:          fixedRepo,
					Status:        noStatus,
					ShellDeadline: time.Second,
					after:         never,
					logAfter:      never,
				}
				if tc.client == ClientGrok {
					r.Ancestor = grokAncestor(4242, 1700000000000, "grok")
				}
				out := r.Run()
				if out.Exit != 0 {
					t.Fatalf("exit %d: %s", out.Exit, out.Stderr)
				}
				// Fresh OFF-mode non-PreTool shell skips preInspect when no files exist, and
				// returning Generation 0 skips Remember, so zero lock opens proves toldRevision
				// and attentionNote never took the lock.
				if opensBeforeHub != 0 || opens.Load() != 0 {
					t.Fatalf("event took sessions lock: beforeHub=%d total=%d", opensBeforeHub, opens.Load())
				}
			})
		}
	})

	t.Run("shell PreToolUse skips toldRevision even for Claude and Codex", func(t *testing.T) {
		for _, client := range []Client{ClientClaude, ClientCodex} {
			t.Run(string(client), func(t *testing.T) {
				env := failureEnv(t)
				m := sessionsFor(env)
				release, err := m.lock(hookLockBudget)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				m.pause = func(d time.Duration) {
					// Fail the first blocked lock wait immediately.
				}
				clock := time.Unix(1_750_000_000, 0)
				m.mono = func() time.Time {
					now := clock
					clock = clock.Add(hookLockBudget)
					return now
				}
				payload := `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"echo hi"}}`
				hub := shellRevisionHub{}
				out := Runner{
					ClientName:    string(client),
					EventName:     "PreToolUse",
					Stdin:         strings.NewReader(payload),
					Hub:           hub,
					Memory:        m,
					Getenv:        env,
					Find:          fixedRepo,
					Status:        noStatus,
					ShellDeadline: time.Second,
					after:         never,
					logAfter:      never,
				}.Run()
				assertAllow(t, client, out)
				fails, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10)
				if err != nil || len(fails) != 1 || fails[0].Stage != "shell session" {
					t.Fatalf("expected only mandatory shell session lock failure (no toldRevision stageSessionFiles entry), got %+v err=%v", fails, err)
				}
			})
		}
	})

	t.Run("root SubagentStart skips toldRevision and takes no lock when no proof exists", func(t *testing.T) {
		start, ev := subagentStart(t, ClientClaude, root)
		if ev.Kind != KindSubagentStart || ev.ParentSessionID != "" {
			t.Fatalf("unexpected subagent event: %+v", ev)
		}
		m := newFileMemory(t)
		opens := countLockOpens(t, filepath.Join(m.dir, sessionsLock))
		var opensBeforeHub int64 = -1
		hub := shellRevisionHub{
			onRegister: func(hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				opensBeforeHub = opens.Load()
				return hubclient.SessionResponse{ExecutionID: "ex", Generation: 0, Attention: pending(7, 1, 0)}, nil
			},
		}
		out := Runner{
			ClientName: "claude",
			EventName:  "SubagentStart",
			Stdin:      bytes.NewReader(start),
			Hub:        hub,
			Memory:     m,
			Getenv:     failureEnv(t),
			Find:       fixedRepo,
			after:      never,
			logAfter:   never,
		}.Run()
		if out.Exit != 0 {
			t.Fatalf("exit %d: %s", out.Exit, out.Stderr)
		}
		if opensBeforeHub != 0 || opens.Load() != 0 {
			t.Fatalf("root SubagentStart took sessions lock: beforeHub=%d total=%d", opensBeforeHub, opens.Load())
		}
	})

	t.Run("Grok SubagentStart with own session still reads toldRevision before hub", func(t *testing.T) {
		start, child := subagentStart(t, ClientGrok, root)
		if child.ParentSessionID == "" {
			t.Fatalf("expected Grok subagent with parent session: %+v", child)
		}
		m := newFileMemory(t)
		if err := m.updateAttention(string(ClientGrok), child.SessionID, func(s *toldState) bool {
			s.tell(hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 200}, 1000)
			return true
		}); err != nil {
			t.Fatal(err)
		}
		opens := countLockOpens(t, filepath.Join(m.dir, sessionsLock))
		var opensBeforeHub int64 = -1
		restored := hubclient.Attention{
			Unread:    1,
			HighWater: 50,
			Identity:  hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 10},
		}
		hub := shellRevisionHub{
			onRegister: func(hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				opensBeforeHub = opens.Load()
				return hubclient.SessionResponse{ExecutionID: "ex", Generation: 0, Attention: restored}, nil
			},
		}
		out := Runner{
			ClientName: "grok",
			EventName:  "SubagentStart",
			Stdin:      bytes.NewReader(start),
			Hub:        hub,
			Memory:     m,
			Getenv:     failureEnv(t),
			Find:       fixedRepo,
			Ancestor:   grokAncestor(4242, 1700000000000, "grok"),
			after:      never,
			logAfter:   never,
		}.Run()
		if out.Exit != 0 {
			t.Fatalf("exit %d: %s", out.Exit, out.Stderr)
		}
		if opensBeforeHub == 0 {
			t.Fatal("Grok SubagentStart did not read toldRevision before asking the hub")
		}
		if told := toldOf(m, ClientGrok, child.SessionID); told.Cursor != 10 {
			t.Fatalf("Grok SubagentStart did not detect restore from pre-hub toldRevision: %+v", told)
		}
	})

	t.Run("Claude and Codex PostToolUse shell still read toldRevision before hub", func(t *testing.T) {
		for _, client := range []Client{ClientClaude, ClientCodex} {
			t.Run(string(client), func(t *testing.T) {
				m := newFileMemory(t)
				if err := m.updateAttention(string(client), "s", func(s *toldState) bool {
					s.tell(hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 200}, 1000)
					return true
				}); err != nil {
					t.Fatal(err)
				}
				opens := countLockOpens(t, filepath.Join(m.dir, sessionsLock))
				var opensBeforeHub int64 = -1
				restored := hubclient.Attention{
					Unread:    1,
					HighWater: 50,
					Identity:  hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 10},
				}
				hub := shellRevisionHub{
					onReconcile: func(hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
						opensBeforeHub = opens.Load()
						return hubclient.ShellResponse{
							Session:       hubclient.SessionResponse{ExecutionID: "ex", Generation: 0},
							CheckResponse: hubclient.CheckResponse{Attention: &restored},
						}, nil
					},
				}
				payload := `{"session_id":"s","cwd":` + quote(root) + `,"tool_name":"Bash","tool_input":{"command":"echo hi"}}`
				out := Runner{
					ClientName:    string(client),
					EventName:     "PostToolUse",
					Stdin:         strings.NewReader(payload),
					Hub:           hub,
					Memory:        m,
					Getenv:        failureEnv(t),
					Find:          fixedRepo,
					Status:        noStatus,
					ShellDeadline: time.Second,
					after:         never,
					logAfter:      never,
				}.Run()
				if out.Exit != 0 {
					t.Fatalf("exit %d: %s", out.Exit, out.Stderr)
				}
				if opensBeforeHub == 0 {
					t.Fatalf("%s PostToolUse shell did not read toldRevision before asking the hub", client)
				}
				if !strings.Contains(string(out.Stdout), "1 unread message") {
					t.Fatalf("%s PostToolUse shell did not announce restored attention: %s", client, out.Stdout)
				}

				// If another hook advances told state while the hub call is in flight,
				// the pre-hub revision prevents a stale reply from looking like a restore.
				staleReply := hubclient.Attention{
					Unread:    1,
					HighWater: 50,
					Identity:  hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 5},
				}
				racedHub := shellRevisionHub{
					onReconcile: func(hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
						if err := m.updateAttention(string(client), "s", func(s *toldState) bool {
							s.tell(hubclient.Identity{Known: true, Pending: true, Stream: testStream, Cursor: 300}, 2000)
							return true
						}); err != nil {
							t.Errorf("concurrent told update failed: %v", err)
						}
						return hubclient.ShellResponse{
							Session:       hubclient.SessionResponse{ExecutionID: "ex", Generation: 0},
							CheckResponse: hubclient.CheckResponse{Attention: &staleReply},
						}, nil
					},
				}
				racedOut := Runner{
					ClientName:    string(client),
					EventName:     "PostToolUse",
					Stdin:         strings.NewReader(payload),
					Hub:           racedHub,
					Memory:        m,
					Getenv:        failureEnv(t),
					Find:          fixedRepo,
					Status:        noStatus,
					ShellDeadline: time.Second,
					after:         never,
					logAfter:      never,
				}.Run()
				if strings.Contains(string(racedOut.Stdout), "unread message") || toldOf(m, client, "s").Cursor != 300 {
					t.Fatalf("%s PostToolUse shell misread a raced reply as a restore: out=%s told=%+v", client, racedOut.Stdout, toldOf(m, client, "s"))
				}
			})
		}
	})
}

func TestConsumeWakePreparesTempOutsideLockAndCleansUp(t *testing.T) {
	t.Run("non-matching prompt creates no temporary file", func(t *testing.T) {
		m := newFileMemory(t)
		writeWake(t, m, "codex", "s", wakeFile("wake-msg", 0))
		spy := m
		restrictCalls := 0
		spy.restrict = func(p string) error {
			restrictCalls++
			return config.OwnerOnly(p)
		}
		if err := spy.consumeWake("codex", "s", "ordinary user prompt"); err != nil {
			t.Fatal(err)
		}
		if restrictCalls != 0 {
			t.Fatalf("read-only consumeWake called restrict %d times, want 0", restrictCalls)
		}
	})

	t.Run("matching prompt prepares temp before taking lock", func(t *testing.T) {
		m := newFileMemory(t)
		writeWake(t, m, "codex", "s", wakeFile("wake-msg", 0))
		var prepared string
		checked := m
		checked.restrict = func(p string) error {
			if p != m.dir {
				unlock, err := m.lock(0)
				if err != nil {
					t.Fatalf("sessions lock was held while preparing consumeWake temp file: %v", err)
				}
				unlock()
				prepared = p
			}
			return config.OwnerOnly(p)
		}
		if err := checked.consumeWake("codex", "s", "wake-msg"); err != nil {
			t.Fatal(err)
		}
		if prepared == "" {
			t.Fatal("consumeWake did not prepare a temporary file")
		}
		if newestAttempt(wakeOf(t, m, "s"))["consumed_ms"] == nil {
			t.Fatal("wake was not marked consumed")
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("consumeWake left temporary files: %v, %v", temps, err)
		}
	})

	t.Run("temp file removed when phase 2 lock misses or wake is consumed concurrently", func(t *testing.T) {
		for _, concurrentConsume := range []bool{false, true} {
			name := "lock timeout"
			if concurrentConsume {
				name = "concurrent consume"
			}
			t.Run(name, func(t *testing.T) {
				m := newFileMemory(t)
				writeWake(t, m, "codex", "s", wakeFile("wake-msg", 0))
				clock := time.Unix(1_750_000_000, 0)
				var prepared string
				var release func()
				tested := m
				tested.mono = func() time.Time { return clock }
				tested.pause = func(d time.Duration) { clock = clock.Add(d) }
				tested.restrict = func(p string) error {
					if err := config.OwnerOnly(p); err != nil {
						return err
					}
					if p != m.dir {
						prepared = p
						if concurrentConsume {
							if err := m.consumeWake("codex", "s", "wake-msg"); err != nil {
								t.Fatalf("concurrent consumeWake failed: %v", err)
							}
						} else {
							var err error
							release, err = m.lock(0)
							if err != nil {
								t.Fatalf("could not hold lock after temp prep: %v", err)
							}
						}
					}
					return nil
				}
				err := tested.consumeWake("codex", "s", "wake-msg")
				if release != nil {
					release()
				}
				if concurrentConsume {
					if err != nil {
						t.Fatalf("concurrent consumeWake returned error: %v", err)
					}
				} else if !errors.Is(err, failSessionsLock) {
					t.Fatalf("contended consumeWake = %v, want failSessionsLock", err)
				}
				if prepared == "" {
					t.Fatal("temp file was never prepared")
				}
				if _, statErr := os.Stat(prepared); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("unused consumeWake temp file was not removed: %v", statErr)
				}
			})
		}
	})
}

func TestScanAntigravityWakeSessionPreparesTempOutsideLockAndCleansUp(t *testing.T) {
	const convID = "e28a6164-6409-4810-b8ee-df8202a16a0b"
	now := time.Unix(1_750_000_000, 0)

	t.Run("read-only scan with no progress creates no temporary file", func(t *testing.T) {
		_, tokenPath, _ := agyTestEnv(t)
		tr := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(tr, []byte(`{"step_index":1}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewSessions(tokenPath)
		writeWakeTestDoc(t, s.WakePath("antigravity", convID), []map[string]any{{
			"id":      "att-1",
			"message": "wake-msg",
			"scan":    map[string]any{"transcript_path": tr},
		}})
		if _, _, err := ScanAntigravityWakeSession(s, convID, tr, now, time.Second); err != nil {
			t.Fatal(err)
		}
		restrictCalls := 0
		s.memory.restrict = func(p string) error {
			restrictCalls++
			return config.OwnerOnly(p)
		}
		if consumed, hasMore, err := ScanAntigravityWakeSession(s, convID, tr, now, time.Second); consumed || hasMore || err != nil {
			t.Fatalf("second scan = (%v, %v, %v), want (false, false, nil)", consumed, hasMore, err)
		}
		if restrictCalls != 0 {
			t.Fatalf("read-only scan called restrict %d times, want 0", restrictCalls)
		}
	})

	t.Run("writing scan prepares temp before taking lock", func(t *testing.T) {
		_, tokenPath, _ := agyTestEnv(t)
		tr := filepath.Join(t.TempDir(), "t.jsonl")
		wakeLine := makeAgySystemStep(t, "SYSTEM", "SYSTEM_MESSAGE", convID, "wake-msg", true)
		if err := os.WriteFile(tr, []byte(wakeLine), 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewSessions(tokenPath)
		writeWakeTestDoc(t, s.WakePath("antigravity", convID), []map[string]any{{
			"id":      "att-1",
			"message": "wake-msg",
			"scan":    map[string]any{"transcript_path": tr},
		}})
		var prepared string
		s.memory.restrict = func(p string) error {
			if p != s.Dir() {
				unlock, err := s.Lock(0)
				if err != nil {
					t.Fatalf("sessions lock was held while preparing scan temp file: %v", err)
				}
				unlock()
				prepared = p
			}
			return config.OwnerOnly(p)
		}
		consumed, hasMore, err := ScanAntigravityWakeSession(s, convID, tr, now, time.Second)
		if err != nil || !consumed || hasMore {
			t.Fatalf("ScanAntigravityWakeSession = (%v, %v, %v), want (true, false, nil)", consumed, hasMore, err)
		}
		if prepared == "" {
			t.Fatal("scan did not prepare a temporary file")
		}
		if temps, err := filepath.Glob(filepath.Join(s.Dir(), ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("scan left temporary files: %v, %v", temps, err)
		}
	})

	t.Run("temp file removed when lock misses or attempt closes before publish", func(t *testing.T) {
		for _, concurrentClose := range []bool{false, true} {
			name := "lock timeout"
			if concurrentClose {
				name = "concurrent close"
			}
			t.Run(name, func(t *testing.T) {
				_, tokenPath, _ := agyTestEnv(t)
				tr := filepath.Join(t.TempDir(), "t.jsonl")
				if err := os.WriteFile(tr, []byte(`{"step_index":1}`+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				s := NewSessions(tokenPath)
				wakePath := s.WakePath("antigravity", convID)
				writeWakeTestDoc(t, wakePath, []map[string]any{{
					"id":      "att-1",
					"message": "wake-msg",
					"scan":    map[string]any{"transcript_path": tr},
				}})
				var prepared string
				var release func()
				s.memory.restrict = func(p string) error {
					if err := config.OwnerOnly(p); err != nil {
						return err
					}
					if p != s.Dir() {
						prepared = p
						if concurrentClose {
							writeWakeTestDoc(t, wakePath, []map[string]any{{
								"id":          "att-1",
								"message":     "wake-msg",
								"consumed_ms": now.UnixMilli(),
							}})
						} else {
							var err error
							release, err = s.Lock(0)
							if err != nil {
								t.Fatalf("could not hold lock after temp prep: %v", err)
							}
						}
					}
					return nil
				}
				consumed, hasMore, err := ScanAntigravityWakeSession(s, convID, tr, now, 0)
				if release != nil {
					release()
				}
				if concurrentClose {
					if consumed || hasMore || err != nil {
						t.Fatalf("concurrent close = (%v, %v, %v), want (false, false, nil)", consumed, hasMore, err)
					}
				} else if !errors.Is(err, failSessionsLock) {
					t.Fatalf("contended scan = %v, want failSessionsLock", err)
				}
				if prepared == "" {
					t.Fatal("scan did not prepare a temporary file")
				}
				if _, statErr := os.Stat(prepared); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("unused scan temp file was not removed: %v", statErr)
				}
			})
		}
	})
}
