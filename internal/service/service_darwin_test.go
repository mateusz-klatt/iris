package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type launchRun struct {
	calls []string
	fail  string
	print string
}

func (f *launchRun) output() string {
	if f.print != "" {
		return f.print
	}
	return printRunning
}

func (f *launchRun) Run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if f.fail != "" && strings.Contains(call, f.fail) {
		return "", errors.New("exit status 1")
	}
	return f.output(), nil
}

// Captured from launchctl print on macOS. The nested "state = active" lines belong to the job's
// endpoints and event sources, so they say nothing about the process.
const (
	printRunning = "gui/501/iris = {\n\tactive count = 1\n\ttype = LaunchAgent\n\tstate = running\n\n\tprogram = /opt/iris\n\tpid = 23019\n\tlast exit code = (never exited)\n\tendpoints = {\n\t\tstate = active\n\t}\n}"
	printCrashed = "gui/501/iris = {\n\tactive count = 0\n\ttype = LaunchAgent\n\tstate = spawn scheduled\n\n\tprogram = /opt/iris\n\truns = 2\n\tlast exit code = 1\n\tendpoints = {\n\t\tstate = active\n\t}\n}"
)

func launchManager(home string, run Runner) launchdManager {
	return newManager(home, "", []string{"/opt/iris", "serve"}, run).(launchdManager)
}

func TestLaunchdLifecycle(t *testing.T) {
	ctx := context.Background()
	run := &launchRun{}
	m := launchManager(t.TempDir(), run)
	if err := m.Install(ctx); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(m.plist)
	if err != nil || !strings.Contains(string(body), Marker) {
		t.Fatalf("%s %v", body, err)
	}
	st, err := m.Status(ctx)
	if err != nil || !st.Installed || !st.Active || st.Detail != "state = running\npid = 23019" {
		t.Fatalf("%+v %v", st, err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.plist); !os.IsNotExist(err) {
		t.Fatal("plist remains")
	}
	if err := m.Uninstall(ctx); err != nil {
		t.Fatalf("nothing installed: %v", err)
	}
}

func TestLaunchdHost(t *testing.T) {
	m := Host("/Users/a", "", []string{"/opt/iris"}).(launchdManager)
	if m.plist != filepath.Join("/Users/a", "Library", "LaunchAgents", "iris.plist") {
		t.Fatal(m.plist)
	}
	if _, ok := m.run.(ExecRunner); !ok {
		t.Fatalf("%T", m.run)
	}
	if want := "gui/"; !strings.HasPrefix(m.domain(), want) {
		t.Fatal(m.domain())
	}
}

func TestLaunchdRefusesAForeignPlist(t *testing.T) {
	ctx := context.Background()
	m := launchManager(t.TempDir(), &launchRun{})
	if err := os.MkdirAll(filepath.Dir(m.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.plist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Install(ctx); err == nil {
		t.Fatal("overwrote a foreign plist")
	}
	if err := m.Uninstall(ctx); err == nil {
		t.Fatal("removed a foreign plist")
	}
}

func TestLaunchdReportsFilesystemFailures(t *testing.T) {
	ctx := context.Background()
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "Library"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := launchManager(blocked, &launchRun{})
	if err := m.Install(ctx); err == nil {
		t.Fatal("plist path runs through a file")
	}
	if err := m.Uninstall(ctx); err == nil {
		t.Fatal("unreadable plist")
	}
	dangling := t.TempDir()
	if err := os.Mkdir(filepath.Join(dangling, "Library"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dangling, "gone"), filepath.Join(dangling, "Library", "LaunchAgents")); err != nil {
		t.Fatal(err)
	}
	if err := launchManager(dangling, &launchRun{}).Install(ctx); err == nil {
		t.Fatal("plist directory cannot be created")
	}
	link := launchManager(t.TempDir(), &launchRun{})
	if err := os.MkdirAll(filepath.Dir(link.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(link.plist), "gone", "plist"), link.plist); err != nil {
		t.Fatal(err)
	}
	if err := link.Install(ctx); err == nil {
		t.Fatal("plist cannot be written")
	}
}

func writePlist(t *testing.T, m launchdManager) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.plist, LaunchdPlist(m.argv, m.log), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchdStartBootstrapsOnlyWhenNotLoaded(t *testing.T) {
	ctx := context.Background()
	run := &launchRun{fail: "print"}
	m := launchManager(t.TempDir(), run)
	writePlist(t, m)
	if st, err := m.Status(ctx); err != nil || !st.Installed || st.Active {
		t.Fatalf("%+v %v", st, err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := run.calls[len(run.calls)-1]; !strings.HasPrefix(got, "launchctl bootstrap ") {
		t.Fatal(got)
	}
}

func TestLaunchdStartNamesAMissingInstall(t *testing.T) {
	run := &launchRun{fail: "print"}
	m := launchManager(t.TempDir(), run)
	err := m.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("launchctl reports this only as an I/O error: %v", err)
	}
	if len(run.calls) != 0 {
		t.Fatalf("%v", run.calls)
	}
}

func TestLaunchdStartLeavesALoadedJobToKeepAlive(t *testing.T) {
	run := &launchRun{print: printCrashed}
	m := launchManager(t.TempDir(), run)
	writePlist(t, m)
	// A second bootstrap of a loaded label fails, and launchd is already restarting this one.
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, call := range run.calls {
		if strings.Contains(call, "bootstrap") {
			t.Fatal(call)
		}
	}
}

func TestLaunchdStatusReadsTheJobStateNotTheLoad(t *testing.T) {
	ctx := context.Background()
	m := launchManager(t.TempDir(), &launchRun{print: printCrashed})
	writePlist(t, m)
	st, err := m.Status(ctx)
	if err != nil || !st.Installed || st.Active || st.Detail != "state = spawn scheduled\nruns = 2\nlast exit code = 1" {
		t.Fatalf("a hub that keeps exiting is not active: %+v %v", st, err)
	}
}

// A legacy multiline --listen argument can imitate top-level job fields. Its raw lines are
// not indented as arguments, so every field after the arguments block is of unknown origin:
// status keeps only the state, which launchctl prints before any argument.
func TestLaunchdStatusShowsOnlyTheJobState(t *testing.T) {
	const out = `gui/501/iris = {
	active count = 1
	type = LaunchAgent
	state = running
	program = /opt/iris
	arguments = {
		/opt/iris
		serve
		--listen
		user:s3cret@127.0.0.1:7878
	state = running s3cret
	pid = 42 s3cret
	runs = 3 s3cret
	last exit code = -1 s3cret
	}
	pid = 023019
	runs = 3
	last exit code = -1
	endpoints = {
		state = active
	}
}`
	m := launchManager(t.TempDir(), &launchRun{print: out})
	writePlist(t, m)
	st, err := m.Status(context.Background())
	if err != nil || !st.Installed || !st.Active || st.Detail != "state = running" {
		t.Fatal("status did not render only recognized states and parsed numbers")
	}
}

// A stopped hub whose legacy multiline argument carries a running state line, printed inside
// the arguments block with the indentation of a job field, is still reported as stopped.
func TestLaunchdStatusIgnoresAStateInsideTheArguments(t *testing.T) {
	const out = `gui/501/iris = {
	active count = 0
	type = LaunchAgent
	state = not running
	program = /opt/iris
	arguments = {
		/opt/iris
		serve
		--listen
		127.0.0.1:7878
	state = running
	pid = 42
	}
	runs = 1
	last exit code = 0
}`
	m := launchManager(t.TempDir(), &launchRun{print: out})
	writePlist(t, m)
	st, err := m.Status(context.Background())
	if err != nil || !st.Installed || st.Active {
		t.Fatalf("a stopped hub was reported as running: %+v %v", st, err)
	}
	if st.Detail != "state = not running" {
		t.Fatalf("%q", st.Detail)
	}
}

// Only the fields before the first nested block count. Whatever follows the arguments block,
// launchd's own pid, runs and last exit code included, may come from a multiline argument, so
// none of it is shown. Each case is the summary and whether the hub is running.
func TestLaunchdSummaryTrustsOnlyTheStructure(t *testing.T) {
	const head = "gui/501/iris = {\n\ttype = LaunchAgent\n\tstate = not running\n\n\tprogram = /opt/iris\n\targuments = {\n\t\t/opt/iris\n\t\tserve\n"
	for _, tc := range []struct {
		name, out, want string
		running         bool
	}{
		{"numbers after the arguments", head + "\t}\n\n\truns = 4\n\tlast exit code = 0\n\tendpoints = {\n\t\tstate = active\n\t}\n}\n", "state = not running", false},
		// The argument "user:s3cret@x\n\t}\n\tpid = 42\n\truns = 9" closes the block early.
		{"an early closer in an argument", head + "\t\tuser:s3cret@x\n\t}\n\tpid = 42\n\truns = 9\n\t}\n\truns = 4\n}", "state = not running", false},
		// The argument "x\n\t}\n\tpid = 42\n\tstate = running\n\tother = {" also opens a block
		// that launchd's own closer ends, so the structure balances.
		{"a balanced replacement block", head + "\t\tx\n\t}\n\tpid = 42\n\tstate = running\n\tother = {\n\t}\n\truns = 4\n}", "state = not running", false},
		{"numbers before the first block", "gui/501/iris = {\n\tstate = running\n\tpid = 23019\n\truns = 4\n\tlast exit code = (never exited)\n\tendpoints = {\n\t}\n}", "state = running\npid = 23019\nruns = 4", true},
		{"a repeated key", "gui/501/iris = {\n\tstate = running\n\tpid = 7\n\tpid = 8\n\truns = 4\n}", "state = running\nruns = 4", true},
		{"a state after a nested block", "gui/501/iris = {\n\targuments = {\n\t\t/opt/iris\n\t}\n\tstate = running\n\tpid = 7\n}", "", false},
		{"a line that is not a field", "gui/501/iris = {\n\tstate = running\n\tuser:s3cret@x\n\tpid = 7\n}", "state = running", true},
		{"an unindented field", "gui/501/iris = {\n\tstate = running\npid = 7\n}", "state = running", true},
		{"a doubly indented field", "gui/501/iris = {\n\tstate = running\n\t\tpid = 7\n}", "state = running", true},
		{"no job block", "\tstate = running\n\tpid = 42", "", false},
		{"no output", "", "", false},
	} {
		fields := jobFields(tc.out)
		if got := jobSummary(fields); got != tc.want || (fields["state"] == "running") != tc.running {
			t.Errorf("%s: %q, running %v", tc.name, got, fields["state"] == "running")
		}
	}
}

// launchd may add states Iris does not know. The summary says so without copying the word.
func TestLaunchdStatusRendersAnUnknownStateAsOther(t *testing.T) {
	const out = "gui/501/iris = {\n\tstate = exiting s3cret\n\tpid = 7\n}"
	m := launchManager(t.TempDir(), &launchRun{print: out})
	writePlist(t, m)
	st, err := m.Status(context.Background())
	if err != nil || !st.Installed || st.Active || st.Detail != "state = other\npid = 7" {
		t.Fatalf("%+v %v", st, err)
	}
	if strings.Contains(st.Detail, "s3cret") || strings.Contains(st.Detail, "exiting") {
		t.Fatal("the state text was copied")
	}
}

func TestLaunchdInstallReplacesALoadedJob(t *testing.T) {
	run := &launchRun{}
	m := launchManager(t.TempDir(), run)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"launchctl bootout " + m.target(),
		"launchctl bootstrap " + m.domain() + " " + m.plist,
	}
	if strings.Join(run.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("%v", run.calls)
	}
}

func TestLaunchdReinstallAppliesNewSettings(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	first := newManager(home, "", []string{"/opt/iris", "serve", "--listen", "127.0.0.1:7878"}, &launchRun{}).(launchdManager)
	if err := first.Install(ctx); err != nil {
		t.Fatal(err)
	}

	run := &launchRun{}
	second := newManager(home, "", []string{"/opt/iris-v2", "serve", "--listen", "127.0.0.1:7878", "--require-host-tokens"}, run).(launchdManager)
	if err := second.Install(ctx); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(second.plist)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "<string>/opt/iris-v2</string>") || !strings.Contains(string(body), "<string>--require-host-tokens</string>") {
		t.Fatal(string(body))
	}
	want := []string{
		"launchctl bootout " + second.target(),
		"launchctl bootstrap " + second.domain() + " " + second.plist,
	}
	if strings.Join(run.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v, want %v", run.calls, want)
	}

	foreign := launchManager(t.TempDir(), &launchRun{})
	if err := os.MkdirAll(filepath.Dir(foreign.plist), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign.plist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	foreignRun := &launchRun{}
	foreign.run = foreignRun
	if err := foreign.Install(ctx); err == nil {
		t.Fatal("overwrote a foreign plist")
	}
	if len(foreignRun.calls) != 0 {
		t.Fatalf("foreign plist ran launchctl: %v", foreignRun.calls)
	}
}

// lateLaunch refuses to load the job until launchd has finished with the old one.
type lateLaunch struct {
	launchRun
	free time.Time
}

func (l *lateLaunch) Run(ctx context.Context, name string, args ...string) (string, error) {
	if args[0] == "print" {
		return "", errors.New("exit status 113")
	}
	if args[0] == "bootstrap" && time.Now().Before(l.free) {
		return "", errors.New("exit status 5")
	}
	return l.launchRun.Run(ctx, name, args...)
}

// With a client connected, launchd is not always done with the old job when bootout returns. Setup
// then reported an error and left the computer without a hub.
func TestLaunchdLoadsTheJobOnceTheOldOneIsGone(t *testing.T) {
	for name, load := range map[string]func(launchdManager, context.Context) error{"install": launchdManager.Install, "start": launchdManager.Start} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := launchManager(home, &launchRun{}).Install(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				run := &lateLaunch{free: time.Now().Add(4 * time.Second)}
				if err := load(launchManager(home, run), t.Context()); err != nil {
					t.Fatal(err)
				}
				if late := time.Since(run.free); late > time.Second {
					t.Errorf("the job was loaded %v after it could be", late)
				}
			})
		})
	}
}

func TestLaunchdInstallReportsAFailedBootstrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		run := &launchRun{fail: "bootstrap"}
		if err := launchManager(t.TempDir(), run).Install(t.Context()); err == nil {
			t.Fatal("the job did not load")
		}
		if waited := time.Since(start); waited > 10*time.Second || len(run.calls) > 100 {
			t.Errorf("the failure took %v and %d calls", waited, len(run.calls))
		}
	})
}

func TestLaunchdStopsTryingWhenTheCallerGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := launchManager(t.TempDir(), &launchRun{fail: "bootstrap"}).Install(ctx); err == nil {
			t.Fatal("the job did not load")
		}
		if waited := time.Since(start); waited != time.Second {
			t.Errorf("the caller gave up after a second, and install after %v", waited)
		}
	})
}

func TestLaunchdStopIsANoOpWhenNotLoaded(t *testing.T) {
	run := &launchRun{fail: "print"}
	m := launchManager(t.TempDir(), run)
	if err := m.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, call := range run.calls {
		if strings.Contains(call, "bootout") {
			t.Fatal(call)
		}
	}
}

func TestLaunchdStopReportsAFailedBootout(t *testing.T) {
	m := launchManager(t.TempDir(), &launchRun{fail: "bootout"})
	if err := m.Stop(context.Background()); err == nil {
		t.Fatal("the job is still loaded")
	}
}

func TestLaunchdPlistSendsOutputToTheLog(t *testing.T) {
	m := launchManager(t.TempDir(), &launchRun{})
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(m.plist)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"StandardOutPath", "StandardErrorPath"} {
		want := "<key>" + key + "</key>\n  <string>" + m.log + "</string>"
		if !strings.Contains(string(body), want) {
			t.Fatalf("%s is missing from\n%s", key, body)
		}
	}
}

func TestLaunchdInstallCreatesAPrivateLog(t *testing.T) {
	m := launchManager(t.TempDir(), &launchRun{})
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(m.log)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	dir, err := os.Stat(filepath.Dir(m.log))
	if err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", dir, err)
	}
}

func oversizedLog(t *testing.T, m launchdManager) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.log), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.log, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(m.log, logLimit); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchdSetsAnOversizedLogAsideOnce(t *testing.T) {
	ctx := context.Background()
	m := launchManager(t.TempDir(), &launchRun{fail: "print"})
	writePlist(t, m)
	oversizedLog(t, m)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(m.log); err != nil || info.Size() != 0 {
		t.Fatalf("%v %v", info, err)
	}
	kept, err := os.Stat(m.log + ".1")
	if err != nil || kept.Size() != logLimit {
		t.Fatalf("%v %v", kept, err)
	}
	if err := os.WriteFile(m.log, []byte("recent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(m.log); err != nil || string(body) != "recent" {
		t.Fatalf("a log under the limit was rotated: %q %v", body, err)
	}
}

func TestLaunchdLogFailuresStopBeforeLaunchd(t *testing.T) {
	ctx := context.Background()
	for name, block := range map[string]func(*testing.T, launchdManager){
		"directory is a file": func(t *testing.T, m launchdManager) {
			if err := os.MkdirAll(filepath.Dir(filepath.Dir(m.log)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Dir(m.log), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"log is a directory": func(t *testing.T, m launchdManager) {
			if err := os.MkdirAll(m.log, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"rotation target is a full directory": func(t *testing.T, m launchdManager) {
			oversizedLog(t, m)
			if err := os.MkdirAll(filepath.Join(m.log+".1", "keep"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		run := &launchRun{fail: "print"}
		m := launchManager(t.TempDir(), run)
		block(t, m)
		if err := m.Install(ctx); err == nil {
			t.Fatalf("%s: install", name)
		}
		writePlist(t, m)
		if err := m.Start(ctx); err == nil {
			t.Fatalf("%s: start", name)
		}
		for _, call := range run.calls {
			if strings.Contains(call, "bootstrap") || strings.Contains(call, "bootout") {
				t.Fatalf("%s: %s", name, call)
			}
		}
	}
}
