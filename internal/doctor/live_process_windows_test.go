//go:build windows

package doctor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func restoreLiveJobCalls(t *testing.T) {
	t.Helper()
	create, limits, assign := createLiveJob, setLiveJobInfo, assignLiveJob
	terminate, query, close := terminateLiveJob, queryLiveJob, closeLiveJob
	snapshot, first, next := threadSnapshot, firstThread, nextThread
	open, resume := openLiveThread, resumeLiveThread
	t.Cleanup(func() {
		createLiveJob, setLiveJobInfo, assignLiveJob = create, limits, assign
		terminateLiveJob, queryLiveJob, closeLiveJob = terminate, query, close
		threadSnapshot, firstThread, nextThread = snapshot, first, next
		openLiveThread, resumeLiveThread = open, resume
	})
}

func windowsLiveCommand(t *testing.T, ctx context.Context) (*exec.Cmd, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "ran")
	cmd := exec.CommandContext(ctx, exe, "mcp", "enable", testCursorServerName)
	cmd.Env = append(os.Environ(), "IRIS_FAKE_CURSOR_ENABLE=1", "IRIS_FAKE_CURSOR_ENABLE_NO_APPROVAL=1", "IRIS_FAKE_CURSOR_ENABLE_REPORT="+report)
	cmd.WaitDelay = processWaitDelay
	return cmd, report
}

func TestWindowsLiveJobContainsTheLauncherBeforeResume(t *testing.T) {
	for _, timedOut := range []bool{false, true} {
		name := "completion"
		if timedOut {
			name = "timeout"
		}
		t.Run(name, func(t *testing.T) {
			restoreLiveJobCalls(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd, report := windowsLiveCommand(t, ctx)
			if timedOut {
				cmd.Env = append(cmd.Env, "IRIS_FAKE_CURSOR_ENABLE_SLEEP=1")
			}
			var events []string
			var job, child windows.Handle
			assignLiveJob = func(h, process windows.Handle) error {
				events = append(events, "assign")
				job = h
				var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
				var pin runtime.Pinner
				pin.Pin(&limits)
				defer pin.Unpin()
				err := windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil)
				if err != nil {
					return err
				}
				if flags := limits.BasicLimitInformation.LimitFlags; flags != windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE {
					t.Errorf("job limit flags = %#x", flags)
				}
				self := windows.CurrentProcess()
				if err := windows.DuplicateHandle(self, process, self, &child, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
					return err
				}
				t.Cleanup(func() { _ = windows.CloseHandle(child) })
				return windows.AssignProcessToJobObject(h, process)
			}
			resumeLiveThread = func(thread windows.Handle) (uint32, error) {
				events = append(events, "resume")
				var info liveJobAccounting
				if err := queryLiveJob(job, &info); err != nil || info.activeProcesses != 1 {
					t.Errorf("job has %d live members before resuming the launcher: %v", info.activeProcesses, err)
				}
				count, err := windows.ResumeThread(thread)
				if err == nil && count != 1 {
					t.Errorf("launcher suspend count = %d, want 1", count)
				}
				if timedOut {
					cancel()
				}
				return count, err
			}
			terminateLiveJob = func(h windows.Handle, code uint32) error {
				events = append(events, "terminate")
				status, err := windows.WaitForSingleObject(child, 0)
				wantStatus := uint32(windows.WAIT_OBJECT_0)
				if timedOut {
					wantStatus = uint32(windows.WAIT_TIMEOUT)
				}
				if err != nil || status != wantStatus {
					t.Errorf("launcher state before termination = %d, %v (timeout: %v)", status, err, timedOut)
				}
				if h != job {
					t.Errorf("terminated job handle %d, assigned %d", h, job)
				}
				return windows.TerminateJobObject(h, code)
			}
			closeLiveJob = func(h windows.Handle) error {
				events = append(events, "close")
				if h != job {
					t.Errorf("closed job handle %d, assigned %d", h, job)
				}
				return windows.CloseHandle(h)
			}
			out, err := combinedLiveOutput(ctx, cmd)
			if (timedOut && !errors.Is(err, context.Canceled)) || (!timedOut && err != nil) {
				t.Errorf("launcher output %q, error %v (timeout: %v)", out, err, timedOut)
			}
			if want := []string{"assign", "resume", "terminate", "close"}; !slices.Equal(events, want) {
				t.Fatalf("job calls = %v, want %v", events, want)
			}
			if status, err := windows.WaitForSingleObject(child, 0); err != nil || status != windows.WAIT_OBJECT_0 {
				t.Errorf("launcher was not reaped: %d, %v", status, err)
			}
			if !timedOut {
				if data, err := os.ReadFile(report); err != nil || !strings.Contains(string(data), "mcp\nenable\n"+testCursorServerName+"\n") {
					t.Errorf("launcher did not receive the arguments: %q, %v", data, err)
				}
			}
		})
	}
}

func TestWindowsLiveJobSetupFailureNeverRunsTheLauncher(t *testing.T) {
	failure := errors.New("injected Windows setup failure")
	for _, tc := range []struct {
		name      string
		configure func(*exec.Cmd, context.CancelFunc)
		want      error
		message   string
		started   bool
	}{
		{name: "create", configure: func(*exec.Cmd, context.CancelFunc) {
			createLiveJob = func(*windows.SecurityAttributes, *uint16) (windows.Handle, error) { return 0, failure }
		}, want: failure, message: "create client job"},
		{name: "limits", configure: func(*exec.Cmd, context.CancelFunc) {
			setLiveJobInfo = func(windows.Handle, *windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION) error { return failure }
		}, want: failure, message: "set client job limits"},
		{name: "start", configure: func(cmd *exec.Cmd, _ context.CancelFunc) {
			cmd.Path = filepath.Join(cmd.Dir, "missing-iris-doctor-client.exe")
		}, want: os.ErrNotExist},
		{name: "assign", configure: func(*exec.Cmd, context.CancelFunc) {
			assignLiveJob = func(windows.Handle, windows.Handle) error { return failure }
		}, want: failure, message: "assign suspended client to job", started: true},
		{name: "cancel before resume", configure: func(_ *exec.Cmd, cancel context.CancelFunc) {
			assignLiveJob = func(job, process windows.Handle) error {
				err := windows.AssignProcessToJobObject(job, process)
				cancel()
				return err
			}
		}, want: context.Canceled, started: true},
		{name: "thread snapshot", configure: func(*exec.Cmd, context.CancelFunc) {
			threadSnapshot = func(uint32, uint32) (windows.Handle, error) { return 0, failure }
		}, want: failure, message: "resume client in job", started: true},
		{name: "first thread", configure: func(*exec.Cmd, context.CancelFunc) {
			firstThread = func(windows.Handle, *windows.ThreadEntry32) error { return windows.ERROR_NO_MORE_FILES }
		}, want: windows.ERROR_NO_MORE_FILES, message: "find initial thread for process", started: true},
		{name: "no matching thread", configure: func(*exec.Cmd, context.CancelFunc) {
			firstThread = func(_ windows.Handle, entry *windows.ThreadEntry32) error {
				entry.OwnerProcessID = uint32(os.Getpid())
				return nil
			}
			nextThread = func(windows.Handle, *windows.ThreadEntry32) error { return windows.ERROR_NO_MORE_FILES }
		}, want: windows.ERROR_NO_MORE_FILES, message: "find initial thread for process", started: true},
		{name: "open thread", configure: func(*exec.Cmd, context.CancelFunc) {
			openLiveThread = func(uint32, bool, uint32) (windows.Handle, error) { return 0, failure }
		}, want: failure, message: "resume client in job", started: true},
		{name: "thread ID reused", configure: func(*exec.Cmd, context.CancelFunc) {
			openLiveThread = func(uint32, bool, uint32) (windows.Handle, error) {
				return windows.OpenThread(windows.THREAD_QUERY_LIMITED_INFORMATION, false, windows.GetCurrentThreadId())
			}
		}, message: "could not verify the suspended client's initial thread", started: true},
		{name: "resume thread", configure: func(*exec.Cmd, context.CancelFunc) {
			resumeLiveThread = func(windows.Handle) (uint32, error) { return 0, failure }
		}, want: failure, message: "resume client in job", started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoreLiveJobCalls(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd, report := windowsLiveCommand(t, ctx)
			cmd.Dir = filepath.Dir(report)
			var closed int
			closeLiveJob = func(job windows.Handle) error {
				closed++
				return windows.CloseHandle(job)
			}
			tc.configure(cmd, cancel)
			out, err := combinedLiveOutput(ctx, cmd)
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("setup failure = %v, output %q", err, out)
			}
			if _, err := os.Stat(report); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("launcher ran before containment: report stat %v", err)
			}
			if (cmd.Process != nil) != tc.started || (cmd.ProcessState != nil) != tc.started {
				t.Errorf("launcher process = %v, state = %v, expected started and reaped = %v", cmd.Process, cmd.ProcessState, tc.started)
			}
			wantClosed := 1
			if tc.name == "create" {
				wantClosed = 0
			}
			if closed != wantClosed {
				t.Errorf("closed %d jobs, want %d", closed, wantClosed)
			}
		})
	}
}

func TestWindowsLiveJobReportsTeardownFailures(t *testing.T) {
	failure := errors.New("injected Windows teardown failure")
	for _, tc := range []struct {
		message   string
		configure func()
	}{
		{message: "terminate client job", configure: func() {
			terminateLiveJob = func(windows.Handle, uint32) error { return failure }
		}},
		{message: "check client job has exited", configure: func() {
			queryLiveJob = func(windows.Handle, *liveJobAccounting) error { return failure }
		}},
		{message: "close client job", configure: func() {
			closeLiveJob = func(job windows.Handle) error {
				return errors.Join(windows.CloseHandle(job), failure)
			}
		}},
	} {
		t.Run(tc.message, func(t *testing.T) {
			restoreLiveJobCalls(t)
			tc.configure()
			ctx := context.Background()
			cmd, _ := windowsLiveCommand(t, ctx)
			if _, err := combinedLiveOutput(ctx, cmd); !errors.Is(err, failure) || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("teardown failure = %v", err)
			}
			if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
				t.Errorf("launcher itself did not succeed: %v", cmd.ProcessState)
			}
		})
	}
}

func TestWaitLiveJobHasABudgetForSurvivingProcesses(t *testing.T) {
	restoreLiveJobCalls(t)
	const job windows.Handle = 31
	var queries int
	queryLiveJob = func(h windows.Handle, info *liveJobAccounting) error {
		if h != job {
			t.Errorf("checked job handle %d, want %d", h, job)
		}
		queries++
		info.activeProcesses = 0
		if queries == 1 {
			info.activeProcesses = 1
		}
		return nil
	}
	if err := waitLiveJob(job, 0); err == nil || !strings.Contains(err.Error(), "still has processes") || queries != 1 {
		t.Fatalf("wait on job with a live process and no time left = %v after %d queries", err, queries)
	}
	queries = 0
	if err := waitLiveJob(job, time.Second); err != nil || queries != 2 {
		t.Fatalf("wait on job as its processes exit = %v after %d queries", err, queries)
	}
}
