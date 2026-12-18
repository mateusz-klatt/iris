package hook

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAnObservationIsWrittenOncePerCauseAndHour(t *testing.T) {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	first := Failure{Time: at, Client: "claude", Event: "PreToolUse", Stage: stageObserved, Error: "skipped: 1 path(s)", Key: "cause"}
	for _, tc := range []struct {
		name    string
		change  func(*Failure)
		written bool
	}{
		{"same cause after another command", func(f *Failure) { f.Time, f.Event = at.Add(time.Minute), "PostToolUse" }, false},
		{"just inside the window", func(f *Failure) { f.Time = at.Add(repeatWindow - time.Second) }, false},
		{"after the clock was set back", func(f *Failure) { f.Time = at.Add(-time.Second) }, true},
		{"an hour later", func(f *Failure) { f.Time = at.Add(repeatWindow) }, true},
		{"another cause", func(f *Failure) { f.Key = "cause2" }, true},
		{"a cause whose key is part of the first", func(f *Failure) { f.Key = "caus" }, true},
		{"another count", func(f *Failure) { f.Error = "skipped: 2 path(s)" }, true},
		{"another client", func(f *Failure) { f.Client = "codex" }, true},
		{"no cause given", func(f *Failure) { f.Key = "" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "token")
			second := first
			tc.change(&second)
			for _, entry := range []Failure{first, second} {
				if err := appendFailure(token, entry); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ReadRecentObservations(token, 10)
			if err != nil || (len(got) == 2) != tc.written || got[0] != first {
				t.Fatalf("log %+v, %v; want the second entry written: %v", got, err, tc.written)
			}
		})
	}
}

// The log is read to look for the cause. Where that fails, or the hook's time is up, nothing is
// written, as for any other step of the log.
func TestALookForTheCauseStopsWithTheLog(t *testing.T) {
	failed := errors.New("read failed")
	entry := Failure{Time: time.Now().UTC(), Client: "claude", Stage: stageObserved, Error: "skipped", Key: "cause"}
	for _, tc := range []struct {
		name    string
		expire  bool
		readErr error
		want    error
	}{
		{"read error", false, failed, failed},
		{"time is up after the size is read", true, nil, os.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "token")
			deadline := time.Now().Add(time.Hour)
			now := deadline.Add(-time.Minute)
			reads := 0
			open := func(path string, flag int, perm os.FileMode) (logFile, error) {
				f, err := os.OpenFile(path, flag, perm)
				return &causeLog{File: f, readErr: tc.readErr, reads: &reads, sized: func() {
					if tc.expire {
						now = deadline
					}
				}}, err
			}
			if err := appendFailureOpen(open, token, entry, func() time.Time { return now }, deadline); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if got, err := ReadRecentObservations(token, 10); err != nil || len(got) != 0 {
				t.Fatalf("written: %+v, %v", got, err)
			}
			if tc.expire && reads != 0 {
				t.Fatal("the log was read after the deadline")
			}
		})
	}
}

type causeLog struct {
	*os.File
	sized   func()
	readErr error
	reads   *int
}

func (f *causeLog) Stat() (os.FileInfo, error) {
	f.sized()
	return f.File.Stat()
}

func (f *causeLog) ReadAt(buf []byte, offset int64) (int, error) {
	*f.reads++
	if f.readErr != nil {
		return 0, f.readErr
	}
	return f.File.ReadAt(buf, offset)
}

func TestTheCauseIsTheSetOfPathsInOneWorktree(t *testing.T) {
	base := uncheckedCause("/repo", []string{`a\b`, "c:x"})
	if base == "" || base != uncheckedCause("/repo", []string{"c:x", `a\b`}) {
		t.Fatal("the order of the paths changed the cause")
	}
	for name, other := range map[string]string{
		"another worktree": uncheckedCause("/repo2", []string{`a\b`, "c:x"}),
		"one path less":    uncheckedCause("/repo", []string{"c:x"}),
		"no names":         uncheckedCause("/repo", nil),
	} {
		if other == base {
			t.Errorf("%s: same cause", name)
		}
	}
	if uncheckedCause("/repo", nil) != "" {
		t.Error("a hub that names no path gave a cause")
	}
}
