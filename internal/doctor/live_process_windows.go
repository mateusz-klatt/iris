package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Seams for job setup and teardown failures that ordinary child processes do not hit.
var (
	createLiveJob    = windows.CreateJobObject
	assignLiveJob    = windows.AssignProcessToJobObject
	terminateLiveJob = windows.TerminateJobObject
	closeLiveJob     = windows.CloseHandle
	threadSnapshot   = windows.CreateToolhelp32Snapshot
	firstThread      = windows.Thread32First
	nextThread       = windows.Thread32Next
	openLiveThread   = windows.OpenThread
	resumeLiveThread = windows.ResumeThread
	setLiveJobInfo   = func(job windows.Handle, info *windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION) error {
		_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)))
		runtime.KeepAlive(info)
		return err
	}
	queryLiveJob = func(job windows.Handle, info *liveJobAccounting) error {
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)), nil)
		runtime.KeepAlive(info)
		return err
	}
)

var liveThreadOwner = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

// combinedLiveOutput retains os/exec's launcher, environment and pipe handling.
// Cancellation targets the job even if the launcher has already exited and a
// descendant still holds the output pipe. WaitDelay remains a bound on the pipe.
func combinedLiveOutput(ctx context.Context, cmd *exec.Cmd) (output []byte, err error) {
	job, err := createLiveJob(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create client job: %w", err)
	}
	defer func() {
		if closeErr := closeLiveJob(job); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close client job: %w", closeErr))
		}
	}()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if err := setLiveJobInfo(job, &info); err != nil {
		return nil, fmt.Errorf("set client job limits: %w", err)
	}

	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Cancel = nil // This function handles cancellation for the whole job.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if err := resumeInLiveJob(ctx, job, cmd); err != nil {
		// Assignment may have failed. Reap the launcher even if it never joined the job.
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return out.Bytes(), err
	}

	terminate := sync.OnceValue(func() error { return terminateLiveJob(job, 1) })
	stop := context.AfterFunc(ctx, func() { _ = terminate() })
	waitErr := cmd.Wait()
	if !stop() {
		waitErr = errors.Join(waitErr, ctx.Err())
	}
	if err := terminate(); err != nil {
		return out.Bytes(), errors.Join(waitErr, fmt.Errorf("terminate client job: %w", err))
	}
	return out.Bytes(), errors.Join(waitErr, waitLiveJob(job, time.Second))
}

func resumeInLiveJob(ctx context.Context, job windows.Handle, cmd *exec.Cmd) error {
	var assignErr error
	handleErr := cmd.Process.WithHandle(func(handle uintptr) {
		assignErr = assignLiveJob(job, windows.Handle(handle))
	})
	if err := errors.Join(handleErr, assignErr); err != nil {
		return fmt.Errorf("assign suspended client to job: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := resumeLiveProcess(uint32(cmd.Process.Pid)); err != nil {
		return fmt.Errorf("resume client in job: %w", err)
	}
	return nil
}

// Go closes the initial thread handle during Start. The launcher was created
// suspended, so it has only its initial thread and cannot create descendants
// before we assign it and resume that thread.
func resumeLiveProcess(pid uint32) error {
	snapshot, err := threadSnapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = firstThread(snapshot, &entry); err == nil; err = nextThread(snapshot, &entry) {
		if entry.OwnerProcessID == pid {
			thread, err := openLiveThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer func() { _ = windows.CloseHandle(thread) }()
			// If the suspended process was killed externally, the thread ID in
			// the snapshot could have been reused before OpenThread.
			if owner, _, _ := liveThreadOwner.Call(uintptr(thread)); owner != uintptr(pid) {
				return errors.New("could not verify the suspended client's initial thread")
			}
			_, err = resumeLiveThread(thread)
			return err
		}
	}
	return fmt.Errorf("find initial thread for process %d: %w", pid, err)
}

// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION is not defined by x/sys/windows.
type liveJobAccounting struct {
	_               [4]int64  // Total and current period user and kernel times.
	_               [2]uint32 // Page faults and total processes.
	activeProcesses uint32
	_               uint32 // Terminated processes.
}

// waitLiveJob gives terminated descendants time to release scratch handles
// before cleanup. It cannot account for processes started outside the job or
// guarantee that Windows has finished all pending I/O as soon as it returns.
func waitLiveJob(job windows.Handle, budget time.Duration) error {
	var info liveJobAccounting
	deadline := time.Now().Add(budget)
	for {
		if err := queryLiveJob(job, &info); err != nil {
			return fmt.Errorf("check client job has exited: %w", err)
		}
		if info.activeProcesses == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("client job still has processes after termination")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
