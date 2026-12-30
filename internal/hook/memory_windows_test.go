package hook

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"golang.org/x/sys/windows"
)

func TestWindowsSessionPruneShortensOnlyOrphanedTempRetention(t *testing.T) {
	m := newFileMemory(t)
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.now = func() time.Time { return now }
	live, err := prepareSessionFile(m.dir, "1", m.restrict)
	if err != nil {
		t.Fatal(err)
	}
	old := now.Add(-2 * time.Hour)
	if err := os.Chtimes(live, old, old); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), exe)
	child.Env = append(os.Environ(), "IRIS_TEST_CODEX_PROCESS=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	// Retain the process object through pruning so Windows cannot reuse this PID.
	handle, openErr := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err := stdin.Close(); err != nil {
		t.Error(err)
	}
	waitErr := child.Wait()
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	if waitErr != nil {
		t.Fatal(waitErr)
	}

	put := func(name string, stamp time.Time) string {
		t.Helper()
		path := filepath.Join(m.dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var orphans []string
	for i := range pruneLimit + 1 {
		orphans = append(orphans, put(fmt.Sprintf(".tmp-win-%d-%03d", pid, i), old))
	}
	kept := []string{
		live,
		put(fmt.Sprintf(".tmp-win-%d-fresh", pid), now.Add(-time.Minute)),
		put(".tmp-12345", old),
		put(".tmp-win-0-12345", old),
		put(".tmp-win-12345", old),
		put("session-proof", old),
	}
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
	remaining := 0
	for _, path := range orphans {
		if _, err := os.Stat(path); err == nil {
			remaining++
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	// The live temp may take a slot in the bounded recheck, depending on PID sort order.
	if remaining < 1 || remaining > 2 {
		t.Fatalf("%d orphans remain after one sweep, want one or two", remaining)
	}
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
	for _, path := range orphans {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("orphan after second sweep: %v", err)
		}
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
	// A paused writer can still publish even if its temp is older than normal session proof.
	now = now.Add(memoryAge)
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
	var publishErr error
	if err := m.underLock(func() { publishErr = m.replacePrepared(&live, m.name("claude", "live"), "1") }); err != nil {
		t.Fatal(err)
	}
	if publishErr != nil {
		t.Fatal(publishErr)
	}
}

func TestWindowsSessionPruneRequiresProofTheTempOwnerExited(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		expireStat  bool
		expireProbe bool
		wantRemoval bool
	}{
		{name: "missing PID", err: windows.ERROR_INVALID_PARAMETER, wantRemoval: true},
		{name: "inaccessible PID", err: windows.ERROR_ACCESS_DENIED},
		{name: "deadline while rechecking age", expireStat: true},
		{name: "deadline while checking PID", err: windows.ERROR_INVALID_PARAMETER, expireProbe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFileMemory(t)
			if err := m.directory(); err != nil {
				t.Fatal(err)
			}
			now := m.clock()()
			mono := now
			m.mono = func() time.Time { return mono }
			deadline := mono.Add(hookLockBudget)
			old := now.Add(-2 * time.Hour)
			path := filepath.Join(m.dir, ".tmp-win-12345-999")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			stat, open := lstatSessionFile, openSessionTempOwner
			t.Cleanup(func() { lstatSessionFile, openSessionTempOwner = stat, open })
			lstatSessionFile = func(name string) (os.FileInfo, error) {
				info, err := stat(name)
				if tc.expireStat && name == path {
					mono = deadline
				}
				return info, err
			}
			openSessionTempOwner = func(_ uint32, _ bool, pid uint32) (windows.Handle, error) {
				if tc.expireStat {
					t.Fatal("checked the owner after the deadline")
				}
				if pid != 12345 {
					t.Fatalf("checked owner PID %d, want 12345", pid)
				}
				if tc.expireProbe {
					mono = deadline
				}
				return 0, tc.err
			}
			if err := m.pruneWithSuccession(deadline, true, nil); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(path)
			if tc.wantRemoval && !errors.Is(err, os.ErrNotExist) || !tc.wantRemoval && err != nil {
				t.Fatalf("stat after pruning (want removal %t): %v", tc.wantRemoval, err)
			}
		})
	}
}

// The session files must be as private as the token: one entry, nothing inherited.
func TestFileMemoryIsOwnerOnlyOnWindows(t *testing.T) {
	m := newFileMemory(t)
	m.Remember("claude", "s", 1)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	// The directory's entry is inherited by what is created inside; the file's is not.
	for path, sddl := range map[string]string{m.dir: "D:P(A;OICI;FA;;;" + sid + ")", m.name("claude", "s"): "D:P(A;;FA;;;" + sid + ")"} {
		expected, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		want := expected.String()
		want = want[strings.Index(want, "("):]
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		got := sd.String()
		if !strings.HasPrefix(got, "D:P") || got[strings.Index(got, "("):] != want {
			t.Fatalf("%s is not owner-only: %s, want %s", path, got, want)
		}
	}
	if m.Recall("claude", "s") != 1 {
		t.Fatal("the owner lost access")
	}
	// The window holzera asked about: a temporary file is owner-only before its own call.
	tmp, err := os.CreateTemp(m.dir, ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(tmp.Name(), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if got := sd.String(); strings.Count(got, "(") != 1 || !strings.Contains(got, user.User.Sid.String()) && !strings.Contains(got, ";;;LA)") {
		t.Fatalf("a file was readable by others before it was protected: %s", got)
	}
	// Pruning and SessionEnd removal still work under the protected DACL.
	m.Forget("claude", "s", 1)
	if m.Recall("claude", "s") != 0 {
		t.Fatal("forget failed")
	}
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
}

func TestFileMemoryKeepsProofWhenItsDirectoryIsReplacedByAFile(t *testing.T) {
	m := newFileMemory(t)
	m.Remember("claude", "s", 3)
	t.Run("directory replaced after protection", func(t *testing.T) {
		saved := m.dir + ".saved"
		m.restrict = func(path string) error {
			if err := config.OwnerOnly(path); err != nil {
				return err
			}
			// A concurrent path replacement can refuse creation after protection succeeded.
			if path == m.dir {
				if err := os.Rename(m.dir, saved); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Remove(m.dir); err != nil && !os.IsNotExist(err) {
						t.Error(err)
					}
					if err := os.Rename(saved, m.dir); err != nil {
						t.Error(err)
					}
				})
				if err := os.WriteFile(m.dir, []byte("replacement"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		}
		m.Remember("claude", "s", 4)
		preserved := m
		preserved.dir = saved
		if got := preserved.Recall("claude", "s"); got != 3 {
			t.Fatalf("a failed write replaced the previous proof with %d", got)
		}
		if entries := mustList(t, saved); len(entries) != 2 {
			t.Fatalf("a failed write left temporary files: %v", entries)
		}
		if raw, err := os.ReadFile(m.dir); err != nil || string(raw) != "replacement" {
			t.Fatalf("a failed write changed the replacement file: %q %v", raw, err)
		}
	})
	m.restrict = config.OwnerOnly
	m.Remember("claude", "s", 4)
	if got := m.Recall("claude", "s"); got != 4 {
		t.Fatalf("a write after access was restored did not replace the proof: %d", got)
	}
}
