//go:build compat

package compattest

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A hook's time limits (D3), the same in every version under test. HookDeadline ends the whole hook.
// After RequestLimit it gives up a shell reconcile, and sends any other request a second time.
const (
	HookDeadline = 1500 * time.Millisecond
	RequestLimit = 300 * time.Millisecond
)

// outOfTime is what a hook writes to its logs when it reaches a limit. The last one is the 50 ms for
// the sessions directory's lock.
var outOfTime = []string{
	"hook deadline exceeded",
	"shell reconciliation passed its deadline",
	"sessions directory lock held past its budget",
}

// HookRun is how long one run of a hook took, and what the hook wrote to its logs.
type HookRun struct {
	Took   time.Duration
	Logged []string
}

// RunHook runs cmd, a hook whose token file is token.
func RunHook(cmd *exec.Cmd, token string) (HookRun, error) {
	started := time.Now()
	err := cmd.Run()
	run := HookRun{Took: time.Since(started)}
	for _, name := range []string{"hook-failures.log", "hook-observed.log"} {
		// A hook leaves out what it cannot write in 50 ms, so a missing file is no error.
		data, _ := os.ReadFile(filepath.Join(filepath.Dir(token), name))
		for line := range bytes.Lines(data) {
			var entry struct {
				Time  time.Time
				Error string
			}
			if json.Unmarshal(line, &entry) == nil && !entry.Time.Before(started) {
				run.Logged = append(run.Logged, entry.Error)
			}
		}
	}
	return run, err
}

// Late reports whether the hook ran out of time. It then allows the action without its usual answer
// or requests, which says how busy the computer was and nothing about the hook. wrong is whether the
// hook did something that the test does not expect.
//
// The hook's own log proves it. Its time only makes it possible: a hook that was cut short took at
// least as long as the limit, so a wrong one that was faster than that has no excuse.
func (r HookRun) Late(wrong bool) bool {
	return r.Took >= HookDeadline || wrong && r.Took >= RequestLimit ||
		slices.ContainsFunc(r.Logged, func(text string) bool { return slices.Contains(outOfTime, text) })
}

// attempts bounds InTime. The pauses between them double from one second to about two minutes and
// last four in all, because what slows a hook is mostly the tests of other packages, and those end.
const attempts = 9

// InTime repeats attempt while it returns the description of a late hook. An attempt without one
// returns "", and checks everything else itself. If a hook is late every time the test fails, so a
// hook that has become slow cannot hide here.
func InTime(t *testing.T, attempt func() (late string)) {
	t.Helper()
	late := inTime(attempt, func(late string, pause time.Duration) {
		t.Logf("%s; trying again in %v", late, pause)
		time.Sleep(pause)
	})
	if late != "" {
		t.Fatalf("a hook was late in each of %d attempts, the last time: %s", attempts, late)
	}
}

func inTime(attempt func() string, wait func(string, time.Duration)) string {
	for i := range attempts - 1 {
		late := attempt()
		if late == "" {
			return ""
		}
		wait(late, time.Second<<i)
	}
	return attempt()
}
