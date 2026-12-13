package service

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

type memoryValue struct {
	text     string
	err      error
	writeErr error
}

func (v *memoryValue) Read() (string, error) { return v.text, v.err }
func (v *memoryValue) Write(s string) error {
	if v.writeErr != nil {
		return v.writeErr
	}
	if v.err != nil {
		return v.err
	}
	v.text = s
	return nil
}
func (v *memoryValue) Remove() error { v.text = ""; return v.err }

type memoryTask struct {
	removed int
	err     error
}

func (t *memoryTask) Remove(context.Context) error { t.removed++; return t.err }

type memoryProcess struct {
	up            bool
	starts, stops int
	err           error
	startErr      error
	note          string
}

func (p *memoryProcess) Responds(context.Context) bool { return p.up }
func (p *memoryProcess) ReadinessNote() string         { return p.note }
func (p *memoryProcess) Start(context.Context) error {
	p.starts++
	err := p.startErr
	if err == nil {
		err = p.err
	}
	p.up = err == nil
	return err
}
func (p *memoryProcess) Stop(context.Context) error { p.stops++; p.up = false; return p.err }
func TestAutostartLifecycle(t *testing.T) {
	ctx := context.Background()
	value := &memoryValue{}
	process := &memoryProcess{}
	m := autostartManager{value, `"C:\Program Files\Iris\iris.exe" service start --db hub.db`, process, &memoryTask{}}
	if err := m.Install(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(ctx)
	if err != nil || !st.Installed || !st.Active || st.Detail != registeredDetail {
		t.Fatalf("%+v %v", st, err)
	}
	if err := m.Start(ctx); err != nil || process.starts != 1 {
		t.Fatalf("duplicate start: %d %v", process.starts, err)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil || process.starts != 2 {
		t.Fatalf("restart: %d %v", process.starts, err)
	}
	if err := m.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status(ctx)
	if err != nil || st.Installed || st.Active || process.stops != 3 || st.Detail != "" {
		t.Fatalf("%+v %v", st, err)
	}
}
func TestAutostartFailure(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("denied")
	value := &memoryValue{err: broken}
	process := &memoryProcess{}
	m := autostartManager{value, "iris service start", process, &memoryTask{}}
	if !errors.Is(m.Install(ctx), broken) || process.starts != 0 || process.stops != 0 {
		t.Fatal("acted after registry failure")
	}
	value.err = nil
	process.startErr = broken
	if !errors.Is(m.Install(ctx), broken) || value.text != "" {
		t.Fatal("kept autostart after spawn failure")
	}
	value.text = "iris service start"
	process.startErr = nil
	process.err = broken
	if !errors.Is(m.Uninstall(ctx), broken) || value.text != "" {
		t.Fatal("failed to remove value after stop failure")
	}
}

type latePhase struct {
	memoryProcess
	polls int
}

// Responds is false for the start check and the first poll, as for a hub opening SQLite.
func (p *latePhase) Responds(context.Context) bool { p.polls++; return p.polls > 2 }

type silentProcess struct{ memoryProcess }

func (*silentProcess) Responds(context.Context) bool { return false }

func TestInstallWaitsForReadiness(t *testing.T) {
	task := &memoryTask{}
	process := &latePhase{}
	m := autostartManager{&memoryValue{}, "iris service start", process, task}
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if process.polls != 3 || task.removed != 1 {
		t.Fatalf("polls %d, task removals %d", process.polls, task.removed)
	}
}

func TestInstallGivesUpWhenTheHubStaysSilent(t *testing.T) {
	task := &memoryTask{}
	value := &memoryValue{}
	m := autostartManager{value, "iris service start", &silentProcess{}, task}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := m.Install(ctx)
	if err == nil || !strings.Contains(err.Error(), "hub log") {
		t.Fatal(err)
	}
	if value.text == "" || task.removed != 0 {
		t.Fatalf("value %q, task removals %d", value.text, task.removed)
	}
}

func TestOldTaskThatCannotBeRemovedIsReported(t *testing.T) {
	denied := errors.New("denied")
	m := autostartManager{&memoryValue{}, "iris service start", &memoryProcess{}, &memoryTask{err: denied}}
	err := m.Install(context.Background())
	if !errors.Is(err, denied) || !strings.Contains(err.Error(), "hub is running") {
		t.Fatal(err)
	}
	if !errors.Is(m.Uninstall(context.Background()), denied) {
		t.Fatal("uninstall hid the task")
	}
}

func TestStatusReportsAnUnprobedListen(t *testing.T) {
	const note = "the saved listen address is not a valid fixed host and port; readiness not probed"
	process := &memoryProcess{note: note}
	m := autostartManager{&memoryValue{text: "iris service start --listen secret"}, "iris service start --listen secret", process, &memoryTask{}}
	st, err := m.Status(context.Background())
	want := registeredDetail + "\n" + note
	if err != nil || !st.Installed || st.Active || st.Detail != want || strings.Contains(st.Detail, "secret") {
		t.Fatalf("%+v %v", st, err)
	}
	unregistered := autostartManager{&memoryValue{}, "", process, &memoryTask{}}
	st, err = unregistered.Status(context.Background())
	if err != nil || st.Installed || st.Active || st.Detail != note {
		t.Fatalf("%+v %v", st, err)
	}
}

// An older release could save a Run command whose --listen holds credentials.
// Status shows the same fixed line for every saved command, whatever its shape.
func TestStatusNeverPrintsTheSavedCommand(t *testing.T) {
	const secret = "s3cret"
	for _, command := range []string{
		`"C:\Program Files\Iris\iris.exe" service start --listen user:` + secret + `@127.0.0.1:7878 --db C:\Data\hub.db`,
		`"C:\Users\` + secret + `\iris.exe" service start`,
		`"C:\unclosed service start --listen user:` + secret,
		"   \t",
	} {
		m := autostartManager{&memoryValue{text: command}, command, &memoryProcess{up: true}, &memoryTask{}}
		st, err := m.Status(context.Background())
		if err != nil || !st.Installed || !st.Active || st.Detail != registeredDetail || strings.Contains(st.Detail, secret) {
			t.Fatalf("detail %q %v", st.Detail, err)
		}
	}
}

func TestStatusReportsARegistryFailure(t *testing.T) {
	denied := errors.New("denied")
	m := autostartManager{&memoryValue{err: denied}, "", &memoryProcess{}, &memoryTask{}}
	if _, err := m.Status(context.Background()); !errors.Is(err, denied) {
		t.Fatal(err)
	}
}

type recordingRunner struct {
	calls  [][]string
	query  string
	failAt int // 1-based call that fails, 0 for none
}

func (r *recordingRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if len(r.calls) == r.failAt {
		return "", errors.New("exit status 1")
	}
	return r.query, nil
}

func TestScheduledTaskRemovesOnlyTheOldIrisTask(t *testing.T) {
	ctx := context.Background()
	query := []string{"schtasks", "/Query", "/TN", "Iris", "/XML"}
	remove := []string{"schtasks", "/Delete", "/F", "/TN", "Iris"}
	// Shape measured from schtasks on Windows 11. Text around it is localized.
	ours := "<Command>C:\\tools\\iris.exe</Command>\n<Arguments>serve --listen 127.0.0.1:7878 --token-file C:\\t</Arguments>"
	absent := &recordingRunner{failAt: 1}
	if err := (scheduledTask{absent}).Remove(ctx); err != nil || !reflect.DeepEqual(absent.calls, [][]string{query}) {
		t.Fatalf("absent: %v %v", absent.calls, err)
	}
	foreign := &recordingRunner{query: "<Command>C:\\backup\\iris.exe</Command><Arguments>--nightly</Arguments>"}
	if err := (scheduledTask{foreign}).Remove(ctx); err != nil || !reflect.DeepEqual(foreign.calls, [][]string{query}) {
		t.Fatalf("someone else's task: %v %v", foreign.calls, err)
	}
	old := &recordingRunner{query: ours}
	if err := (scheduledTask{old}).Remove(ctx); err != nil || !reflect.DeepEqual(old.calls, [][]string{query, remove}) {
		t.Fatalf("old task: %v %v", old.calls, err)
	}
	refused := &recordingRunner{query: ours, failAt: 2}
	if err := (scheduledTask{refused}).Remove(ctx); err == nil {
		t.Fatal("hid a failed delete")
	}
}

func TestRunnerHelper(t *testing.T) {
	switch os.Getenv("IRIS_RUNNER_TEST") {
	case "":
		return
	case "speak":
		_, _ = os.Stdout.WriteString("  said  \n")
		os.Exit(0)
	case "complain":
		_, _ = os.Stderr.WriteString("refused\n")
		os.Exit(3)
	default:
		os.Exit(4)
	}
}

func TestExecRunner(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	run := func(mode string) (string, error) {
		t.Setenv("IRIS_RUNNER_TEST", mode)
		return ExecRunner{}.Run(ctx, bin, "-test.run=^TestRunnerHelper$")
	}
	if out, err := run("speak"); out != "said" || err != nil {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := run("complain"); out != "refused" || err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := run("silent"); out != "" || err == nil {
		t.Fatalf("%q %v", out, err)
	}
}

type tracedValue struct {
	memoryValue
	events *[]string
}

func (v *tracedValue) Read() (string, error) {
	*v.events = append(*v.events, "read")
	return v.memoryValue.Read()
}
func (v *tracedValue) Write(s string) error {
	*v.events = append(*v.events, "write:"+s)
	return v.memoryValue.Write(s)
}
func (v *tracedValue) Remove() error {
	*v.events = append(*v.events, "remove")
	return v.memoryValue.Remove()
}

type tracedProcess struct {
	memoryProcess
	events  *[]string
	active  string
	nextTag string
	foreign bool
}

func (p *tracedProcess) Responds(context.Context) bool {
	if p.up {
		*p.events = append(*p.events, "responds:up")
	} else {
		*p.events = append(*p.events, "responds:down")
	}
	return p.up
}
func (p *tracedProcess) Start(ctx context.Context) error {
	*p.events = append(*p.events, "start:"+p.nextTag)
	err := p.memoryProcess.Start(ctx)
	if err == nil {
		p.active = p.nextTag
	}
	return err
}
func (p *tracedProcess) Stop(ctx context.Context) error {
	*p.events = append(*p.events, "stop")
	if p.foreign {
		p.stops++
		return p.err
	}
	p.active = ""
	return p.memoryProcess.Stop(ctx)
}

func TestAutostartReinstallStopsOldBeforeStartingNew(t *testing.T) {
	ctx := context.Background()
	var events []string
	value := &tracedValue{memoryValue: memoryValue{text: "iris service start --listen 127.0.0.1:7878"}, events: &events}
	process := &tracedProcess{
		memoryProcess: memoryProcess{up: true},
		events:        &events,
		active:        "old",
		nextTag:       "enforced",
	}
	task := &memoryTask{}
	newCmd := "iris service start --listen 127.0.0.1:7878 --require-host-tokens"
	m := autostartManager{value: value, command: newCmd, process: process, legacy: task}
	if err := m.Install(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"read", "write:" + newCmd, "stop", "responds:down", "start:enforced", "responds:up"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events %v, want %v", events, want)
	}
	if value.text != newCmd || process.active != "enforced" || process.stops != 1 || process.starts != 1 || task.removed != 1 {
		t.Fatalf("value=%q active=%q stops=%d starts=%d removed=%d", value.text, process.active, process.stops, process.starts, task.removed)
	}
	// service start keeps leaving a running hub alone.
	if err := m.Start(ctx); err != nil || process.starts != 1 || process.stops != 1 {
		t.Fatalf("start disturbed running hub: err=%v starts=%d stops=%d", err, process.starts, process.stops)
	}
}

func TestAutostartInstallRefusesForeignHubAndRestoresRegistration(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		prev string
	}{
		{"fresh install", ""},
		{"existing service", "iris service start --listen 127.0.0.1:7878"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			value := &tracedValue{memoryValue: memoryValue{text: tc.prev}, events: &events}
			process := &tracedProcess{
				memoryProcess: memoryProcess{up: true},
				events:        &events,
				active:        "foreign",
				nextTag:       "new",
				foreign:       true,
			}
			task := &memoryTask{}
			m := autostartManager{value: value, command: "iris service start --require-host-tokens", process: process, legacy: task}
			err := m.Install(ctx)
			if !errors.Is(err, errForeignHub) || !strings.Contains(err.Error(), "stop that hub") || !strings.Contains(err.Error(), "iris service install") {
				t.Fatalf("expected foreign hub error, got %v", err)
			}
			if process.starts != 0 || !process.up || process.active != "foreign" || value.text != tc.prev || task.removed != 0 {
				t.Fatalf("starts=%d up=%v active=%q value=%q removed=%d", process.starts, process.up, process.active, value.text, task.removed)
			}
		})
	}
}

func TestAutostartInstallKeepsRunningHubWhenRegistryWriteFails(t *testing.T) {
	ctx := context.Background()
	denied := errors.New("denied")
	const prev = "iris service start --listen 127.0.0.1:7878"
	value := &memoryValue{text: prev, writeErr: denied}
	process := &memoryProcess{up: true}
	task := &memoryTask{}
	m := autostartManager{value: value, command: prev + " --require-host-tokens", process: process, legacy: task}
	if err := m.Install(ctx); !errors.Is(err, denied) {
		t.Fatalf("got %v, want %v", err, denied)
	}
	if process.stops != 0 || process.starts != 0 || !process.up || value.text != prev || task.removed != 0 {
		t.Fatalf("stops=%d starts=%d up=%v value=%q removed=%d", process.stops, process.starts, process.up, value.text, task.removed)
	}
}

func TestAutostartInstallRestoresRegistrationWhenStopOrStartFails(t *testing.T) {
	ctx := context.Background()
	failed := errors.New("failed")
	const prev = "iris service start --listen 127.0.0.1:7878"

	stopFailValue := &memoryValue{text: prev}
	stopFailProc := &memoryProcess{up: true, err: failed}
	m := autostartManager{value: stopFailValue, command: prev + " --require-host-tokens", process: stopFailProc, legacy: &memoryTask{}}
	if err := m.Install(ctx); !errors.Is(err, failed) {
		t.Fatalf("stop failure: %v", err)
	}
	if stopFailProc.starts != 0 || stopFailValue.text != prev {
		t.Fatalf("stop failure left starts=%d value=%q", stopFailProc.starts, stopFailValue.text)
	}

	startFailValue := &memoryValue{text: prev}
	startFailProc := &memoryProcess{up: true, startErr: failed}
	m = autostartManager{value: startFailValue, command: prev + " --require-host-tokens", process: startFailProc, legacy: &memoryTask{}}
	if err := m.Install(ctx); !errors.Is(err, failed) || !errors.Is(err, errNoHub) {
		t.Fatalf("start failure: %v", err)
	}
	if startFailProc.stops != 1 || startFailProc.starts != 1 || startFailValue.text != prev {
		t.Fatalf("start failure left stops=%d starts=%d value=%q", startFailProc.stops, startFailProc.starts, startFailValue.text)
	}
}
