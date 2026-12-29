package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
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

func TestEvidenceHubReserveAndWaitBudget(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)

	for _, tc := range []struct {
		name        string
		deadline    time.Time
		wantReserve time.Duration
		wantWait    time.Duration
	}{
		{
			name:        "no deadline gets 500 ms wait and zero reserve",
			deadline:    time.Time{},
			wantReserve: 0,
			wantWait:    evidenceLockWait,
		},
		{
			name:        "1.5 s client hook deadline caps reserve at 400 ms and wait at 500 ms",
			deadline:    now.Add(DefaultDeadline),
			wantReserve: maxEvidenceHubReserve,
			wantWait:    evidenceLockWait,
		},
		{
			name:        "1 s remote shell deadline reserves one third and caps wait at 500 ms",
			deadline:    now.Add(RemoteReconcileDeadline),
			wantReserve: RemoteReconcileDeadline / 3,
			wantWait:    evidenceLockWait,
		},
		{
			name:        "300 ms local shell deadline reserves 100 ms and waits 200 ms",
			deadline:    now.Add(ReconcileDeadline),
			wantReserve: 100 * time.Millisecond,
			wantWait:    200 * time.Millisecond,
		},
		{
			name:        "75 ms remaining gives 50 ms wait while keeping full 25 ms reserve",
			deadline:    now.Add(75 * time.Millisecond),
			wantReserve: 25 * time.Millisecond,
			wantWait:    hookLockBudget,
		},
		{
			name:        "60 ms remaining keeps full 20 ms reserve instead of 50 ms floor",
			deadline:    now.Add(60 * time.Millisecond),
			wantReserve: 20 * time.Millisecond,
			wantWait:    40 * time.Millisecond,
		},
		{
			name:        "30 ms remaining keeps full 10 ms reserve",
			deadline:    now.Add(30 * time.Millisecond),
			wantReserve: 10 * time.Millisecond,
			wantWait:    20 * time.Millisecond,
		},
		{
			name:        "zero remaining expires immediately",
			deadline:    now,
			wantReserve: 0,
			wantWait:    0,
		},
		{
			name:        "past deadline has zero reserve and stays expired",
			deadline:    now.Add(-10 * time.Millisecond),
			wantReserve: 0,
			wantWait:    -10 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotReserve := evidenceHubReserve(now, tc.deadline)
			if gotReserve != tc.wantReserve {
				t.Fatalf("evidenceHubReserve = %v, want %v", gotReserve, tc.wantReserve)
			}
			mode := evidenceWait(now, tc.deadline)
			gotWait := mode.holdDeadline.Sub(now)
			if gotWait != tc.wantWait {
				t.Fatalf("evidenceWait duration = %v, want %v", gotWait, tc.wantWait)
			}
			if !tc.deadline.IsZero() && mode.holdDeadline.After(tc.deadline) {
				t.Fatalf("evidenceWait %v exceeded caller deadline %v", mode.holdDeadline, tc.deadline)
			}
			if !tc.deadline.IsZero() && tc.deadline.Sub(mode.holdDeadline) < gotReserve {
				t.Fatalf("evidenceWait left %v, less than reserve %v", tc.deadline.Sub(mode.holdDeadline), gotReserve)
			}
		})
	}
}

func TestEvidenceWaitLimitIncludesDirectoryLookup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		callerLimit time.Duration
		lookupTime  time.Duration
	}{
		{"hub reserve", ReconcileDeadline, 200 * time.Millisecond},
		{"wait cap", RemoteReconcileDeadline, evidenceLockWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFileMemory(t)
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			now := start
			m.mono = func() time.Time { return now }
			lstat, open := lstatSessionFile, openSessionsLock
			t.Cleanup(func() { lstatSessionFile, openSessionsLock = lstat, open })
			lstatSessionFile = func(path string) (os.FileInfo, error) {
				info, err := lstat(path)
				if path == m.dir {
					now = start.Add(tc.lookupTime)
				}
				return info, err
			}
			lockOpened := false
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				lockOpened = true
				return open(path, flags, perm)
			}
			_, err := m.inspectEvidenceDeadline("claude", "slow-lookup", start.Add(tc.callerLimit), true, false)
			if !errors.Is(err, failSessionsLock) || lockOpened {
				t.Fatalf("inspection = %v, lock opened = %t after %s lookup", err, lockOpened, tc.lookupTime)
			}
		})
	}
}

func TestEvidenceLockGrantedAfter200msStillGivesClaim(t *testing.T) {
	t.Run("PreToolUse edit hook takes claim after 200 ms waits on both evidence locks", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		m := sessionsFor(getenv)
		// Place the fake clock in the future so context.WithDeadline carries the exact
		// caller deadline without firing on wall time during the test.
		start := time.Now().Add(time.Hour)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "s-200ms", 2)
		m2cWriteExact(t, m, "claude", "s-200ms", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(2),
		})

		const waitBeforeGrant = 200 * time.Millisecond
		var (
			release      func()
			waitedInStep time.Duration
			totalWaited  time.Duration
		)
		holdLock := func() {
			unlock, err := m.lock(0)
			if err != nil {
				t.Fatalf("hold sessions lock: %v", err)
			}
			release = sync.OnceFunc(unlock)
			waitedInStep = 0
		}
		t.Cleanup(func() {
			if release != nil {
				release()
			}
		})
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waitedInStep += d
			totalWaited += d
			if release != nil && waitedInStep >= waitBeforeGrant {
				release()
				release = nil
			}
		}

		holdLock()
		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				// Contend finalAdmitAndPublish for another 200 ms after registration.
				holdLock()
				return m2cClassifiedSession(m2cExecID(2), 2, m2cExecID(1), "hook", "stale_retry", true), nil
			},
			filesFunc: func(context.Context, hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
				return hubclient.TouchResponse{Action: "deny", Message: "claimed by peer"}, nil
			},
		}
		target := filepath.Join(root, "a.go")
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":"s-200ms","cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, root, target)),
			Hub:        h,
			Memory:     m,
			Getenv:     successionProfile(t, getenv, true),
			Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:        m.mono,
			logAfter:   never,
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), start.Add(DefaultDeadline))
		defer cancel()
		state := &runState{stage: "read"}
		out := r.execute(ctx, state)
		if out.Exit != 0 || !strings.Contains(string(out.Stdout), "claimed by peer") {
			t.Fatalf("edit hook did not enforce Touch claim after 200 ms lock waits: exit=%d stdout=%s stderr=%s", out.Exit, out.Stdout, out.Stderr)
		}
		if _, err := state.snapshot(); err != nil {
			t.Fatalf("unexpected hook failure: %v", err)
		}
		if totalWaited != 2*waitBeforeGrant {
			t.Fatalf("total fake wait = %v, want %v", totalWaited, 2*waitBeforeGrant)
		}
		if !slices.Contains(h.trace, "touch_files:id="+m2cExecID(2)+":gen=2") {
			t.Fatalf("TouchFiles did not run: %v", h.trace)
		}
	})

	t.Run("MCP Sessions.InspectEvidence succeeds when lock is granted after 200 ms", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			deadline time.Duration
		}{
			{"with 1.5 s deadline", DefaultDeadline},
			{"without deadline", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tokenPath := filepath.Join(t.TempDir(), "hub.token")
				start := time.Unix(1_750_000_000, 0)
				now := start
				s := NewTestSessions(tokenPath, func() time.Time { return now }, nil)
				s.memory.now = func() time.Time { return now }
				s.memory.Remember("claude", "mcp-200ms", 2)
				m2cWriteExact(t, s.memory, "claude", "mcp-200ms", sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 2, ExecutionID: m2cExecID(12),
				})
				unlock, err := s.Lock(0)
				if err != nil {
					t.Fatal(err)
				}
				release := sync.OnceFunc(unlock)
				t.Cleanup(release)
				var waited time.Duration
				s.SetLockPause(func(d time.Duration) {
					now = now.Add(d)
					waited += d
					if waited >= 200*time.Millisecond {
						release()
					}
				})
				var callerDeadline time.Time
				if tc.deadline > 0 {
					callerDeadline = start.Add(tc.deadline)
				}
				snap, err := s.InspectEvidence("claude", "mcp-200ms", callerDeadline, true, false)
				if err != nil || snap.Generation != 2 || snap.Record.ExecutionID != m2cExecID(12) {
					t.Fatalf("InspectEvidence = (%+v, %v), want G2/%s", snap, err, m2cExecID(12))
				}
				if waited != 200*time.Millisecond {
					t.Fatalf("waited = %v, want 200ms", waited)
				}
			})
		}
	})
}

func TestEvidenceWaitCapsAndNoSecondTryWhenWaitRunsOut(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		wantWait time.Duration
	}{
		{"300 ms local shell deadline", ReconcileDeadline, 200 * time.Millisecond},
		{"1 s remote shell deadline", RemoteReconcileDeadline, evidenceLockWait},
		{"1.5 s client hook deadline", DefaultDeadline, evidenceLockWait},
		{"no deadline", 0, evidenceLockWait},
	} {
		t.Run("InspectEvidence_"+tc.name, func(t *testing.T) {
			tokenPath := filepath.Join(t.TempDir(), "hub.token")
			start := time.Unix(1_750_000_000, 0)
			now := start
			s := NewTestSessions(tokenPath, func() time.Time { return now }, nil)
			s.memory.now = func() time.Time { return now }
			s.memory.Remember("claude", "cap", 2)
			unlock, err := s.Lock(0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			var waited time.Duration
			s.SetLockPause(func(d time.Duration) {
				now = now.Add(d)
				waited += d
			})
			lockPath := filepath.Join(s.Dir(), sessionsLock)
			origOpen := openSessionsLock
			t.Cleanup(func() { openSessionsLock = origOpen })
			opens := 0
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				if path == lockPath {
					opens++
				}
				return origOpen(path, flags, perm)
			}
			var callerDeadline time.Time
			if tc.deadline > 0 {
				callerDeadline = start.Add(tc.deadline)
			}
			if _, err := s.InspectEvidence("claude", "cap", callerDeadline, true, false); !errors.Is(err, failSessionsLock) {
				t.Fatalf("InspectEvidence = %v, want failSessionsLock", err)
			}
			if waited != tc.wantWait {
				t.Fatalf("wait cap = %v, want %v", waited, tc.wantWait)
			}
			if opens != 1 {
				t.Fatalf("lock opens = %d, want 1 (no second try when wait runs out)", opens)
			}
		})
	}

	t.Run("finalInspectAndPublishON stops at cap with no second try when wait runs out", func(t *testing.T) {
		getenv := failureEnv(t)
		m := sessionsFor(getenv)
		start := time.Unix(1_750_000_000, 0)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "cap-final", 2)
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var waited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
		}
		lockPath := filepath.Join(m.dir, sessionsLock)
		origOpen := openSessionsLock
		t.Cleanup(func() { openSessionsLock = origOpen })
		opens := 0
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if path == lockPath {
				opens++
			}
			return origOpen(path, flags, perm)
		}
		state := &runState{stage: "session"}
		a := &registrationAttempt{
			state:             state,
			mem:               m,
			files:             m,
			hasFiles:          true,
			client:            "claude",
			session:           "cap-final",
			stage:             "session",
			successionEnabled: true,
			admitted:          true,
			admittedGen:       2,
			executionID:       m2cExecID(2),
			classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
		}
		if ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline)); ok || !errors.Is(err, failSessionsLock) {
			t.Fatalf("finalInspectAndPublishON = (%t, %v), want (false, failSessionsLock)", ok, err)
		}
		if waited != evidenceLockWait {
			t.Fatalf("wait cap = %v, want %v", waited, evidenceLockWait)
		}
		if opens != 1 {
			t.Fatalf("lock opens = %d, want 1 (no second try when wait runs out)", opens)
		}
	})
}

func TestEvidenceHoldStartsAtLockGrant(t *testing.T) {
	t.Run("inspectEvidence gets full 50 ms hold after a 200 ms wait", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "grant-read", 2)
		m2cWriteExact(t, m, "claude", "grant-read", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(21),
		})
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		t.Cleanup(release)
		var waited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
			if waited >= 200*time.Millisecond {
				release()
			}
		}
		prefix := m.name("claude", "grant-read")
		origGenOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origGenOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			if path == prefix {
				// Spend 40 ms inside the hold (240 ms after entry, 40 ms after grant).
				now = now.Add(40 * time.Millisecond)
			}
			return origGenOpen(path)
		}
		snap, err := m.inspectEvidenceDeadline("claude", "grant-read", start.Add(DefaultDeadline), true, false)
		if err != nil || snap.Generation != 2 || snap.Record.ExecutionID != m2cExecID(21) {
			t.Fatalf("inspectEvidenceDeadline = (%+v, %v), want G2/%s", snap, err, m2cExecID(21))
		}
		if waited != 200*time.Millisecond {
			t.Fatalf("waited = %v, want 200ms", waited)
		}
	})

	t.Run("finalInspectAndPublishON gets full 50 ms hold after a 200 ms wait", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "grant-final", 1)
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		t.Cleanup(release)
		var waited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
			if waited >= 200*time.Millisecond {
				release()
			}
		}
		prefix := m.name("claude", "grant-final")
		origGenOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origGenOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			if path == prefix {
				now = now.Add(40 * time.Millisecond)
			}
			return origGenOpen(path)
		}
		a := &registrationAttempt{
			state:             &runState{stage: "session"},
			mem:               m,
			files:             m,
			hasFiles:          true,
			client:            "claude",
			session:           "grant-final",
			stage:             "session",
			successionEnabled: true,
			admitted:          true,
			admittedGen:       2,
			executionID:       m2cExecID(22),
			classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
		}
		if ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline)); !ok || err != nil {
			t.Fatalf("finalInspectAndPublishON = (%t, %v), want (true, nil)", ok, err)
		}
		if rec, ok := m2cReadExact(t, m, "claude", "grant-final"); !ok || rec.Generation != 2 || rec.ExecutionID != m2cExecID(22) {
			t.Fatalf("exact record = (%+v, %t)", rec, ok)
		}
	})

	t.Run("hold still ends at caller deadline when less than 50 ms remain at grant", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "grant-cap", 2)
		m2cWriteExact(t, m, "claude", "grant-cap", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(23),
		})
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		t.Cleanup(release)
		var waited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
			if waited >= 40*time.Millisecond {
				release()
			}
		}
		prefix := m.name("claude", "grant-cap")
		origGenOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origGenOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			if path == prefix {
				// 30 ms into the hold hits the 70 ms caller deadline, before 50 ms from grant.
				now = now.Add(30 * time.Millisecond)
			}
			return origGenOpen(path)
		}
		if _, err := m.inspectEvidenceDeadline("claude", "grant-cap", start.Add(70*time.Millisecond), true, false); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("inspectEvidenceDeadline = %v, want ErrDeadlineExceeded at caller deadline", err)
		}
	})
}

func TestEvidenceHoldExpiryDoesNotRepeat(t *testing.T) {
	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		t.Run(pathKind, func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			now := start
			m.now = func() time.Time { return now }
			m.mono = func() time.Time { return now }
			session := "hold-expiry-once-" + pathKind
			m.Remember("claude", session, 1)
			m2cWriteExact(t, m, "claude", session, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 1, ExecutionID: m2cExecID(29),
			})
			lockPath := filepath.Join(m.dir, sessionsLock)
			origLockOpen, origExactOpen := openSessionsLock, exactRecordOpen
			t.Cleanup(func() {
				openSessionsLock = origLockOpen
				exactRecordOpen = origExactOpen
			})
			opens := 0
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				f, err := origLockOpen(path, flags, perm)
				if path == lockPath && err == nil {
					opens++
				}
				return f, err
			}
			exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
				now = now.Add(hookLockBudget)
				return origExactOpen(path, expected)
			}
			var stepErr error
			if pathKind == "inspectEvidence" {
				_, stepErr = m.inspectEvidenceDeadline("claude", session, start.Add(DefaultDeadline), true, false)
			} else {
				a := &registrationAttempt{
					state:             &runState{stage: "session"},
					mem:               m,
					files:             m,
					hasFiles:          true,
					client:            "claude",
					session:           session,
					stage:             "session",
					successionEnabled: true,
					admitted:          true,
					admittedGen:       2,
					executionID:       m2cExecID(30),
					classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
				}
				var ok bool
				ok, stepErr = a.finalInspectAndPublishON(start.Add(DefaultDeadline))
				if ok {
					t.Fatal("finalInspectAndPublishON succeeded after hold expiry")
				}
			}
			if !errors.Is(stepErr, os.ErrDeadlineExceeded) {
				t.Fatalf("expired hold = %v, want ErrDeadlineExceeded", stepErr)
			}
			if opens != 1 {
				t.Fatalf("lock opens = %d, want 1 (no second try on hold expiry)", opens)
			}
		})
	}
}

func TestFinalAdmissionOptionalPublishExpiry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expireOn     string
		wantObsCount int
		wantExecGen  int
	}{
		{
			name:         "hold expires after exact record publish and before generation publish",
			expireOn:     "after-exec",
			wantObsCount: 1,
			wantExecGen:  2,
		},
		{
			name:         "hold expires before exact record publish",
			expireOn:     "before-exec",
			wantObsCount: 2,
			wantExecGen:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := gitRepo(t)
			getenv := failureEnv(t)
			m := sessionsFor(getenv)
			start := time.Now().Add(time.Hour)
			now := start
			m.now = func() time.Time { return now }
			m.mono = func() time.Time { return now }
			m.Remember("claude", "pub-opt", 1)
			m2cWriteExact(t, m, "claude", "pub-opt", sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 1, ExecutionID: m2cExecID(43),
			})

			prefix := m.name("claude", "pub-opt")
			execPath := executionPath(prefix)
			lockPath := filepath.Join(m.dir, sessionsLock)
			origLockOpen, origPublish := openSessionsLock, publishSessionFile
			t.Cleanup(func() {
				openSessionsLock = origLockOpen
				publishSessionFile = origPublish
			})

			var inFinal bool
			finalLockOpens := 0
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				if inFinal && path == lockPath {
					finalLockOpens++
				}
				return origLockOpen(path, flags, perm)
			}
			publishes := map[string]int{}
			publishSessionFile = func(oldpath, newpath string, deadline time.Time, required bool, mono func() time.Time, pause func(time.Duration)) error {
				publishes[newpath]++
				if newpath == execPath && tc.expireOn == "before-exec" {
					now = now.Add(hookLockBudget)
				}
				err := origPublish(oldpath, newpath, deadline, required, mono, pause)
				if newpath == execPath && tc.expireOn == "after-exec" {
					now = now.Add(hookLockBudget)
				}
				return err
			}

			h := &m2cHub{
				regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
					inFinal = true
					return m2cClassifiedSession(m2cExecID(44), 2, m2cExecID(43), "hook", "stale_retry", true), nil
				},
				filesFunc: func(context.Context, hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
					inFinal = false
					return hubclient.TouchResponse{Action: "allow"}, nil
				},
			}
			target := filepath.Join(root, "c.go")
			r := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":"pub-opt","cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, root, target)),
				Hub:        h,
				Memory:     m,
				Getenv:     successionProfile(t, getenv, true),
				Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
				Now:        m.mono,
				logAfter:   never,
			}.withHubProfile()
			ctx, cancel := context.WithDeadline(t.Context(), start.Add(DefaultDeadline))
			defer cancel()
			state := &runState{stage: "read"}
			out := r.execute(ctx, state)
			assertAllow(t, ClientClaude, out)
			if finalLockOpens != 1 {
				t.Fatalf("final admission lock opens = %d, want 1 (must not repeat after admission checks)", finalLockOpens)
			}
			if publishes[execPath] != 1 || publishes[prefix] != 1 {
				t.Fatalf("publish counts = %v, want 1 each", publishes)
			}
			if !slices.Contains(h.trace, "touch_files:id="+m2cExecID(44)+":gen=2") {
				t.Fatalf("TouchFiles did not run: %v", h.trace)
			}
			if _, err := state.snapshot(); err != nil {
				t.Fatalf("optional publish expiry should not record hook failure: %v", err)
			}
			if obs := state.observations(); len(obs) != tc.wantObsCount {
				t.Fatalf("observations = %v, want %d write observations", obs, tc.wantObsCount)
			}
			if rec, ok := m2cReadExact(t, m, "claude", "pub-opt"); !ok || rec.Generation != tc.wantExecGen {
				t.Fatalf("exact record = (%+v, %t), want G%d", rec, ok, tc.wantExecGen)
			}
			if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
				t.Fatalf("leftover temp files: %v (%v)", temps, err)
			}
		})
	}
}

func TestNonClaimCallersAndSuccessionOffKeep50msBudget(t *testing.T) {
	// Release the lock at 100 ms so a 500 ms waiter would acquire it, while a 50 ms
	// caller must stop at hookLockBudget (50 ms) and give way.
	newContended := func(t *testing.T) (fileMemory, *time.Time, *time.Duration, func()) {
		t.Helper()
		m := newFileMemory(t)
		now := time.Unix(1_750_000_000, 0)
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		var waited time.Duration
		var release func()
		t.Cleanup(func() {
			if release != nil {
				release()
			}
		})
		hold := func() {
			if release != nil {
				release()
				release = nil
			}
			unlock, err := m.lock(0)
			if err != nil {
				t.Fatal(err)
			}
			release = sync.OnceFunc(unlock)
			waited = 0
		}
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
			if release != nil && waited >= 100*time.Millisecond {
				release()
				release = nil
			}
		}
		return m, &now, &waited, hold
	}

	assert50ms := func(t *testing.T, waited time.Duration) {
		t.Helper()
		if waited != hookLockBudget {
			t.Fatalf("waited %v, want %v", waited, hookLockBudget)
		}
	}

	t.Run("updateAttention keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		hold()
		if err := m.updateAttention("claude", "s", func(*toldState) bool { return true }); !errors.Is(err, failSessionsLock) {
			t.Fatalf("updateAttention = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)
	})

	t.Run("toldRevision keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		hold()
		if _, err := m.toldRevision("claude", "s"); !errors.Is(err, failSessionsLock) {
			t.Fatalf("toldRevision = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)
	})

	t.Run("forgetAttention keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		hold()
		if err := m.forgetAttention("claude", "s"); !errors.Is(err, failSessionsLock) {
			t.Fatalf("forgetAttention = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)
	})

	t.Run("consumeWake keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		writeWake(t, m, "codex", "s", wakeFile("wake-msg", 0))
		hold()
		if err := m.consumeWake("codex", "s", "wake-msg"); !errors.Is(err, failSessionsLock) {
			t.Fatalf("consumeWake = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)
	})

	for _, on := range []bool{false, true} {
		label := "OFF"
		if on {
			label = "ON"
		}
		t.Run("pruneWithSuccession_"+label+" keeps 50 ms", func(t *testing.T) {
			m, now, waited, hold := newContended(t)
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			stale := filepath.Join(m.dir, "stale-entry")
			if err := os.WriteFile(stale, []byte("1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := now.Add(-memoryAge - time.Hour)
			if err := os.Chtimes(stale, old, old); err != nil {
				t.Fatal(err)
			}
			hold()
			if err := m.pruneWithSuccession(now.Add(DefaultDeadline), on, nil); !errors.Is(err, failSessionsLock) {
				t.Fatalf("pruneWithSuccession(%t) = %v, want failSessionsLock", on, err)
			}
			assert50ms(t, *waited)
		})

		t.Run("rememberWithSuccession_"+label+" keeps 50 ms", func(t *testing.T) {
			m, now, waited, hold := newContended(t)
			m.Remember("claude", "s", 1)
			hold()
			m.rememberWithSuccession("claude", "s", 2, now.Add(DefaultDeadline), on)
			assert50ms(t, *waited)
			if gen, err := ReadGeneration(m.name("claude", "s")); err != nil || gen != 1 {
				t.Fatalf("generation = (%d, %v), want 1", gen, err)
			}
		})

		t.Run("forgetEvidenceObserved_"+label+" caps the lock wait at 50 ms and the caller deadline", func(t *testing.T) {
			m, now, waited, hold := newContended(t)
			m.Remember("claude", "s", 2)
			wantMarker := endedMarkerPath(m.name("claude", "s"))
			for _, remaining := range []time.Duration{DefaultDeadline, 4 * time.Millisecond} {
				hold()
				if failed := m.forgetEvidenceObserved("claude", "s", 2, now.Add(remaining), on, nil); failed != wantMarker {
					t.Fatalf("forgetEvidenceObserved(%t) = %q, want %q", on, failed, wantMarker)
				}
				if want := min(remaining, hookLockBudget); *waited != want {
					t.Fatalf("waited %v, want %v", *waited, want)
				}
			}
		})
	}

	t.Run("retainGeneration keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		hold()
		m.retainGeneration("claude", "s", 2)
		assert50ms(t, *waited)
		if gen, err := ReadGeneration(m.name("claude", "s")); err != nil || gen != 0 {
			t.Fatalf("retainGeneration wrote past 50 ms: (%d, %v)", gen, err)
		}
	})

	t.Run("RecallGeneration keeps 50 ms", func(t *testing.T) {
		m, _, waited, hold := newContended(t)
		m.Remember("claude", "s", 2)
		hold()
		if _, err := m.RecallGeneration("claude", "s"); !errors.Is(err, failSessionsLock) {
			t.Fatalf("RecallGeneration = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)
	})

	t.Run("AdvanceShimEvidence keeps 50 ms", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "hub.token")
		now := time.Unix(1_750_000_000, 0)
		s := NewTestSessions(tokenPath, func() time.Time { return now }, nil)
		s.memory.now = func() time.Time { return now }
		s.SetPublicationGuards(func(context.Context) bool { return true }, func() bool { return true })
		prior := sessionproof.Pair{Generation: 2, ExecutionID: m2cExecID(50)}
		child := sessionproof.Pair{Generation: 3, ExecutionID: m2cExecID(51)}
		m2cWriteExact(t, s.memory, "claude", "shim-50ms", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: prior.Generation, ExecutionID: prior.ExecutionID,
		})
		unlock, err := s.Lock(0)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		t.Cleanup(release)
		var waited time.Duration
		s.SetLockPause(func(d time.Duration) {
			now = now.Add(d)
			waited += d
			if waited >= 100*time.Millisecond {
				release()
			}
		})
		_, _, _, _, _, err = advanceHookSuccessor(s, t.Context(), "claude", "shim-50ms", prior, child, 0, 0, false)
		if !errors.Is(err, failSessionsLock) {
			t.Fatalf("AdvanceShimEvidence = %v, want failSessionsLock", err)
		}
		assert50ms(t, waited)
	})

	t.Run("succession disabled evidence inspect and final admission stay at 50 ms with no hold deadline or retry", func(t *testing.T) {
		m, now, waited, hold := newContended(t)
		m.Remember("claude", "off-s", 2)
		hold()
		if _, err := m.inspectEvidenceWithTouch("claude", "off-s", now.Add(DefaultDeadline), false, false, true); !errors.Is(err, failSessionsLock) {
			t.Fatalf("OFF inspectEvidenceWithTouch = %v, want failSessionsLock", err)
		}
		assert50ms(t, *waited)

		// OFF finalAdmitAndPublish remembers via acquireOnly(50 ms) and stops at 50 ms.
		hold()
		a := &registrationAttempt{
			state:             &runState{stage: "session"},
			mem:               m,
			files:             m,
			hasFiles:          true,
			client:            "claude",
			session:           "off-s",
			stage:             "session",
			successionEnabled: false,
			admitted:          true,
			admittedGen:       3,
			executionID:       m2cExecID(52),
		}
		if ok, err := (Runner{}).finalAdmitAndPublish(t.Context(), a); !ok || err != nil {
			t.Fatalf("OFF finalAdmitAndPublish = (%t, %v), want (true, nil)", ok, err)
		}
		assert50ms(t, *waited)
		if gen, err := ReadGeneration(m.name("claude", "off-s")); err != nil || gen != 2 {
			t.Fatalf("OFF finalAdmitAndPublish waited past 50 ms and wrote G%d (%v)", gen, err)
		}

		// OFF inspect has no 50 ms post-lock hold cap before callerDeadline and never triggers a second try.
		m2 := newFileMemory(t)
		clock := time.Unix(1_750_000_000, 0)
		m2.now = func() time.Time { return clock }
		m2.mono = func() time.Time { return clock }
		m2.Remember("claude", "off-hold", 2)
		lockPath := filepath.Join(m2.dir, sessionsLock)
		origLockOpen, origGenOpen := openSessionsLock, generationFileOpen
		t.Cleanup(func() {
			openSessionsLock = origLockOpen
			generationFileOpen = origGenOpen
		})
		opens := 0
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if path == lockPath {
				opens++
			}
			return origLockOpen(path, flags, perm)
		}
		prefix := m2.name("claude", "off-hold")
		generationFileOpen = func(path string) (*os.File, error) {
			if path == prefix {
				clock = clock.Add(2 * hookLockBudget)
			}
			return origGenOpen(path)
		}
		snap, err := m2.inspectEvidenceWithTouch("claude", "off-hold", clock.Add(DefaultDeadline), false, false, true)
		if err != nil || snap.Generation != 2 || snap.RecordState != sessionproof.FileSkipped {
			t.Fatalf("OFF inspect under slow hold = (%+v, %v)", snap, err)
		}
		if opens != 1 {
			t.Fatalf("OFF inspect lock opens = %d, want 1", opens)
		}
	})
}

func TestEvidenceHoldCountsLockTimestampIOAndChecksFinalReadDeadline(t *testing.T) {
	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		t.Run(pathKind, func(t *testing.T) {
			runStep := func(m fileMemory, session string, callerDeadline time.Time) (bool, error) {
				if pathKind == "inspectEvidence" {
					_, err := m.inspectEvidenceDeadline("claude", session, callerDeadline, true, false)
					return err == nil, err
				}
				a := &registrationAttempt{
					state:             &runState{stage: "session"},
					mem:               m,
					files:             m,
					hasFiles:          true,
					client:            "claude",
					session:           session,
					stage:             "session",
					successionEnabled: true,
					admitted:          true,
					admittedGen:       2,
					executionID:       m2cExecID(62),
					classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
				}
				return a.finalInspectAndPublishON(callerDeadline)
			}

			t.Run("lock timestamp I/O counts inside the 50 ms hold", func(t *testing.T) {
				m := newFileMemory(t)
				start := time.Unix(1_750_000_000, 0)
				now := start
				m.now = func() time.Time { return now }
				m.mono = func() time.Time { return now }
				session := "ts-io-" + pathKind
				m.Remember("claude", session, 1)
				m2cWriteExact(t, m, "claude", session, sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 1, ExecutionID: m2cExecID(63),
				})
				prefix := m.name("claude", session)
				// Simulate 30 ms spent in touchSessionsLock after grant, then 20 ms during
				// the generation read (50 ms from grant). With a 70 ms deadline (23.3 ms reserve),
				// only 20 ms remain so no second try runs.
				m.now = func() time.Time {
					now = now.Add(30 * time.Millisecond)
					return now
				}
				origGenOpen := generationFileOpen
				t.Cleanup(func() { generationFileOpen = origGenOpen })
				generationFileOpen = func(path string) (*os.File, error) {
					if path == prefix {
						now = now.Add(20 * time.Millisecond)
					}
					return origGenOpen(path)
				}
				ok, err := runStep(m, session, start.Add(70*time.Millisecond))
				if ok || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("step = (%t, %v), want (false, ErrDeadlineExceeded)", ok, err)
				}
				if gen, rerr := ReadGeneration(prefix); rerr != nil || gen != 1 {
					t.Fatalf("expired hold altered generation file: (%d, %v)", gen, rerr)
				}
			})

			t.Run("final mandatory read checks deadline after ReadAll and close", func(t *testing.T) {
				m := newFileMemory(t)
				start := time.Unix(1_750_000_000, 0)
				now := start
				m.now = func() time.Time { return now }
				m.mono = func() time.Time { return now }
				session := "final-read-close-" + pathKind
				m.Remember("claude", session, 1)
				m2cWriteExact(t, m, "claude", session, sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 1, ExecutionID: m2cExecID(64),
				})
				prefix := m.name("claude", session)
				execPath := executionPath(prefix)
				afterSessionFileRead(t, execPath, func() {
					now = now.Add(hookLockBudget)
				})
				// 70 ms deadline leaves 20 ms <= 23.3 ms reserve so the expired hold fails directly.
				ok, err := runStep(m, session, start.Add(70*time.Millisecond))
				if ok || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("late final read = (%t, %v), want (false, ErrDeadlineExceeded)", ok, err)
				}
				if gen, rerr := ReadGeneration(prefix); rerr != nil || gen != 1 {
					t.Fatalf("late final read published generation: (%d, %v)", gen, rerr)
				}
			})
		})
	}
}

func TestSessionsLockReleasedOnPanicAfterGrant(t *testing.T) {
	for _, pathKind := range []string{"lockAcquire", "finalAdmission"} {
		t.Run(pathKind, func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			m.mono = func() time.Time { return start }
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			// Trigger a panic inside touchSessionsLock after the lock is granted,
			// before the caller's deferred unlock is registered.
			const boom = "panic after lock grant"
			m.now = func() time.Time { panic(boom) }

			var recovered any
			func() {
				defer func() { recovered = recover() }()
				if pathKind == "lockAcquire" {
					unlock, err := m.lock(hookLockBudget)
					if err == nil {
						unlock()
					}
					return
				}
				a := &registrationAttempt{
					state:             &runState{stage: "session"},
					mem:               m,
					files:             m,
					hasFiles:          true,
					client:            "claude",
					session:           "panic-grant",
					stage:             "session",
					successionEnabled: true,
					admitted:          true,
					admittedGen:       2,
					executionID:       m2cExecID(78),
					classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
				}
				_, _ = a.finalInspectAndPublishON(start.Add(DefaultDeadline))
			}()
			if recovered != boom {
				t.Fatalf("recovered = %v, want %q", recovered, boom)
			}

			// The lock must be immediately acquirable without waiting.
			probe := fileMemory{dir: m.dir, now: func() time.Time { return start }, mono: m.mono, restrict: m.restrict}
			unlock, err := probe.lock(0)
			if err != nil {
				t.Fatalf("lock stayed held after post-grant panic: %v", err)
			}
			unlock()
		})
	}
}

func TestFinalAdmissionDoesNotRetryNonDeadlineReadErrors(t *testing.T) {
	for _, target := range []string{"ended", "generation", "execution"} {
		t.Run(target, func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return start }
			session := "no-retry-io-" + target
			m.Remember("claude", session, 1)
			prefix := m.name("claude", session)
			marker := endedMarkerPath(prefix)
			if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			execPath := writeTestExecutionRecord(t, m, "claude", session, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 1, ExecutionID: m2cExecID(79),
			})

			lockPath := filepath.Join(m.dir, sessionsLock)
			origLockOpen, origGenOpen, origExactOpen := openSessionsLock, generationFileOpen, exactRecordOpen
			t.Cleanup(func() {
				openSessionsLock = origLockOpen
				generationFileOpen = origGenOpen
				exactRecordOpen = origExactOpen
			})
			opens := 0
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				f, err := origLockOpen(path, flags, perm)
				if path == lockPath && err == nil {
					opens++
				}
				return f, err
			}
			switch target {
			case "ended":
				generationFileOpen = func(path string) (*os.File, error) {
					if path == marker {
						return nil, os.ErrPermission
					}
					return origGenOpen(path)
				}
			case "generation":
				generationFileOpen = func(path string) (*os.File, error) {
					if path == prefix {
						return nil, os.ErrPermission
					}
					return origGenOpen(path)
				}
			case "execution":
				exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
					if path == execPath {
						return nil, os.ErrPermission
					}
					return origExactOpen(path, expected)
				}
			}

			a := &registrationAttempt{
				state:             &runState{stage: "session"},
				mem:               m,
				files:             m,
				hasFiles:          true,
				client:            "claude",
				session:           session,
				stage:             "session",
				successionEnabled: true,
				admitted:          true,
				admittedGen:       2,
				executionID:       m2cExecID(80),
				classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
			}
			ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline))
			if ok || err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("finalAdmission on %s permission error = (%t, %v), want non-deadline veto", target, ok, err)
			}
			if opens != 1 {
				t.Fatalf("lock opens = %d, want 1 (non-deadline read error must not retry)", opens)
			}
		})
	}
}

func TestEvidenceNeverWaitsOrRetriesPastDeadlineMinusReserve(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remaining   time.Duration
		wantWait    time.Duration
		wantReserve time.Duration
		wantOpens   int
	}{
		{"60 ms left leaves full 20 ms reserve", 60 * time.Millisecond, 40 * time.Millisecond, 20 * time.Millisecond, 1},
		{"30 ms left leaves full 10 ms reserve", 30 * time.Millisecond, 20 * time.Millisecond, 10 * time.Millisecond, 1},
		{"0 ms left neither opens lock nor waits", 0, 0, 0, 0},
	} {
		for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
			t.Run(pathKind+"/"+tc.name, func(t *testing.T) {
				m := newFileMemory(t)
				start := time.Unix(1_750_000_000, 0)
				now := start
				m.now = func() time.Time { return now }
				m.mono = func() time.Time { return now }
				session := "tight-" + pathKind + "-" + tc.name
				m.Remember("claude", session, 1)
				unlock, err := m.lock(0)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				var waited time.Duration
				m.pause = func(d time.Duration) {
					now = now.Add(d)
					waited += d
				}
				lockPath := filepath.Join(m.dir, sessionsLock)
				origLockOpen := openSessionsLock
				t.Cleanup(func() { openSessionsLock = origLockOpen })
				opens := 0
				openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
					f, err := origLockOpen(path, flags, perm)
					if path == lockPath && err == nil {
						opens++
					}
					return f, err
				}
				deadline := start.Add(tc.remaining)
				var stepErr error
				if pathKind == "inspectEvidence" {
					_, stepErr = m.inspectEvidenceDeadline("claude", session, deadline, true, false)
				} else {
					a := &registrationAttempt{
						state:             &runState{stage: "session"},
						mem:               m,
						files:             m,
						hasFiles:          true,
						client:            "claude",
						session:           session,
						stage:             "session",
						successionEnabled: true,
						admitted:          true,
						admittedGen:       2,
						executionID:       m2cExecID(81),
						classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
					}
					_, stepErr = a.finalInspectAndPublishON(deadline)
				}
				if stepErr == nil {
					t.Fatal("contended tight-budget call unexpectedly succeeded")
				}
				if waited != tc.wantWait || opens != tc.wantOpens {
					t.Fatalf("waited=%v opens=%d, want %v and %d", waited, opens, tc.wantWait, tc.wantOpens)
				}
				if left := deadline.Sub(now); left != tc.wantReserve {
					t.Fatalf("remaining after wait = %v, want reserve %v", left, tc.wantReserve)
				}
			})
		}
	}

	t.Run("edit hook with 60 ms left before final admission stops at deadline minus reserve", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		m := sessionsFor(getenv)
		start := time.Now().Add(time.Hour)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "d3-tight", 2)
		m2cWriteExact(t, m, "claude", "d3-tight", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(82),
		})
		var release func()
		t.Cleanup(func() {
			if release != nil {
				release()
			}
		})
		var finalWaited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			finalWaited += d
		}
		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				// Leave only 60 ms of the 1.5 s deadline for final admission (20 ms reserve, 40 ms max wait).
				now = start.Add(DefaultDeadline - 60*time.Millisecond)
				u, err := m.lock(0)
				if err != nil {
					t.Fatalf("hold lock before final admission: %v", err)
				}
				release = sync.OnceFunc(u)
				return m2cClassifiedSession(m2cExecID(82), 2, m2cExecID(81), "hook", "stale_retry", true), nil
			},
		}
		target := filepath.Join(root, "d3.go")
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":"d3-tight","cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, root, target)),
			Hub:        h,
			Memory:     m,
			Getenv:     successionProfile(t, getenv, true),
			Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:        m.mono,
			logAfter:   never,
		}.withHubProfile()
		deadline := start.Add(DefaultDeadline)
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		state := &runState{stage: "read"}
		out := r.execute(ctx, state)
		assertAllow(t, ClientClaude, out)
		if finalWaited != 40*time.Millisecond {
			t.Fatalf("final admission waited %v, want 40ms", finalWaited)
		}
		if rem := deadline.Sub(now); rem != 20*time.Millisecond {
			t.Fatalf("remaining after hook = %v, want 20ms reserve (within 1.5s deadline)", rem)
		}
	})
}

func TestPartialExpiredCleanupUpdatesSnapshot(t *testing.T) {
	t.Run("removes hash and execution while keeping ended marker on ordinary marker removal error", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return start }
		session := "partial-clean-marker"
		prefix := m.name("claude", session)
		execPath := executionPath(prefix)
		marker := endedMarkerPath(prefix)
		m.Remember("claude", session, 2)
		m2cWriteExact(t, m, "claude", session, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(91),
		})
		if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := start.Add(-memoryAge - time.Hour)
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}

		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(path string) error {
			if path == marker {
				return os.ErrPermission
			}
			return origRemove(path)
		}

		a := &registrationAttempt{
			state:             &runState{stage: "session"},
			ev:                Event{Client: ClientClaude, SessionID: session, Kind: KindPreTool},
			mem:               m,
			files:             m,
			hasFiles:          true,
			client:            "claude",
			session:           session,
			stage:             "session",
			successionEnabled: true,
		}
		gen, endedThrough, err := a.preInspect(t.Context(), 0)
		if err != nil || gen != 0 || endedThrough != 2 || a.vetoed {
			t.Fatalf("preInspect after partial cleanup = (gen=%d, endedThrough=%d, err=%v, vetoed=%t), want (0, 2, nil, false)", gen, endedThrough, err, a.vetoed)
		}
		if a.preSnap.GenerationState != sessionproof.FileAbsent || a.preSnap.Generation != 0 {
			t.Fatalf("snapshot generation = (%d, %v), want (0, FileAbsent)", a.preSnap.Generation, a.preSnap.GenerationState)
		}
		if a.preSnap.RecordState != sessionproof.FileAbsent {
			t.Fatalf("snapshot record state = %v, want FileAbsent", a.preSnap.RecordState)
		}
		if a.preSnap.EndedState != sessionproof.FileValid || a.preSnap.Ended != 2 {
			t.Fatalf("snapshot ended = (%d, %v), want (2, FileValid)", a.preSnap.Ended, a.preSnap.EndedState)
		}
		if _, err := os.Lstat(prefix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("hash file after partial cleanup = %v, want ErrNotExist", err)
		}
		if _, err := os.Lstat(execPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("execution file after partial cleanup = %v, want ErrNotExist", err)
		}
		if _, err := os.Lstat(marker); err != nil {
			t.Fatalf("ended marker must stay on disk when its removal fails: %v", err)
		}
	})

	t.Run("removes hash but keeps execution and ended marker when execution removal fails", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return start }
		session := "partial-clean-exec"
		prefix := m.name("claude", session)
		execPath := executionPath(prefix)
		marker := endedMarkerPath(prefix)
		m.Remember("claude", session, 2)
		m2cWriteExact(t, m, "claude", session, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(92),
		})
		if err := os.WriteFile(marker, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := start.Add(-memoryAge - time.Hour)
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}

		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(path string) error {
			if path == execPath {
				return os.ErrPermission
			}
			return origRemove(path)
		}

		a := &registrationAttempt{
			state:             &runState{stage: "session"},
			ev:                Event{Client: ClientClaude, SessionID: session, Kind: KindPreTool},
			mem:               m,
			files:             m,
			hasFiles:          true,
			client:            "claude",
			session:           session,
			stage:             "session",
			successionEnabled: true,
		}
		_, _, err := a.preInspect(t.Context(), 0)
		if !errors.Is(err, errEndedGeneration) {
			t.Fatalf("preInspect with remaining ended execution = %v, want errEndedGeneration", err)
		}
		if a.preSnap.GenerationState != sessionproof.FileAbsent || a.preSnap.Generation != 0 {
			t.Fatalf("snapshot generation = (%d, %v), want (0, FileAbsent)", a.preSnap.Generation, a.preSnap.GenerationState)
		}
		if a.preSnap.RecordState != sessionproof.FileValid || a.preSnap.EndedState != sessionproof.FileValid || a.preSnap.Ended != 2 {
			t.Fatalf("snapshot after exec removal failure = %+v, want valid record and ended marker 2", a.preSnap)
		}
	})
}

func TestReadEndMarkerUsesOpenFileModTimeWithoutLstatTimeout(t *testing.T) {
	t.Run("readEndMarkerDeadline uses open-file mtime without calling Lstat", func(t *testing.T) {
		dir := t.TempDir()
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		fresh := filepath.Join(dir, "fresh.ended")
		aged := filepath.Join(dir, "aged.ended")
		if err := os.WriteFile(fresh, []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fresh, start, start); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(aged, []byte("4\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := start.Add(-memoryAge - time.Hour)
		if err := os.Chtimes(aged, old, old); err != nil {
			t.Fatal(err)
		}

		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatCalls := 0
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			if path == fresh || path == aged {
				lstatCalls++
				clock = deadline
			}
			return origLstat(path)
		}

		m := fileMemory{now: func() time.Time { return start }, mono: func() time.Time { return clock }}
		gen, expired, err := m.readEndMarkerDeadline(fresh, deadline)
		if err != nil || gen != 3 || expired {
			t.Fatalf("readEndMarkerDeadline(fresh) = (%d, %t, %v), want (3, false, nil)", gen, expired, err)
		}
		gen, expired, err = m.readEndMarkerDeadline(aged, deadline)
		if err != nil || gen != 4 || !expired {
			t.Fatalf("readEndMarkerDeadline(aged) = (%d, %t, %v), want (4, true, nil)", gen, expired, err)
		}
		if lstatCalls != 0 {
			t.Fatalf("lstatSessionFile calls on readable markers = %d, want 0", lstatCalls)
		}
	})

	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		t.Run(pathKind+" keeps end floor without Lstat expiry", func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			now := start
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return now }
			session := "end-lstat-" + pathKind
			prefix := m.name("claude", session)
			marker := endedMarkerPath(prefix)
			m.Remember("claude", session, 2)
			m2cWriteExact(t, m, "claude", session, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 2, ExecutionID: m2cExecID(93),
			})
			if err := os.WriteFile(marker, []byte("3\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(marker, start, start); err != nil {
				t.Fatal(err)
			}

			origLstat := lstatSessionFile
			t.Cleanup(func() { lstatSessionFile = origLstat })
			lstatSessionFile = func(path string) (os.FileInfo, error) {
				info, err := origLstat(path)
				if path == marker {
					now = now.Add(hookLockBudget)
					_ = os.Remove(marker)
				}
				return info, err
			}

			if pathKind == "inspectEvidence" {
				snap, err := m.inspectEvidenceWithTouch("claude", session, start.Add(DefaultDeadline), true, false, false)
				if err != nil || snap.EndedState != sessionproof.FileValid || snap.Ended != 3 {
					t.Fatalf("inspectEvidenceWithTouch = (%+v, %v), want valid ended floor 3", snap, err)
				}
				return
			}
			a := &registrationAttempt{
				state:             &runState{stage: "session"},
				mem:               m,
				files:             m,
				hasFiles:          true,
				client:            "claude",
				session:           session,
				stage:             "session",
				successionEnabled: true,
				admitted:          true,
				admittedGen:       2,
				executionID:       m2cExecID(93),
				classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
			}
			ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline))
			if ok || !errors.Is(err, errEndedGeneration) || a.endedFloor != 3 {
				t.Fatalf("finalInspectAndPublishON = (%t, %v, endedFloor=%d), want (false, errEndedGeneration, 3)", ok, err, a.endedFloor)
			}
		})
	}
}

func TestForgetEvidenceChecksDeadlineBeforeTempRewrite(t *testing.T) {
	m := newFileMemory(t)
	start := time.Unix(1_750_000_000, 0)
	deadline := start.Add(hookLockBudget)
	m.now = func() time.Time { return start }
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	prefix := m.name("claude", "forget-rewrite-deadline")
	marker := endedMarkerPath(prefix)
	if err := os.WriteFile(prefix, []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var preparedTmp string
	origRestrict := m.restrict
	m.restrict = func(p string) error {
		if p != m.dir {
			preparedTmp = p
		}
		return origRestrict(p)
	}

	readDone := false
	afterSessionFileRead(t, marker, func() { readDone = true })
	postReadMonoCalls := 0
	var tmpContentAtCheck []byte
	m.mono = func() time.Time {
		if !readDone {
			return start
		}
		postReadMonoCalls++
		if postReadMonoCalls == 1 {
			// Let readGenerationDeadline finish before the deadline so execution reaches the rewrite guard.
			return start
		}
		if postReadMonoCalls == 2 {
			tmpContentAtCheck, _ = os.ReadFile(preparedTmp)
		}
		return deadline
	}

	got := m.forgetEvidence("claude", "forget-rewrite-deadline", 1, deadline, true)
	if got != marker {
		t.Fatalf("forgetEvidence = %q, want %q", got, marker)
	}
	if postReadMonoCalls < 2 {
		t.Fatalf("post-read deadline checks = %d, want at least 2", postReadMonoCalls)
	}
	if strings.TrimSpace(string(tmpContentAtCheck)) != "1" {
		t.Fatalf("prepared temp at pre-rewrite deadline check = %q, want original \"1\" before rewrite", string(tmpContentAtCheck))
	}
	if m.Recall("claude", "forget-rewrite-deadline") != 3 {
		t.Fatal("forgetEvidence removed proof despite aborting before temp rewrite")
	}
}

func TestReadErrorCrossingDeadlineDoesNotRetryEvidenceHold(t *testing.T) {
	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		for _, target := range []string{"ended", "hash", "execution"} {
			t.Run(pathKind+"/"+target, func(t *testing.T) {
				m := newFileMemory(t)
				start := time.Unix(1_750_000_000, 0)
				now := start
				m.now = func() time.Time { return start }
				m.mono = func() time.Time { return now }
				session := "read-err-deadline-" + pathKind + "-" + target
				prefix := m.name("claude", session)
				marker := endedMarkerPath(prefix)
				execPath := executionPath(prefix)
				m.Remember("claude", session, 2)
				m2cWriteExact(t, m, "claude", session, sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 2, ExecutionID: m2cExecID(94),
				})
				if err := os.WriteFile(marker, []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				targetPath := marker
				switch target {
				case "hash":
					targetPath = prefix
				case "execution":
					targetPath = execPath
				}
				lockPath := filepath.Join(m.dir, sessionsLock)
				origLockOpen := openSessionsLock
				origGenOpen := generationFileOpen
				origExactOpen := exactRecordOpen
				origClose := closeSessionReadFile
				t.Cleanup(func() {
					openSessionsLock = origLockOpen
					generationFileOpen = origGenOpen
					exactRecordOpen = origExactOpen
					closeSessionReadFile = origClose
				})
				opens := 0
				openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
					f, err := origLockOpen(path, flags, perm)
					if path == lockPath && err == nil {
						opens++
					}
					return f, err
				}
				generationFileOpen = func(path string) (*os.File, error) {
					if path == targetPath {
						return os.OpenFile(path, os.O_WRONLY, 0)
					}
					return origGenOpen(path)
				}
				exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
					if path == targetPath {
						return os.OpenFile(path, os.O_WRONLY, 0)
					}
					return origExactOpen(path, expected)
				}
				closeSessionReadFile = func(f *os.File) error {
					err := origClose(f)
					if f.Name() == targetPath {
						now = now.Add(hookLockBudget)
					}
					return err
				}

				if pathKind == "inspectEvidence" {
					snap, err := m.inspectEvidenceWithTouch("claude", session, start.Add(DefaultDeadline), true, false, false)
					if opens != 1 {
						t.Fatalf("lock opens = %d, want 1 (read error crossing deadline must not retry)", opens)
					}
					switch target {
					case "ended":
						if snap.EndedState != sessionproof.FileDamaged {
							t.Fatalf("ended state = %v, want FileDamaged (err=%v)", snap.EndedState, err)
						}
					case "hash":
						if snap.GenerationState != sessionproof.FileDamaged {
							t.Fatalf("generation state = %v, want FileDamaged (err=%v)", snap.GenerationState, err)
						}
					case "execution":
						if err != nil || snap.RecordState != sessionproof.FileDamaged {
							t.Fatalf("execution read = (%v, %v), want (FileDamaged, nil)", snap.RecordState, err)
						}
					}
					return
				}
				a := &registrationAttempt{
					state:             &runState{stage: "session"},
					mem:               m,
					files:             m,
					hasFiles:          true,
					client:            "claude",
					session:           session,
					stage:             "session",
					successionEnabled: true,
					admitted:          true,
					admittedGen:       2,
					executionID:       m2cExecID(94),
					classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
				}
				ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline))
				if ok || err == nil {
					t.Fatalf("finalInspectAndPublishON = (%t, %v), want veto", ok, err)
				}
				if opens != 1 {
					t.Fatalf("lock opens = %d, want 1 (read error crossing deadline must not retry)", opens)
				}
				if !a.damaged {
					t.Fatalf("attempt damaged = false, want true for %s read error crossing deadline", target)
				}
				if target == "execution" && !errors.Is(err, errDamagedAfterEnd) {
					t.Fatalf("finalInspectAndPublishON on execution read error = %v, want errDamagedAfterEnd", err)
				}
			})
		}
	}
}

func TestExactRecordStatErrorCrossingDeadlineIsDamaged(t *testing.T) {
	t.Run("readExactRecordDeadline classifies stat permission error and non-regular file before deadline check", func(t *testing.T) {
		dir := t.TempDir()
		execPath := filepath.Join(dir, "rec.execution")
		dirPath := filepath.Join(dir, "dir.execution")
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat := exactRecordStat
		t.Cleanup(func() { exactRecordStat = origStat })

		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			clock = deadline
			return nil, exactRecordID{}, os.ErrPermission
		}
		if _, st, err := readExactRecordDeadline(execPath, func() time.Time { return clock }, deadline); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("late stat permission error = (%v, %v), want (FileDamaged, ErrInvalidRecord)", st, err)
		}

		clock = start
		exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
			info, id, err := origStat(path)
			clock = deadline
			return info, id, err
		}
		if _, st, err := readExactRecordDeadline(dirPath, func() time.Time { return clock }, deadline); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("late non-regular stat = (%v, %v), want (FileDamaged, ErrInvalidRecord)", st, err)
		}
	})

	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		t.Run(pathKind, func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			now := start
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return now }
			session := "late-exec-stat-" + pathKind
			prefix := m.name("claude", session)
			execPath := executionPath(prefix)
			m.Remember("claude", session, 2)
			m2cWriteExact(t, m, "claude", session, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 2, ExecutionID: m2cExecID(95),
			})
			origStat := exactRecordStat
			t.Cleanup(func() { exactRecordStat = origStat })
			exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
				if path == execPath {
					now = now.Add(hookLockBudget)
					return nil, exactRecordID{}, os.ErrPermission
				}
				return origStat(path)
			}
			if pathKind == "inspectEvidence" {
				snap, err := m.inspectEvidenceWithTouch("claude", session, start.Add(DefaultDeadline), true, false, false)
				if err != nil || snap.RecordState != sessionproof.FileDamaged {
					t.Fatalf("inspectEvidenceWithTouch = (%+v, %v), want FileDamaged with nil err", snap, err)
				}
				return
			}
			a := &registrationAttempt{
				state:             &runState{stage: "session"},
				mem:               m,
				files:             m,
				hasFiles:          true,
				client:            "claude",
				session:           session,
				stage:             "session",
				successionEnabled: true,
				admitted:          true,
				admittedGen:       2,
				executionID:       m2cExecID(95),
				classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary},
			}
			ok, err := a.finalInspectAndPublishON(start.Add(DefaultDeadline))
			if ok || !errors.Is(err, errLocalProofDamaged) {
				t.Fatalf("finalInspectAndPublishON = (%t, %v), want (false, errLocalProofDamaged)", ok, err)
			}
		})
	}

	for _, kind := range []string{"permission_error", "directory"} {
		t.Run("inspectEvidence skips Chtimes after late exact-record stat "+kind+" and keeps damage", func(t *testing.T) {
			m := newFileMemory(t)
			start := time.Unix(1_750_000_000, 0)
			now := start
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return now }
			session := "late-stat-touch-" + kind
			prefix := m.name("claude", session)
			execPath := executionPath(prefix)
			m.Remember("claude", session, 2)
			old := start.Add(-48 * time.Hour)
			if err := os.Chtimes(prefix, old, old); err != nil {
				t.Fatal(err)
			}
			if kind == "directory" {
				if err := os.MkdirAll(execPath, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				m2cWriteExact(t, m, "claude", session, sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 2, ExecutionID: m2cExecID(96),
				})
			}

			origStat := exactRecordStat
			t.Cleanup(func() { exactRecordStat = origStat })
			exactRecordStat = func(path string) (os.FileInfo, exactRecordID, error) {
				if path == execPath {
					now = now.Add(hookLockBudget)
					if kind == "permission_error" {
						return nil, exactRecordID{}, os.ErrPermission
					}
				}
				return origStat(path)
			}

			snap, err := m.inspectEvidenceWithTouch("claude", session, start.Add(DefaultDeadline), true, false, true)
			if err != nil || snap.RecordState != sessionproof.FileDamaged {
				t.Fatalf("inspectEvidenceWithTouch = (%+v, %v), want FileDamaged with nil err", snap, err)
			}
			if snap.GenerationState != sessionproof.FileValid || snap.Generation != 2 {
				t.Fatalf("snapshot generation = (%d, %v), want (2, FileValid)", snap.Generation, snap.GenerationState)
			}
			info, statErr := os.Stat(prefix)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if !info.ModTime().Equal(old) {
				t.Fatalf("touchGeneration refreshed mtime past deadline: got %v, want %v", info.ModTime(), old)
			}
		})
	}
}

func TestD9RetainFallbackCapsAtReserve(t *testing.T) {
	// Contend the lock until 4 ms before limit, then verify each post-grant step stops at limit.
	contendLateGrant := func(t *testing.T, m *fileMemory, now *time.Time, limit time.Time) {
		t.Helper()
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(unlock)
		t.Cleanup(release)
		m.pause = func(d time.Duration) {
			*now = now.Add(d)
			if !now.Before(limit.Add(-4 * time.Millisecond)) {
				release()
			}
		}
	}

	t.Run("late grant stops after first read crosses limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)
		prefix := m.name("claude", "retain-read1")
		endedPath := endedMarkerPath(prefix)

		origOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origOpen })
		openedEnded := false
		generationFileOpen = func(path string) (*os.File, error) {
			if path == prefix {
				now = limit
			}
			if path == endedPath {
				openedEnded = true
			}
			return origOpen(path)
		}
		tempCreated := false
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				tempCreated = true
			}
			return origRestrict(p)
		}

		m.retainGenerationDeadline("claude", "retain-read1", 2, limit)
		if openedEnded || tempCreated {
			t.Fatalf("post-expiry work ran after first read: openedEnded=%t tempCreated=%t", openedEnded, tempCreated)
		}
		if got := m.Recall("claude", "retain-read1"); got != 0 {
			t.Fatalf("Recall = G%d, want G0", got)
		}
	})

	t.Run("late grant stops after ended read crosses limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)
		prefix := m.name("claude", "retain-read2")
		endedPath := endedMarkerPath(prefix)
		if err := os.WriteFile(endedPath, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		origOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			if path == endedPath {
				now = limit
			}
			return origOpen(path)
		}
		tempCreated := false
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				tempCreated = true
			}
			return origRestrict(p)
		}

		marker := m.retainGenerationDeadline("claude", "retain-read2", 2, limit)
		if marker.Damaged || tempCreated {
			t.Fatalf("post-expiry work ran after ended read: marker=%+v tempCreated=%t", marker, tempCreated)
		}
		if got := m.Recall("claude", "retain-read2"); got != 0 {
			t.Fatalf("Recall = G%d, want G0", got)
		}
	})

	t.Run("late grant skips timestamp refresh past limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		prefix := m.name("claude", "retain-touch")
		endedPath := endedMarkerPath(prefix)
		if err := os.WriteFile(prefix, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := start.Add(-48 * time.Hour)
		if err := os.Chtimes(prefix, old, old); err != nil {
			t.Fatal(err)
		}
		contendLateGrant(t, &m, &now, limit)

		// Let both reads succeed, then hit limit on the guard right before touchGeneration.
		deadlineChecksAfterLstat := 0
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			if path == endedPath {
				deadlineChecksAfterLstat = 2
				return nil, os.ErrNotExist
			}
			return origLstat(path)
		}
		m.mono = func() time.Time {
			if deadlineChecksAfterLstat > 0 {
				deadlineChecksAfterLstat--
				if deadlineChecksAfterLstat == 0 {
					now = limit
				}
			}
			return now
		}

		m.retainGenerationDeadline("claude", "retain-touch", 2, limit)
		if !now.Equal(limit) {
			t.Fatal("retainGenerationDeadline did not reach the timestamp refresh guard")
		}
		info, err := os.Stat(prefix)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Fatalf("touchGeneration refreshed mtime past limit: got %v, want %v", info.ModTime(), old)
		}
	})

	t.Run("late grant skips temp creation in replace past limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)
		prefix := m.name("claude", "retain-replace-pre")
		endedPath := endedMarkerPath(prefix)

		// Let both absent reads succeed, then hit limit right before replaceDeadline creates a temp file.
		endedLstatDone := false
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			info, err := origLstat(path)
			if path == endedPath {
				endedLstatDone = true
			}
			return info, err
		}
		m.mono = func() time.Time {
			if endedLstatDone {
				now = limit
			}
			return now
		}
		tempCreated := false
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				tempCreated = true
			}
			return origRestrict(p)
		}

		m.retainGenerationDeadline("claude", "retain-replace-pre", 2, limit)
		if tempCreated {
			t.Fatal("replaceDeadline created a temp file past limit")
		}
		if got := m.Recall("claude", "retain-replace-pre"); got != 0 {
			t.Fatalf("Recall = G%d, want G0", got)
		}
	})

	t.Run("late grant stops before write in prepareSessionFile past limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)

		origCreate, origClose := createSessionTempFile, closeSessionTempFile
		t.Cleanup(func() {
			createSessionTempFile = origCreate
			closeSessionTempFile = origClose
		})
		createSessionTempFile = func(dir, pattern string) (*os.File, error) {
			f, err := origCreate(dir, pattern)
			if err == nil {
				now = limit
			}
			return f, err
		}
		var bytesAtClose []byte
		closeSessionTempFile = func(f *os.File) error {
			err := origClose(f)
			bytesAtClose, _ = os.ReadFile(f.Name())
			return err
		}
		restrictCalled := false
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				restrictCalled = true
			}
			return origRestrict(p)
		}

		m.retainGenerationDeadline("claude", "retain-prep-write", 2, limit)
		if len(bytesAtClose) != 0 {
			t.Fatalf("prepareSessionFile wrote %q past limit, want empty temp file", string(bytesAtClose))
		}
		if restrictCalled {
			t.Fatal("prepareSessionFile ran ACL restriction after expiring before write")
		}
		if got := m.Recall("claude", "retain-prep-write"); got != 0 {
			t.Fatalf("Recall = G%d, want G0", got)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files after expired write: %v (%v)", temps, err)
		}
	})

	t.Run("late grant stops before ACL in prepareSessionFile past limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)

		origClose := closeSessionTempFile
		t.Cleanup(func() { closeSessionTempFile = origClose })
		var bytesAtClose []byte
		closeSessionTempFile = func(f *os.File) error {
			err := origClose(f)
			bytesAtClose, _ = os.ReadFile(f.Name())
			now = limit
			return err
		}
		restrictCalled := false
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				restrictCalled = true
			}
			return origRestrict(p)
		}

		m.retainGenerationDeadline("claude", "retain-prep-acl", 2, limit)
		if string(bytesAtClose) != "2\n" {
			t.Fatalf("bytes before ACL expiry = %q, want \"2\\n\"", string(bytesAtClose))
		}
		if restrictCalled {
			t.Fatal("prepareSessionFile ran ACL restriction past limit")
		}
		if got := m.Recall("claude", "retain-prep-acl"); got != 0 {
			t.Fatalf("Recall = G%d, want G0", got)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files after expired ACL: %v (%v)", temps, err)
		}
	})

	t.Run("late grant aborts rename in replace past limit", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Unix(1_750_000_000, 0)
		now := start
		limit := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		contendLateGrant(t, &m, &now, limit)

		// Cross limit while preparing the temp file so replaceSessionFileDeadline aborts rename.
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p != m.dir {
				now = limit
			}
			return origRestrict(p)
		}

		m.retainGenerationDeadline("claude", "retain-replace-rename", 2, limit)
		if got := m.Recall("claude", "retain-replace-rename"); got != 0 {
			t.Fatalf("Recall after expired rename = G%d, want G0", got)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files after expired rename: %v (%v)", temps, err)
		}
	})

	for _, tc := range []struct {
		name               string
		remAtHub           time.Duration
		releaseAtWait      time.Duration
		expireTempRestrict bool
		wantWait           time.Duration
		wantOpens          int
		wantRem            time.Duration
		wantRestoredG2     bool
	}{
		{
			name:      "D9 recheck at deadline minus reserve skips retainGeneration wait",
			remAtHub:  60 * time.Millisecond,
			wantWait:  40 * time.Millisecond,
			wantOpens: 1,
			wantRem:   20 * time.Millisecond,
		},
		{
			name:      "D9 recheck caps retainGeneration wait at deadline minus reserve",
			remAtHub:  780 * time.Millisecond, // reserve 260 ms -> 520 ms to reserve; preInspect waits 500 ms, retain waits 20 ms
			wantWait:  520 * time.Millisecond,
			wantOpens: 2,
			wantRem:   260 * time.Millisecond,
		},
		{
			name:           "D9 recheck retainGeneration late grant before reserve boundary restores proof",
			remAtHub:       780 * time.Millisecond,
			releaseAtWait:  510 * time.Millisecond,
			wantWait:       510 * time.Millisecond,
			wantOpens:      2,
			wantRem:        270 * time.Millisecond,
			wantRestoredG2: true,
		},
		{
			name:               "D9 recheck retainGeneration late grant stops replace at deadline minus reserve",
			remAtHub:           780 * time.Millisecond,
			releaseAtWait:      516 * time.Millisecond,
			expireTempRestrict: true,
			wantWait:           516 * time.Millisecond,
			wantOpens:          2,
			wantRem:            260 * time.Millisecond,
			wantRestoredG2:     false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := gitRepo(t)
			getenv := failureEnv(t)
			m := sessionsFor(getenv)
			start := time.Now().Add(time.Hour)
			now := start
			m.now = func() time.Time { return now }
			m.mono = func() time.Time { return now }
			session := "d9-retain-" + strings.ReplaceAll(tc.name, " ", "-")
			m.Remember("claude", session, 2)
			m2cWriteExact(t, m, "claude", session, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
				Generation: 2, ExecutionID: m2cExecID(99),
			})
			prefix := m.name("claude", session)
			lockPath := filepath.Join(m.dir, sessionsLock)

			var release func()
			t.Cleanup(func() {
				if release != nil {
					release()
				}
			})
			inD9 := false
			var waitedAfterHub time.Duration
			m.pause = func(d time.Duration) {
				now = now.Add(d)
				if inD9 {
					waitedAfterHub += d
					if tc.releaseAtWait > 0 && waitedAfterHub >= tc.releaseAtWait && release != nil {
						release()
						release = nil
					}
				}
			}
			deadline := start.Add(DefaultDeadline)
			if tc.expireTempRestrict {
				origRestrict := m.restrict
				m.restrict = func(p string) error {
					if inD9 && p != m.dir {
						// Advance the remaining 4 ms to deadline - reserve during temp prep.
						now = deadline.Add(-tc.wantRem)
					}
					return origRestrict(p)
				}
			}
			origLockOpen := openSessionsLock
			t.Cleanup(func() { openSessionsLock = origLockOpen })
			opensAfterHub := 0
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				f, err := origLockOpen(path, flags, perm)
				if inD9 && path == lockPath && err == nil {
					opensAfterHub++
				}
				return f, err
			}

			regCalls := 0
			h := &m2cHub{
				regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
					regCalls++
					if regCalls == 1 {
						return hubclient.SessionResponse{}, lostWithHighest(2)
					}
					// On the D9 retry reply, registerWithAttempt immediately runs preInspect(ctx, floor)
					// with retained=2. Contend the lock here so failMandatoryInspect runs retainGeneration.
					now = deadline.Add(-tc.remAtHub)
					_ = os.Remove(prefix)
					u, err := m.lock(0)
					if err != nil {
						t.Fatalf("hold lock before D9 recheck: %v", err)
					}
					release = sync.OnceFunc(u)
					inD9 = true
					return m2cClassifiedSession(m2cExecID(100), 3, m2cExecID(99), "hook", "stale_retry", true), nil
				},
			}
			target := filepath.Join(root, "d9.go")
			r := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, session, root, target)),
				Hub:        h,
				Memory:     m,
				Getenv:     successionProfile(t, getenv, true),
				Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
				Now:        m.mono,
				logAfter:   never,
			}.withHubProfile()
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			out := r.execute(ctx, &runState{stage: "read"})
			assertAllow(t, ClientClaude, out)
			if regCalls != 2 {
				t.Fatalf("RegisterSession calls = %d, want 2 (D9 retry path)", regCalls)
			}
			if waitedAfterHub != tc.wantWait {
				t.Fatalf("D9 wait = %v, want %v", waitedAfterHub, tc.wantWait)
			}
			if opensAfterHub != tc.wantOpens {
				t.Fatalf("D9 lock opens = %d, want %d", opensAfterHub, tc.wantOpens)
			}
			if rem := deadline.Sub(now); rem != tc.wantRem {
				t.Fatalf("remaining after D9 hook = %v, want %v", rem, tc.wantRem)
			}
			if release != nil {
				release()
				release = nil
			}
			wantGen := 0
			if tc.wantRestoredG2 {
				wantGen = 2
			}
			if got := m.Recall("claude", session); got != wantGen {
				t.Fatalf("Recall after D9 fallback = G%d, want G%d", got, wantGen)
			}
			if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
				t.Fatalf("leftover temp files after D9 fallback: %v (%v)", temps, err)
			}
		})
	}
}

func TestUpdateAttentionDeadlineStopsBeforeEachStep(t *testing.T) {
	newTracker := func(t *testing.T) (fileMemory, *time.Time, time.Time, *struct {
		mkdirs, dirRestricts, tmpCreates, tmpRestricts, lockOpens, reads, opensPrepared, removes int
	}) {
		t.Helper()
		m := newFileMemory(t)
		start := time.Now().Add(time.Hour)
		now := start
		deadline := start.Add(20 * time.Millisecond)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		counts := &struct {
			mkdirs, dirRestricts, tmpCreates, tmpRestricts, lockOpens, reads, opensPrepared, removes int
		}{}
		origMkdir, origCreate, origLockOpen, origRead, origOpenPrep, origRemove := mkdirSessionDir, createSessionTempFile, openSessionsLock, readSessionTextFile, openPreparedSessionFile, removeSessionFile
		t.Cleanup(func() {
			mkdirSessionDir = origMkdir
			createSessionTempFile = origCreate
			openSessionsLock = origLockOpen
			readSessionTextFile = origRead
			openPreparedSessionFile = origOpenPrep
			removeSessionFile = origRemove
		})
		origRestrict := m.restrict
		m.restrict = func(p string) error {
			if p == m.dir {
				counts.dirRestricts++
			} else {
				counts.tmpRestricts++
			}
			return origRestrict(p)
		}
		mkdirSessionDir = func(p string, perm os.FileMode) error {
			if p == m.dir {
				counts.mkdirs++
			}
			return origMkdir(p, perm)
		}
		createSessionTempFile = func(dir, pattern string) (*os.File, error) {
			if dir == m.dir {
				counts.tmpCreates++
			}
			return origCreate(dir, pattern)
		}
		lockPath := filepath.Join(m.dir, sessionsLock)
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			f, err := origLockOpen(path, flags, perm)
			if path == lockPath && err == nil {
				counts.lockOpens++
			}
			return f, err
		}
		readSessionTextFile = func(path string) ([]byte, error) {
			if strings.HasSuffix(path, ".attention") {
				counts.reads++
			}
			return origRead(path)
		}
		openPreparedSessionFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
			counts.opensPrepared++
			return origOpenPrep(name, flag, perm)
		}
		removeSessionFile = func(path string) error {
			if strings.HasPrefix(filepath.Base(path), ".tmp-") {
				counts.removes++
			}
			return origRemove(path)
		}
		return m, &now, deadline, counts
	}

	t.Run("expired before directory skips all filesystem and lock work", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		*now = deadline
		callbackRan := false
		err := m.updateAttentionDeadline("claude", "att-exp-dir", deadline, func(*toldState) bool {
			callbackRan = true
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.mkdirs != 0 || c.dirRestricts != 0 || c.tmpCreates != 0 || c.tmpRestricts != 0 || c.lockOpens != 0 || c.reads != 0 || callbackRan {
			t.Fatalf("work ran past deadline: %+v callback=%t", *c, callbackRan)
		}
		// Runner.attentionNote skips failure logging and returns empty on deadline expiry.
		env := failureEnv(t)
		logCalled := false
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Getenv:     env,
			Now:        m.mono,
			logAfter: func(time.Duration) <-chan time.Time {
				logCalled = true
				return never(0)
			},
			openLog: func(string, int, os.FileMode) (logFile, error) {
				logCalled = true
				return nil, os.ErrPermission
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "att-exp-dir"}
		if note := r.attentionNote(ctx, ev, pending(100, 1, 0), false, 0); note != "" || logCalled {
			t.Fatalf("attentionNote past deadline = (%q, logCalled=%t), want empty and no log", note, logCalled)
		}
	})

	t.Run("expired after MkdirAll skips directory ACL", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevMkdir := mkdirSessionDir
		mkdirSessionDir = func(p string, perm os.FileMode) error {
			err := prevMkdir(p, perm)
			if p == m.dir {
				*now = deadline
			}
			return err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-acl", deadline, func(*toldState) bool { return true })
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.mkdirs != 1 || c.dirRestricts != 0 || c.tmpCreates != 0 || c.lockOpens != 0 {
			t.Fatalf("counts after MkdirAll expiry = %+v, want only mkdirs=1", *c)
		}
	})

	t.Run("expired after directory ACL skips temp creation", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevRestrict := m.restrict
		m.restrict = func(p string) error {
			err := prevRestrict(p)
			if p == m.dir {
				*now = deadline
			}
			return err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-tmp", deadline, func(*toldState) bool { return true })
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.dirRestricts != 1 || c.tmpCreates != 0 || c.lockOpens != 0 {
			t.Fatalf("counts after dir ACL expiry = %+v, want only dirRestricts=1", *c)
		}
	})

	t.Run("expired after CreateTemp skips temp ACL and lock", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevCreate := createSessionTempFile
		createSessionTempFile = func(dir, pattern string) (*os.File, error) {
			f, err := prevCreate(dir, pattern)
			if dir == m.dir && err == nil {
				*now = deadline
			}
			return f, err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-tmpacl", deadline, func(*toldState) bool { return true })
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.tmpCreates != 1 || c.tmpRestricts != 0 || c.lockOpens != 0 {
			t.Fatalf("counts after CreateTemp expiry = %+v, want tmpCreates=1 only", *c)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files: %v (%v)", temps, err)
		}
	})

	t.Run("expired after temp ACL removes unpublished temp and skips lock acquisition", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevRestrict := m.restrict
		m.restrict = func(p string) error {
			err := prevRestrict(p)
			if p != m.dir {
				*now = deadline
			}
			return err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-lock", deadline, func(*toldState) bool { return true })
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.tmpRestricts != 1 || c.lockOpens != 0 || c.removes != 0 {
			t.Fatalf("counts after temp ACL expiry = %+v, want tmpRestricts=1, lockOpens=0, removes=0", *c)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files: %v (%v)", temps, err)
		}
	})

	t.Run("contended lock wait caps at caller deadline instead of 50 ms", func(t *testing.T) {
		m, now, _, _ := newTracker(t)
		deadline := now.Add(14 * time.Millisecond)
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var waited time.Duration
		m.pause = func(d time.Duration) {
			*now = now.Add(d)
			waited += d
		}
		if err := m.updateAttentionDeadline("claude", "att-wait-cap", deadline, func(*toldState) bool { return true }); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("contended updateAttentionDeadline = %v, want ErrDeadlineExceeded", err)
		}
		if waited != 14*time.Millisecond {
			t.Fatalf("waited = %v, want 14ms (capped at caller deadline)", waited)
		}
	})

	t.Run("expired after lock grant skips readSessionText and callback", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		m.now = func() time.Time {
			// touchSessionsLock calls m.clock()() after lock grant.
			*now = deadline
			return *now
		}
		callbackRan := false
		err := m.updateAttentionDeadline("claude", "att-exp-grant", deadline, func(*toldState) bool {
			callbackRan = true
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.reads != 0 || callbackRan {
			t.Fatalf("ran after post-grant expiry: reads=%d callback=%t", c.reads, callbackRan)
		}
	})

	t.Run("expired during readSessionText skips callback", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevRead := readSessionTextFile
		readSessionTextFile = func(path string) ([]byte, error) {
			raw, err := prevRead(path)
			if strings.HasSuffix(path, ".attention") {
				*now = deadline
			}
			return raw, err
		}
		callbackRan := false
		err := m.updateAttentionDeadline("claude", "att-exp-read", deadline, func(*toldState) bool {
			callbackRan = true
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if c.reads != 1 || callbackRan {
			t.Fatalf("ran after read expiry: reads=%d callback=%t", c.reads, callbackRan)
		}
	})

	t.Run("expired before refreshAttention keeps aged mtime untouched", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		start := *now
		if err := m.updateAttention("claude", "att-exp-refresh", func(s *toldState) bool {
			s.Latest, s.Told = Counts{1, 0}, Counts{1, 0}
			return true
		}); err != nil {
			t.Fatal(err)
		}
		attPath := m.counts("claude", "att-exp-refresh")
		old := start.Add(-48 * time.Hour)
		if err := os.Chtimes(attPath, old, old); err != nil {
			t.Fatal(err)
		}
		c.opensPrepared = 0
		err := m.updateAttentionDeadline("claude", "att-exp-refresh", deadline, func(*toldState) bool {
			*now = deadline
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		info, statErr := os.Stat(attPath)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if !info.ModTime().Equal(old) || c.opensPrepared != 0 {
			t.Fatalf("refreshAttention or replace ran past deadline: mtime=%v want=%v opensPrepared=%d", info.ModTime(), old, c.opensPrepared)
		}
	})

	t.Run("expired before replacePrepared open does not open temp or return note", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Now: func() time.Time {
				// attentionNote calls r.now() inside the callback to decide the note.
				*now = deadline
				return *now
			},
		}
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "att-exp-prepopen"}
		if note := r.attentionNote(ctx, ev, pending(100, 1, 0), false, 0); note != "" {
			t.Fatalf("attentionNote returned %q despite expired replacePrepared", note)
		}
		if c.opensPrepared != 0 {
			t.Fatalf("openPreparedSessionFile calls = %d, want 0", c.opensPrepared)
		}
		if _, err := os.Stat(m.counts("claude", "att-exp-prepopen")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attention file written past deadline: %v", err)
		}
	})

	t.Run("expired after openPreparedSessionFile skips write and rename", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevOpen := openPreparedSessionFile
		var openedTmp string
		openPreparedSessionFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
			f, err := prevOpen(name, flag, perm)
			if err == nil {
				openedTmp = name
				*now = deadline
			}
			return f, err
		}
		origClose := closeSessionTempFile
		t.Cleanup(func() { closeSessionTempFile = origClose })
		wroteAfterOpen := false
		closeSessionTempFile = func(f *os.File) error {
			err := origClose(f)
			if f.Name() == openedTmp {
				wroteAfterOpen = true
			}
			return err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-prepwrite", deadline, func(s *toldState) bool {
			s.Latest = Counts{1, 0}
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if wroteAfterOpen {
			t.Fatal("writePreparedSessionFile wrote past deadline after OpenFile")
		}
		if _, statErr := os.Stat(m.counts("claude", "att-exp-prepwrite")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("attention file renamed past deadline: %v", statErr)
		}
		if c.removes != 0 {
			t.Fatalf("deferred temp remove ran past deadline: removes=%d", c.removes)
		}
	})

	t.Run("expired after writePreparedSessionFile skips rename", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		origClose := closeSessionTempFile
		t.Cleanup(func() { closeSessionTempFile = origClose })
		closes := 0
		closeSessionTempFile = func(f *os.File) error {
			err := origClose(f)
			closes++
			// Close 1 is prepareSessionFileDeadline; close 2 is writePreparedSessionFileDeadline.
			if closes == 2 {
				*now = deadline
			}
			return err
		}
		err := m.updateAttentionDeadline("claude", "att-exp-rename", deadline, func(s *toldState) bool {
			s.Latest = Counts{2, 0}
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("err = %v, want ErrDeadlineExceeded", err)
		}
		if _, statErr := os.Stat(m.counts("claude", "att-exp-rename")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("attention file renamed past deadline: %v", statErr)
		}
		if c.removes != 0 {
			t.Fatalf("deferred temp remove ran past deadline: removes=%d", c.removes)
		}
	})

	t.Run("temp write consumes the 50 ms replacement budget", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		prevClose := closeSessionTempFile
		t.Cleanup(func() { closeSessionTempFile = prevClose })
		closeSessionTempFile = func(f *os.File) error {
			err := prevClose(f)
			if c.opensPrepared != 0 {
				*now = now.Add(hookLockBudget)
			}
			return err
		}
		// The caller still has time after the write, but the replacement does not.
		deadline = deadline.Add(time.Second)
		err := m.updateAttentionDeadline("claude", "att-replace-budget", deadline, func(s *toldState) bool {
			s.Latest = Counts{2, 0}
			return true
		})
		if !errors.Is(err, os.ErrDeadlineExceeded) || c.opensPrepared != 1 || c.removes != 1 {
			t.Fatalf("expired replacement = %v, counts = %+v", err, *c)
		}
		if _, err := os.Stat(m.counts("claude", "att-replace-budget")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attention file was published after the replacement deadline: %v", err)
		}
	})

	t.Run("deadline-free temp write keeps a fresh rename budget", func(t *testing.T) {
		m, now, _, c := newTracker(t)
		prevClose := closeSessionTempFile
		t.Cleanup(func() { closeSessionTempFile = prevClose })
		closeSessionTempFile = func(f *os.File) error {
			err := prevClose(f)
			if c.opensPrepared != 0 {
				*now = now.Add(hookLockBudget)
			}
			return err
		}
		want := toldState{Latest: Counts{2, 0}}
		err := m.updateAttention("claude", "att-no-deadline", func(s *toldState) bool {
			*s = want
			return true
		})
		if err != nil {
			t.Fatalf("deadline-free replacement = %v", err)
		}
		got, err := os.ReadFile(m.counts("claude", "att-no-deadline"))
		if err != nil || string(got) != want.line()+"\n" {
			t.Fatalf("published attention = %q, err = %v, want %q", got, err, want.line()+"\n")
		}
	})

	t.Run("expired before deferred remove skips removeSessionFile", func(t *testing.T) {
		m, now, deadline, c := newTracker(t)
		err := m.updateAttentionDeadline("claude", "att-exp-remove", deadline, func(*toldState) bool {
			*now = deadline
			return false
		})
		if err != nil {
			t.Fatalf("err = %v, want nil when callback declines write", err)
		}
		if c.tmpCreates != 1 || c.removes != 0 {
			t.Fatalf("counts = %+v, want tmpCreates=1 and removes=0 past deadline", *c)
		}
	})

	t.Run("unused temp file is removed before deadline", func(t *testing.T) {
		m, _, deadline, c := newTracker(t)
		if err := m.updateAttentionDeadline("claude", "att-clean-remove", deadline, func(*toldState) bool {
			return false
		}); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if c.tmpCreates != 1 || c.removes != 1 {
			t.Fatalf("counts = %+v, want tmpCreates=1 and removes=1 before deadline", *c)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files before deadline: %v (%v)", temps, err)
		}
	})

	t.Run("mid-call cancellation aborts attentionNote and cursorFollow before write", func(t *testing.T) {
		for _, kind := range []string{"attentionNote", "cursorFollow"} {
			t.Run(kind, func(t *testing.T) {
				m := newFileMemory(t)
				ctx, cancel := context.WithCancel(t.Context())
				origRead := readSessionTextFile
				t.Cleanup(func() { readSessionTextFile = origRead })
				readSessionTextFile = func(path string) ([]byte, error) {
					raw, err := origRead(path)
					if strings.HasSuffix(path, ".attention") {
						cancel()
					}
					return raw, err
				}
				r := Runner{ClientName: "cursor", Memory: m}
				ev := Event{Client: ClientCursor, Kind: KindPrompt, SessionID: "mid-cancel-" + kind}
				if kind == "attentionNote" {
					if note := r.attentionNote(ctx, ev, pending(100, 1, 0), false, 0); note != "" {
						t.Fatalf("attentionNote after mid-call cancel = %q, want empty", note)
					}
				} else {
					if r.cursorFollow(ctx, ev, pending(100, 1, 0), 0) {
						t.Fatal("cursorFollow after mid-call cancel = true, want false")
					}
				}
				if _, err := os.Stat(m.counts("cursor", ev.SessionID)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("wrote attention file after mid-call cancel: %v", err)
				}
			})
		}
	})

	t.Run("cursorFollow skips expired deadline without logging", func(t *testing.T) {
		m, now, deadline, _ := newTracker(t)
		*now = deadline
		logCalled := false
		r := Runner{
			ClientName: "cursor",
			Memory:     m,
			Getenv:     failureEnv(t),
			Now:        m.mono,
			logAfter: func(time.Duration) <-chan time.Time {
				logCalled = true
				return never(0)
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientCursor, Kind: KindStop, SessionID: "cursor-exp"}
		if r.cursorFollow(ctx, ev, pending(100, 1, 0), 0) || logCalled {
			t.Fatalf("cursorFollow past deadline logged=%t, want false and no log", logCalled)
		}
	})
}

func TestRecordFailureDeadlineBoundsAndSkipsPastDeadline(t *testing.T) {
	t.Run("at work deadline still logs with full 50 ms D3 post-deadline budget", func(t *testing.T) {
		env := failureEnv(t)
		past := time.Now().Add(-time.Second)
		ctx, cancel := context.WithDeadline(t.Context(), past)
		defer cancel()
		if ctx.Err() == nil {
			t.Fatal("expected work deadline ctx to be expired")
		}
		var gotBudget time.Duration
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Getenv:     env,
			Now:        func() time.Time { return past },
			logAfter: func(d time.Duration) <-chan time.Time {
				gotBudget = d
				return never(0)
			},
		}.withHubProfile()
		r.recordFailureDeadline(ctx, stageSessionFiles, failSessionsLock, nil)
		if gotBudget != failureLogBudget {
			t.Fatalf("budget at work deadline = %v, want %v", gotBudget, failureLogBudget)
		}
		fails, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10)
		if err != nil || len(fails) != 1 || fails[0].Error != string(failSessionsLock) {
			t.Fatalf("failure dropped at work deadline: fails=%+v err=%v", fails, err)
		}
	})

	t.Run("partial overrun past work deadline caps failure log at deadline plus 50 ms", func(t *testing.T) {
		env := failureEnv(t)
		workDeadline := time.Now().Add(time.Hour)
		now := workDeadline.Add(35 * time.Millisecond)
		ctx, cancel := context.WithDeadline(t.Context(), workDeadline)
		defer cancel()
		var gotBudget time.Duration
		blockOpen := make(chan struct{})
		t.Cleanup(func() { close(blockOpen) })
		r := Runner{
			ClientName: "claude",
			Getenv:     env,
			Now:        func() time.Time { return now },
			openLog: func(string, int, os.FileMode) (logFile, error) {
				<-blockOpen
				return nil, os.ErrPermission
			},
			logAfter: func(d time.Duration) <-chan time.Time {
				gotBudget = d
				ch := make(chan time.Time, 1)
				ch <- now
				return ch
			},
		}.withHubProfile()
		r.recordFailureDeadline(ctx, stageSessionFiles, failSessionsLock, nil)
		if gotBudget != 15*time.Millisecond {
			t.Fatalf("budget 35ms past work deadline = %v, want 15ms", gotBudget)
		}
	})

	t.Run("at or past work deadline plus 50 ms skips logging", func(t *testing.T) {
		workDeadline := time.Now().Add(time.Hour)
		ctx, cancel := context.WithDeadline(t.Context(), workDeadline)
		defer cancel()
		called := false
		r := Runner{
			ClientName: "claude",
			Getenv:     failureEnv(t),
			Now:        func() time.Time { return workDeadline.Add(failureLogBudget) },
			logAfter: func(time.Duration) <-chan time.Time {
				called = true
				return never(0)
			},
			openLog: func(string, int, os.FileMode) (logFile, error) {
				called = true
				return nil, os.ErrPermission
			},
		}.withHubProfile()
		r.recordFailureDeadline(ctx, stageSessionFiles, failSessionsLock, nil)
		if called {
			t.Fatal("recordFailureDeadline ran past work deadline + 50ms")
		}
	})

	t.Run("attention failure before work deadline keeps 50 ms budget without exceeding deadline plus 50 ms", func(t *testing.T) {
		env := failureEnv(t)
		m := sessionsFor(env)
		start := time.Now().Add(time.Hour)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		m.pause = func(d time.Duration) { now = now.Add(d) }

		// 65 ms left: updateAttention waits 50 ms and fails with failSessionsLock at deadline-15ms;
		// the log budget is min(50ms, (deadline+50ms) - now) = 50ms.
		deadline := start.Add(65 * time.Millisecond)
		var gotBudget time.Duration
		blockOpen := make(chan struct{})
		t.Cleanup(func() { close(blockOpen) })
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Getenv:     env,
			Now:        m.mono,
			openLog: func(string, int, os.FileMode) (logFile, error) {
				<-blockOpen
				return nil, os.ErrPermission
			},
			logAfter: func(d time.Duration) <-chan time.Time {
				gotBudget = d
				ch := make(chan time.Time, 1)
				ch <- now
				return ch
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "att-log-cap"}
		if note := r.attentionNote(ctx, ev, pending(100, 1, 0), false, 0); note != "" {
			t.Fatalf("attentionNote = %q, want empty", note)
		}
		if gotBudget != failureLogBudget {
			t.Fatalf("failure log budget = %v, want %v", gotBudget, failureLogBudget)
		}
	})
}

func TestToldRevisionDeadlineStopsBeforeLockReadAndLog(t *testing.T) {
	t.Run("expired before lock skips lock, read, and failure log", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Now().Add(time.Hour)
		deadline := start
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return deadline }
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(m.dir, sessionsLock)
		origLockOpen, origRead := openSessionsLock, readSessionTextFile
		t.Cleanup(func() {
			openSessionsLock = origLockOpen
			readSessionTextFile = origRead
		})
		lockOpens, reads := 0, 0
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			f, err := origLockOpen(path, flags, perm)
			if path == lockPath && err == nil {
				lockOpens++
			}
			return f, err
		}
		readSessionTextFile = func(path string) ([]byte, error) {
			if strings.HasSuffix(path, ".attention") {
				reads++
			}
			return origRead(path)
		}
		logCalled := false
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Getenv:     failureEnv(t),
			Now:        m.mono,
			logAfter: func(time.Duration) <-chan time.Time {
				logCalled = true
				return never(0)
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "told-exp"}
		if rev := r.toldRevision(ctx, ev); rev != fromReplay {
			t.Fatalf("toldRevision = %d, want fromReplay", rev)
		}
		if lockOpens != 0 || reads != 0 || logCalled {
			t.Fatalf("ran past deadline: lockOpens=%d reads=%d logCalled=%t", lockOpens, reads, logCalled)
		}
	})

	t.Run("contended lock wait caps at caller deadline and skips failure log", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Now().Add(time.Hour)
		now := start
		deadline := start.Add(14 * time.Millisecond)
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		if err := m.directory(); err != nil {
			t.Fatal(err)
		}
		unlock, err := m.lock(0)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		var waited time.Duration
		m.pause = func(d time.Duration) {
			now = now.Add(d)
			waited += d
		}
		logCalled := false
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Getenv:     failureEnv(t),
			Now:        m.mono,
			logAfter: func(time.Duration) <-chan time.Time {
				logCalled = true
				return never(0)
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "told-wait-cap"}
		if rev := r.toldRevision(ctx, ev); rev != fromReplay {
			t.Fatalf("toldRevision = %d, want fromReplay", rev)
		}
		if waited != 14*time.Millisecond || logCalled {
			t.Fatalf("waited=%v logCalled=%t, want 14ms and false", waited, logCalled)
		}
	})

	t.Run("expired after lock grant skips readSessionText and failure log", func(t *testing.T) {
		m := newFileMemory(t)
		start := time.Now().Add(time.Hour)
		now := start
		deadline := start.Add(20 * time.Millisecond)
		m.mono = func() time.Time { return now }
		m.now = func() time.Time {
			now = deadline
			return now
		}
		origRead := readSessionTextFile
		t.Cleanup(func() { readSessionTextFile = origRead })
		reads := 0
		readSessionTextFile = func(path string) ([]byte, error) {
			if strings.HasSuffix(path, ".attention") {
				reads++
			}
			return origRead(path)
		}
		logCalled := false
		r := Runner{
			ClientName: "claude",
			Memory:     m,
			Getenv:     failureEnv(t),
			Now:        m.mono,
			logAfter: func(time.Duration) <-chan time.Time {
				logCalled = true
				return never(0)
			},
		}.withHubProfile()
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPrompt, SessionID: "told-exp-grant"}
		if rev := r.toldRevision(ctx, ev); rev != fromReplay {
			t.Fatalf("toldRevision = %d, want fromReplay", rev)
		}
		if reads != 0 || logCalled {
			t.Fatalf("ran past post-grant deadline: reads=%d logCalled=%t", reads, logCalled)
		}
	})
}

func TestExpiredContextKeepsSuccessionAndStopsOffInspectBeforeIO(t *testing.T) {
	t.Run("expired context does not flip successionEnabled off", func(t *testing.T) {
		getenv := successionProfile(t, failureEnv(t), true)
		r := Runner{ClientName: "claude", Getenv: getenv}.withHubProfile()
		pastCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		ev := Event{Client: ClientClaude, Kind: KindPostTool, SessionID: "exp-succ"}
		attempt := r.newRegistrationAttempt(pastCtx, &runState{stage: "shell session"}, ev, "shell session")
		if !attempt.successionEnabled {
			t.Fatal("expired context flipped attempt.successionEnabled to false")
		}
		canceledCtx, cancel2 := context.WithCancel(t.Context())
		cancel2()
		attempt2 := r.newRegistrationAttempt(canceledCtx, &runState{stage: "shell session"}, ev, "shell session")
		if !attempt2.successionEnabled {
			t.Fatal("canceled context flipped attempt.successionEnabled to false")
		}
	})

	for _, enabled := range []bool{true, false} {
		label := "OFF"
		if enabled {
			label = "ON"
		}
		t.Run("preInspect and inspectEvidenceWithTouch "+label+" stop before lstat and lock at expired deadline", func(t *testing.T) {
			getenv := successionProfile(t, failureEnv(t), enabled)
			m := sessionsFor(getenv)
			start := time.Now().Add(time.Hour)
			deadline := start
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return deadline }
			m.Remember("claude", "exp-inspect-"+label, 2)

			origLstat, origLockOpen := lstatSessionFile, openSessionsLock
			t.Cleanup(func() {
				lstatSessionFile = origLstat
				openSessionsLock = origLockOpen
			})
			lstats, lockOpens := 0, 0
			lstatSessionFile = func(path string) (os.FileInfo, error) {
				lstats++
				return origLstat(path)
			}
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				lockOpens++
				return origLockOpen(path, flags, perm)
			}

			// Direct inspectEvidenceWithTouch must stop before lstat and lock on both ON and OFF.
			if _, err := m.inspectEvidenceWithTouch("claude", "exp-inspect-"+label, deadline, enabled, false, true); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("inspectEvidenceWithTouch %s = %v, want ErrDeadlineExceeded", label, err)
			}
			if lstats != 0 || lockOpens != 0 {
				t.Fatalf("inspectEvidenceWithTouch %s did I/O past deadline: lstats=%d lockOpens=%d", label, lstats, lockOpens)
			}

			// preInspect on PostTool shell (OFF pre-check path) and PreTool must also stop before lstat and lock.
			r := Runner{ClientName: "claude", Memory: m, Getenv: getenv}.withHubProfile()
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			for _, kind := range []Kind{KindPostTool, KindPreTool} {
				ev := Event{Client: ClientClaude, Kind: kind, SessionID: "exp-inspect-" + label}
				attempt := r.newRegistrationAttempt(ctx, &runState{stage: "shell session"}, ev, "shell session")
				if attempt.successionEnabled != enabled {
					t.Fatalf("successionEnabled = %t, want %t", attempt.successionEnabled, enabled)
				}
				if _, _, err := attempt.preInspect(ctx, 0); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("preInspect %s %v = %v, want ErrDeadlineExceeded", label, kind, err)
				}
				if lstats != 0 || lockOpens != 0 {
					t.Fatalf("preInspect %s %v did I/O past deadline: lstats=%d lockOpens=%d", label, kind, lstats, lockOpens)
				}
			}
		})

		t.Run("inspectEvidenceWithTouch "+label+" stops before lock when dir lstat crosses deadline", func(t *testing.T) {
			getenv := successionProfile(t, failureEnv(t), enabled)
			m := sessionsFor(getenv)
			start := time.Now().Add(time.Hour)
			now := start
			deadline := start.Add(10 * time.Millisecond)
			m.now = func() time.Time { return start }
			m.mono = func() time.Time { return now }
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}

			origLstat, origLockOpen := lstatSessionFile, openSessionsLock
			t.Cleanup(func() {
				lstatSessionFile = origLstat
				openSessionsLock = origLockOpen
			})
			lockOpens := 0
			lstatSessionFile = func(path string) (os.FileInfo, error) {
				info, err := origLstat(path)
				if path == m.dir {
					now = deadline
				}
				return info, err
			}
			openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
				lockOpens++
				return origLockOpen(path, flags, perm)
			}

			if _, err := m.inspectEvidenceWithTouch("claude", "exp-after-lstat-"+label, deadline, enabled, false, true); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("inspectEvidenceWithTouch %s after lstat expiry = %v, want ErrDeadlineExceeded", label, err)
			}
			if lockOpens != 0 {
				t.Fatalf("inspectEvidenceWithTouch %s opened lock past deadline after dir lstat: %d", label, lockOpens)
			}
		})
	}
}

func TestReadExactRecordOpenRaceLstatDeadlineAndDamage(t *testing.T) {
	t.Run("late open-race lstat returns deadline exceeded instead of absence", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "open-race.execution")
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origOpen, origLstat := exactRecordOpen, lstatSessionFile
		t.Cleanup(func() {
			exactRecordOpen = origOpen
			lstatSessionFile = origLstat
		})
		openCalled := false
		exactRecordOpen = func(string, exactRecordID) (*os.File, error) {
			openCalled = true
			return nil, os.ErrNotExist
		}
		lstatSessionFile = func(p string) (os.FileInfo, error) {
			if openCalled && p == path {
				clock = deadline
				return nil, os.ErrNotExist
			}
			return origLstat(p)
		}
		if _, st, err := readExactRecordDeadline(path, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) || st != "" {
			t.Fatalf("late open-race lstat = (%v, %v), want (\"\", ErrDeadlineExceeded)", st, err)
		}
	})

	t.Run("late open-race non-absent lstat keeps damage", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "open-race-dir.execution")
		if err := os.WriteFile(path, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origOpen, origLstat := exactRecordOpen, lstatSessionFile
		t.Cleanup(func() {
			exactRecordOpen = origOpen
			lstatSessionFile = origLstat
		})
		openCalled := false
		exactRecordOpen = func(p string, _ exactRecordID) (*os.File, error) {
			openCalled = true
			_ = os.Remove(p)
			if mkErr := os.Mkdir(p, 0o700); mkErr != nil {
				t.Fatal(mkErr)
			}
			return nil, os.ErrNotExist
		}
		lstatSessionFile = func(p string) (os.FileInfo, error) {
			info, err := origLstat(p)
			if openCalled && p == path {
				clock = deadline
			}
			return info, err
		}
		if _, st, err := readExactRecordDeadline(path, func() time.Time { return clock }, deadline); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("late open-race dir = (%v, %v), want (FileDamaged, ErrInvalidRecord)", st, err)
		}
	})
}

func TestOFFInspectionAndFinalInspectReturnMandatoryTimeoutPastDeadline(t *testing.T) {
	newEditEnv := func(t *testing.T, session string) (string, func(string) string, fileMemory, *time.Time, time.Time, *m2cHub, Runner) {
		t.Helper()
		root := gitRepo(t)
		getenv := successionProfile(t, failureEnv(t), false)
		m := sessionsFor(getenv)
		start := time.Now().Add(time.Hour)
		now := start
		deadline := start.Add(DefaultDeadline)
		m.now = func() time.Time { return start }
		m.mono = func() time.Time { return now }
		m.Remember("claude", session, 2)
		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				return hubclient.SessionResponse{ExecutionID: m2cExecID(80), Generation: 3}, nil
			},
		}
		target := filepath.Join(root, "a.go")
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, session, root, target)),
			Hub:        h,
			Memory:     m,
			Getenv:     getenv,
			Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:        m.mono,
			logAfter:   never,
		}.withHubProfile()
		return root, getenv, m, &now, deadline, h, r
	}

	t.Run("OFF inspect late lock open returns mandatory timeout and blocks registration and TouchFiles", func(t *testing.T) {
		_, _, m, now, deadline, h, r := newEditEnv(t, "off-late-lock")
		lockPath := filepath.Join(m.dir, sessionsLock)
		origLockOpen := openSessionsLock
		t.Cleanup(func() { openSessionsLock = origLockOpen })
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			f, err := origLockOpen(path, flags, perm)
			if path == lockPath && err == nil {
				*now = deadline
			}
			return f, err
		}
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		state := &runState{stage: "read"}
		out := r.execute(ctx, state)
		assertAllow(t, ClientClaude, out)
		if _, err := state.snapshot(); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("state failure = %v, want ErrDeadlineExceeded", err)
		}
		if _, merr := state.mandatoryStatus(nil); !errors.Is(merr, os.ErrDeadlineExceeded) {
			t.Fatalf("mandatoryStatus = %v, want ErrDeadlineExceeded", merr)
		}
		if len(h.trace) != 0 {
			t.Fatalf("OFF late lock open still called hub: %v", h.trace)
		}
		if gen, err := ReadGeneration(m.name("claude", "off-late-lock")); err != nil || gen != 2 {
			t.Fatalf("generation file changed after OFF late lock open: G%d (%v)", gen, err)
		}
	})

	t.Run("OFF inspect late read returns mandatory timeout and blocks registration and TouchFiles", func(t *testing.T) {
		_, _, m, now, deadline, h, r := newEditEnv(t, "off-late-read")
		prefix := m.name("claude", "off-late-read")
		origGenOpen := generationFileOpen
		t.Cleanup(func() { generationFileOpen = origGenOpen })
		generationFileOpen = func(path string) (*os.File, error) {
			f, err := origGenOpen(path)
			if path == prefix && err == nil {
				*now = deadline
			}
			return f, err
		}
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		state := &runState{stage: "read"}
		out := r.execute(ctx, state)
		assertAllow(t, ClientClaude, out)
		if _, err := state.snapshot(); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("state failure = %v, want ErrDeadlineExceeded", err)
		}
		if _, merr := state.mandatoryStatus(nil); !errors.Is(merr, os.ErrDeadlineExceeded) {
			t.Fatalf("mandatoryStatus = %v, want ErrDeadlineExceeded", merr)
		}
		if len(h.trace) != 0 {
			t.Fatalf("OFF late read still called hub: %v", h.trace)
		}
		if gen, err := ReadGeneration(prefix); err != nil || gen != 2 {
			t.Fatalf("generation file changed after OFF late read: G%d (%v)", gen, err)
		}
	})

	for _, lateTarget := range []string{"ended", "generation"} {
		t.Run("OFF finalInspectOFF late "+lateTarget+" read blocks publication and TouchFiles", func(t *testing.T) {
			session := "off-final-" + lateTarget
			_, _, m, now, deadline, h, r := newEditEnv(t, session)
			prefix := m.name("claude", session)
			wantPath := prefix
			if lateTarget == "ended" {
				wantPath = prefix + ".ended"
				if err := os.WriteFile(wantPath, []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Let preInspect complete before deadline, then expire during finalInspectOFF.
			var regDone bool
			prevReg := h.regFunc
			h.regFunc = func(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				resp, err := prevReg(ctx, req)
				regDone = true
				return resp, err
			}
			origGenOpen := generationFileOpen
			t.Cleanup(func() { generationFileOpen = origGenOpen })
			generationFileOpen = func(path string) (*os.File, error) {
				f, err := origGenOpen(path)
				if regDone && path == wantPath && err == nil {
					*now = deadline
				}
				return f, err
			}
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			state := &runState{stage: "read"}
			out := r.execute(ctx, state)
			assertAllow(t, ClientClaude, out)
			if _, err := state.snapshot(); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("state failure = %v, want ErrDeadlineExceeded", err)
			}
			if _, merr := state.mandatoryStatus(nil); !errors.Is(merr, os.ErrDeadlineExceeded) {
				t.Fatalf("mandatoryStatus = %v, want ErrDeadlineExceeded", merr)
			}
			for _, call := range h.trace {
				if strings.HasPrefix(call, "touch") {
					t.Fatalf("OFF late finalInspectOFF still sent dependent touch: %v", h.trace)
				}
			}
			if gen, err := ReadGeneration(prefix); err != nil || gen != 2 {
				t.Fatalf("OFF late finalInspectOFF published generation G%d (%v), want G2 unchanged", gen, err)
			}
		})
	}

	t.Run("OFF late confirming lstat reports mandatory timeout and blocks publication and Touch", func(t *testing.T) {
		session := "off-final-absent"
		_, _, m, now, deadline, h, r := newEditEnv(t, session)
		prefix := m.name("claude", session)
		prevReg := h.regFunc
		h.regFunc = func(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
			if err := os.Remove(prefix); err != nil {
				t.Fatal(err)
			}
			return prevReg(ctx, req)
		}
		origLstat := lstatSessionFile
		t.Cleanup(func() { lstatSessionFile = origLstat })
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			info, err := origLstat(path)
			if path == prefix && errors.Is(err, os.ErrNotExist) {
				*now = deadline
			}
			return info, err
		}
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		state := &runState{stage: "read"}
		assertAllow(t, ClientClaude, r.execute(ctx, state))
		if _, err := os.Stat(prefix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("generation published after late confirming lstat: stat error = %v", err)
		}
		if len(h.trace) != 1 || !strings.HasPrefix(h.trace[0], "register:") {
			t.Errorf("hub calls = %v, want only registration", h.trace)
		}
		if _, err := state.mandatoryStatus(nil); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("mandatoryStatus = %v, want ErrDeadlineExceeded", err)
		}
	})

	t.Run("OFF expiry during publication setup blocks dependent requests", func(t *testing.T) {
		for _, tc := range []struct {
			request, event, toolFields string
		}{
			{request: "TouchFiles"},
			{request: "Reconcile", event: "PreToolUse", toolFields: `,"tool_name":"Bash","tool_input":{"command":"echo hi"}`},
			{request: "EndExecution", event: "SessionEnd"},
		} {
			t.Run(tc.request, func(t *testing.T) {
				const session = "off-publication-expired"
				root, _, m, now, deadline, h, r := newEditEnv(t, session)
				prefix := m.name("claude", session)
				if tc.event != "" {
					r.EventName = tc.event
					r.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":%q%s}`, session, root, tc.event, tc.toolFields))
				}
				prevReg := h.regFunc
				h.regFunc = func(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
					reply, err := prevReg(ctx, req)
					reply.Capabilities = []string{"file_claims"}
					return reply, err
				}
				r.Status = func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return map[string]string{}, nil
				}
				r.shellTimeout = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
					return context.WithDeadline(ctx, deadline)
				}
				var tmp string
				origCreate := createSessionTempFile
				t.Cleanup(func() { createSessionTempFile = origCreate })
				createSessionTempFile = func(dir, pattern string) (*os.File, error) {
					f, err := origCreate(dir, pattern)
					if dir == m.dir && err == nil {
						tmp = f.Name()
						*now = deadline
					}
					return f, err
				}
				ctx, cancel := context.WithDeadline(t.Context(), deadline)
				defer cancel()
				state := &runState{stage: "read"}
				assertAllow(t, ClientClaude, r.execute(ctx, state))
				if err := ctx.Err(); err != nil {
					t.Fatalf("context timer fired before the fake deadline check: %v", err)
				}
				if tmp == "" {
					t.Fatal("publication setup did not create a temporary file")
				}
				if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("temporary file after publication setup expiry: stat error = %v, want ErrNotExist", err)
				}
				if gen, err := ReadGeneration(prefix); err != nil || gen != 2 {
					t.Errorf("generation after publication setup expiry = (G%d, %v), want (G2, nil)", gen, err)
				}
				if len(h.trace) != 1 || !strings.HasPrefix(h.trace[0], "register:") {
					t.Errorf("hub calls = %v, want only registration", h.trace)
				}
				if _, err := state.snapshot(); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("state failure = %v, want ErrDeadlineExceeded", err)
				}
			})
		}
	})
}
