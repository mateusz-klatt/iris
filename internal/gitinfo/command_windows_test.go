package gitinfo

import (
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
// it could never leave again.
func tieForTest(t *testing.T) {
	t.Helper()
	assign := assignToJob
	t.Cleanup(func() {
		_ = windows.CloseHandle(tied.job)
		tied.job, assignToJob = 0, assign
	})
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

// The job ends with its last handle from before the first unfinished git starts until the last one
// has finished, with a Stopper or without one. A git that does not start counts for nothing.
func TestTheJobEndsWithTheProcessOnlyWhileAGitIsUnfinished(t *testing.T) {
	tieForTest(t)
	expect := func(when string, want uint32) {
		t.Helper()
		if got := jobLimits(t); got != want {
			t.Fatalf("%s, the job's limits are %#x, want %#x", when, got, want)
		}
	}
	const ends = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	expect("before any git", 0)
	ctx, stopper := WithStopper(t.Context())
	first, finishFirst, err := waiting(t, ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, finishSecond, err := waiting(t, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	expect("while two gits wait", ends)
	if _, err := start(ctx, gitCommand(ctx, filepath.Join(t.TempDir(), "not here"), "version")); err == nil {
		t.Fatal("a git in a directory that is not there started")
	}
	expect("after a start that failed", ends)
	stopper.Stop()
	_ = first.Wait()
	finishFirst()
	expect("while one git still waits", ends)
	_ = second.(*exec.Cmd).Process.Kill()
	_ = second.Wait()
	finishSecond()
	expect("after the last git", 0)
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
