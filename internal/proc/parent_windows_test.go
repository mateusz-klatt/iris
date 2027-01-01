package proc

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSelfStartTimeUsesWindowsProcessEvidence(t *testing.T) {
	read := processTimes
	t.Cleanup(func() { processTimes = read })

	want := time.Unix(1_700_000_000, 123_456_700)
	processTimes = func(handle windows.Handle, created, _, _, _ *windows.Filetime) error {
		if handle != windows.CurrentProcess() {
			t.Fatalf("read handle %v, want the current process", handle)
		}
		*created = windows.NsecToFiletime(want.UnixNano())
		return nil
	}
	if got, ok := SelfStartTime(); !ok || !got.Equal(want) {
		t.Fatalf("SelfStartTime = %v, %v; want %v", got, ok, want)
	}

	processTimes = func(windows.Handle, *windows.Filetime, *windows.Filetime, *windows.Filetime, *windows.Filetime) error {
		return windows.ERROR_ACCESS_DENIED
	}
	if got, ok := SelfStartTime(); ok || !got.IsZero() {
		t.Fatalf("failed process read returned %v, %v", got, ok)
	}

	processTimes = func(windows.Handle, *windows.Filetime, *windows.Filetime, *windows.Filetime, *windows.Filetime) error {
		return nil
	}
	if got, ok := SelfStartTime(); ok || !got.IsZero() {
		t.Fatalf("missing creation time returned %v, %v", got, ok)
	}
}

func TestParentHelper(t *testing.T) {
	if os.Getenv("IRIS_PROC_TEST_CHILD") == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func parentChild(t *testing.T) *exec.Cmd {
	t.Helper()
	t.Setenv("IRIS_PROC_TEST_CHILD", "1")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestParentHelper$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func TestWatchRefusesWhatItCannotOpen(t *testing.T) {
	if _, err := watch(0); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := watch(0x7FFFFFF0); err == nil {
		t.Fatal("watched a process that does not exist")
	}
}

func TestWatchFollowsTheOriginalProcess(t *testing.T) {
	cmd := parentChild(t)
	w, err := watch(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !w.Alive() {
		t.Fatal("running process reported dead")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if w.Alive() {
		t.Fatal("exited process reported alive")
	}
}

func TestWatchParentSeesThisTestRunner(t *testing.T) {
	w, err := WatchParent()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !w.Alive() {
		t.Fatal("the parent of this test is running")
	}
}

func TestAliveIsFalseOnAClosedHandle(t *testing.T) {
	w, err := WatchParent()
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if w.Alive() {
		t.Fatal("a failed wait counted as alive")
	}
}

func TestLookupOS(t *testing.T) {
	if _, ok := lookupOS(0); ok {
		t.Fatal("pid 0")
	}
	if _, ok := lookupOS(0x7FFFFFF0); ok {
		t.Fatal("no such process")
	}
	got, ok := lookupOS(os.Getpid())
	if !ok {
		t.Fatal("this process")
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got.PID != os.Getpid() || got.PPID != os.Getppid() || got.StartMS <= 0 || !strings.EqualFold(got.Name, bin) || !strings.EqualFold(got.Exe, bin) {
		t.Fatalf("%+v, executable %s", got, bin)
	}
	if got.Launcher != "" {
		t.Fatalf("the walk read a command line it does not query: %q", got.Launcher)
	}
}

// A zero Filetime reads as the year 2185. Such a start would make a parent look younger than its child, and two
// failed queries would confirm each other.
func TestAStartThatWindowsDoesNotSayIsUnknown(t *testing.T) {
	read := processTimes
	t.Cleanup(func() { processTimes = read })
	for name, query := range map[string]struct {
		created windows.Filetime
		err     error
	}{
		"the query fails":         {windows.NsecToFiletime(time.Now().UnixNano()), windows.ERROR_ACCESS_DENIED},
		"it has no creation time": {},
	} {
		t.Run(name, func(t *testing.T) {
			processTimes = func(_ windows.Handle, created, _, _, _ *windows.Filetime) error {
				*created = query.created
				return query.err
			}
			if got, ok := Lookup(os.Getpid()); !ok || got.PID != os.Getpid() || got.StartMS != 0 {
				t.Errorf("%+v, %v", got, ok)
			}
		})
	}
}

// Windows keeps the PID of a parent that has exited, and gives it to a later process. So the walk ends at a
// process that started after its supposed child, as it does where no process has the PID.
func TestTheWalkEndsWhereAnotherProcessHasThePIDOfTheParent(t *testing.T) {
	now := time.Now().UnixMilli()
	const second, hour = int64(1000), int64(3600 * 1000)
	type process struct {
		name  string
		start int64
	}
	for name, c := range map[string]struct {
		chain []process // each one has the PID that the one before names as its parent's
		want  string
	}{
		"every parent is older":                           {[]process{{"iris", now}, {"cmd", now - second}, {"claude", now - hour}}, "claude"},
		"all in one millisecond":                          {[]process{{"iris", now}, {"cmd", now}, {"claude", now}}, "claude"},
		"the client is another's":                         {[]process{{"iris", now}, {"cmd", now - hour}, {"claude", now - hour + 1}}, ""},
		"the helper is its own, the client is another's":  {[]process{{"iris", now}, {"node", now - hour}, {"claude", now - second}}, "node"},
		"the client of a long-lived process is another's": {[]process{{"iris", now - hour}, {"claude", now - second}}, ""},
		"the start of the child is unknown":               {[]process{{"iris", now}, {"cmd", 0}, {"claude", now - second}}, "claude"},
		"the start of the parent is unknown":              {[]process{{"iris", now}, {"cmd", now - hour}, {"claude", 0}}, "claude"},
		"the clock was set back since the client's start": {[]process{{"iris", now}, {"cmd", now - second}, {"claude", now + hour}}, "claude"},
	} {
		t.Run(name, func(t *testing.T) {
			get := func(pid int) (Snapshot, bool) {
				if i := 100 - pid; i >= 0 && i < len(c.chain) {
					return Snapshot{PID: pid, PPID: pid - 1, Name: c.chain[i].name + ".exe", StartMS: c.chain[i].start}, true
				}
				return Snapshot{}, false
			}
			if got, ok := NearestFrom(100, get, nil); ok != (c.want != "") || baseName(got.Name) != c.want && ok {
				t.Errorf("%+v, %v, want %q", got, ok, c.want)
			}
		})
	}
}

func TestExecutablePathSurvivesARetitledAgent(t *testing.T) {
	image := `C:\Users\dev\.grok\downloads\grok-1.0.92-windows-x86_64.exe`
	got, err := executableOS(1, Snapshot{Name: "grok", Exe: image})
	if err != nil || got != image {
		t.Fatalf("retitled agent executable = %q, %v", got, err)
	}
	got, err = executableOS(1, Snapshot{Name: image})
	if err != nil || got != image {
		t.Fatalf("image-only executable = %q, %v", got, err)
	}
}

func TestImageNameOfABadHandleIsEmpty(t *testing.T) {
	if got := imageName(0); got != "" {
		t.Fatal(got)
	}
}

func TestTerminateWindows(t *testing.T) {
	if err := terminateOS(0x7FFFFFF0, 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing pid = %v", err)
	}
	self, ok := Lookup(os.Getpid())
	if !ok {
		t.Fatal("self lookup")
	}
	if got, err := Executable(self.PID, self.StartMS); err != nil || !strings.EqualFold(got, self.Name) {
		t.Fatalf("Executable(self) = %q, %v (want %q)", got, err, self.Name)
	}
	if err := terminateOS(self.PID, self.StartMS+1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mismatched startMS = %v", err)
	}
	child := parentChild(t)
	snap, ok := Lookup(child.Process.Pid)
	if !ok {
		t.Fatal("child lookup")
	}
	if err := Terminate(snap.PID, snap.StartMS); err != nil {
		t.Fatalf("Terminate(child) = %v", err)
	}
	_ = child.Wait()
}
