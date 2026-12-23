//go:build compat

package compattest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestInTimeStopsAtTheFirstAttemptInTimeAndGivesUpAfterNine(t *testing.T) {
	for _, tc := range []struct {
		name         string
		late         int
		wantAttempts int
		wantPauses   time.Duration
		want         string
	}{
		{"never late", 0, 1, 0, ""},
		{"late twice", 2, 3, 3 * time.Second, ""},
		{"in time at the last attempt", 8, 9, 255 * time.Second, ""},
		{"always late", 100, 9, 255 * time.Second, "late 9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran, pauses := 0, time.Duration(0)
			got := inTime(func() string {
				if ran++; ran <= tc.late {
					return fmt.Sprintf("late %d", ran)
				}
				return ""
			}, func(late string, pause time.Duration) {
				if want := fmt.Sprintf("late %d", ran); late != want {
					t.Errorf("paused for %q, want %q", late, want)
				}
				pauses += pause
			})
			if got != tc.want || ran != tc.wantAttempts || pauses != tc.wantPauses {
				t.Errorf("got %q after %d attempts and %v of pauses, want %q after %d and %v",
					got, ran, pauses, tc.want, tc.wantAttempts, tc.wantPauses)
			}
		})
	}
}

func TestLateNeedsALimitThatTheHookCanHaveReached(t *testing.T) {
	for _, tc := range []struct {
		name  string
		run   HookRun
		wrong bool
		want  bool
	}{
		{"right and quick", HookRun{Took: 100 * time.Millisecond}, false, false},
		{"wrong before any limit", HookRun{Took: 299 * time.Millisecond}, true, false},
		{"wrong after a request's limit", HookRun{Took: 300 * time.Millisecond}, true, true},
		{"right after a request's limit", HookRun{Took: 1499 * time.Millisecond}, false, false},
		{"as long as the deadline", HookRun{Took: 1500 * time.Millisecond}, false, true},
		{"its log names a limit", HookRun{Took: 100 * time.Millisecond, Logged: []string{"x", outOfTime[0]}}, false, true},
		{"its log names something else", HookRun{Took: 100 * time.Millisecond, Logged: []string{"x"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.run.Late(tc.wrong); got != tc.want {
				t.Errorf("late = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunHookReadsWhatThisRunLogged(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	entry := func(at time.Time, text string) string {
		return fmt.Sprintf(`{"time":%q,"client":"claude","error":%q}`+"\n", at.Format(time.RFC3339Nano), text)
	}
	// No hook runs here. An entry from the future stands for one that is written during the run.
	before, during := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	for name, text := range map[string]string{
		"hook-failures.log": entry(before, "old failure") + "{cut off\n" + entry(during, "failure"),
		"hook-observed.log": entry(before, "old observation") + entry(during, "observation"),
	} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(token), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run, err := RunHook(exec.Command(self, "-test.run=^$"), token)
	if err != nil || run.Took <= 0 || !slices.Equal(run.Logged, []string{"failure", "observation"}) {
		t.Errorf("run = %+v, %v", run, err)
	}
	run, err = RunHook(exec.Command(self, "-test.run=^$"), filepath.Join(t.TempDir(), "hub.token"))
	if err != nil || len(run.Logged) != 0 {
		t.Errorf("run without logs = %+v, %v", run, err)
	}
}
