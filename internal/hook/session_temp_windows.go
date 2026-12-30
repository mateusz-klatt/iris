package hook

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const sessionTempPrefix = ".tmp-win-"

var (
	sessionTempPattern   = sessionTempPrefix + strconv.Itoa(os.Getpid()) + "-*"
	openSessionTempOwner = windows.OpenProcess
)

func sessionPrunePolicy(name string, cutoff, tempCutoff time.Time) (time.Time, func() bool) {
	tag, tagged := strings.CutPrefix(name, sessionTempPrefix)
	if !tagged {
		return cutoff, nil
	}
	owner, _, ok := strings.Cut(tag, "-")
	if !ok {
		return cutoff, nil
	}
	pid, err := strconv.ParseUint(owner, 10, 32)
	if err != nil || pid == 0 {
		return cutoff, nil
	}
	return tempCutoff, func() bool {
		// Writers can create a temp before taking .lock. A reusable PID may keep an orphan
		// longer, but only a missing or exited process lets the sweep remove this file.
		handle, err := openSessionTempOwner(windows.SYNCHRONIZE, false, uint32(pid))
		if err != nil {
			return errors.Is(err, windows.ERROR_INVALID_PARAMETER)
		}
		defer func() { _ = windows.CloseHandle(handle) }()
		state, err := windows.WaitForSingleObject(handle, 0)
		return err == nil && state == windows.WAIT_OBJECT_0
	}
}
