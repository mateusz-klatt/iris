package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

func failureEnv(t *testing.T) func(string) string {
	t.Helper()
	token := filepath.Join(t.TempDir(), "hub.token")
	return func(k string) string {
		if k == "IRIS_TOKEN_FILE" {
			return token
		}
		return ""
	}
}

type failureHub struct {
	stage string
	// entered is closed when RegisterSession starts, for a deadline that must fire there.
	entered chan struct{}
}

func (h failureHub) RegisterSession(ctx context.Context, _ hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	if h.stage == "session" {
		return hubclient.SessionResponse{}, &hubclient.Error{Code: "unavailable", Message: "SECRET PAYLOAD"}
	}
	if h.stage == "timeout" {
		close(h.entered)
		<-ctx.Done()
		return hubclient.SessionResponse{}, ctx.Err()
	}
	return hubclient.SessionResponse{ExecutionID: "ex", Generation: 1}, nil
}
func (h failureHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	if h.stage == "touch" {
		return hubclient.TouchResponse{}, &hubclient.Error{Code: "bad_request", Message: "SECRET PAYLOAD"}
	}
	return hubclient.TouchResponse{Action: "unexpected SECRET PAYLOAD"}, nil
}
func (h failureHub) EndExecution(context.Context, string, int) error {
	return errors.New("SECRET PAYLOAD")
}

type failureReader struct{}

func (failureReader) Read([]byte) (int, error) { return 0, errors.New("SECRET PAYLOAD") }

func TestFailureLogStagesAndPrivacy(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		change      func(*Runner)
	}{
		{"read", "read", func(r *Runner) { r.Stdin = failureReader{} }},
		{"json", "decode", func(r *Runner) { r.Stdin = strings.NewReader(`{"SECRET PAYLOAD":`) }},
		{"missing-session", "decode", func(r *Runner) { r.Stdin = strings.NewReader(`{"cwd":"SECRET PAYLOAD"}`) }},
		{"client", "client", func(r *Runner) { r.ClientName = "unsupported" }},
		{"repository", "repository", func(r *Runner) {
			r.Find = func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, os.ErrPermission }
		}},
		{"hub", "hub", func(r *Runner) { r.Hub = nil }},
		{"session", "session", func(r *Runner) { r.Hub = failureHub{stage: "session"} }},
		{"touch", "touch", func(r *Runner) { r.Hub = failureHub{stage: "touch"} }},
		{"end", "end", func(r *Runner) { r.EventName = "SessionEnd" }},
		{"action", "touch", func(r *Runner) {}},
		{"paths", "paths", func(r *Runner) {
			r.Stdin = strings.NewReader(`{"session_id":"s","cwd":"/repo","tool_name":"Write","tool_input":{}}`)
		}},
		{"panic", "repository", func(r *Runner) { r.Find = func(string) (gitinfo.Repo, error) { panic("SECRET PAYLOAD") } }},
		{"timeout", "session", func(r *Runner) {
			// The deadline fires only once the hook is waiting on the hub, so the stage it
			// records cannot depend on how fast the machine reached it.
			entered := make(chan struct{})
			r.Hub = failureHub{stage: "timeout", entered: entered}
			r.after = func(time.Duration) <-chan time.Time {
				fired := make(chan time.Time)
				go func() { <-entered; close(fired) }()
				return fired
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			token := getenv("IRIS_TOKEN_FILE")
			r := Runner{ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(editPayload(ClientClaude, "/repo")), Getenv: getenv, Hub: failureHub{}, Find: func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: "/repo"}, nil }, after: never, logAfter: never, lockClock: stands}
			tc.change(&r)
			out := r.Run()
			assertAllow(t, ClientClaude, out)
			entries, err := ReadRecentFailures(token, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 {
				t.Fatalf("entries: %+v", entries)
			}
			entry := entries[0]
			if entry.Time.IsZero() || entry.Stage != tc.stage || entry.Event != r.EventName || entry.Error == "" {
				t.Fatal(entry)
			}
			raw, err := os.ReadFile(failurePath(token))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "SECRET PAYLOAD") {
				t.Fatalf("payload leaked: %s", raw)
			}
			time.Sleep(15 * time.Millisecond)
			entries, err = ReadRecentFailures(token, 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("late worker logged twice: %v %v", entries, err)
			}
		})
	}
}
func TestFailureLogRotation(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	for i := 0; i < 500; i++ {
		if err := appendFailure(token, Failure{Time: time.Now().UTC(), Client: "claude", Event: "PreToolUse", Stage: "touch", Error: strings.Repeat("x", 200)}); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(failurePath(token))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > failureLogLimit {
		t.Fatal(info.Size())
	}
	if info.Mode().Perm()&0077 != 0 && os.PathSeparator != '\\' {
		t.Fatal(info.Mode())
	}
	entries, err := ReadRecentFailures(token, 3)
	if err != nil || len(entries) != 3 {
		t.Fatal(entries, err)
	}
	if entries[2].Time.Before(entries[0].Time) {
		t.Fatal("entries out of order")
	}
}
func TestUnwritableFailureLogStillAllows(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.Mkdir(failurePath(token), 0700); err != nil {
		t.Fatal(err)
	}
	// That logging cannot delay the answer is TestSlowFailureLoggerDoesNotHoldHook's job, by
	// order. Here the failed write is awaited, so the test checks only that the hook allows.
	out := (Runner{ClientName: "kimi", Stdin: strings.NewReader("{"), Getenv: func(k string) string {
		if k == "IRIS_TOKEN_FILE" {
			return token
		}
		return ""
	}, after: never, logAfter: never, lockClock: stands}).Run()
	assertAllow(t, ClientKimi, out)
}

func TestNormalAllowsDoNotLogFailures(t *testing.T) {
	getenv := failureEnv(t)
	var startupLookups atomic.Int32
	processStart := func() (time.Time, bool) {
		startupLookups.Add(1)
		return time.Now(), true
	}
	mainAt := time.Now()
	for _, payload := range []string{`{"session_id":"s","cwd":"/outside","tool_name":"Read"}`, `{"session_id":"s","cwd":"/outside","tool_name":"Write","tool_input":{"path":"file"}}`} {
		out := (Runner{ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(payload), Getenv: getenv, MainAt: mainAt, ProcessStart: processStart, Find: func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, gitinfo.ErrNotRepo }, after: never, lockClock: stands}).Run()
		assertAllow(t, ClientClaude, out)
	}
	entries, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if got := startupLookups.Load(); got != 0 {
		t.Fatalf("success looked up startup time %d times", got)
	}
}

func TestFailureLogReadsOldAndNewTimingsTogether(t *testing.T) {
	token := failureEnv(t)("IRIS_TOKEN_FILE")
	const old = `{"time":"2026-01-01T00:00:00Z","client":"codex","stage":"read","timings":{"phase":"local","local_ms":17}}`
	const detailed = `{"time":"2026-01-01T00:00:01Z","client":"codex","stage":"read","timings":{"phase":"local","startup_ms":5,"local_ms":17,"local":{"input_ms":14,"other_ms":3}}}`
	if err := os.WriteFile(failurePath(token), []byte(old+"\n"+detailed+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := ReadRecentFailures(token, 2)
	if err != nil || len(entries) != 2 {
		t.Fatalf("read both entries: %v, %v", entries, err)
	}
	legacy, current := entries[0].Timings, entries[1].Timings
	if legacy == nil || legacy.LocalMS == nil || *legacy.LocalMS != 17 || legacy.Local != nil || legacy.StartupMS != nil {
		t.Fatalf("unexpected legacy timings: %+v", legacy)
	}
	if current == nil || current.LocalMS == nil || *current.LocalMS != 17 ||
		current.StartupMS == nil || *current.StartupMS != 5 ||
		current.Local == nil || current.Local.InputMS == nil || *current.Local.InputMS != 14 || current.Local.OtherMS != 3 {
		t.Fatalf("unexpected detailed timings: %+v", current)
	}
}

func TestFailureRecorderAddsStartupToTimedFailures(t *testing.T) {
	const wantStartup = int64(17)
	mainAt := time.Unix(1, 0)
	for _, tc := range []struct {
		name      string
		lookup    func() (time.Time, bool)
		available bool
	}{
		{"available", func() (time.Time, bool) { return mainAt.Add(-17 * time.Millisecond), true }, true},
		{"unavailable", func() (time.Time, bool) { return time.Time{}, false }, false},
		{"zero", func() (time.Time, bool) { return time.Time{}, true }, false},
		{"backward clock", func() (time.Time, bool) { return mainAt.Add(time.Millisecond), true }, false},
		{"panic", func() (time.Time, bool) { panic("startup lookup failed") }, false},
		{"OS process started after main timestamp", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			synctest.Test(t, func(t *testing.T) {
				r := Runner{ClientName: "claude", Getenv: getenv, MainAt: mainAt, ProcessStart: tc.lookup}
				local, firstByte := int64(23), int64(5)
				snapshot := hubclient.RequestTimings{Phase: hubclient.PhaseFirstByte, Attempt: 2, LocalMS: &local, FirstByteMS: &firstByte}
				r.recordEntries(Failure{Stage: "session", Timings: &snapshot})
				entries, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 1)
				if err != nil || len(entries) != 1 || entries[0].Timings == nil {
					t.Fatalf("failed to record timings: %v, %v", entries, err)
				}
				got := entries[0].Timings
				if tc.available {
					if got.StartupMS == nil || *got.StartupMS != wantStartup {
						t.Fatalf("startup = %v, want %d ms", got.StartupMS, wantStartup)
					}
				} else if got.StartupMS != nil {
					t.Fatalf("startup = %d ms, want omitted", *got.StartupMS)
				}
				if got.Phase != snapshot.Phase || got.Attempt != snapshot.Attempt || got.LocalMS == nil ||
					*got.LocalMS != local || got.FirstByteMS == nil || *got.FirstByteMS != firstByte || snapshot.StartupMS != nil {
					t.Fatalf("startup lookup changed the snapshot or existing timing fields: got %+v, snapshot %+v", got, snapshot)
				}
			})
		})
	}
}

func TestStartupLookupTimeoutPreservesFailureAndHookOutput(t *testing.T) {
	getenv := failureEnv(t)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		now := time.Now()
		r := Runner{
			ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader("{"), Getenv: getenv,
			MainAt: now,
			ProcessStart: func() (time.Time, bool) {
				close(entered)
				<-release
				return now, true
			},
		}
		assertAllow(t, ClientClaude, r.Run())
		select {
		case <-entered:
		default:
			t.Fatal("startup lookup was not attempted")
		}
		if elapsed := time.Since(now); elapsed != failureStartupBudget {
			t.Fatalf("hook waited %v for startup lookup, want %v", elapsed, failureStartupBudget)
		}
		entries, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 1)
		if err != nil || len(entries) != 1 || entries[0].Stage != "decode" || entries[0].Timings == nil {
			t.Fatalf("blocked startup lookup lost base diagnostic: %v, %v", entries, err)
		}
		timings := entries[0].Timings
		if timings.StartupMS != nil || timings.LocalMS == nil || timings.Local == nil {
			t.Fatalf("blocked startup lookup changed the available timings: %+v", timings)
		}
	})
}

func TestFailureRecorderSkipsOptionalStartupWhenBudgetIsSpent(t *testing.T) {
	getenv := failureEnv(t)
	workDeadline := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(t.Context(), workDeadline)
	defer cancel()
	var tokenResolved bool
	var startupLookups atomic.Int32
	r := Runner{
		ClientName: "claude", MainAt: workDeadline,
		Getenv: func(key string) string {
			tokenResolved = true
			return getenv(key)
		},
		Now: func() time.Time {
			if tokenResolved {
				return workDeadline.Add(failureLogBudget - time.Nanosecond)
			}
			return workDeadline
		},
		ProcessStart: func() (time.Time, bool) {
			startupLookups.Add(1)
			return workDeadline, true
		},
		logAfter: never,
	}
	local := int64(23)
	r.recordEntriesDeadline(ctx, Failure{Stage: "session", Timings: &hubclient.RequestTimings{LocalMS: &local}})
	entries, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 1)
	if err != nil || len(entries) != 1 || entries[0].Timings == nil || entries[0].Timings.StartupMS != nil {
		t.Fatalf("expected base diagnostic with startup omitted: %v, %v", entries, err)
	}
	if got := startupLookups.Load(); got != 0 {
		t.Fatalf("ran the optional startup lookup %d times with no lookup budget", got)
	}
}

func TestSlowFailureLoggerDoesNotHoldHook(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resumeOffset time.Duration
		wantEntries  int
	}{
		{"resume before log deadline", -time.Millisecond, 1},
		{"resume after log deadline", time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := failureEnv(t)("IRIS_TOKEN_FILE")
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				unblock := make(chan struct{})
				defer close(unblock)
				start := time.Now()
				now := start
				r := Runner{
					ClientName: "copilot",
					EventName:  "preToolUse",
					Stdin:      strings.NewReader("{"),
					Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
					Now:        func() time.Time { return now },
					Getenv: func(key string) string {
						if key != "IRIS_TOKEN_FILE" {
							return ""
						}
						close(started)
						<-unblock
						return token
					},
				}
				out := r.Run()
				assertAllow(t, ClientCopilot, out)
				select {
				case <-started:
				default:
					t.Fatal("hook returned before the logger reached the stalled token lookup")
				}
				if elapsed := time.Since(start); elapsed != failureLogBudget {
					t.Errorf("hook returned after %v, want the logging budget %v", elapsed, failureLogBudget)
				}
				// The watchdog ran on virtual time. Move the recorder clock to the
				// chosen side of the absolute deadline before releasing the lookup.
				now = start.Add(DefaultDeadline + failureLogBudget + tc.resumeOffset)
			})
			entries, err := ReadRecentFailures(token, 1)
			if err != nil || len(entries) != tc.wantEntries {
				t.Fatalf("after logging resumed: entries = %v, err = %v, want %d entries", entries, err, tc.wantEntries)
			}
			if tc.wantEntries == 1 && entries[0].Stage != "decode" {
				t.Fatalf("entry stage = %q, want decode", entries[0].Stage)
			}
		})
	}
}

// recorderLog records which operations the worker began. Fd is also called to
// unlock, which must still happen after the deadline.
type recorderLog struct {
	*os.File
	step   func(string)
	fdUsed bool
}

func (f *recorderLog) Fd() uintptr {
	if !f.fdUsed {
		f.fdUsed = true
		f.step("lock")
	}
	return f.File.Fd()
}

func (f *recorderLog) Stat() (os.FileInfo, error) {
	f.step("stat")
	return f.File.Stat()
}

func (f *recorderLog) ReadAt(buf []byte, offset int64) (int, error) {
	f.step("read tail")
	return f.File.ReadAt(buf, offset)
}

func (f *recorderLog) Truncate(size int64) error {
	f.step("truncate")
	return f.File.Truncate(size)
}

func (f *recorderLog) WriteAt(buf []byte, offset int64) (int, error) {
	f.step("rewrite tail")
	return f.File.WriteAt(buf, offset)
}

func (f *recorderLog) Seek(offset int64, whence int) (int64, error) {
	f.step("seek")
	return f.File.Seek(offset, whence)
}

func (f *recorderLog) Write(buf []byte) (int, error) {
	f.step("write")
	return f.File.Write(buf)
}

func (f *recorderLog) Close() error {
	f.step("close")
	return f.File.Close()
}

func TestFailureRecorderStopsAtPostDeadlineIOBound(t *testing.T) {
	steps := []string{"token lookup", "lstat", "open", "lock", "stat", "read tail", "truncate", "rewrite tail", "seek", "write"}
	for i, next := range steps {
		name := next
		if next == "rewrite tail" {
			name = "expiry after truncate keeps the tail"
		}
		t.Run(name, func(t *testing.T) {
			token := fullLog(t)
			logPath := failurePath(token)
			var tail []byte
			if next == "rewrite tail" {
				full, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				_, tail, _ = bytes.Cut(full[len(full)-failureLogLimit/2:], []byte("\n"))
			}
			workDeadline := time.Now().Add(time.Hour)
			ctx, cancel := context.WithDeadline(t.Context(), workDeadline)
			defer cancel()
			logDeadline := workDeadline.Add(failureLogBudget)
			var calls []string
			step := func(name string) { calls = append(calls, name) }
			lstat := lstatFailureLog
			t.Cleanup(func() { lstatFailureLog = lstat })
			lstatFailureLog = func(path string) (os.FileInfo, error) {
				step("lstat")
				return lstat(path)
			}
			clockReads := 0
			r := Runner{
				ClientName: "claude",
				Getenv: func(string) string {
					step("token lookup")
					return token
				},
				Now: func() time.Time {
					clockReads++
					if clockReads > 1 && len(calls) >= i {
						return logDeadline
					}
					return workDeadline
				},
				openLog: func(path string, flags int, perm os.FileMode) (logFile, error) {
					step("open")
					f, err := os.OpenFile(path, flags, perm)
					if err != nil {
						return nil, err
					}
					return &recorderLog{File: f, step: step}, nil
				},
				logAfter: never,
			}
			r.recordEntriesDeadline(ctx, Failure{Stage: "session"})
			want := slices.Clone(steps[:i])
			if next == "rewrite tail" {
				want = append(want, next)
				got, err := os.ReadFile(logPath)
				if err != nil || !bytes.Equal(got, tail) {
					t.Errorf("log after expiry during rotation has %d bytes, want the retained %d-byte tail, err = %v", len(got), len(tail), err)
				}
			}
			if i > slices.Index(steps, "open") {
				want = append(want, "close")
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("recorder operations = %v, want %v", calls, want)
			}
		})
	}
}

// A reader that arrives during a write waits. Windows file locks are mandatory, so
// without a shared lock the read fails. A writer that finds the file busy skips its
// entry, because logging must never delay a hook, so only reads must succeed here.
func TestFailureLogReadDuringWrites(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			entry := Failure{Time: time.Now().UTC(), Client: "claude", Event: "pre_tool", Stage: "session", Error: "x"}
			_ = appendFailure(token, entry)
		}
	}()
	for {
		if _, err := ReadRecentFailures(token, 10); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func TestFailureLogReadWaitsWhileWriteHoldsTheLock(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	entry := Failure{Time: time.Now().UTC(), Client: "claude", Event: "pre_tool", Stage: "session", Error: "held"}
	if err := appendFailure(token, entry); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(failurePath(token), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err = tryLockFile(f); err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() {
		entries, err := ReadRecentFailures(token, 10)
		if err != nil {
			read <- err
			return
		}
		if len(entries) != 1 || entries[0].Error != "held" {
			read <- errors.New("missing entry")
			return
		}
		read <- nil
	}()
	select {
	case err := <-read:
		t.Fatalf("read finished while the write lock was held: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	unlockFile(f)
	if err := <-read; err != nil {
		t.Fatalf("read did not resume after the lock was released: %v", err)
	}
}

func TestMalformedClientConfigStillLogsTheFailure(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	out := (Runner{ClientName: "kimi", Stdin: strings.NewReader("{"), Getenv: func(k string) string {
		if k == "IRIS_TOKEN_FILE" {
			return token
		}
		return ""
	}, after: never, logAfter: never, lockClock: stands}).Run()
	assertAllow(t, ClientKimi, out)
	entries, err := ReadRecentFailures(token, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatal("malformed client.json left no failure trace")
	}
	if entries[0].Stage == "" || entries[0].Client != "kimi" {
		t.Fatal(entries[0])
	}
}

func TestRecordFailureUsesRelocatedTokenFileFromClientConfig(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(key, home)
	}
	fallback, _, err := (hubclient.EnvConfig{Getenv: func(string) string { return "" }}).BaseTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	relocated := filepath.Join(t.TempDir(), "hub.token")
	if err := hubclient.UpdateConfig(filepath.Join(filepath.Dir(fallback), "client.json"), hubclient.FileConfig{
		Hub:       "http://127.0.0.1:7878",
		TokenFile: relocated,
	}); err != nil {
		t.Fatal(err)
	}
	out := (Runner{
		ClientName: "claude",
		EventName:  "PreToolUse",
		Stdin:      strings.NewReader("{"),
		Getenv:     func(string) string { return "" },
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		// The recorder must read the whole client.json; the 15 ms budget has its own test.
		configAfter: never,
	}).Run()
	assertAllow(t, ClientClaude, out)
	entries, err := ReadRecentFailures(relocated, 10)
	if err != nil || len(entries) != 1 || entries[0].Stage != "decode" || entries[0].Client != "claude" {
		t.Fatalf("relocated log = %+v, err = %v", entries, err)
	}
	defaultEntries, err := ReadRecentFailures(fallback, 10)
	if err != nil || len(defaultEntries) != 0 {
		t.Fatalf("default log unexpectedly written: %+v, err = %v", defaultEntries, err)
	}
}

func TestRecordFailureFallsBackWhenClientConfigStalls(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(key, home)
	}
	fallback, _, err := (hubclient.EnvConfig{Getenv: func(string) string { return "" }}).BaseTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(fallback), 0o700); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	unblock := make(chan struct{})
	readDone := make(chan struct{})
	defer func() {
		close(unblock)
		<-readDone
	}()
	stalled := func(budget time.Duration) <-chan time.Time {
		if budget != 15*time.Millisecond {
			t.Errorf("failure recorder allowed %v for client.json, want 15ms", budget)
		}
		c := make(chan time.Time)
		go func() {
			<-entered
			close(c)
		}()
		return c
	}
	out := (Runner{
		ClientName: "claude",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader("{"),
		Getenv:     func(string) string { return "" },
		readConfig: func(string) ([]byte, error) {
			defer close(readDone)
			close(entered)
			<-unblock
			return nil, os.ErrNotExist
		},
	}).WithTestWaits(never, never, stalled).Run()
	assertAllow(t, ClientClaude, out)
	entries, err := ReadRecentFailures(fallback, 10)
	if err != nil || len(entries) != 1 || entries[0].Stage != "decode" || entries[0].Client != "claude" {
		t.Fatalf("fallback log = %+v, err = %v", entries, err)
	}
}

func TestAppendFailureDoesNotRecreateRemovedDirectory(t *testing.T) {
	removedRoot := filepath.Join(t.TempDir(), "iris-test-home-removed")
	removedDir := filepath.Join(removedRoot, "iris")
	token := filepath.Join(removedDir, "hub.token")
	err := appendFailure(token, Failure{Time: time.Now().UTC(), Client: "claude", Event: "SessionStart", Stage: "session", Error: "hook deadline exceeded"})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("appendFailure error = %v, want os.ErrNotExist", err)
	}
	if _, statErr := os.Stat(removedRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("missing directory was created: stat err = %v", statErr)
	}

	// An abandoned recorder goroutine that finishes after its home directory is removed
	// must not recreate that directory.
	ephemeral := filepath.Join(t.TempDir(), "iris-test-home-ephemeral")
	if err := os.MkdirAll(ephemeral, 0o700); err != nil {
		t.Fatal(err)
	}
	ephemeralToken := filepath.Join(ephemeral, "hub.token")
	unblock := make(chan struct{})
	written := make(chan struct{})
	expired := func(time.Duration) <-chan time.Time {
		c := make(chan time.Time)
		close(c)
		return c
	}
	out := (Runner{
		ClientName: "claude",
		EventName:  "SessionStart",
		Stdin:      strings.NewReader("{"),
		Getenv: func(key string) string {
			<-unblock
			if key == "IRIS_TOKEN_FILE" {
				return ephemeralToken
			}
			return ""
		},
		logAfter: expired,
		logged:   func() { close(written) },
	}).Run()
	assertAllow(t, ClientClaude, out)
	if err := os.RemoveAll(ephemeral); err != nil {
		t.Fatal(err)
	}
	close(unblock)
	<-written
	if _, statErr := os.Stat(ephemeral); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("abandoned recorder recreated removed directory: stat err = %v", statErr)
	}
}

func TestPinnedObserverPerformsZeroConfigReads(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	var reads atomic.Int32
	r := Runner{
		ClientName: "codex",
		EventName:  "mcp",
		Getenv: func(key string) string {
			if key == "IRIS_TOKEN_FILE" {
				return token
			}
			return ""
		},
		readConfig: func(string) ([]byte, error) {
			reads.Add(1)
			return nil, os.ErrNotExist
		},
		logAfter: never,
	}
	for range 5 {
		r.record(stageObserved, "wake_stream_following", nil)
	}
	if got := reads.Load(); got != 0 {
		t.Fatalf("pinned observer read client.json %d times, want 0", got)
	}
	entries, err := ReadRecentObservations(token, 10)
	if err != nil || len(entries) != 5 {
		t.Fatalf("observations = %+v, err = %v", entries, err)
	}
}

func TestHookLogsTooLargeLimitsAndAllows(t *testing.T) {
	root := gitRepo(t)
	cases := []struct {
		name, event, stage, payload, caps, route, hubResp, wantErr string
		status                                                     func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error)
	}{
		{
			name:    "touch claim_limit",
			event:   "PreToolUse",
			stage:   "touch",
			payload: editPayload(ClientClaude, root),
			route:   "/v1/claims/touch",
			hubResp: `{"error":{"code":"too_large","message":"SECRET maximum 500 live claims","details":{"limit":"claim_limit"}}}`,
			wantErr: "hub request failed: too_large (claim_limit)",
		},
		{
			name:    "touch/files request_body_limit",
			event:   "PreToolUse",
			stage:   "touch",
			payload: editPayload(ClientClaude, root),
			caps:    `"capabilities":["file_claims"],`,
			route:   "/v1/claims/touch/files",
			hubResp: `{"error":{"code":"too_large","message":"SECRET body exceeds limit","details":{"limit":"request_body_limit"}}}`,
			wantErr: "hub request failed: too_large (request_body_limit)",
		},
		{
			name:    "reconcile older hub without details",
			event:   "PostToolUse",
			stage:   "shell session",
			payload: fmt.Sprintf(`{"session_id":"s1","cwd":%q,"tool_name":"Bash","tool_input":{"command":"ls"}}`, root),
			route:   "/v1/shell/reconcile",
			hubResp: `{"error":{"code":"too_large","message":"SECRET legacy body error"}}`,
			wantErr: "hub request failed: too_large (unknown)",
			status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return map[string]string{"a.txt": "??"}, nil
			},
		},
		{
			name:    "touch unrecognized limit detail",
			event:   "PreToolUse",
			stage:   "touch",
			payload: editPayload(ClientClaude, root),
			route:   "/v1/claims/touch",
			hubResp: `{"error":{"code":"too_large","message":"SECRET","details":{"limit":"SECRET_DETAIL"}}}`,
			wantErr: "hub request failed: too_large (unknown)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/sessions" {
					_, _ = fmt.Fprintf(w, `{"execution_id":"ex_1","generation":1,"handle":"ex_1",%s"agent":{"name":"claude-host"}}`, tc.caps)
					return
				}
				if r.URL.Path == tc.route {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					_, _ = w.Write([]byte(tc.hubResp))
					return
				}
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			getenv := failureEnv(t)
			token := getenv("IRIS_TOKEN_FILE")
			r := Runner{
				ClientName:    "claude",
				EventName:     tc.event,
				Stdin:         strings.NewReader(tc.payload),
				Getenv:        getenv,
				Hub:           &hubclient.Client{Config: hubURL(srv.URL)},
				Status:        tc.status,
				ShellDeadline: time.Minute,
				after:         never,
				logAfter:      never,
				lockClock:     stands,
			}
			out := r.Run()
			assertAllow(t, ClientClaude, out)
			entries, err := ReadRecentFailures(token, 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("entries = %+v, err = %v", entries, err)
			}
			if entries[0].Stage != tc.stage || entries[0].Error != tc.wantErr {
				t.Fatalf("got %+v, want stage %q error %q", entries[0], tc.stage, tc.wantErr)
			}
			raw, err := os.ReadFile(failurePath(token))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "SECRET") {
				t.Fatalf("hub message or detail leaked: %s", raw)
			}
		})
	}
}

func TestHookLogsOverCapGitStatusAndAllows(t *testing.T) {
	root := t.TempDir()
	initCmd := exec.Command("git", "init", "-q", root)
	initCmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for i := range 800 {
		name := strings.Repeat("n", 100) + strconv.Itoa(1000+i)
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	getenv := failureEnv(t)
	token := getenv("IRIS_TOKEN_FILE")
	payload := fmt.Sprintf(`{"conversationId":"conv-1","workspacePaths":[%q],"toolCall":{"name":"run_command","args":{"CommandLine":"pip install pkg"}}}`, root)
	out := Runner{
		ClientName:    "antigravity",
		EventName:     "post_tool_use",
		Stdin:         strings.NewReader(payload),
		Getenv:        getenv,
		Hub:           reconcileHub{},
		ShellDeadline: time.Minute,
		after:         never,
		logAfter:      never,
		lockClock:     stands,
	}.Run()
	wantAllow := Encode(Event{Client: ClientAntigravity, Kind: KindPostTool}, Decision{Action: ActionAllow})
	if out.Exit != wantAllow.Exit || string(out.Stdout) != string(wantAllow.Stdout) {
		t.Fatalf("got stdout %q stderr %q exit %d; want stdout %q exit %d", out.Stdout, out.Stderr, out.Exit, wantAllow.Stdout, wantAllow.Exit)
	}
	entries, err := ReadRecentFailures(token, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %+v, err = %v", entries, err)
	}
	got := entries[0]
	if got.Stage != "shell status" || got.Error != failStatusTooLarge || got.Degraded() {
		t.Fatalf("got %+v, want stage shell status and error %q (non-degraded)", got, failStatusTooLarge)
	}
}

func TestFailureTextMapsOSDeadlineExceeded(t *testing.T) {
	if got := failureText(os.ErrDeadlineExceeded); got != "hook deadline exceeded" {
		t.Fatalf("failureText(os.ErrDeadlineExceeded) = %q, want %q", got, "hook deadline exceeded")
	}
	wrapped := &os.PathError{Op: "replace", Path: "/tmp/secret", Err: os.ErrDeadlineExceeded}
	if got := failureText(wrapped); got != "hook deadline exceeded" {
		t.Fatalf("failureText(wrapped os.ErrDeadlineExceeded) = %q, want %q", got, "hook deadline exceeded")
	}
}
