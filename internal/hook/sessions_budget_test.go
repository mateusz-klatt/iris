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
	m := newFileMemory(t)
	m.mono = func() time.Time { return now }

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
			name:        "60 ms remaining keeps at least the 50 ms floor",
			deadline:    now.Add(60 * time.Millisecond),
			wantReserve: 20 * time.Millisecond,
			wantWait:    hookLockBudget,
		},
		{
			name:        "30 ms remaining never waits past caller deadline",
			deadline:    now.Add(30 * time.Millisecond),
			wantReserve: 10 * time.Millisecond,
			wantWait:    30 * time.Millisecond,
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
			mode := m.evidenceWait(tc.deadline, gotReserve)
			gotWait := mode.holdDeadline.Sub(now)
			if gotWait != tc.wantWait {
				t.Fatalf("evidenceWait duration = %v, want %v", gotWait, tc.wantWait)
			}
			if !tc.deadline.IsZero() && mode.holdDeadline.After(tc.deadline) {
				t.Fatalf("evidenceWait %v exceeded caller deadline %v", mode.holdDeadline, tc.deadline)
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

func TestEvidenceSecondTryOnHoldExpiry(t *testing.T) {
	for _, pathKind := range []string{"inspectEvidence", "finalAdmission"} {
		t.Run(pathKind, func(t *testing.T) {
			runStep := func(m fileMemory, session string, callerDeadline time.Time) (*runState, error) {
				if pathKind == "inspectEvidence" {
					_, err := m.inspectEvidenceDeadline("claude", session, callerDeadline, true, false)
					return nil, err
				}
				state := &runState{stage: "session"}
				a := &registrationAttempt{
					state:             state,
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
				_, err := a.finalInspectAndPublishON(callerDeadline)
				return state, err
			}

			setup := func(t *testing.T, session string) (fileMemory, *time.Time) {
				t.Helper()
				m := newFileMemory(t)
				now := time.Unix(1_750_000_000, 0)
				m.now = func() time.Time { return now }
				m.mono = func() time.Time { return now }
				m.Remember("claude", session, 1)
				m2cWriteExact(t, m, "claude", session, sessionproof.Record{
					Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
					Generation: 1, ExecutionID: m2cExecID(29),
				})
				return m, &now
			}

			t.Run("second try succeeds after releasing the lock", func(t *testing.T) {
				m, now := setup(t, "retry-ok")
				start := *now
				lockPath := filepath.Join(m.dir, sessionsLock)
				origLockOpen, origExactOpen := openSessionsLock, exactRecordOpen
				t.Cleanup(func() {
					openSessionsLock = origLockOpen
					exactRecordOpen = origExactOpen
				})
				opens, exactOpens := 0, 0
				releasedBeforeRetry := false
				openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
					if path == lockPath {
						opens++
						if opens == 2 {
							probe := fileMemory{dir: m.dir, now: m.now, mono: m.mono, restrict: m.restrict}
							openSessionsLock = origLockOpen
							unlock, err := probe.lock(0)
							if err == nil {
								releasedBeforeRetry = true
								unlock()
							}
						}
					}
					return origLockOpen(path, flags, perm)
				}
				exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
					exactOpens++
					if exactOpens == 1 {
						*now = now.Add(hookLockBudget)
					}
					return origExactOpen(path, expected)
				}
				if _, err := runStep(m, "retry-ok", start.Add(DefaultDeadline)); err != nil {
					t.Fatalf("second try failed: %v", err)
				}
				if opens != 2 || !releasedBeforeRetry {
					t.Fatalf("opens=%d releasedBeforeRetry=%t, want 2 and true", opens, releasedBeforeRetry)
				}
			})

			t.Run("second try hold expires and stops after one repeat", func(t *testing.T) {
				m, now := setup(t, "retry-fail")
				start := *now
				lockPath := filepath.Join(m.dir, sessionsLock)
				origLockOpen, origExactOpen := openSessionsLock, exactRecordOpen
				t.Cleanup(func() {
					openSessionsLock = origLockOpen
					exactRecordOpen = origExactOpen
				})
				opens := 0
				openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
					if path == lockPath {
						opens++
					}
					return origLockOpen(path, flags, perm)
				}
				exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
					*now = now.Add(hookLockBudget)
					return origExactOpen(path, expected)
				}
				if _, err := runStep(m, "retry-fail", start.Add(DefaultDeadline)); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("double expiry = %v, want ErrDeadlineExceeded", err)
				}
				if opens != 2 {
					t.Fatalf("lock opens = %d, want 2 (at most one repeat)", opens)
				}
			})

			t.Run("second try wait runs out and fails once", func(t *testing.T) {
				m, now := setup(t, "retry-wait-fail")
				start := *now
				m.pause = func(d time.Duration) { *now = now.Add(d) }
				lockPath := filepath.Join(m.dir, sessionsLock)
				origLockOpen, origExactOpen := openSessionsLock, exactRecordOpen
				t.Cleanup(func() {
					openSessionsLock = origLockOpen
					exactRecordOpen = origExactOpen
				})
				var release func()
				t.Cleanup(func() {
					if release != nil {
						release()
					}
				})
				opens, exactOpens := 0, 0
				openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
					if path == lockPath {
						opens++
						if opens == 2 {
							openSessionsLock = origLockOpen
							probe := fileMemory{dir: m.dir, now: m.now, mono: m.mono, restrict: m.restrict}
							unlock, err := probe.lock(0)
							if err != nil {
								t.Fatalf("hold lock before second try: %v", err)
							}
							release = sync.OnceFunc(unlock)
						}
					}
					return origLockOpen(path, flags, perm)
				}
				exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
					exactOpens++
					if exactOpens == 1 {
						*now = now.Add(hookLockBudget)
					}
					return origExactOpen(path, expected)
				}
				state, err := runStep(m, "retry-wait-fail", start.Add(DefaultDeadline))
				if !errors.Is(err, failSessionsLock) {
					t.Fatalf("second try wait timeout = %v, want failSessionsLock", err)
				}
				if opens != 2 {
					t.Fatalf("lock opens = %d, want 2", opens)
				}
				if state != nil {
					obs := state.observations()
					if len(obs) != 1 || obs[0] != SessionsLockTimeout {
						t.Fatalf("observations = %v, want single %q", obs, SessionsLockTimeout)
					}
				}
			})

			for _, tc := range []struct {
				name      string
				waitSpent time.Duration
			}{
				// 300 ms deadline has 100 ms reserve; hold adds 50 ms so remaining is 100 ms or 90 ms.
				{"remaining equals reserve", 150 * time.Millisecond},
				{"remaining below reserve", 160 * time.Millisecond},
			} {
				t.Run("no second try when "+tc.name, func(t *testing.T) {
					m, now := setup(t, "no-retry-"+strings.ReplaceAll(tc.name, " ", "-"))
					start := *now
					unlock, err := m.lock(0)
					if err != nil {
						t.Fatal(err)
					}
					release := sync.OnceFunc(unlock)
					t.Cleanup(release)
					var waited time.Duration
					m.pause = func(d time.Duration) {
						*now = now.Add(d)
						waited += d
						if waited >= tc.waitSpent {
							release()
						}
					}
					lockPath := filepath.Join(m.dir, sessionsLock)
					origLockOpen, origExactOpen := openSessionsLock, exactRecordOpen
					t.Cleanup(func() {
						openSessionsLock = origLockOpen
						exactRecordOpen = origExactOpen
					})
					opens := 0
					openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
						if path == lockPath {
							opens++
						}
						return origLockOpen(path, flags, perm)
					}
					exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
						*now = now.Add(hookLockBudget)
						return origExactOpen(path, expected)
					}
					if _, err := runStep(m, "no-retry-"+strings.ReplaceAll(tc.name, " ", "-"), start.Add(ReconcileDeadline)); !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatalf("expired hold = %v, want ErrDeadlineExceeded", err)
					}
					if opens != 1 {
						t.Fatalf("lock opens = %d, want 1 (too little time left for second try)", opens)
					}
				})
			}
		})
	}
}

func TestFinalAdmissionRepeatedWithoutPublishingTwice(t *testing.T) {
	t.Run("mandatory read timeout repeats once and publishes each file once", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		m := sessionsFor(getenv)
		start := time.Now().Add(time.Hour)
		now := start
		m.now = func() time.Time { return now }
		m.mono = func() time.Time { return now }
		m.Remember("claude", "pub-once", 1)
		m2cWriteExact(t, m, "claude", "pub-once", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 1, ExecutionID: m2cExecID(41),
		})

		prefix := m.name("claude", "pub-once")
		execPath := executionPath(prefix)
		lockPath := filepath.Join(m.dir, sessionsLock)
		origLockOpen, origExactOpen, origPublish := openSessionsLock, exactRecordOpen, publishSessionFile
		t.Cleanup(func() {
			openSessionsLock = origLockOpen
			exactRecordOpen = origExactOpen
			publishSessionFile = origPublish
		})

		var inFinal bool
		finalLockOpens, finalExactOpens := 0, 0
		openSessionsLock = func(path string, flags int, perm os.FileMode) (*os.File, error) {
			if inFinal && path == lockPath {
				finalLockOpens++
			}
			return origLockOpen(path, flags, perm)
		}
		exactRecordOpen = func(path string, expected exactRecordID) (*os.File, error) {
			if inFinal && path == execPath {
				finalExactOpens++
				if finalExactOpens == 1 {
					now = now.Add(hookLockBudget)
				}
			}
			return origExactOpen(path, expected)
		}
		publishes := map[string]int{}
		publishSessionFile = func(oldpath, newpath string, deadline time.Time, required bool, mono func() time.Time, pause func(time.Duration)) error {
			publishes[newpath]++
			return origPublish(oldpath, newpath, deadline, required, mono, pause)
		}

		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				inFinal = true
				return m2cClassifiedSession(m2cExecID(42), 2, m2cExecID(41), "hook", "stale_retry", true), nil
			},
			filesFunc: func(context.Context, hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
				inFinal = false
				return hubclient.TouchResponse{Action: "allow"}, nil
			},
		}
		target := filepath.Join(root, "b.go")
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(fmt.Sprintf(`{"session_id":"pub-once","cwd":%q,"hook_event_name":"PreToolUse","tool_name":"Write","tool_input":{"file_path":%q}}`, root, target)),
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
		if finalLockOpens != 2 {
			t.Fatalf("final admission lock opens = %d, want 2", finalLockOpens)
		}
		if publishes[execPath] != 1 || publishes[prefix] != 1 {
			t.Fatalf("publish counts = %v, want 1 each for .execution and <hash>", publishes)
		}
		if !slices.Contains(h.trace, "touch_files:id="+m2cExecID(42)+":gen=2") {
			t.Fatalf("TouchFiles did not run: %v", h.trace)
		}
		if rec, ok := m2cReadExact(t, m, "claude", "pub-once"); !ok || rec.Generation != 2 || rec.ExecutionID != m2cExecID(42) {
			t.Fatalf("exact record = (%+v, %t)", rec, ok)
		}
		if gen, err := ReadGeneration(prefix); err != nil || gen != 2 {
			t.Fatalf("generation = (%d, %v), want 2", gen, err)
		}
		if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
			t.Fatalf("leftover temp files: %v (%v)", temps, err)
		}
	})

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

		t.Run("forgetEvidenceObserved_"+label+" keeps 50 ms", func(t *testing.T) {
			m, now, waited, hold := newContended(t)
			m.Remember("claude", "s", 2)
			hold()
			wantMarker := endedMarkerPath(m.name("claude", "s"))
			if failed := m.forgetEvidenceObserved("claude", "s", 2, now.Add(DefaultDeadline), on, nil); failed != wantMarker {
				t.Fatalf("forgetEvidenceObserved(%t) = %q, want %q", on, failed, wantMarker)
			}
			assert50ms(t, *waited)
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
		_, _, _, _, _, err = s.AdvanceShimEvidence(t.Context(), "claude", "shim-50ms", prior, child, 0, 0, false)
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

		// OFF inspect has no post-lock hold deadline and never triggers a second try.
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
				clock = clock.Add(time.Hour)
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
