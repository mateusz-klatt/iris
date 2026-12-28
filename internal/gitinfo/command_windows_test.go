package gitinfo

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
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
