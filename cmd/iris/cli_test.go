package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/buildinfo"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/service"
)

func capture(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	fn()
	_ = outW.Close()
	_ = errW.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, outR)
	_, _ = io.Copy(&errBuf, errR)
	return outBuf.String(), errBuf.String()
}

func TestMainReportsTheVersionAndRejectsAnUnknownCommand(t *testing.T) {
	origExit, origArgs, origLog := exitProcess, os.Args, log.Writer()
	t.Cleanup(func() { exitProcess = origExit; os.Args = origArgs; log.SetOutput(origLog) })
	exitProcess = func(code int) {
		if code != 0 {
			t.Errorf("exit %d", code)
		}
		panic("exit")
	}
	os.Args = []string{"iris", "version"}
	out, _ := capture(t, func() {
		defer func() {
			if recover() == nil {
				t.Error("main returned")
			}
		}()
		main()
	})
	if strings.TrimSpace(out) != buildinfo.String() {
		t.Fatal(out)
	}
	// main filters what net/http logs about unsolicited bytes before any command runs.
	if filter, ok := log.Writer().(hubclient.IdleLogFilter); !ok || filter.W != origLog {
		t.Fatalf("log output %T", log.Writer())
	}

	_, errText := capture(t, func() {
		if code := dispatch(nil); code != 1 {
			t.Fatalf("code %d", code)
		}
	})
	if !strings.Contains(errText, "usage: iris serve") {
		t.Fatal(errText)
	}
	for _, command := range []string{"setup", "doctor", "status", "healthcheck", "service", "token", "admin", "guard", "hook", "mcp", "watch", "integrate", "version"} {
		if !strings.Contains(errText, "| "+command) {
			t.Fatalf("usage does not name %s: %s", command, errText)
		}
	}
	out, _ = capture(t, func() {
		if code := dispatch([]string{"--version"}); code != 0 {
			t.Fatalf("code %d", code)
		}
	})
	if strings.TrimSpace(out) != buildinfo.String() {
		t.Fatalf("--version printed %q", out)
	}
	if code := dispatch([]string{"nope"}); code != 1 {
		t.Fatal(code)
	}
}

func TestDispatchHookIntegrateDoctorAndServiceUsage(t *testing.T) {
	oldIn := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("{"))
	_ = w.Close()
	os.Stdin = r
	ties, oldTie := 0, tieGits
	tieGits = func() { ties++ }
	t.Cleanup(func() { os.Stdin = oldIn; tieGits = oldTie })
	if code := dispatch([]string{"hook", "--client", "kimi", "--event", "PreToolUse"}); code != 0 || ties != 1 {
		t.Fatalf("hook %d, and it tied its gits to itself %d times", code, ties)
	}

	_, errText := capture(t, func() {
		if code := dispatch([]string{"integrate"}); code != 2 {
			t.Fatalf("integrate %d", code)
		}
		if code := dispatch([]string{"integrate", "--all", "extra"}); code != 2 {
			t.Fatalf("integrate all %d", code)
		}
		if code := dispatch([]string{"integrate", "not-a-client"}); code != 2 {
			t.Fatalf("integrate name %d", code)
		}
		if code := dispatch([]string{"doctor", "extra"}); code != 2 {
			t.Fatalf("doctor %d", code)
		}
		if code := dispatch([]string{"doctor", "--bogus"}); code != 2 {
			t.Fatalf("doctor flag %d", code)
		}
		if code := dispatch([]string{"status", "extra"}); code != 2 {
			t.Fatalf("status %d", code)
		}
		if code := dispatch([]string{"healthcheck", "extra"}); code != 2 {
			t.Fatalf("healthcheck %d", code)
		}
		if code := dispatch([]string{"service"}); code != 2 {
			t.Fatalf("service %d", code)
		}
		if code := dispatch([]string{"service", "install", "--bogus"}); code != 2 {
			t.Fatalf("service flag %d", code)
		}
		if code := dispatch([]string{"setup", "--bogus"}); code != 2 {
			t.Fatalf("setup %d", code)
		}
	})
	if !strings.Contains(errText, "usage: iris integrate") || !strings.Contains(errText, "unknown client") || !strings.Contains(errText, "usage: iris doctor") || !strings.Contains(errText, "usage: iris healthcheck") || !strings.Contains(errText, "usage: iris service") {
		t.Fatal(errText)
	}
	if ties != 1 {
		t.Fatalf("another command than hook tied its gits to itself: %d times in all", ties)
	}
}

// fakeClaude stands in for the Claude CLI, which integrate runs for its plugin.
func fakeClaude(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if _, err := integrate.PlaceFake(dir, "claude"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestIntegrateOneClientThenRemoveIt(t *testing.T) {
	fakeClaude(t)
	out, errText := capture(t, func() {
		if code := dispatch([]string{"integrate", "claude"}); code != 0 {
			t.Fatalf("install %d", code)
		}
		if code := dispatch([]string{"integrate", "--remove", "claude"}); code != 0 {
			t.Fatalf("remove %d", code)
		}
	})
	if !strings.Contains(out, "integrated claude") || !strings.Contains(out, "removed claude") {
		t.Fatalf("out %q err %q", out, errText)
	}
}

// Copilot loads the extension only with its experimental features on, which Iris leaves to the
// person, so integrate says what is left to do. A removal that has to keep an extension file
// somebody changed exits 1, names the file and does not claim it removed Copilot.
func TestIntegrateCopilotReportsItsStepAndAnExtensionItKept(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "copilot")
	t.Setenv("COPILOT_HOME", home)
	t.Setenv("IRIS_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("PATH", t.TempDir())
	client, _ := integrate.ByName(integrate.Copilot)
	out, errText := capture(t, func() {
		if code := dispatch([]string{"integrate", "copilot"}); code != 0 {
			t.Fatalf("install %d", code)
		}
	})
	if want := "integrated copilot\ncopilot: " + client.Human() + "\n"; out != want || errText != "" {
		t.Fatalf("out %q err %q", out, errText)
	}
	extension := filepath.Join(home, "extensions", "iris", "extension.mjs")
	if err := os.WriteFile(extension, []byte("export {};\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errText = capture(t, func() {
		if code := dispatch([]string{"integrate", "--remove", "copilot"}); code != 1 {
			t.Fatalf("remove %d", code)
		}
	})
	if out != "" || !strings.Contains(errText, extension) || !strings.Contains(errText, "move it aside") {
		t.Fatalf("out %q err %q", out, errText)
	}
	if got, err := os.ReadFile(extension); err != nil || string(got) != "export {};\n" {
		t.Fatalf("changed extension = %q, %v", got, err)
	}
}

// Codex records when a person reviewed its hooks, so integrate prints that step only while it is
// still needed.
func TestIntegrateCodexPrintsTheHooksReviewOnlyWhileItIsNeeded(t *testing.T) {
	codexWakeIntegrationHome(t)
	integrateCodex := func() string {
		out, errText := capture(t, func() {
			if code := dispatch([]string{"integrate", "codex"}); code != 0 {
				t.Fatalf("integrate codex %d", code)
			}
		})
		if errText != "" {
			t.Fatalf("stderr %q", errText)
		}
		return out
	}
	if out := integrateCodex(); out != "integrated codex\ncodex: Review hooks once in /hooks\n" {
		t.Fatalf("before the review: %q", out)
	}
	codex, _ := integrate.ByName(integrate.Codex)
	files, err := codex.Files(integrate.Layout{})
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(files[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"session_start", "user_prompt_submit", "pre_tool_use", "post_tool_use", "stop", "session_end"} {
		// %q escapes a path's backslashes and quotes as a TOML basic string does.
		config = fmt.Appendf(config, "\n[hooks.state.%q]\ntrusted_hash = \"sha256:x\"\n", files[0]+":"+event+":0:0")
	}
	if err := os.WriteFile(files[1], config, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := integrateCodex(); out != "integrated codex\n" {
		t.Fatalf("after the review: %q", out)
	}
}

func TestDoctorLiveWithNoClientSpendsNothing(t *testing.T) {
	// No client binary can be found, so nothing billable can start even with --yes.
	// A client on the developer's PATH would otherwise run for real.
	t.Setenv("PATH", t.TempDir())
	out, errText := capture(t, func() {
		if code := dispatch([]string{"doctor", "--live", "--yes", "--hub-url", "http://127.0.0.1:1"}); code != 1 {
			t.Fatalf("code %d", code)
		}
	})
	if !strings.Contains(out, "hub: unreachable") || !strings.Contains(errText, "no client is ready for a live run") {
		t.Fatalf("out %q err %q", out, errText)
	}
}

type scriptedService struct {
	err    error
	status service.Status
}

func (s scriptedService) Install(context.Context) error   { return s.err }
func (s scriptedService) Uninstall(context.Context) error { return s.err }
func (s scriptedService) Start(context.Context) error     { return s.err }
func (s scriptedService) Stop(context.Context) error      { return s.err }
func (s scriptedService) Status(context.Context) (service.Status, error) {
	return s.status, s.err
}

func TestServiceReportsEachLifecycleOutcome(t *testing.T) {
	orig := hostService
	t.Cleanup(func() { hostService = orig })
	binDir := t.TempDir()
	if _, err := integrate.PlaceFake(binDir, "iris"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	hostService = func(string, string, []string) service.Manager {
		return scriptedService{}
	}
	out, _ := capture(t, func() {
		for _, verb := range []string{"install", "uninstall", "start", "stop"} {
			if code := runService([]string{verb}); code != 0 {
				t.Fatalf("%s %d", verb, code)
			}
		}
		if code := runService([]string{"status"}); code != 4 {
			t.Fatalf("not installed: %d", code)
		}
	})
	if !strings.Contains(out, "installed") || !strings.Contains(out, "uninstalled") || !strings.Contains(out, "installed: false") {
		t.Fatal(out)
	}

	hostService = func(string, string, []string) service.Manager {
		return scriptedService{err: errors.New("refused"), status: service.Status{Detail: "down"}}
	}
	_, errText := capture(t, func() {
		for _, verb := range []string{"install", "uninstall", "start", "stop", "status"} {
			if code := runService([]string{verb}); code != 1 {
				t.Fatalf("%s %d", verb, code)
			}
		}
	})
	if !strings.Contains(errText, "refused") {
		t.Fatal(errText)
	}

	mgr, err := userService("127.0.0.1:9", filepath.Join(t.TempDir(), "token"))
	if err != nil || mgr == nil {
		t.Fatal(err)
	}
}

func TestServiceStatusExitCodesFollowSystemctl(t *testing.T) {
	for _, tc := range []struct {
		st   service.Status
		code int
	}{
		{service.Status{Installed: true, Active: true}, 0},
		{service.Status{Installed: true}, 3},
		{service.Status{}, 4},
		// A hub nobody installed may answer, but the service is still absent.
		{service.Status{Active: true}, 4},
	} {
		if got := statusExit(tc.st); got != tc.code {
			t.Fatalf("%+v: %d, want %d", tc.st, got, tc.code)
		}
	}
}

func TestServiceRejectsAMissingHome(t *testing.T) {
	binDir := t.TempDir()
	if _, err := integrate.PlaceFake(binDir, "iris"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("AppData", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, err := userServiceDB("", "", ""); err == nil {
		t.Fatal("missing config dir")
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if _, err := userServiceDB("127.0.0.1:9", filepath.Join(t.TempDir(), "token"), ""); err == nil {
		t.Fatal("missing home")
	}
}

func TestServeRejectsBadFlagsAndStopsWhenSignalled(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "hub.db")
	token := filepath.Join(dir, "hub.token")
	if err := run([]string{"serve", "--listen", "0.0.0.0:9"}); err == nil {
		t.Fatal("cleartext non-loopback")
	}
	if err := run([]string{"serve", "extra"}); err == nil {
		t.Fatal("extra")
	}
	if err := run([]string{"serve", "--nope"}); err == nil {
		t.Fatal("flag")
	}
	if err := run([]string{"serve", "--public-url", "http://iris.example"}); err == nil {
		t.Fatal("public url")
	}
	if err := run([]string{"serve", "--connectors"}); err == nil || !strings.Contains(err.Error(), "--public-url") {
		t.Fatal("connectors without a public URL", err)
	}
	if err := run([]string{"serve", "--connector-send"}); err == nil || !strings.Contains(err.Error(), "--connectors") {
		t.Fatal("connector send without connectors", err)
	}
	if err := run([]string{"serve", "--connectors", "--public-url", "https://iris.example", "--connector-people"}); err == nil || !strings.Contains(err.Error(), "--connector-send") {
		t.Fatal("connector people without connector send", err)
	}
	for _, flagName := range []string{"--connector-mark-read", "--connector-operate", "--connector-access", "--connector-handoffs"} {
		if err := run([]string{"serve", "--public-url", "https://iris.example", flagName}); err == nil || !strings.Contains(err.Error(), flagName+" needs --connectors") {
			t.Fatalf("%s without connectors: %v", flagName, err)
		}
	}
	if err := run([]string{"serve", "--db", db, "--token-file", token, "--connectors", "--public-url", "https://iris.example", "--connector-handoffs"}); err == nil || !strings.Contains(err.Error(), "--connector-handoffs needs --notes") {
		t.Fatal("handoff reads without notes", err)
	}
	for _, path := range []string{db, token} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("invalid handoff configuration accessed %q: %v", path, err)
		}
	}
	if err := run([]string{"serve", "--connectors", "--public-url", "https://iris.example", "--connector-handoff-updates"}); err == nil || !strings.Contains(err.Error(), "--connector-handoff-updates needs --connector-handoffs") {
		t.Fatal("handoff updates without handoff reads", err)
	}
	if err := run([]string{"serve", "--public-url", "https://iris.example", "--connector-self-register"}); err == nil || !strings.Contains(err.Error(), "--connector-self-register needs --connectors") {
		t.Fatal("self-registration without connectors", err)
	}
	if err := os.Mkdir(db, 0700); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"serve", "--db", db, "--token-file", token}); err == nil {
		t.Fatal("directory database")
	}
	_ = os.RemoveAll(db)

	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("AppData", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if err := run([]string{"serve"}); err == nil {
		t.Fatal("missing config")
	}
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))

	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "tls.db"), "--token-file", filepath.Join(dir, "tls.token"), "--tls-cert", cert, "--tls-key", key, "--allowed-hosts", " iris.example:443, ,other.example:443", "--public-url", "https://iris.example"}); err == nil || !strings.Contains(err.Error(), "failed to find any PEM data in certificate input") {
		t.Fatalf("invalid certificate was not rejected by TLS: %v", err)
	}
}

func TestServeRejectsOversizedPublicURLBeforeCreatingState(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "hub.db")
	token := filepath.Join(dir, "hub.token")
	// A regression that starts the hub must still let this test exit.
	original := serveContext
	t.Cleanup(func() { serveContext = original })
	serveContext = func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	err := run([]string{"serve", "--listen", "127.0.0.1:0", "--db", db, "--token-file", token,
		"--connectors", "--public-url", "https://" + strings.Repeat("x", 1024)})
	if err == nil || !strings.Contains(err.Error(), "1024 bytes") {
		t.Error("serve did not reject the oversized public URL")
	}
	for _, path := range []string{db, token} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("serve created %s before rejecting the URL", filepath.Base(path))
		}
	}
}

// On Unix TestServeStopsOnSIGTERM proves a signal ends this context. Windows cannot signal
// itself, so here the test ends the context directly and asserts what follows: a clean exit.
func TestServeExitsCleanlyWhenItsContextEnds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	original := serveContext
	t.Cleanup(func() { serveContext = original })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, stop }

	errCh := make(chan error, 1)
	_, stderr := capture(t, func() {
		go func() {
			errCh <- run([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "hub.token")})
		}()
		stop()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("a hub told to stop did not exit cleanly: %v", err)
			}
		case <-time.After(hangLimit):
			t.Error("the hub did not stop")
		}
	})
	if !strings.Contains(stderr, "Iris listening on 127.0.0.1:") {
		t.Fatalf("%q", stderr)
	}
}

func TestWatchStopsWhenItCannotReportTheRejectedToken(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/bind" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("unexpected binding request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		if _, err := io.WriteString(w, `{"error":{"code":"unauthorized","message":"rejected"}}`); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	t.Setenv("IRIS_HUB_URL", srv.URL)
	t.Setenv("IRIS_TOKEN_FILE", token)
	t.Setenv("IRIS_EXECUTION", "ex_test")
	closed, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = closed
	t.Cleanup(func() { os.Stdout = original })
	if err := runWatch([]string{"--client", "claude"}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("a monitor unable to print kept running or hid the output error: %v", err)
	}
}

func TestGuardHelpCheckAndInstall(t *testing.T) {
	if err := runGuard(nil); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"--help"}); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"-h"}); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"install", "extra"}); err == nil {
		t.Fatal("extra")
	}
	if err := runGuard([]string{"frobnicate"}); err == nil {
		t.Fatal("unknown")
	}

	repo := t.TempDir()
	init := exec.Command("git", "init")
	init.Dir = repo
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	t.Chdir(repo)
	if err := runGuard([]string{"install"}); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"check"}); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"remove"}); err != nil {
		t.Fatal(err)
	}
}

func TestGuardTreatsADeletedWorkingDirectoryAsNoRepository(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux reports a deleted working directory: Windows refuses to delete it and macOS still names it")
	}
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if err := runGuard([]string{"install"}); err == nil || !strings.Contains(err.Error(), "not a git worktree") {
		t.Fatalf("install: %v", err)
	}
	// A check that cannot look warns and allows, the same as outside a repository.
	_, stderr := capture(t, func() {
		if err := runGuard([]string{"check"}); err != nil {
			t.Fatalf("check: %v", err)
		}
	})
	if !strings.Contains(stderr, "not a git worktree") {
		t.Fatalf("%q", stderr)
	}
}

func TestRemovedUIIsAnUnknownCommandWithoutSideEffects(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	configPath := filepath.Join(dir, "client.json")
	const originalConfig = "invalid configuration\n"
	if err := os.WriteFile(configPath, []byte(originalConfig), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("IRIS_HUB_URL", srv.URL)
	t.Setenv("IRIS_TOKEN_FILE", filepath.Join(dir, "missing.token"))
	t.Setenv("PATH", dir)
	_, unknown := capture(t, func() {
		if code := dispatch([]string{"nope"}); code != 1 {
			t.Fatalf("unknown command exit = %d", code)
		}
	})
	for _, args := range [][]string{{"ui"}, {"ui", "extra"}} {
		out, errText := capture(t, func() {
			if code := dispatch(args); code != 1 {
				t.Fatalf("removed command exit = %d", code)
			}
		})
		if out != "" || errText != unknown || strings.Contains(errText, "| ui") {
			t.Fatalf("removed command output = %q, %q; want only unknown-command usage %q", out, errText, unknown)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "client.json" {
		t.Fatalf("removed command changed local files: %v, %v", entries, err)
	}
	got, err := os.ReadFile(configPath)
	if err != nil || string(got) != originalConfig {
		t.Fatalf("removed command changed configuration: %q, %v", got, err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("removed command contacted the hub %d times", got)
	}
}

func TestWatchAndMCPRejectBadArgumentsAndAMissingParent(t *testing.T) {
	if err := runWatch(nil); err == nil {
		t.Fatal("watch usage")
	}
	if err := runWatch([]string{"--client", "claude", "extra"}); err == nil {
		t.Fatal("watch extra")
	}
	if err := runMCP([]string{"--bogus"}); err == nil {
		t.Fatal("mcp flag")
	}
	if err := runMCP(nil); err == nil {
		t.Fatal("mcp usage")
	}
	orig := watchParent
	t.Cleanup(func() { watchParent = orig })
	watchParent = func() (*proc.ParentWatch, error) { return nil, errors.New("no parent") }
	for _, client := range []string{"claude", "grok"} {
		if err := runWatch([]string{"--client", client}); err == nil || !strings.Contains(err.Error(), "no parent") {
			t.Fatalf("%s: %v", client, err)
		}
	}
	if err := runMCP([]string{"--client", "claude"}); err == nil || !strings.Contains(err.Error(), "no parent") {
		t.Fatal(err)
	}
}

func TestServeAnnouncesNothingWhenThePortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	dir := t.TempDir()
	var serveErr error
	_, stderr := capture(t, func() {
		serveErr = run([]string{"serve", "--listen", taken.Addr().String(), "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "hub.token")})
	})
	if serveErr == nil {
		t.Fatal("serve bound a port in use")
	}
	if strings.Contains(stderr, "listening") {
		t.Fatalf("a hub that never bound said %q", stderr)
	}
}

func TestGuardRecordsTheStableIris(t *testing.T) {
	self := func() (string, error) { return "/opt/iris/libexec/iris", nil }
	broken := func() (string, error) { return "", errors.New("no executable") }
	abs, _ := filepath.Abs(filepath.Join("bin", "iris"))
	cases := []struct {
		onPath string
		self   func() (string, error)
		goos   string
		want   string
	}{
		{abs, self, "linux", abs},
		{"iris", self, "darwin", "/opt/iris/libexec/iris"},
		{"iris", broken, "linux", "iris"},
		{"iris.exe", func() (string, error) { return `C:\Program Files\iris\iris.exe`, nil }, "windows", "C:/Program Files/iris/iris.exe"},
	}
	for _, tc := range cases {
		if got := guardIris(tc.onPath, tc.self, tc.goos); got != tc.want {
			t.Errorf("guardIris(%q, %s) = %q, want %q", tc.onPath, tc.goos, got, tc.want)
		}
	}
}

func TestIntegrateCreatesResolvedTokenDirectoryWith0700(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData", "APPDATA"} {
		t.Setenv(key, home)
	}
	t.Setenv("IRIS_TOKEN_FILE", "")
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("IRIS_STATE_DIR", filepath.Join(home, "state"))
	t.Setenv("PATH", t.TempDir())

	cfgDir, err := (integrate.Layout{}).IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}

	// Removing an integration must not create the Iris configuration directory.
	capture(t, func() {
		if code := runIntegrate([]string{"codex", "--remove"}); code != 0 {
			t.Fatalf("remove on fresh home = %d", code)
		}
	})
	if _, err := os.Stat(cfgDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--remove created config dir: %v", err)
	}

	// Plain `iris integrate codex` creates the configuration directory with 0700 so early
	// hook failures are logged even before `iris setup` or `iris serve` runs.
	capture(t, func() {
		if code := runIntegrate([]string{"codex"}); code != 0 {
			t.Fatalf("integrate codex = %d", code)
		}
	})
	info, err := os.Stat(cfgDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("config dir missing after integrate: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("config dir mode = %o, want 700", info.Mode().Perm())
	}
	synctest.Test(t, func(t *testing.T) {
		out := (hook.Runner{
			ClientName: "codex",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader("{"),
			Getenv:     os.Getenv,
		}).Run()
		if out.Exit != 0 {
			t.Fatalf("failing hook exit = %d", out.Exit)
		}
	})
	tokenFile := filepath.Join(cfgDir, "hub.token")
	if entries, err := hook.ReadRecentFailures(tokenFile, 5); err != nil || len(entries) != 1 {
		t.Fatalf("early hook failure was not recorded after integrate: %+v, err=%v", entries, err)
	}

	// When client.json relocates token_file into another directory, `iris integrate` creates
	// that relocated directory too.
	relocatedDir := filepath.Join(home, "relocated-cfg")
	relocatedToken := filepath.Join(relocatedDir, "hub.token")
	if err := hubclient.UpdateConfig(filepath.Join(cfgDir, "client.json"), hubclient.FileConfig{
		Hub:       "http://127.0.0.1:7878",
		TokenFile: relocatedToken,
	}); err != nil {
		t.Fatal(err)
	}
	capture(t, func() {
		if code := runIntegrate([]string{"codex"}); code != 0 {
			t.Fatalf("integrate with relocated token_file = %d", code)
		}
	})
	info, err = os.Stat(relocatedDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("relocated token dir missing after integrate: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("relocated token dir mode = %o, want 700", info.Mode().Perm())
	}

	// A blocked token directory fails integrate with exit 1 and reports the error.
	blocker := filepath.Join(home, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_TOKEN_FILE", filepath.Join(blocker, "hub.token"))
	_, errText := capture(t, func() {
		if code := runIntegrate([]string{"codex"}); code != 1 {
			t.Fatalf("blocked config dir exit = %d, want 1", code)
		}
	})
	if !strings.Contains(errText, "config dir:") {
		t.Fatalf("blocked config dir stderr = %q", errText)
	}

	// Unresolvable configuration directory returns an error.
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "AppData", "APPDATA", "IRIS_TOKEN_FILE"} {
		t.Setenv(key, "")
	}
	if err := ensureIntegrateConfigDir(integrate.Layout{Getenv: func(string) string { return "" }}); err == nil {
		t.Fatal("expected error when configuration directory cannot be resolved")
	}
}

// A hub's or a proxy's error text reaches the terminal only through the redaction step, so a
// URL with credentials in it, even behind a field prefix, is shown without them.
func TestTheErrorLineHidesURLCredentials(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"upstream=https://user:s3cret@proxy.example/ refused"}}`))
	}))
	t.Cleanup(hub.Close)
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_HUB_URL", hub.URL)
	t.Setenv("IRIS_TOKEN_FILE", token)
	_, errText := capture(t, func() {
		if code := dispatch([]string{"connector", "client", "list"}); code != 1 {
			t.Errorf("code %d", code)
		}
	})
	if strings.Contains(errText, "s3cret") || !strings.Contains(errText, "upstream=https://proxy.example/") {
		t.Fatal(errText)
	}
}
