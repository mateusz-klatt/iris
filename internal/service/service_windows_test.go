package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func closeForTest(t *testing.T, close func() error) {
	t.Helper()
	if err := close(); err != nil {
		t.Error(err)
	}
}

func closeHandleForTest(t *testing.T, handle windows.Handle) {
	t.Helper()
	closeForTest(t, func() error { return windows.CloseHandle(handle) })
}

func TestRegistryOwnValue(t *testing.T) {
	v := registryValue{runKey, fmt.Sprintf("Iris-test-%d-%d", os.Getpid(), time.Now().UnixNano())}
	t.Cleanup(func() {
		if err := v.Remove(); err != nil {
			t.Error(err)
		}
	})
	if err := v.Write(`"C:\Program Files\Iris\iris.exe" service start`); err != nil {
		t.Fatal(err)
	}
	got, err := v.Read()
	if err != nil || !strings.Contains(got, "service start") {
		t.Fatalf("%q %v", got, err)
	}
	if err := v.Remove(); err != nil {
		t.Fatal(err)
	}
	got, err = v.Read()
	if err != nil || got != "" {
		t.Fatalf("%q %v", got, err)
	}
}
func TestDetachedHubHelper(t *testing.T) {
	if os.Getenv("IRIS_SERVICE_TEST_CHILD") != "1" {
		return
	}
	fmt.Println("detached child")
	if addr := os.Getenv("IRIS_SERVICE_TEST_ADDR"); addr != "" {
		tag := os.Getenv("IRIS_SERVICE_TEST_TAG")
		_ = http.ListenAndServe(addr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, tag)
		}))
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

// helperHub describes a real detached child of this test binary.
func helperHub(t *testing.T, dir, stem, addr string) detachedHub {
	t.Helper()
	t.Setenv("IRIS_SERVICE_TEST_CHILD", "1")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return detachedHub{argv: []string{bin, "-test.run=^TestDetachedHubHelper$"}, dir: dir, stem: stem, addr: addr}
}

// helperProcess runs the child directly and never leaves it behind.
func helperProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	p := helperHub(t, "", "", "")
	cmd := exec.Command(p.argv[0], p.argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func writePID(t *testing.T, p detachedHub, id processIdentity) {
	t.Helper()
	raw, err := json.Marshal(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.path(".pid"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer closeForTest(t, l.Close)
	return l.Addr().String()
}

func testKey(t *testing.T) string {
	t.Helper()
	key := fmt.Sprintf(`Software\Iris-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		if err := registry.DeleteKey(registry.CURRENT_USER, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Error(err)
		}
	})
	return key
}

func TestRegistryMissingKeyAndValue(t *testing.T) {
	v := registryValue{testKey(t), "Iris"}
	if got, err := v.Read(); got != "" || err != nil {
		t.Fatalf("missing key: %q %v", got, err)
	}
	if err := v.Remove(); err != nil {
		t.Fatalf("remove from missing key: %v", err)
	}
	if err := v.Write("iris service start"); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Read(); got != "iris service start" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	if err := v.Remove(); err != nil {
		t.Fatal(err)
	}
	if got, err := v.Read(); got != "" || err != nil {
		t.Fatalf("missing value: %q %v", got, err)
	}
	if err := v.Remove(); err != nil {
		t.Fatalf("remove missing value: %v", err)
	}
}

func TestRegistryReportsRealFailures(t *testing.T) {
	v := registryValue{testKey(t), "Iris"}
	if err := v.Write("x"); err != nil {
		t.Fatal(err)
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, v.key, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer closeForTest(t, k.Close)
	if err := k.SetDWordValue(v.name, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Read(); err == nil {
		t.Fatal("a value of the wrong type read as absent")
	}
	long := registryValue{strings.Repeat("x", 300), "Iris"}
	if err := long.Write("x"); err == nil {
		t.Fatal("wrote under a key name the registry rejects")
	}
}

func TestHostUsesTheGivenDatabaseAndAddress(t *testing.T) {
	db := filepath.Join(`C:\Data Dir`, "other.db")
	m := Host("", "", []string{`C:\Program Files\Iris\iris.exe`, "serve", "--listen", "127.0.0.1:9", "--db", db}).(autostartManager)
	if m.value != (registryValue{runKey, "Iris"}) {
		t.Fatalf("%+v", m.value)
	}
	want := `"C:\Program Files\Iris\iris.exe" service start --listen 127.0.0.1:9 --db "` + db + `"`
	if m.command != want {
		t.Fatalf("%s\nwant %s", m.command, want)
	}
	hub := m.process.(detachedHub)
	if hub.dir != `C:\Data Dir` || hub.stem != "other.db.hub" || hub.addr != "127.0.0.1:9" {
		t.Fatalf("%+v", hub)
	}
	if _, ok := m.legacy.(scheduledTask); !ok {
		t.Fatalf("%T", m.legacy)
	}
}

func TestHostDefaultsKeepTheOriginalFileNames(t *testing.T) {
	m := Host("", "", []string{"iris", "serve", "--db"}).(autostartManager)
	hub := m.process.(detachedHub)
	if hub.stem != "hub" || hub.addr != "127.0.0.1:7878" {
		t.Fatalf("%+v", hub)
	}
	if hubStem(filepath.Join("dir", "hub")) == "hub" {
		t.Fatal("a database named hub shares files with hub.db")
	}
}

func TestTwoHubsInOneDirectoryKeepSeparateIdentities(t *testing.T) {
	dir := t.TempDir()
	first := helperHub(t, dir, hubStem("first.db"), "127.0.0.1:1")
	second := helperHub(t, dir, hubStem("second.db"), "127.0.0.1:1")
	ctx := context.Background()
	for _, p := range []detachedHub{first, second} {
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Stop(ctx) })
	}
	h, err := second.openRecorded()
	if err != nil || h == 0 {
		t.Fatalf("second hub was not recorded: %v %v", h, err)
	}
	defer closeHandleForTest(t, h)
	if err := first.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(h, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("stopping one hub stopped the other: %v %v", state, err)
	}
}

func TestRealAutostartLifecycle(t *testing.T) {
	addr := freeAddress(t)
	t.Setenv("IRIS_SERVICE_TEST_ADDR", addr)
	dir := t.TempDir()
	hub := helperHub(t, dir, "hub", addr)
	task := &recordingRunner{}
	m := autostartManager{value: registryValue{testKey(t), "Iris"}, command: "iris service start", process: hub, legacy: scheduledTask{task}}
	ctx := context.Background()
	t.Cleanup(func() { _ = hub.Stop(ctx) })
	if err := m.Install(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(ctx)
	if err != nil || !st.Installed || !st.Active || st.Detail != registeredDetail {
		t.Fatalf("%+v %v", st, err)
	}
	raw, err := os.ReadFile(hub.path(".pid"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(hub.path(".pid")); string(again) != string(raw) {
		t.Fatal("start replaced a running hub")
	}
	if err := m.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status(ctx)
	if err != nil || st.Installed || st.Active {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := os.Stat(hub.path(".pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("identity survived: %v", err)
	}
}

func TestRealAutostartInstallReplacesRunningHubAndRefusesForeignHub(t *testing.T) {
	ctx := context.Background()
	addr := freeAddress(t)
	dir := t.TempDir()
	key := registryValue{testKey(t), "Iris"}

	readBody := func(target string) string {
		t.Helper()
		res, err := readinessClient().Get("http://" + target + "/v1/status")
		if err != nil {
			t.Fatal(err)
		}
		defer closeForTest(t, res.Body.Close)
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	t.Setenv("IRIS_SERVICE_TEST_ADDR", addr)
	t.Setenv("IRIS_SERVICE_TEST_TAG", "old")
	oldHub := helperHub(t, dir, "hub", addr)
	t.Cleanup(func() { _ = oldHub.Stop(ctx) })
	oldMgr := autostartManager{value: key, command: "iris service start --listen " + addr, process: oldHub, legacy: scheduledTask{&recordingRunner{}}}
	if err := oldMgr.Install(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readBody(addr); got != "old" {
		t.Fatalf("initial hub answered %q, want old", got)
	}
	oldPID, err := os.ReadFile(oldHub.path(".pid"))
	if err != nil {
		t.Fatal(err)
	}
	oldHandle, err := oldHub.openRecorded()
	if err != nil || oldHandle == 0 {
		t.Fatalf("openRecorded old hub: %v %v", oldHandle, err)
	}
	defer closeHandleForTest(t, oldHandle)

	t.Setenv("IRIS_SERVICE_TEST_TAG", "new")
	newHub := helperHub(t, dir, "hub", addr)
	newCmd := "iris service start --listen " + addr + " --require-host-tokens"
	newMgr := autostartManager{value: key, command: newCmd, process: newHub, legacy: scheduledTask{&recordingRunner{}}}
	if err := newMgr.Install(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(oldHandle, 0); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("old hub did not exit on reinstall: state=%v err=%v", state, err)
	}
	newPID, err := os.ReadFile(newHub.path(".pid"))
	if err != nil || string(newPID) == string(oldPID) {
		t.Fatalf("pid was not replaced: %q %v", newPID, err)
	}
	if got := readBody(addr); got != "new" {
		t.Fatalf("reinstalled hub answered %q, want new", got)
	}
	if saved, err := key.Read(); err != nil || saved != newCmd {
		t.Fatalf("saved command = %q (%v), want %q", saved, err, newCmd)
	}
	if err := newHub.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	// A foreign hub answering on the address without a recorded PID is refused and left running.
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "foreign")
	}))
	defer foreignSrv.Close()
	foreignDir := t.TempDir()
	foreignKey := registryValue{testKey(t), "Iris"}
	const prevCmd = "iris service start --listen 127.0.0.1:7878"
	if err := foreignKey.Write(prevCmd); err != nil {
		t.Fatal(err)
	}
	foreignHub := helperHub(t, foreignDir, "hub", foreignSrv.Listener.Addr().String())
	foreignMgr := autostartManager{value: foreignKey, command: "iris service start --require-host-tokens", process: foreignHub, legacy: scheduledTask{&recordingRunner{}}}
	if err := foreignMgr.Install(ctx); !errors.Is(err, errForeignHub) {
		t.Fatalf("expected foreign hub error, got %v", err)
	}
	if got := readBody(foreignSrv.Listener.Addr().String()); got != "foreign" {
		t.Fatalf("foreign hub stopped answering: %q", got)
	}
	if _, err := os.Stat(foreignHub.path(".pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("started a second hub beside a foreign one: %v", err)
	}
	if saved, err := foreignKey.Read(); err != nil || saved != prevCmd {
		t.Fatalf("registry value not restored: %q (%v), want %q", saved, err, prevCmd)
	}
}

func TestResponds(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
	defer srv.Close()
	ctx := context.Background()
	if !(detachedHub{addr: srv.Listener.Addr().String()}).Responds(ctx) {
		t.Fatal("healthy hub")
	}
	code = http.StatusInternalServerError
	if (detachedHub{addr: srv.Listener.Addr().String()}).Responds(ctx) {
		t.Fatal("a failing hub counted as up")
	}
	if (detachedHub{}).Responds(ctx) {
		t.Fatal("no address counted as up")
	}
	if (detachedHub{addr: "127.0.0.1:1"}).Responds(ctx) {
		t.Fatal("closed port")
	}
}

// countingTrip records every request. An invalid listen must leave calls at zero.
type countingTrip struct {
	calls int
	fn    func(*http.Request) (*http.Response, error)
}

func (c *countingTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	return c.fn(r)
}

func useProbeTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	prev := probeTransport
	probeTransport = rt
	t.Cleanup(func() { probeTransport = prev })
}

// The probe keeps no connection alive, so Go has no idle connection to read in
// the background and log from.
func TestTheProbeKeepsNoConnectionAlive(t *testing.T) {
	if tr, ok := readinessClient().Transport.(*http.Transport); !ok || !tr.DisableKeepAlives {
		t.Fatalf("%+v", readinessClient().Transport)
	}
}

func TestInvalidListenIsNotProbed(t *testing.T) {
	trip := &countingTrip{fn: func(r *http.Request) (*http.Response, error) {
		t.Errorf("probed %s", r.URL.Redacted())
		return nil, errors.New("probed")
	}}
	useProbeTransport(t, trip)
	db := filepath.Join(t.TempDir(), "hub.db")
	// Probing requires a valid listen address with a host. Invalid saved values
	// are neither sent nor included in the status.
	for _, listen := range []string{
		"user:s3cret@127.0.0.1:7878",
		"https://user:s3cret@hub.example/",
		"127.0.0.1:7878/s3cret",
		"127.0.0.1:7878?s3cret",
		"127.0.0.1:7878#s3cret",
		"127.0.0.1",
		":7878",
		// An empty or zero port asks for a free one. The transport would send a
		// request for an empty port to port 80, where any server could answer.
		"127.0.0.1:",
		"127.0.0.1:0",
		"127.0.0.1:000",
		"[::1]:",
		"[127.0.0.1]:0",
		// A service name binds, but the probe only asks a decimal port.
		"127.0.0.1:http-alt",
		"127.0.0.1:HTTP",
		// A service name that starts with an out-of-range number.
		"127.0.0.1:65536http",
		"127.0.0.1:65536",
		"127.0.0.1:7878%40user:s3cret",
		"[s3cret]:7878",
	} {
		m := Host("", "", []string{`C:\iris.exe`, "serve", "--listen", listen, "--db", db}).(autostartManager)
		hub := m.process.(detachedHub)
		if hub.Responds(context.Background()) {
			t.Fatal("invalid listen counted as up")
		}
		note := hub.ReadinessNote()
		if note != readinessNotProbed || strings.Contains(note, "s3cret") || strings.Contains(note, "user:") {
			t.Fatalf("note %q", note)
		}
		saved := &memoryValue{text: "iris service start"}
		task := &memoryTask{}
		managed := autostartManager{value: saved, command: saved.text, process: hub, legacy: task}
		st, err := managed.Status(context.Background())
		want := registeredDetail + "\n" + readinessNotProbed
		if err != nil || st.Active || st.Detail != want || strings.Contains(st.Detail, "s3cret") {
			t.Fatalf("%+v %v", st, err)
		}
		if err := managed.Stop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := managed.Uninstall(context.Background()); err != nil || saved.text != "" || task.removed != 1 {
			t.Fatalf("uninstall %v value %q removed %d", err, saved.text, task.removed)
		}
	}
	if trip.calls != 0 {
		t.Fatalf("requests %d", trip.calls)
	}
}

// A valid listen is probed at its host and port, at the status path and nothing
// else. A bracketed IPv4 literal, which net.Listen accepts, loses its brackets,
// and a port loses its leading zeros.
func TestValidListenIsProbedAsSaved(t *testing.T) {
	var got []string
	trip := &countingTrip{fn: func(r *http.Request) (*http.Response, error) {
		got = append(got, r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}}
	useProbeTransport(t, trip)
	for _, tc := range []struct{ listen, addr string }{
		{"127.0.0.1:7878", "127.0.0.1:7878"},
		{"[::1]:7879", "[::1]:7879"},
		{"[fe80::1%12]:7880", "[fe80::1%12]:7880"},
		{"[127.0.0.1]:7881", "127.0.0.1:7881"},
		{"127.0.0.1:07882", "127.0.0.1:7882"},
	} {
		hub := Host("", "", []string{`C:\iris.exe`, "serve", "--listen", tc.listen}).(autostartManager).process.(detachedHub)
		if hub.addr != tc.addr || hub.ReadinessNote() != "" || !hub.Responds(context.Background()) {
			t.Fatalf("%q: %+v", tc.listen, hub)
		}
	}
	want := []string{"http://127.0.0.1:7878/v1/status", "http://[::1]:7879/v1/status", "http://[fe80::1%2512]:7880/v1/status", "http://127.0.0.1:7881/v1/status", "http://127.0.0.1:7882/v1/status"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestProbeDoesNotFollowARedirect(t *testing.T) {
	trip := &countingTrip{fn: func(r *http.Request) (*http.Response, error) {
		if r.URL.User != nil {
			t.Error("request carried userinfo")
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"http://user:s3cret@127.0.0.1:9/stolen"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    r,
		}, nil
	}}
	useProbeTransport(t, trip)
	hub := detachedHub{addr: "127.0.0.1:7878"}
	if hub.ReadinessNote() != "" {
		t.Fatal("valid listen was refused")
	}
	if hub.Responds(context.Background()) || trip.calls != 1 {
		t.Fatalf("redirect followed or counted as ready, calls %d", trip.calls)
	}
}

func TestStartLeavesARespondingHubAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	p := detachedHub{argv: []string{"does-not-exist"}, dir: t.TempDir(), stem: "hub", addr: srv.Listener.Addr().String()}
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.path(".pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("started a second hub: %v", err)
	}
}

func TestLockedRefusesConcurrentAndBrokenState(t *testing.T) {
	dir := t.TempDir()
	p := detachedHub{dir: dir, stem: "hub"}
	ran := false
	err := p.locked(func() error {
		return p.locked(func() error { ran = true; return nil })
	})
	if err == nil || ran || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("%v ran=%v", err, ran)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	blocked := detachedHub{dir: filepath.Join(file, "below"), stem: "hub"}
	if err := blocked.locked(func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("directory below a file: %v", err)
	}
	directory := detachedHub{dir: t.TempDir(), stem: "hub"}
	if err := os.Mkdir(directory.path("-process.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := directory.locked(func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("lock path is a directory: %v", err)
	}
}

func TestLockedReleasesTheFileAfterAnOperationFails(t *testing.T) {
	p := detachedHub{dir: t.TempDir(), stem: "hub"}
	broken := errors.New("operation failed")
	if err := p.locked(func() error { return broken }); !errors.Is(err, broken) {
		t.Fatalf("operation error was lost: %v", err)
	}
	ran := false
	if err := p.locked(func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("failed operation retained its lock: ran=%v %v", ran, err)
	}
}

func TestStartReportsWhatStopsIt(t *testing.T) {
	ctx := context.Background()
	closed := "127.0.0.1:1"
	p := detachedHub{argv: []string{"does-not-exist"}, dir: t.TempDir(), stem: "hub", addr: closed}
	if err := p.Start(ctx); err == nil {
		t.Fatal("started a missing binary")
	}
	if _, err := os.Stat(p.path(".pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recorded a process that never ran: %v", err)
	}
	unlogged := detachedHub{argv: []string{"does-not-exist"}, dir: t.TempDir(), stem: "hub", addr: closed}
	if err := os.Mkdir(unlogged.path(".log"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := unlogged.Start(ctx); err == nil || !strings.Contains(err.Error(), "hub.log") {
		t.Fatalf("started without a log: %v", err)
	}
	corrupt := detachedHub{dir: t.TempDir(), stem: "hub", addr: closed}
	if err := os.WriteFile(corrupt.path(".pid"), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := corrupt.Start(ctx); err == nil {
		t.Fatal("ignored a corrupt identity")
	}
	if err := corrupt.Stop(ctx); err == nil {
		t.Fatal("removed a corrupt identity without reporting it")
	}
}

func TestOpenRecordedRejectsWhatIsNotTheHub(t *testing.T) {
	p := detachedHub{dir: t.TempDir(), stem: "hub"}
	if h, err := p.openRecorded(); h != 0 || err != nil {
		t.Fatalf("no file: %v %v", h, err)
	}
	unreadable := detachedHub{dir: t.TempDir(), stem: "hub"}
	if err := os.Mkdir(unreadable.path(".pid"), 0700); err != nil {
		t.Fatal(err)
	}
	if h, err := unreadable.openRecorded(); h != 0 || err == nil {
		t.Fatalf("unreadable identity: %v %v", h, err)
	}
	writePID(t, p, processIdentity{})
	if h, err := p.openRecorded(); h != 0 || err == nil {
		t.Fatalf("empty identity: %v %v", h, err)
	}
	writePID(t, p, processIdentity{PID: 0xFFFFFFF0, Created: 1})
	if h, err := p.openRecorded(); h != 0 || err != nil {
		t.Fatalf("no such process: %v %v", h, err)
	}
	// The System process refuses this access. An elevated runner may open it instead,
	// and then the creation time still rejects it.
	writePID(t, p, processIdentity{PID: 4, Created: 1})
	if h, err := p.openRecorded(); h != 0 || (err != nil && !errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
		t.Fatalf("protected process: %v %v", h, err)
	}
	cmd := helperProcess(t)
	created, err := processCreated(cmd.Process)
	if err != nil {
		t.Fatal(err)
	}
	writePID(t, p, processIdentity{uint32(cmd.Process.Pid), created})
	h, err := p.openRecorded()
	if h == 0 || err != nil {
		t.Fatalf("running hub: %v %v", h, err)
	}
	closeHandleForTest(t, h)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if h, err := p.openRecorded(); h != 0 || err != nil {
		t.Fatalf("exited hub: %v %v", h, err)
	}
}

func TestStaleIdentityIsReplacedByANewHub(t *testing.T) {
	p := helperHub(t, t.TempDir(), "hub", "127.0.0.1:1")
	writePID(t, p, processIdentity{PID: 0xFFFFFFF0, Created: 1})
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := p.openRecorded()
	if err != nil || h == 0 {
		t.Fatalf("%v %v", h, err)
	}
	closeHandleForTest(t, h)
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnrecordedHubDoesNotKeepRunning(t *testing.T) {
	wait := func(cmd *exec.Cmd) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("unrecorded hub did not report termination: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("hub kept running without an identity")
		}
	}
	broken := errors.New("no identity")
	p := detachedHub{dir: t.TempDir(), stem: "hub"}
	cmd := helperProcess(t)
	if err := p.record(cmd.Process, func(*os.Process) (uint64, error) { return 0, broken }); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	wait(cmd)
	if err := os.Mkdir(p.path(".pid"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd = helperProcess(t)
	if err := p.record(cmd.Process, processCreated); err == nil {
		t.Fatal("wrote an identity into a directory")
	}
	wait(cmd)
}

func TestProcessCreatedNeedsALiveHandle(t *testing.T) {
	cmd := helperProcess(t)
	created, err := processCreated(cmd.Process)
	if err != nil || created == 0 {
		t.Fatalf("%d %v", created, err)
	}
	released, err := os.FindProcess(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := released.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := processCreated(released); err == nil {
		t.Fatal("read a released process")
	}
}

func TestTerminateJudgesByTheWait(t *testing.T) {
	cmd := helperProcess(t)
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer closeHandleForTest(t, h)
	if err := terminate(h, 1); err == nil || !strings.Contains(err.Error(), "did not stop") {
		t.Fatalf("a refused termination counted as stopped: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := terminate(h, 5000); err != nil {
		t.Fatalf("an exited process is stopped: %v", err)
	}
}

func TestForgetKeepsTheIdentityOfARunningHub(t *testing.T) {
	p := detachedHub{dir: t.TempDir(), stem: "hub"}
	writePID(t, p, processIdentity{PID: 7, Created: 7})
	stuck := errors.New("hub did not stop")
	if err := p.forget(stuck); !errors.Is(err, stuck) {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.path(".pid")); err != nil {
		t.Fatalf("identity lost: %v", err)
	}
	path, err := windows.UTF16PtrFromString(p.path(".pid"))
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.forget(nil); err == nil {
		t.Fatal("removed a file that another process holds")
	}
	closeHandleForTest(t, held)
	if err := p.forget(nil); err != nil {
		t.Fatal(err)
	}
	if err := p.forget(nil); err != nil {
		t.Fatalf("second stop: %v", err)
	}
}
func TestDetachedHubIdentity(t *testing.T) {
	t.Setenv("IRIS_SERVICE_TEST_CHILD", "1")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := detachedHub{argv: []string{bin, "-test.run=^TestDetachedHubHelper$"}, dir: t.TempDir(), stem: "hub", addr: "127.0.0.1:1"}
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.dir, "hub.pid")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var id processIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		t.Fatal(err)
	}
	// Keep the original identity available even if a later assertion fails.
	t.Cleanup(func() {
		_ = os.WriteFile(path, raw, 0600)
		if err := p.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	h, err := p.openRecorded()
	if err != nil || h == 0 {
		t.Fatalf("identity: %v %v", h, err)
	}
	defer closeHandleForTest(t, h)
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(path)
	if string(again) != string(raw) {
		t.Fatal("duplicate start replaced identity")
	}
	id.Created++
	wrong, _ := json.Marshal(id)
	if err := os.WriteFile(path, wrong, 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(h, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("stopped mismatched process: %v %v", state, err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := windows.WaitForSingleObject(h, 0); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("did not stop: %v %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(p.dir, "hub.log")); err != nil {
		t.Fatal(err)
	}
}

func TestHostRunValueQuotingTable(t *testing.T) {
	folders := []string{
		"R&D",
		"a(b)",
		"a;b",
		"a,b",
		"a^b",
		"100%",
		"$HOME",
		"O'Brien",
		"O\u2019Brien",
		"plain",
		"my dir",
	}
	for _, folder := range folders {
		t.Run(folder, func(t *testing.T) {
			bin := `C:\Users\` + folder + `\iris.exe`
			db := `C:\Users\` + folder + `\hub.db`
			m := Host("", "", []string{bin, "serve", "--listen", "127.0.0.1:7878", "--db", db}).(autostartManager)
			got, err := windows.DecomposeCommandLine(m.command)
			if err != nil {
				t.Fatalf("DecomposeCommandLine(%q): %v", m.command, err)
			}
			want := []string{bin, "service", "start", "--listen", "127.0.0.1:7878", "--db", db}
			if !slices.Equal(got, want) {
				t.Fatalf("parsed %q = %q, want %q", m.command, got, want)
			}
		})
	}
}
