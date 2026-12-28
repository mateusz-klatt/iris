package gitinfo

import (
	"os/exec"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// stopDescendants does nothing on Windows. The deadline kills only the process that Go started,
// and with Git for Windows that is often a small launcher, cmd\git.exe, which waits for the real
// git. EndWithThisProcess stops the rest.
func stopDescendants(*exec.Cmd) {}

// Seams that tests replace, to see what happens where Windows refuses.
var (
	createJob   = windows.CreateJobObject
	assignToJob = windows.AssignProcessToJobObject
)

// tied is the job object that this process shares with everything it starts.
var tied struct {
	sync.Mutex
	job        windows.Handle // 0 before EndWithThisProcess, and where Windows refused
	unfinished int            // gits that launch started and that have not finished
}

// EndWithThisProcess makes every git that this process starts from now on end with it at the
// latest, and with git everything that git started. It is for a process that ends soon and starts
// nothing else, such as a hook, because a process cannot leave a job.
//
// This process joins a job object of its own. What it starts is born in that job, so nothing can
// slip out before it is put there. While a git is unfinished, the job is set to end with its last
// handle, which this process holds: Windows closes it when the process is gone, whether it
// returned, crashed or was killed. Once no git is unfinished, that setting is off again, so what a
// finished git left running on purpose, such as its file system monitor, lives on.
//
// Where Windows refuses the job, a git that is stopped at its deadline can still leave behind what
// it started, as without this.
func EndWithThisProcess() {
	tied.Lock()
	defer tied.Unlock()
	if tied.job != 0 {
		return
	}
	job, _ := createJob(nil, nil) // without a job there is nothing to join, and that fails below
	if err := assignToJob(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	tied.job = job
}

// launch starts cmd. Until the caller calls ended, after Wait, cmd counts as unfinished.
func launch(cmd *exec.Cmd) (ended func(), err error) {
	countUnfinished(1)
	if err := cmd.Start(); err != nil {
		countUnfinished(-1)
		return nil, err
	}
	return func() { countUnfinished(-1) }, nil
}

// countUnfinished adds n to the unfinished gits and sets the job to end with this process exactly
// while there is one.
func countUnfinished(n int) {
	tied.Lock()
	defer tied.Unlock()
	tied.unfinished += n
	// Without a job of its own the process may be in its client's, which is not to be changed.
	if tied.job == 0 {
		return
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if tied.unfinished > 0 {
		limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	}
	// The call takes the address as a number, so the value must not move.
	var pin runtime.Pinner
	pin.Pin(&limits)
	defer pin.Unpin()
	_, _ = windows.SetInformationJobObject(tied.job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
}
