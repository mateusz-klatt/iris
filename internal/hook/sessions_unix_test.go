//go:build !windows

package hook

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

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
