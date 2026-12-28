package gitinfo

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tieForTest calls EndWithThisProcess without putting the test's own process into the job, which
// it could never leave again. Gits that other tests stopped don't count.
func tieForTest(t *testing.T) {
	t.Helper()
	assign := assignToJob
	t.Cleanup(func() {
		_ = windows.CloseHandle(tied.job)
		tied.job, assignToJob = 0, assign
	})
	tied.unfinished = 0
	assignToJob = func(_, process windows.Handle) error {
		if process != windows.CurrentProcess() {
			t.Errorf("process %v joins the job, not this one", process)
		}
		return nil
	}
	EndWithThisProcess()
}

// jobLimits are the limits that Windows has for the job of EndWithThisProcess.
func jobLimits(t *testing.T) uint32 {
	t.Helper()
	limits := new(windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION)
	var pin runtime.Pinner
	pin.Pin(limits)
	defer pin.Unpin()
	if err := windows.QueryInformationJobObject(tied.job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(limits)), uint32(unsafe.Sizeof(*limits)), nil); err != nil {
		t.Fatal(err)
	}
	return limits.BasicLimitInformation.LimitFlags
}

// jobEnds is the limit with which Windows ends a job's processes with its last handle.
const jobEnds = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

func expectJobLimits(t *testing.T, when string, want uint32) {
	t.Helper()
	if got := jobLimits(t); got != want {
		t.Fatalf("%s, the job's limits are %#x, want %#x", when, got, want)
	}
}

// The job ends with its last handle from before the first unfinished git starts until the last one
// has finished, with a Stopper or without one. A git that does not start counts for nothing.
func TestTheJobEndsWithTheProcessOnlyWhileAGitIsUnfinished(t *testing.T) {
	tieForTest(t)
	expectJobLimits(t, "before any git", 0)
	ctx, _ := WithStopper(t.Context())
	first, finishFirst, err := waiting(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, finishSecond, err := waiting(t, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	expectJobLimits(t, "while two gits wait", jobEnds)
	if _, err := start(ctx, gitCommand(ctx, filepath.Join(t.TempDir(), "not here"), "version")); err == nil {
		t.Fatal("a git in a directory that is not there started")
	}
	expectJobLimits(t, "after a start that failed", jobEnds)
	// Neither git was stopped by its context or its Stopper.
	_ = first.(*exec.Cmd).Process.Kill()
	_ = first.Wait()
	finishFirst()
	expectJobLimits(t, "while one git still waits", jobEnds)
	_ = second.(*exec.Cmd).Process.Kill()
	_ = second.Wait()
	finishSecond()
	expectJobLimits(t, "after the last git", 0)
}

// Stopping git ends the process that Go started, and with the real git.exe only that one, so its
// end says nothing about what it started: the job still ends with this process, whoever stopped
// git, and also after another git has finished.
func TestAGitThatWasStoppedStaysUnfinished(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(cancel context.CancelFunc, stopper *Stopper)
	}{
		{"by its Stopper", func(_ context.CancelFunc, stopper *Stopper) { stopper.Stop() }},
		{"by its context", func(cancel context.CancelFunc, _ *Stopper) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tieForTest(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, stopper := WithStopper(ctx)
			git, finish, err := waiting(t, ctx)
			if err != nil {
				t.Fatal(err)
			}
			tc.stop(cancel, stopper)
			_ = git.Wait()
			finish()
			expectJobLimits(t, "after the end of a git that was stopped", jobEnds)
			if err := run(t.Context(), gitCommand(t.Context(), t.TempDir(), "version")); err != nil {
				t.Fatal(err)
			}
			expectJobLimits(t, "after another git", jobEnds)
		})
	}
}

// firstWrite closes its channel at the first write.
type firstWrite struct {
	sync.Once
	seen chan struct{}
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.Do(func() { close(w.seen) })
	return len(p), nil
}

// Most programs find cmd\git.exe, a launcher. At its deadline wait stops it, here without os/exec,
// whose own goroutine can come too late. The real git behind it waits for more input and still has the
// pipe for its output, but wait returns, and that git stays unfinished. A hook waits like this for a
// full status that it tries, and has to keep to its budget.
func TestNobodyWaitsForTheGitBehindAStoppedLauncher(t *testing.T) {
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(filepath.FromSlash(strings.TrimSpace(string(out))), "..", "..", "..", "cmd")
	if _, err := os.Stat(filepath.Join(launcher, "git.exe")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", launcher+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	if err := run(t.Context(), gitCommand(t.Context(), root, "init", "-q", "--template=")); err != nil {
		t.Fatal(err)
	}
	tieForTest(t)
	stdin, ask, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ask.Close() }() // ends the real git
	ctx, _ := WithStopper(t.Context())
	answer := &firstWrite{seen: make(chan struct{})}
	git := gitCommand(ctx, root, "cat-file", "--batch-check")
	git.Stdin, git.Stdout = stdin, answer
	finish, err := start(ctx, git)
	_ = stdin.Close()
	if err != nil {
		t.Fatal(err)
	}
	deadline, pass := context.WithCancel(ctx)
	defer pass()
	ended := make(chan error, 1)
	go func() { ended <- wait(deadline, git) }()
	// The real git runs once it has answered.
	if _, err := ask.WriteString("nothing\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-answer.seen:
	case err := <-ended:
		t.Fatalf("git ended without an answer: %v", err)
	}
	pass()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a stopped git ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for the git behind the launcher")
	}
	finish()
	expectJobLimits(t, "while that git goes on", jobEnds)
	if _, err := ask.WriteString("something\n"); err != nil {
		t.Fatalf("the git behind the launcher is gone, so this test shows nothing: %v", err)
	}
}

// A git that ended before the deadline is not late, even if its caller sees both at once.
func TestAGitThatEndedInTimeIsNotLate(t *testing.T) {
	ctx, _ := WithStopper(t.Context())
	git := gitCommand(ctx, t.TempDir(), "version")
	var out strings.Builder
	git.Stdout = &out
	finish, err := start(ctx, git)
	if err != nil {
		t.Fatal(err)
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(git.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(process) }()
	if event, err := windows.WaitForSingleObject(process, windows.INFINITE); event != windows.WAIT_OBJECT_0 {
		t.Fatalf("waiting for git: %#x, %v", event, err)
	}
	deadline, pass := context.WithCancel(ctx)
	pass()
	err = wait(deadline, git)
	finish()
	if err != nil || !strings.HasPrefix(out.String(), "git version ") {
		t.Fatalf("%q, %v", out.String(), err)
	}
}

// The process holds the only handle of its one job: a second call takes no other, and no child can
// inherit it. A handle left in a git would keep the job, and so that git, after the process.
func TestOnlyThisProcessHoldsTheJob(t *testing.T) {
	tieForTest(t)
	job := tied.job
	if EndWithThisProcess(); job == 0 || tied.job != job {
		t.Fatalf("a second call changed the job from %v to %v", job, tied.job)
	}
	var flags uint32
	read, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetHandleInformation").Call(uintptr(job), uintptr(unsafe.Pointer(&flags)))
	if read == 0 || flags&windows.HANDLE_FLAG_INHERIT != 0 {
		t.Fatalf("the handle's flags are %#x (%v): a child could inherit it", flags, err)
	}
}

// Where Windows gives no job, or does not take the process into it, git works as before.
func TestGitWorksWhereWindowsRefusesTheJob(t *testing.T) {
	create, assign := createJob, assignToJob
	t.Cleanup(func() { createJob, assignToJob = create, assign })
	refused := errors.New("refused")
	for _, tc := range []struct {
		name   string
		refuse func()
	}{
		{"no job", func() {
			createJob = func(*windows.SecurityAttributes, *uint16) (windows.Handle, error) { return 0, refused }
			assignToJob = func(job, _ windows.Handle) error {
				t.Errorf("joins the job %v without having one", job)
				return refused
			}
		}},
		{"no place in it", func() {
			createJob, assignToJob = create, func(windows.Handle, windows.Handle) error { return refused }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.refuse()
			EndWithThisProcess()
			root := t.TempDir()
			if out, err := exec.Command("git", "init", "-q", "--template=", root).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v\n%s", err, out)
			}
			writeFile(t, filepath.Join(root, "new.txt"), "")
			ctx, _ := WithStopper(t.Context())
			if status, err := Status(ctx, root); err != nil || !maps.Equal(status, map[string]string{"new.txt": "??"}) {
				t.Fatalf("status = %v, %v", status, err)
			}
			if tied.job != 0 {
				t.Fatalf("kept the job %v that was refused", tied.job)
			}
		})
	}
}
