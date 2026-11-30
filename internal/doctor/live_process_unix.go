//go:build !windows

package doctor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func combinedLiveOutput(_ context.Context, cmd *exec.Cmd) ([]byte, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// os/exec calls Cancel only after Start. The group can outlive its
		// leader, but the signal cannot reach a child that left the group.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd.CombinedOutput()
}
