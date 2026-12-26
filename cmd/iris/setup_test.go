package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/service"
)

type setupPlugins struct{}

func (setupPlugins) MarketplaceAdd(string) error    { return nil }
func (setupPlugins) Install(string) error           { return nil }
func (setupPlugins) Uninstall(string) error         { return nil }
func (setupPlugins) MarketplaceRemove(string) error { return nil }

func TestSetupDeclineWritesNothing(t *testing.T) {
	home := t.TempDir()
	called := false
	var out bytes.Buffer
	code := setup(nil, setupEnv{
		in:   strings.NewReader("n\n"),
		out:  &out,
		errw: &out,
		layout: integrate.Layout{
			Home:     home,
			StateDir: filepath.Join(home, "state"),
			Getenv:   func(string) string { return "" },
		},
		detect: func(func(string) (string, error)) []string { return []string{integrate.Codex} },
		installService: func(serviceSettings) error {
			called = true
			return nil
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			t.Fatal("doctor ran after a decline")
			return doctor.Result{}, nil
		},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 0 || called {
		t.Fatalf("code %d service %v\n%s", code, called, out.String())
	}
	if !strings.Contains(out.String(), "Hub: http://127.0.0.1:7878") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".codex")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("decline wrote client files")
	}
	for _, name := range integrate.Names {
		if !strings.Contains(out.String(), "Iris inactive on "+name+"\n") {
			t.Fatalf("missing inactive %s\n%s", name, out.String())
		}
	}
}

func TestSetupIntegratesOnlyTheDetectedClient(t *testing.T) {
	home := t.TempDir()
	iris, err := integrate.PlaceFake(home, "iris")
	if err != nil {
		t.Fatal(err)
	}
	layout := integrate.Layout{
		Home:     home,
		StateDir: filepath.Join(home, "state"),
		Getenv:   func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "iris" {
				return iris, nil
			}
			return "", errors.New("not found")
		},
	}
	serviceCalls := 0
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub-url", "https://hub.example"}, setupEnv{
		out:     &out,
		errw:    &out,
		layout:  layout,
		detect:  func(func(string) (string, error)) []string { return []string{integrate.Codex} },
		plugins: setupPlugins{},
		installService: func(serviceSettings) error {
			serviceCalls++
			return nil
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 0 {
		t.Fatal(code, out.String())
	}
	if serviceCalls != 0 {
		t.Fatal("remote hub installed a local service")
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if configured, enabled, err := integrate.CodexWake(layout); err != nil || !configured || !enabled {
		t.Fatalf("fresh setup did not enable Codex idle wake: configured/enabled %v/%v, %v", configured, enabled, err)
	}
	text := out.String()
	if !strings.Contains(text, "codex: Review hooks once in /hooks") {
		t.Fatal(text)
	}
	if strings.Contains(text, "Iris inactive on codex") {
		t.Fatal(text)
	}
	for _, name := range integrate.Names {
		if name == integrate.Codex {
			continue
		}
		if !strings.Contains(text, "Iris inactive on "+name+"\n") {
			t.Fatalf("missing inactive %s\n%s", name, text)
		}
	}
}

func TestSetupPreservesExplicitCodexWakeDisable(t *testing.T) {
	home := t.TempDir()
	customHome := filepath.Join(home, "custom-codex")
	layout := integrate.Layout{
		Home: home, StateDir: filepath.Join(home, "state"),
		Getenv: func(key string) string {
			if key == "CODEX_HOME" {
				return customHome
			}
			return ""
		},
		LookPath: func(string) (string, error) { return "", os.ErrNotExist },
	}
	if err := integrate.InstallCodexWake(layout, false); err != nil {
		t.Fatal(err)
	}
	config, err := integrate.CodexConfig(layout)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
		out: &out, errw: &out, layout: layout,
		detect: func(func(string) (string, error)) []string { return []string{integrate.Codex} },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 0 {
		t.Fatalf("setup exit %d: %s", code, out.String())
	}
	after, err := os.ReadFile(config)
	if err != nil || !bytes.Equal(after, before) || !bytes.Contains(after, []byte(`"--wake=false"`)) {
		t.Fatalf("setup changed explicit wake preference: %s, %v", after, err)
	}
	if configured, enabled, err := integrate.CodexWake(layout); err != nil || !configured || enabled {
		t.Fatalf("setup did not preserve disable: configured/enabled %v/%v, %v", configured, enabled, err)
	}
}

func TestSetupDefaultsAntigravityWakeOnAndPreservesExplicitChoices(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "iris")
	layout := integrate.Layout{
		Home:            home,
		StateDir:        filepath.Join(home, "state"),
		Getenv:          func(string) string { return "" },
		LookPath:        func(string) (string, error) { return "", os.ErrNotExist },
		PinnedConfigDir: func() (string, error) { return cfgDir, nil },
		GOOS:            "linux",
	}
	runAgySetup := func() {
		t.Helper()
		var out bytes.Buffer
		code := setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
			out: &out, errw: &out, layout: layout,
			detect: func(func(string) (string, error)) []string { return []string{integrate.Antigravity} },
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
				return doctor.Result{HubUp: true, TokenOK: true}, nil
			},
			tokenFile: filepath.Join(cfgDir, "hub.token"),
		})
		if code != 0 {
			t.Fatalf("setup exit %d: %s", code, out.String())
		}
	}

	markerPath := filepath.Join(cfgDir, "antigravity-wake")
	runAgySetup()
	if enabled, err := integrate.AntigravityWake(layout); err != nil || !enabled {
		t.Fatalf("fresh setup: enabled=%v err=%v", enabled, err)
	}
	if raw, err := os.ReadFile(markerPath); err != nil || string(raw) != "default\n" {
		t.Fatalf("fresh setup marker = %q, %v", raw, err)
	}

	if err := integrate.InstallAntigravityWake(layout, false); err != nil {
		t.Fatal(err)
	}
	runAgySetup()
	if enabled, err := integrate.AntigravityWake(layout); err != nil || enabled {
		t.Fatalf("setup after --no-wake: enabled=%v err=%v", enabled, err)
	}
	if raw, err := os.ReadFile(markerPath); err != nil || string(raw) != "off\n" {
		t.Fatalf("setup after --no-wake marker = %q, %v", raw, err)
	}

	if err := integrate.InstallAntigravityWake(layout, true); err != nil {
		t.Fatal(err)
	}
	runAgySetup()
	if enabled, err := integrate.AntigravityWake(layout); err != nil || !enabled {
		t.Fatalf("setup after --wake: enabled=%v err=%v", enabled, err)
	}
	if raw, err := os.ReadFile(markerPath); err != nil || string(raw) != "on\n" {
		t.Fatalf("setup after --wake marker = %q, %v", raw, err)
	}
}

func TestSetupMovesTheAntigravityDefaultToTheWaitingToolAndSaysSo(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "iris")
	layout := integrate.Layout{
		Home:            home,
		StateDir:        filepath.Join(home, "state"),
		Getenv:          func(string) string { return "" },
		LookPath:        func(name string) (string, error) { return "/opt/" + name, nil },
		CommandVersion:  func(context.Context, string, time.Duration) (string, error) { return "1.6.4", nil },
		PinnedConfigDir: func() (string, error) { return cfgDir, nil },
		GOOS:            "linux",
	}
	for _, announced := range []bool{true, false} {
		var out bytes.Buffer
		code := setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
			out: &out, errw: &out, layout: layout,
			detect: func(func(string) (string, error)) []string { return []string{integrate.Antigravity} },
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
				return doctor.Result{HubUp: true, TokenOK: true}, nil
			},
			tokenFile: filepath.Join(cfgDir, "hub.token"),
		})
		if code != 0 || strings.Contains(out.String(), antigravityMCPWakeNotice) != announced {
			t.Fatalf("exit %d, want announced %v: %s", code, announced, out.String())
		}
	}
	if raw, err := os.ReadFile(filepath.Join(cfgDir, "antigravity-wake")); err != nil || string(raw) != "default-mcp\n" {
		t.Fatalf("marker = %q, %v", raw, err)
	}
}

func TestSetupLoopbackInstallsService(t *testing.T) {
	var listen, token string
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub-url", "http://127.0.0.1:7878"}, setupEnv{
		out:    &out,
		errw:   &out,
		detect: func(func(string) (string, error)) []string { return nil },
		installService: func(settings serviceSettings) error {
			listen, token = settings.Listen, settings.TokenFile
			return nil
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: sharedToken(t, filepath.Join(t.TempDir(), "hub.token")),
		layout: integrate.Layout{
			Home:   t.TempDir(),
			Getenv: func(string) string { return "" },
		},
	})
	if code != 0 {
		t.Fatal(code, out.String())
	}
	if listen != "127.0.0.1:7878" || token == "" {
		t.Fatalf("listen %q token %q", listen, token)
	}
	if !strings.Contains(out.String(), "Files: none") {
		t.Fatal(out.String())
	}
}

func TestSetupPersistsRemoteConfiguration(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "https://iris.klatt.ie", "--clients", "claude"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: token,
		layout:         integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect:         func(func(string) (string, error)) []string { return []string{integrate.Codex, integrate.Claude} },
		plugins:        setupPlugins{},
		installService: func(serviceSettings) error { t.Fatal("remote service installed"); return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	if code != 0 {
		t.Fatal(code, out.String())
	}
	raw, err := os.ReadFile(filepath.Join(home, "client.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "https://iris.klatt.ie") || !strings.Contains(string(raw), "hub.token") {
		t.Fatal(string(raw))
	}
	if _, err := os.Stat(token); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("setup created a token", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "hooks.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unselected codex integrated", err)
	}
	if !strings.Contains(out.String(), "setup cannot fetch it") {
		t.Fatal(out.String())
	}
}

func TestSetupDoesNotAskForATokenThatIsThere(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "https://iris.klatt.ie", "--clients", "claude"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: token,
		layout:  integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect:  func(func(string) (string, error)) []string { return []string{integrate.Claude} },
		plugins: setupPlugins{},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	if code != 0 || strings.Contains(out.String(), "setup cannot fetch it") {
		t.Fatal(code, out.String())
	}
}

func TestTokenMissing(t *testing.T) {
	dir := t.TempDir()
	blank := filepath.Join(dir, "blank")
	full := filepath.Join(dir, "full")
	if err := os.WriteFile(blank, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !tokenMissing(filepath.Join(dir, "absent")) || !tokenMissing(blank) || tokenMissing(full) {
		t.Fatal("wrong verdict")
	}
}

func TestSetupServiceFailureEndsWithNextStep(t *testing.T) {
	serviceSandbox(t)
	for _, installErr := range []error{errors.New("access denied"), nil} {
		var out bytes.Buffer
		tokenFile := sharedToken(t, filepath.Join(t.TempDir(), "hub.token"))
		var installed serviceSettings
		code := setup([]string{"--yes"}, setupEnv{
			out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: tokenFile,
			detect: func(func(string) (string, error)) []string { return nil },
			installService: func(settings serviceSettings) error {
				installed = settings
				return installErr
			},
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) { return doctor.Result{}, nil },
		})
		text := out.String()
		reason := "hub is unreachable after service installation"
		if installErr != nil {
			reason = installErr.Error()
		}
		if code != 1 || installed.Listen != "127.0.0.1:7878" || installed.TokenFile != tokenFile || installed.Database == "" ||
			!strings.HasSuffix(text, "Service could not start: "+reason+"\nNext step: "+serveCommand(installed, runtime.GOOS)+"\n") {
			t.Fatalf("code %d\n%s", code, text)
		}
	}
}

func TestSetupUsesTheInstalledOwnerInThePreviewAndRecoveryCommand(t *testing.T) {
	serviceSandbox(t)
	dir := t.TempDir()
	saved := serviceSettings{
		Listen: "127.0.0.1:9983", TokenFile: filepath.Join(dir, "owner credentials", "owner.token"),
		Database: filepath.Join(dir, "managed hub.db"), RequireHostTokens: true,
	}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	clientPath := sharedToken(t, filepath.Join(dir, "client.token"))
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "http://" + saved.Listen}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: clientPath,
		detect: func(func(string) (string, error)) []string { return nil },
		installService: func(settings serviceSettings) error {
			if settings != saved {
				t.Fatalf("service got %+v, want %+v", settings, saved)
			}
			return errors.New("test service failure")
		},
		runDoctor: func(_ context.Context, options doctor.Options) (doctor.Result, error) {
			if options.TokenFile != clientPath {
				t.Fatalf("doctor got %q, want client path %q", options.TokenFile, clientPath)
			}
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	command := serveCommand(saved, runtime.GOOS)
	text := out.String()
	if code != 1 || !strings.Contains(text, "Service: "+command+"\n") ||
		!strings.Contains(text, "Next step: "+command+"\n") || strings.Contains(text, clientPath) {
		t.Fatalf("setup exposed a different service command: %d %s", code, text)
	}
}

func TestSetupRefusesUnreadableServiceSettingsBeforeUpdatingTheClient(t *testing.T) {
	serviceSandbox(t)
	filename, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(`{"broken"`), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "client.token")
	getenv := func(string) string { return "" }
	env := hubclient.EnvConfig{Getenv: getenv, DefaultTokenFile: tokenPath}
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "http://127.0.0.1:7878"}, setupEnv{
		out: &out, errw: &out, getenv: getenv, tokenFile: tokenPath,
		detect: func(func(string) (string, error)) []string { return nil },
		installService: func(serviceSettings) error {
			t.Fatal("setup attempted an install with unknown service settings")
			return nil
		},
	})
	if code != 1 || !strings.Contains(out.String(), "service:") {
		t.Fatalf("setup did not explain the service settings error: %d %s", code, out.String())
	}
	configFile := env.Load().ConfigFile
	if configFile == "" {
		t.Fatal("test client profile path is empty")
	}
	if _, err := os.Stat(configFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup wrote its client profile: %v", err)
	}
}

func TestSetupReportsTheManagedRecoveryWhenServiceSettingsPublicationFails(t *testing.T) {
	serviceSandbox(t)
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "http://127.0.0.1:7878"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: filepath.Join(t.TempDir(), "client.token"),
		detect:    func(func(string) (string, error)) []string { return nil },
		installService: func(serviceSettings) error {
			return fmt.Errorf("%w\nRetry with iris service install using these settings", errServiceInstallRecovery)
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	printed := out.String()
	if code != 1 || !strings.Contains(printed, "Retry with iris service install") ||
		strings.Contains(printed, "Next step: iris serve") || strings.Contains(printed, "Service could not start") {
		t.Fatalf("setup reported the wrong recovery: %d %s", code, printed)
	}
}

type setupPreviewWriter struct {
	io.Writer
	onPreview func()
}

func (w setupPreviewWriter) Write(data []byte) (int, error) {
	if bytes.HasPrefix(data, []byte("Service: iris serve ")) {
		w.onPreview()
	}
	return w.Writer.Write(data)
}

func TestSetupRechecksTheServiceSettingsAfterPreview(t *testing.T) {
	for _, test := range []struct {
		name       string
		yes        bool
		listenOnly bool
		corrupt    bool
	}{
		{name: "interactive"},
		{name: "unattended", yes: true},
		{name: "saved listen changed", listenOnly: true},
		{name: "invalidated during review", corrupt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := t.TempDir()
			current := serviceSettings{
				Listen: "127.0.0.1:9983", TokenFile: filepath.Join(dir, "new-owner.token"),
				Database: filepath.Join(dir, "new.db"), RequireHostTokens: true,
			}
			next := current
			if test.listenOnly {
				if err := saveServiceSettings(current); err != nil {
					t.Fatal(err)
				}
				next.Listen = "127.0.0.1:9984"
			}
			tokenPath := sharedToken(t, filepath.Join(dir, "client.token"))
			getenv := func(string) string { return "" }
			clientEnv := hubclient.EnvConfig{Getenv: getenv, DefaultTokenFile: tokenPath}
			configFile := clientEnv.Load().ConfigFile
			var out bytes.Buffer
			args := []string{"--hub", "http://" + current.Listen}
			if test.yes {
				args = append(args, "--yes")
			}
			var installed serviceSettings
			code := setup(args, setupEnv{
				in: strings.NewReader("y\n"), errw: &out, getenv: getenv, tokenFile: tokenPath,
				out: setupPreviewWriter{Writer: &out, onPreview: func() {
					if err := saveServiceSettings(next); err != nil {
						t.Fatal(err)
					}
					if test.corrupt {
						filename, err := serviceSettingsPath()
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filename, []byte(`{"broken"`), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}},
				detect: func(func(string) (string, error)) []string { return nil },
				installService: func(settings serviceSettings) error {
					installed = settings
					return nil
				},
				runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
					return doctor.Result{HubUp: true, TokenOK: true}, nil
				},
			})
			want := "Proposed service: " + serveCommand(current, runtime.GOOS)
			if test.corrupt {
				want = errMalformedServiceSettings.Error()
			}
			if !strings.Contains(out.String(), want) {
				t.Fatalf("setup did not explain changed settings: %s", out.String())
			}
			if test.yes {
				if code != 0 || installed != current {
					t.Fatalf("setup installed %+v (%d): %s", installed, code, out.String())
				}
				return
			}
			if code != 1 || installed != (serviceSettings{}) ||
				(!test.corrupt && !strings.Contains(out.String(), "Run iris setup again")) {
				t.Fatalf("setup reused a stale confirmation: %d %s", code, out.String())
			}
			if _, err := os.Stat(configFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("setup wrote its client profile: %v", err)
			}
		})
	}
}

func TestSetupRefusesAnUnavailableServiceLock(t *testing.T) {
	serviceSandbox(t)
	filename, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filename+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", "http://127.0.0.1:7878"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: filepath.Join(t.TempDir(), "client.token"),
		detect:    func(func(string) (string, error)) []string { return nil },
		installService: func(serviceSettings) error {
			t.Fatal("setup tried to install without the settings lock")
			return nil
		},
	})
	if code != 1 || !strings.Contains(out.String(), "service.json.lock") {
		t.Fatalf("setup failed to report the service lock: %d %s", code, out.String())
	}
}

// declinedSetup runs setup, answers no, and returns what it printed.
func declinedSetup(t *testing.T, args []string, found []string, vars map[string]string) (string, int) {
	t.Helper()
	home := t.TempDir()
	var out bytes.Buffer
	code := setup(args, setupEnv{
		in:     strings.NewReader("n\n"),
		out:    &out,
		errw:   &out,
		getenv: func(key string) string { return vars[key] },
		layout: integrate.Layout{
			Home:     home,
			StateDir: filepath.Join(home, "state"),
			Getenv:   func(string) string { return "" },
		},
		detect:    func(func(string) (string, error)) []string { return found },
		tokenFile: filepath.Join(home, "hub.token"),
	})
	return out.String(), code
}

func TestSetupClientsAcceptAliasesAndAnyCase(t *testing.T) {
	cases := []struct{ flag, client, file string }{
		{"CODEX", integrate.Codex, filepath.Join(".codex", "hooks.json")},
		{" Cursor-Agent ", integrate.Cursor, filepath.Join(".cursor", "hooks.json")},
		{"grok,kimi-code", integrate.Kimi, filepath.Join(".kimi-code", "config.toml")},
	}
	for _, tc := range cases {
		t.Run(tc.flag, func(t *testing.T) {
			text, code := declinedSetup(t, []string{"--clients", tc.flag}, []string{tc.client}, nil)
			if code != 0 || !strings.Contains(text, tc.file) {
				t.Fatalf("code %d\n%s", code, text)
			}
		})
	}
}

func TestSetupClientsStillRefuseAnUnknownName(t *testing.T) {
	text, code := declinedSetup(t, []string{"--clients", "emacs"}, nil, nil)
	if code != 2 || !strings.Contains(text, `unknown client "emacs"`) {
		t.Fatalf("code %d\n%s", code, text)
	}
	// The name is echoed through the redaction step.
	text, code = declinedSetup(t, []string{"--clients", "https://user:s3cret@x.example/"}, nil, nil)
	if code != 2 || strings.Contains(text, "s3cret") || !strings.Contains(text, `unknown client "https://x.example/"`) {
		t.Fatalf("code %d\n%s", code, text)
	}
}

func TestSetupRefusesAnInvalidLocalListenBeforePlanning(t *testing.T) {
	home := t.TempDir()
	var out, errOut bytes.Buffer
	code := setup([]string{"--yes", "--hub-url", "http://127.0.0.1:65536"}, setupEnv{
		out:       &out,
		errw:      &errOut,
		getenv:    func(string) string { return "" },
		tokenFile: filepath.Join(home, "hub.token"),
		detect: func(func(string) (string, error)) []string {
			t.Fatal("setup began planning a service with an invalid address")
			return nil
		},
	})
	// The user typed a URL, so the message is about the URL and not a listen address.
	if code != 2 || out.Len() != 0 || errOut.String() != errSetupHubPort.Error()+"\n" ||
		strings.Contains(errOut.String(), "65536") || strings.Contains(errOut.String(), "listen") {
		t.Fatalf("setup did not report the fixed hub URL error: %q", errOut.String())
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("setup wrote files: %v %v", entries, err)
	}
}

func TestSetupRefusesHubURLCredentialsBeforeStoring(t *testing.T) {
	const secretURL = "https://user:s3cret@hub.example/"
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	configPath := filepath.Join(home, "client.json")
	var out, errOut bytes.Buffer
	code := setup([]string{"--yes", "--hub-url", secretURL}, setupEnv{
		out:  &out,
		errw: &errOut,
		getenv: func(string) string {
			return ""
		},
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			t.Fatal("doctor ran")
			return doctor.Result{}, nil
		},
		tokenFile: token,
	})
	text := out.String() + errOut.String()
	if code != 2 || strings.Contains(text, "s3cret") || strings.Contains(text, "user:") || !strings.Contains(errOut.String(), "must not contain credentials") {
		t.Fatal("setup printed hub credentials or stored them")
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("setup wrote client.json", err)
	}

	out.Reset()
	errOut.Reset()
	code = setup([]string{"--yes"}, setupEnv{
		out:    &out,
		errw:   &errOut,
		getenv: func(key string) string { return map[string]string{"IRIS_HUB_URL": secretURL}[key] },
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			t.Fatal("doctor ran")
			return doctor.Result{}, nil
		},
		tokenFile: token,
	})
	text = out.String() + errOut.String()
	if code != 2 || strings.Contains(text, "s3cret") || strings.Contains(text, "user:") {
		t.Fatal("setup printed credentials from the environment")
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("setup wrote client.json from the environment", err)
	}

	out.Reset()
	errOut.Reset()
	code = setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
		out:  &out,
		errw: &errOut,
		getenv: func(key string) string {
			return map[string]string{"IRIS_HUB_URL": "https://user:s3cret@other.example/"}[key]
		},
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: token,
	})
	text = out.String() + errOut.String()
	stored, readErr := os.ReadFile(configPath)
	if code != 0 || readErr != nil || strings.Contains(text, "s3cret") || strings.Contains(text, "user:") || strings.Contains(string(stored), "s3cret") || strings.Contains(string(stored), "user:") {
		t.Fatal("setup stored or printed the environment credentials")
	}
	if !strings.Contains(text, "https://other.example") {
		t.Fatal("setup dropped the override host")
	}
	if !strings.Contains(string(stored), "https://hub.example") {
		t.Fatal("setup did not store the flag hub")
	}

	out.Reset()
	errOut.Reset()
	code = setup([]string{"--yes", "--hub-url", "https://us%zzer:p@ss w0rd@hub.example/"}, setupEnv{
		out:    &out,
		errw:   &errOut,
		getenv: func(string) string { return "" },
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			t.Fatal("doctor ran")
			return doctor.Result{}, nil
		},
		tokenFile: token,
	})
	text = out.String() + errOut.String()
	if code != 2 || strings.Contains(text, "us%zz") || strings.Contains(text, "p@ss") || strings.Contains(text, "w0rd") || !strings.Contains(errOut.String(), "hub url is not valid") {
		t.Fatal("setup printed an unparseable hub url")
	}

	out.Reset()
	errOut.Reset()
	code = setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
		out:  &out,
		errw: &errOut,
		getenv: func(key string) string {
			return map[string]string{"IRIS_HUB_URL": "https://us%zzer:p@ss w0rd@other.example/"}[key]
		},
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: token,
	})
	text = out.String() + errOut.String()
	if code != 0 || strings.Contains(text, "us%zz") || strings.Contains(text, "p@ss") || strings.Contains(text, "w0rd") || !strings.Contains(text, "(hub URL not shown)") {
		t.Fatal("setup printed an unparseable environment hub url")
	}

	out.Reset()
	errOut.Reset()
	code = setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
		out:  &out,
		errw: &errOut,
		getenv: func(key string) string {
			return map[string]string{"IRIS_HUB_URL": "https:u:s3cret@other"}[key]
		},
		layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: token,
	})
	text = out.String() + errOut.String()
	if code != 0 || strings.Contains(text, "s3cret") || strings.Contains(text, "u:s3cret") || !strings.Contains(text, "(hub URL not shown)") {
		t.Fatal("setup printed an opaque environment hub url")
	}
}

func TestSetupWarnsWhenTheEnvironmentOverridesTheChosenHub(t *testing.T) {
	vars := map[string]string{"IRIS_HUB_URL": "https://other.example"}
	text, _ := declinedSetup(t, []string{"--hub-url", hubclient.DefaultHubURL}, nil, vars)
	if !strings.Contains(text, "IRIS_HUB_URL is set to https://other.example") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "Hub: "+hubclient.DefaultHubURL+"\n") {
		t.Fatal(text)
	}
}

func TestSetupDoesNotWarnWhenTheEnvironmentAgrees(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"unset":          nil,
		"same":           {"IRIS_HUB_URL": "https://hub.example"},
		"trailing slash": {"IRIS_HUB_URL": "https://hub.example/"},
	} {
		t.Run(name, func(t *testing.T) {
			text, _ := declinedSetup(t, []string{"--hub-url", "https://hub.example"}, nil, vars)
			if strings.Contains(text, "IRIS_HUB_URL") {
				t.Fatal(text)
			}
		})
	}
}

func TestServeCommandQuotesOwnerPathsInTheHostShell(t *testing.T) {
	for _, tc := range []struct {
		goos, tokenFile, database, want string
	}{
		{"linux", "/plain/owner.token", "/plain/hub.db", "iris serve --listen 127.0.0.1:7878 --token-file /plain/owner.token --db /plain/hub.db --require-host-tokens"},
		{"linux", "/p/owner's $(date).token", "/p/hub db", `iris serve --listen 127.0.0.1:7878 --token-file '/p/owner'"'"'s $(date).token' --db '/p/hub db' --require-host-tokens`},
		{"windows", `C:\Users\Owner's A B\owner.token`, `C:\DB\hub.db`, `iris serve --listen 127.0.0.1:7878 --token-file 'C:\Users\Owner''s A B\owner.token' --db 'C:\DB\hub.db' --require-host-tokens`},
		{"windows", "C:\\Users\\O\u2018\u2019\u201a\u201bBrien\\owner.token", `C:\Users\R&D\hub.db`, "iris serve --listen 127.0.0.1:7878 --token-file 'C:\\Users\\O\u2018\u2018\u2019\u2019\u201a\u201a\u201b\u201bBrien\\owner.token' --db 'C:\\Users\\R&D\\hub.db' --require-host-tokens"},
	} {
		configured := serviceSettings{Listen: "127.0.0.1:7878", TokenFile: tc.tokenFile, Database: tc.database, RequireHostTokens: true}
		if got := serveCommand(configured, tc.goos); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.goos, got, tc.want)
		}
	}
}

func TestSetupStopsOnABrokenClientConfiguration(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "client.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := setup([]string{"--yes"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: filepath.Join(home, "hub.token"),
		detect:    func(func(string) (string, error)) []string { return nil },
	})
	if code != 1 || !strings.Contains(out.String(), "client.json") {
		t.Fatalf("code %d\n%s", code, out.String())
	}
}

func TestSetupStopsWhenItCannotSaveTheConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("directory modes are not enforced here")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	var out bytes.Buffer
	code := setup([]string{"--yes"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: filepath.Join(dir, "hub.token"),
		detect:    func(func(string) (string, error)) []string { return nil },
		installService: func(serviceSettings) error {
			t.Fatal("installed a service after the configuration failed")
			return nil
		},
	})
	if code != 1 {
		t.Fatalf("code %d\n%s", code, out.String())
	}
}

type promptWatchWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	once    sync.Once
	seen    chan struct{}
	trigger string
}

func (w *promptWatchWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	text := w.buf.String()
	w.mu.Unlock()
	if strings.Contains(text, w.trigger) {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

// An owner can change session_succession while setup waits. Setup stops and keeps the owner's file,
// so it cannot restore the value it read before the prompt.
func TestSetupPreservesOwnerDisableDuringPromptAndUntouchedToggle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ownerJSON string
	}{
		{
			name:      "owner sets false while setup waits on prompt",
			ownerJSON: `{"hub_url":"https://old.example","session_succession":false}`,
		},
		{
			name:      "owner removes key while setup waits on prompt",
			ownerJSON: `{"hub_url":"https://old.example"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tokenFile := filepath.Join(home, "hub.token")
			cfgPath := filepath.Join(home, "client.json")
			if err := os.WriteFile(tokenFile, []byte("tok"), 0o600); err != nil {
				t.Fatal(err)
			}
			enable := true
			if err := hubclient.UpdateConfig(cfgPath, hubclient.FileConfig{Hub: "https://old.example", TokenFile: "hub.token", SessionSuccession: &enable}); err != nil {
				t.Fatal(err)
			}

			pr, pw := io.Pipe()
			out := &promptWatchWriter{seen: make(chan struct{}), trigger: "Proceed? [y/N]"}
			var errBuf bytes.Buffer
			codeCh := make(chan int, 1)
			go func() {
				codeCh <- setup([]string{"--hub-url", "https://new.example"}, setupEnv{
					in:             pr,
					out:            out,
					errw:           &errBuf,
					getenv:         func(string) string { return "" },
					tokenFile:      tokenFile,
					detect:         func(func(string) (string, error)) []string { return nil },
					installService: func(serviceSettings) error { return nil },
					runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
						return doctor.Result{HubUp: true, TokenOK: true}, nil
					},
				})
			}()

			<-out.seen
			if err := os.WriteFile(cfgPath, []byte(tc.ownerJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(pw, "y\n"); err != nil {
				t.Fatal(err)
			}
			_ = pw.Close()

			if code := <-codeCh; code != 1 {
				t.Fatalf("setup exited %d after the owner's change: %s", code, errBuf.String())
			}
			if raw, err := os.ReadFile(cfgPath); err != nil || string(raw) != tc.ownerJSON {
				t.Fatalf("setup replaced the owner's file: %s (%v)", raw, err)
			}
		})
	}

	// --yes preserves existing true and cleans up invalid string values cleanly.
	t.Run("preserve untouched true and drop invalid value", func(t *testing.T) {
		home := t.TempDir()
		tokenFile := filepath.Join(home, "hub.token")
		cfgPath := filepath.Join(home, "client.json")
		_ = os.WriteFile(tokenFile, []byte("tok"), 0o600)
		enable := true
		_ = hubclient.UpdateConfig(cfgPath, hubclient.FileConfig{Hub: "https://old.example", TokenFile: "hub.token", SessionSuccession: &enable})

		var out bytes.Buffer
		if code := setup([]string{"--yes", "--hub-url", "https://new.example"}, setupEnv{
			out: &out, errw: &out, getenv: func(string) string { return "" },
			tokenFile: tokenFile,
			detect:    func(func(string) (string, error)) []string { return nil },
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
				return doctor.Result{HubUp: true, TokenOK: true}, nil
			},
		}); code != 0 {
			t.Fatalf("setup --yes failed: %d\n%s", code, out.String())
		}
		var got hubclient.FileConfig
		raw, _ := os.ReadFile(cfgPath)
		_ = json.Unmarshal(raw, &got)
		if got.SessionSuccession == nil || !*got.SessionSuccession {
			t.Fatalf("setup dropped valid true toggle: %s", raw)
		}

		// Invalid value must not block setup and gets dropped when omitted.
		if err := os.WriteFile(cfgPath, []byte(`{"hub_url":"https://old.example","session_succession":"bad"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if code := setup([]string{"--yes", "--hub-url", "https://clean.example"}, setupEnv{
			out: &out, errw: &out, getenv: func(string) string { return "" },
			tokenFile: tokenFile,
			detect:    func(func(string) (string, error)) []string { return nil },
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
				return doctor.Result{HubUp: true, TokenOK: true}, nil
			},
		}); code != 0 {
			t.Fatalf("setup with bad session_succession failed: %d\n%s", code, out.String())
		}
		if raw, _ = os.ReadFile(cfgPath); bytes.Contains(raw, []byte("session_succession")) {
			t.Fatalf("invalid session_succession remained after setup: %s", raw)
		}
	})
}

// iris setup --host-id is the enrollment step for host-bound tokens (#583): it saves the logical
// host ID in client.json, keeps it on a later run without the flag, says when it replaces one,
// and refuses an invalid ID before writing anything.
func TestSetupSavesTheHostID(t *testing.T) {
	home := t.TempDir()
	token := filepath.Join(home, "hub.token")
	cfgPath := filepath.Join(home, "client.json")
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out bytes.Buffer
		seen := ""
		code := setup(append([]string{"--yes", "--hub", "https://hub.example"}, args...), setupEnv{
			out: &out, errw: &out, getenv: func(string) string { return "" }, tokenFile: token,
			layout: integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
			detect: func(func(string) (string, error)) []string { return nil },
			runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
				// Doctor runs after the write, so it checks the host this run saved.
				seen, _ = (hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: token}).Load().EffectiveHost(func() (string, error) { return "", nil })
				return doctor.Result{HubUp: true, TokenOK: true}, nil
			},
		})
		return code, out.String(), seen
	}
	saved := func() string {
		t.Helper()
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var got hubclient.FileConfig
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		return got.HostID
	}

	for _, bad := range []string{"", "two words", "a:b", "Operator"} {
		if code, text, _ := run("--host-id", bad); code != 2 || !strings.Contains(text, "invalid --host-id") {
			t.Fatalf("%q: code %d\n%s", bad, code, text)
		}
		if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%q: an invalid ID wrote client.json: %v", bad, err)
		}
	}

	code, text, seen := run("--host-id", "Desk-01")
	if code != 0 || saved() != "Desk-01" || seen != "Desk-01" {
		t.Fatalf("code %d saved %q doctor saw %q\n%s", code, saved(), seen, text)
	}
	if !strings.Contains(text, "Host ID: Desk-01 (saved as host_id; the hub needs a token bound to it: iris token add --host-id Desk-01 NAME)") || strings.Contains(text, "replaces") {
		t.Fatal(text)
	}

	if code, text, _ := run(); code != 0 || saved() != "Desk-01" || strings.Contains(text, "Host ID:") {
		t.Fatalf("a run without --host-id must keep the saved ID: code %d saved %q\n%s", code, saved(), text)
	}
	if code, text, _ := run("--host-id", "Desk-01"); code != 0 || strings.Contains(text, "replaces") {
		t.Fatalf("the same ID replaces nothing: code %d\n%s", code, text)
	}
	if code, text, _ := run("--host-id", "desk-02"); code != 0 || saved() != "desk-02" || !strings.Contains(text, "This replaces host_id Desk-01.") {
		t.Fatalf("code %d saved %q\n%s", code, saved(), text)
	}
}

func TestWaitForLocalHubPollsUntilReadyOrCancelled(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	waitForLocalHub(context.Background(), srv.Listener.Addr().String())
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waitForLocalHub(ctx, closedAddr)
}

func TestSetupWaitsForRestartedLocalHubBeforeDoctor(t *testing.T) {
	serviceSandbox(t)
	var probes atomic.Int32
	var restarted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !restarted.Load() || probes.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	home := t.TempDir()
	token := sharedToken(t, filepath.Join(home, "hub.token"))
	cfgPath := filepath.Join(home, "client.json")
	var steps []string
	hostService = func(_, _ string, _ []string) service.Manager {
		return testServiceInstaller{install: func() error {
			steps = append(steps, "install")
			if _, err := os.Stat(cfgPath); err != nil {
				t.Errorf("client.json missing before restart: %v", err)
			}
			restarted.Store(true)
			return nil
		}}
	}

	var out bytes.Buffer
	code := setup([]string{"--yes", "--hub", srv.URL}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: token,
		layout:    integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect:    func(func(string) (string, error)) []string { return nil },
		waitHub: func(ctx context.Context, listen string) {
			steps = append(steps, "wait")
			// service.json is published before waitHub and doctor run.
			if saved, err := loadServiceSettings(); err != nil || saved.Listen != listen {
				t.Errorf("service.json not published before wait: %+v (%v)", saved, err)
			}
			waitForLocalHub(ctx, listen)
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			steps = append(steps, "doctor")
			if probes.Load() < 2 {
				t.Errorf("doctor ran before hub became ready (probes=%d)", probes.Load())
			}
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	if code != 0 || strings.Join(steps, ",") != "install,wait,doctor" {
		t.Fatalf("code=%d steps=%v\n%s", code, steps, out.String())
	}

	// waitHub is skipped when service installation fails and on remote hubs.
	hostService = func(string, string, []string) service.Manager {
		return scriptedService{err: errors.New("restart failed")}
	}
	out.Reset()
	code = setup([]string{"--yes", "--hub", srv.URL}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: token,
		layout:    integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect:    func(func(string) (string, error)) []string { return nil },
		waitHub: func(context.Context, string) {
			t.Fatal("waited for hub after failed install")
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: false}, nil
		},
	})
	if code != 1 {
		t.Fatalf("failed install code=%d\n%s", code, out.String())
	}

	out.Reset()
	code = setup([]string{"--yes", "--hub", "https://hub.example"}, setupEnv{
		out: &out, errw: &out, getenv: func(string) string { return "" },
		tokenFile: token,
		layout:    integrate.Layout{Home: home, StateDir: filepath.Join(home, "state"), Getenv: func(string) string { return "" }},
		detect:    func(func(string) (string, error)) []string { return nil },
		waitHub: func(context.Context, string) {
			t.Fatal("waited for local hub on remote setup")
		},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	})
	if code != 0 {
		t.Fatalf("remote setup code=%d\n%s", code, out.String())
	}
}
