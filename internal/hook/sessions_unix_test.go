//go:build !windows

package hook

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/unix"
)

func TestAttentionRefreshStopsBeforeUnixTimestampWrite(t *testing.T) {
	m := newFileMemory(t)
	path := filepath.Join(m.dir, "session.attention")
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_750_000_000, 0)
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	clock := now
	deadline := now.Add(time.Millisecond)
	m.mono = func() time.Time { return clock }
	m.now = func() time.Time {
		clock = deadline
		return now
	}
	if m.refreshAttention(path, "", deadline) {
		t.Fatal("attention refresh succeeded at the deadline")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) {
		t.Fatalf("modification time = %v, want %v", info.ModTime(), old)
	}
}

func TestSessionsLockRemainsUsableUnderRestrictiveUmask(t *testing.T) {
	if os.Getenv("IRIS_TEST_SESSION_LOCK_UMASK") != "1" {
		// Umask is process-wide. Keep it in a helper process so unrelated tests and background
		// hook observation writes retain their normal creation permissions.
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, bin, "-test.run=^TestSessionsLockRemainsUsableUnderRestrictiveUmask$", "-test.count=1")
		child.Env = append(os.Environ(), "IRIS_TEST_SESSION_LOCK_UMASK=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("restrictive-umask lock regression: %v\n%s", err, out)
		}
		return
	}
	s := newSessions(t)
	old := unix.Umask(0o777)
	defer unix.Umask(old)
	first, err := s.Lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	first()
	path := filepath.Join(s.Dir(), sessionsLock)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the first lock retained unusable umask permissions: %v, %v", info, err)
	}
	// A fresh caller must reopen the same stable inode while the restrictive umask remains.
	reopened := NewSessions(filepath.Join(filepath.Dir(s.Dir()), "hub.token"))
	second, err := reopened.Lock(hookLockBudget)
	if err != nil {
		t.Fatalf("a subsequent caller could not reopen the lock: %v", err)
	}
	second()
}

func TestUnchangedAttentionSurvivesPruningWithoutReplacement(t *testing.T) {
	m := newSessions(t).memory
	now := time.Unix(1_750_000_000, 0)
	m.now = func() time.Time { return now }
	m.mono = m.now
	r := Runner{Memory: m, Now: m.now, Getenv: failureEnv(t)}
	ev := Event{Client: ClientClaude, SessionID: "s", Kind: KindPreTool}
	note := func(cursor int64) string {
		return r.attentionNote(t.Context(), ev, pending(cursor, 1, 0), false, fromReplay)
	}
	if note(42) == "" {
		t.Fatal("first identity was not announced")
	}
	path := m.counts("claude", "s")
	stale := now.Add(-memoryAge - time.Hour)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := note(42); got != "" {
		t.Fatalf("repeated identity announced again: %q", got)
	}
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(now) {
		t.Fatalf("unchanged attention should refresh the same file: %v, %v", after, err)
	}
	if note(43) == "" {
		t.Fatal("new identity with the same counts was not announced")
	}
	changed, err := os.Stat(path)
	if err != nil || os.SameFile(after, changed) || toldOf(m, ev.Client, ev.SessionID).Cursor != 43 {
		t.Fatalf("new identity did not replace the old state: %v, %v", changed, err)
	}
	if temps, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
		t.Fatalf("attention left temporary files: %v, %v", temps, err)
	}
}

func TestAttentionRepairsNoncanonicalOrExposedFiles(t *testing.T) {
	m := newSessions(t).memory
	frozen := time.Now()
	m.mono = func() time.Time { return frozen }
	path := m.counts("claude", "s")
	line := (toldState{Rev: 7}).line() + "\n"
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
	}{
		{"extra line", line + "junk\n", 0o600},
		{"loose permissions", line, 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := m.updateAttention("claude", "s", func(*toldState) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != line {
				t.Fatalf("repaired state = %q, %v", got, err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode() != 0o600 {
				t.Fatalf("repaired permissions = %v, %v", info, err)
			}
		})
	}
}

func TestAttentionReplacesHardLinksSymlinksAndForeignOwner(t *testing.T) {
	line := (toldState{Rev: 7}).line() + "\n"

	t.Run("hard link is replaced", func(t *testing.T) {
		m := newSessions(t).memory
		now := time.Unix(1_750_000_000, 0)
		m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
		path := m.counts("claude", "hardlink")
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		secondLink := filepath.Join(filepath.Dir(m.dir), "second-link")
		if err := os.Link(path, secondLink); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.updateAttention("claude", "hardlink", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || os.SameFile(before, after) {
			t.Fatalf("hard-linked attention file was not replaced: %v, %v", after, err)
		}
		if after.Mode() != 0o600 || uint64(after.Sys().(*syscall.Stat_t).Nlink) != 1 {
			t.Fatalf("replaced attention file mode=%v nlink=%d", after.Mode(), after.Sys().(*syscall.Stat_t).Nlink)
		}
		linkInfo, err := os.Lstat(secondLink)
		if err != nil || !os.SameFile(before, linkInfo) {
			t.Fatalf("second link no longer points at original inode: %v, %v", linkInfo, err)
		}
	})

	t.Run("symlink is replaced", func(t *testing.T) {
		m := newSessions(t).memory
		now := time.Unix(1_750_000_000, 0)
		m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
		target := filepath.Join(filepath.Dir(m.dir), "target-attention")
		if err := os.WriteFile(target, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		path := m.counts("claude", "symlink")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		targetInfo, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.updateAttention("claude", "symlink", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || after.Mode() != 0o600 || os.SameFile(targetInfo, after) {
			t.Fatalf("symlinked attention file was not replaced with a regular 0600 file: %v, %v", after, err)
		}
	})

	t.Run("foreign effective UID is replaced", func(t *testing.T) {
		m := newSessions(t).memory
		now := time.Unix(1_750_000_000, 0)
		m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
		path := m.counts("claude", "foreign-uid")
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		origUID := attentionOwnerUID
		t.Cleanup(func() { attentionOwnerUID = origUID })
		attentionOwnerUID = func() int { return os.Geteuid() + 1 }
		if err := m.updateAttention("claude", "foreign-uid", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || os.SameFile(before, after) || after.Mode() != 0o600 {
			t.Fatalf("attention file with foreign owner was not replaced: %v, %v", after, err)
		}
	})

	t.Run("mode other than 0600 is replaced", func(t *testing.T) {
		m := newSessions(t).memory
		now := time.Unix(1_750_000_000, 0)
		m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
		path := m.counts("claude", "readonly")
		if err := os.WriteFile(path, []byte(line), 0o400); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.updateAttention("claude", "readonly", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || os.SameFile(before, after) || after.Mode() != 0o600 {
			t.Fatalf("0400 attention file was not replaced with 0600: %v, %v", after, err)
		}
	})
}

func TestUpdateAttentionIgnoresTempPrepErrorWhenUnchangedAndPrivate(t *testing.T) {
	m := newSessions(t).memory
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	if err := m.updateAttention("claude", "s", func(s *toldState) bool {
		s.Rev = 5
		return true
	}); err != nil {
		t.Fatal(err)
	}
	path := m.counts("claude", "s")
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	prepFailure := errors.New("temp prep failed")
	brokenPrep := m
	brokenPrep.restrict = func(p string) error {
		if p != m.dir {
			return prepFailure
		}
		return config.OwnerOnly(p)
	}
	if err := brokenPrep.updateAttention("claude", "s", func(*toldState) bool { return true }); err != nil {
		t.Fatalf("unchanged private file failed on temp prep error: %v", err)
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("unchanged private file was replaced despite prep error: %v, %v", after, err)
	}
	if err := brokenPrep.updateAttention("claude", "s", func(s *toldState) bool {
		s.Rev = 6
		return true
	}); !errors.Is(err, prepFailure) {
		t.Fatalf("changed file did not report prep error: %v", err)
	}
	if got := parseTold(m.read(path)); got.Rev != 5 {
		t.Fatalf("failed replacement altered told state: %+v", got)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := brokenPrep.updateAttention("claude", "s", func(*toldState) bool { return true }); !errors.Is(err, prepFailure) {
		t.Fatalf("non-private file did not report prep error: %v", err)
	}
}

func TestTouchSessionsLockThrottlesAndUsesOpenHandle(t *testing.T) {
	m := newSessions(t).memory
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	lockPath := filepath.Join(m.dir, sessionsLock)

	unlock, err := m.lock(hookLockBudget)
	if err != nil {
		t.Fatal(err)
	}
	unlock()

	// Within a day in the past or future, taking the lock leaves .lock's mtime alone.
	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"recent past", now.Add(-time.Hour)},
		{"recent future", now.Add(time.Hour)},
	} {
		t.Run("keeps "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(lockPath, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			unlock, err := m.lock(hookLockBudget)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(tc.ts) {
				t.Fatalf("mtime changed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), tc.ts, err)
			}
		})
	}

	// Older than a day or more than a day in the future refreshes .lock's mtime to now.
	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"2 days old", now.Add(-48 * time.Hour)},
		{"25 hours in future", now.Add(25 * time.Hour)},
	} {
		t.Run("refreshes "+tc.name, func(t *testing.T) {
			if err := os.Chtimes(lockPath, tc.ts, tc.ts); err != nil {
				t.Fatal(err)
			}
			unlock, err := m.lock(hookLockBudget)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(now) {
				t.Fatalf("mtime not refreshed for %s: got %v, want %v (err=%v)", tc.name, info.ModTime(), now, err)
			}
		})
	}

	t.Run("refreshes when open handle stat fails", func(t *testing.T) {
		recent := now.Add(-time.Hour)
		if err := os.Chtimes(lockPath, recent, recent); err != nil {
			t.Fatal(err)
		}
		origStat := statSessionsLock
		t.Cleanup(func() { statSessionsLock = origStat })
		statSessionsLock = func(*os.File) (os.FileInfo, error) {
			return nil, errors.New("stat failed")
		}
		unlock, err := m.lock(hookLockBudget)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		if info, err := os.Stat(lockPath); err != nil || !info.ModTime().Equal(now) {
			t.Fatalf("unreadable handle stat did not refresh mtime: got %v, want %v (err=%v)", info.ModTime(), now, err)
		}
	})

	t.Run("decides from open handle rather than path", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, sessionsLock)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		recent := now.Add(-time.Hour)
		if err := os.Chtimes(p, recent, recent); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if err := os.Rename(p, p+".orig"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-48 * time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		touchSessionsLock(f, now)
		if info, err := os.Stat(p); err != nil || !info.ModTime().Equal(old) {
			t.Fatalf("touchSessionsLock consulted path instead of open handle: got %v, want %v (err=%v)", info.ModTime(), old, err)
		}
	})
}

func TestRefreshAttentionThrottlesTimeUpdates(t *testing.T) {
	m := newSessions(t).memory
	now := time.Unix(1_750_000_000, 0)
	m.now, m.mono = func() time.Time { return now }, func() time.Time { return now }
	if err := m.updateAttention("claude", "s", func(s *toldState) bool {
		s.Rev = 1
		return true
	}); err != nil {
		t.Fatal(err)
	}
	path := m.counts("claude", "s")
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range []time.Time{now.Add(-time.Hour), now.Add(time.Hour)} {
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
		if err := m.updateAttention("claude", "s", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(ts) {
			t.Fatalf("recent attention file changed unexpectedly: same=%v mtime=%v want=%v err=%v", os.SameFile(before, after), after.ModTime(), ts, err)
		}
	}
	for _, ts := range []time.Time{now.Add(-48 * time.Hour), now.Add(25 * time.Hour)} {
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
		if err := m.updateAttention("claude", "s", func(*toldState) bool { return true }); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(now) {
			t.Fatalf("stale/future attention file did not refresh in place: same=%v mtime=%v want=%v err=%v", os.SameFile(before, after), after.ModTime(), now, err)
		}
	}
}
