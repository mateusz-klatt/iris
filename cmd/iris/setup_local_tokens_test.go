package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/service"
)

// sharedToken is a client token that setup finds in place, so a new local service shares its file.
func sharedToken(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("shared-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// usedHub leaves the default database of a hub that has run before, and returns the configuration
// directory. The test must be in a serviceSandbox.
func usedHub(t *testing.T) string {
	t.Helper()
	dir := configDir(t)
	if err := os.WriteFile(filepath.Join(dir, "hub.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func configDir(t *testing.T) string {
	t.Helper()
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(cfg.Database)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func tokenIn(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// managedHub makes the service manager run the hub in this process, with the command line that setup
// gives it. Installing again changes nothing, because the hub already runs.
func managedHub(t *testing.T) *[]string {
	t.Helper()
	original := serveContext
	ctx, stop := context.WithCancel(context.Background())
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, stop }
	var argv []string
	ended := make(chan error, 1)
	hostService = func(_, _ string, got []string) service.Manager {
		return testServiceInstaller{install: func() error {
			if argv == nil {
				go func() { ended <- run(got[1:]) }()
			}
			argv = got
			return nil
		}}
	}
	t.Cleanup(func() {
		stop()
		if argv != nil {
			if err := <-ended; err != nil {
				t.Errorf("the hub ended with %v", err)
			}
		}
		serveContext = original
	})
	return &argv
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().String()
}

// localSetup is a setup without clients on this computer, called desk by its system.
func localSetup(out *bytes.Buffer, tokenFile string) setupEnv {
	return setupEnv{
		out: out, errw: out, getenv: func(string) string { return "" }, tokenFile: tokenFile,
		hostname: func() (string, error) { return "desk", nil },
		detect:   func(func(string) (string, error)) []string { return nil },
		layout:   integrate.Layout{Getenv: func(string) string { return "" }},
		waitHub:  waitForLocalHub,
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
	}
}

func TestANewLocalHubEnforcesATokenThatSetupGetsForItsComputer(t *testing.T) {
	serviceSandbox(t)
	argv := managedHub(t)
	dir, listen := configDir(t), freeAddress(t)
	client, owner := filepath.Join(dir, "hub.token"), filepath.Join(dir, "owner.token")
	var out bytes.Buffer
	if code := setup([]string{"--yes", "--hub", "http://" + listen}, localSetup(&out, client)); code != 0 {
		t.Fatalf("setup returned %d:\n%s", code, out.String())
	}
	if flagValue(*argv, "--token-file") != owner || !slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("the hub runs as %v", *argv)
	}
	secret, ownerSecret := tokenIn(t, client), tokenIn(t, owner)
	if secret == ownerSecret || strings.Contains(out.String(), secret) || strings.Contains(out.String(), ownerSecret) {
		t.Fatalf("setup shared or printed a token:\n%s", out.String())
	}

	profile := hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: client}
	register := func(profile hubclient.Config, host string) error {
		_, err := (&hubclient.Client{Config: profile}).RegisterSession(t.Context(), hubclient.SessionRequest{
			Client: "claude", SessionID: "s-" + host, Host: host, CWD: "/work", Worktree: "/work", CommonDir: "/work/.git",
		})
		return err
	}
	if host, err := profile.Load().EffectiveHost(func() (string, error) { return "renamed", nil }); err != nil || host != "desk" {
		t.Fatalf("a new name of the computer changes its host ID to %q (%v)", host, err)
	}
	if err := register(profile.Load(), "desk"); err != nil {
		t.Fatalf("this computer's sessions are refused: %v", err)
	}
	if err := register(profile.Load(), "laptop"); err == nil {
		t.Fatal("this computer's token works for another one")
	}
	if err := register(ownerTokenFileConfig{Config: profile.Load(), path: owner}, "desk"); err == nil {
		t.Fatal("the hub accepts sessions without a token of their own")
	}

	// The owner's commands work only with the owner's file, which the output names.
	var list bytes.Buffer
	ask := []string{"--owner-token-file", owner, "list"}
	if err := tokenCommand(t.Context(), &hubclient.Client{Config: profile.Load()}, ask, &list); err != nil ||
		strings.Count(list.String(), "setup-") != 1 {
		t.Fatalf("the owner sees %q (%v)", list.String(), err)
	}
	if err := tokenCommand(t.Context(), &hubclient.Client{Config: profile.Load()}, ask[2:], &list); err == nil {
		t.Fatal("this computer's token acts as the owner's")
	}
	if want := shellCommand(append([]string{"iris", "token"}, ask...), integrate.Layout{}.OS()); !strings.Contains(out.String(), want) {
		t.Fatalf("setup doesn't show %s:\n%s", want, out.String())
	}

	// Setup again: the hub, its owner file and the token stay as they are.
	out.Reset()
	before := slices.Clone(*argv)
	if code := setup([]string{"--yes", "--hub", "http://" + listen}, localSetup(&out, client)); code != 0 ||
		!slices.Equal(*argv, before) || tokenIn(t, client) != secret || tokenIn(t, owner) != ownerSecret {
		t.Fatalf("a second setup returned %d with %v:\n%s", code, *argv, out.String())
	}

	// The token is lost: setup gets another one, and the first stays good for a profile that has it.
	out.Reset()
	if err := os.Remove(client); err != nil {
		t.Fatal(err)
	}
	if code := setup([]string{"--yes", "--hub", "http://" + listen}, localSetup(&out, client)); code != 0 || tokenIn(t, client) == secret {
		t.Fatalf("setup didn't replace the lost token: %d\n%s", code, out.String())
	}
	if err := register(profile.Load(), "desk"); err != nil {
		t.Fatalf("the second token is refused: %v", err)
	}
	other := ownerTokenFileConfig{Config: profile.Load(), path: filepath.Join(dir, "first.token")}
	if err := os.WriteFile(other.path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := register(other, "desk"); err != nil {
		t.Fatalf("setup revoked a token that another profile uses: %v", err)
	}
}

// Whatever a hub has left behind can be needed to open it, so its next service finds it in place.
func TestOnlyANewLocalHubGetsAnOwnerFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dir, client string)
		client  string
		owner   string
		enroll  bool
		isNew   bool
	}{
		{"nothing", func(*testing.T, string, string) {}, "hub.token", "owner.token", true, true},
		{"owner file of a first start that failed", func(t *testing.T, dir, _ string) {
			sharedToken(t, filepath.Join(dir, "owner.token"))
		}, "hub.token", "owner.token", true, true},
		{"database without tokens", func(t *testing.T, _, _ string) { usedHub(t) }, "hub.token", "hub.token", false, false},
		{"client token", func(t *testing.T, _, client string) { sharedToken(t, client) }, "hub.token", "hub.token", false, false},
		{"client on the owner's path", func(*testing.T, string, string) {}, "owner.token", "owner.token", false, false},
		{"owner file of an earlier service", func(t *testing.T, dir, client string) {
			usedHub(t)
			sharedToken(t, client)
			sharedToken(t, filepath.Join(dir, "owner.token"))
		}, "hub.token", "owner.token", false, false},
		{"owner file and no client token", func(t *testing.T, dir, _ string) {
			usedHub(t)
			sharedToken(t, filepath.Join(dir, "owner.token"))
		}, "hub.token", "owner.token", true, false},
		{"owner file with enforced host-tokens marker", func(t *testing.T, dir, _ string) {
			usedHub(t)
			sharedToken(t, filepath.Join(dir, "owner.token"))
			if err := os.WriteFile(filepath.Join(dir, "host-tokens"), []byte("iris-host-tokens-v1:enforced\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "hub.token", "owner.token", true, true},
		{"owner file with damaged host-tokens marker", func(t *testing.T, dir, _ string) {
			usedHub(t)
			sharedToken(t, filepath.Join(dir, "owner.token"))
			if err := os.WriteFile(filepath.Join(dir, "host-tokens"), []byte("broken\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "hub.token", "owner.token", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			client := filepath.Join(dir, tc.client)
			tc.prepare(t, dir, client)
			plan, err := setupServiceSettings("", client, "")
			if err != nil || plan.settings.TokenFile != filepath.Join(dir, tc.owner) || plan.settings.RequireHostTokens != tc.isNew || plan.enroll != tc.enroll {
				t.Fatalf("setup plans %+v (%v)", plan, err)
			}
		})
	}
}

func TestSetupSaysWhenThisComputerGetsNoToken(t *testing.T) {
	const advice = "This computer has no token for the hub yet. Run iris setup again."
	t.Run("no hub", func(t *testing.T) {
		serviceSandbox(t)
		dir := configDir(t)
		client := filepath.Join(dir, "hub.token")
		var out bytes.Buffer
		env := localSetup(&out, client)
		env.waitHub = nil
		env.installService = func(serviceSettings) error { return nil }
		if code := setup([]string{"--yes", "--hub", "http://" + freeAddress(t)}, env); code != 1 || !strings.Contains(out.String(), advice) {
			t.Fatalf("setup returned %d:\n%s", code, out.String())
		}
		if _, err := os.Lstat(client); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("setup left a client token: %v", err)
		}
	})
	t.Run("token that can no longer be saved", func(t *testing.T) {
		serviceSandbox(t)
		managedHub(t)
		client := filepath.Join(configDir(t), "hub.token")
		var out bytes.Buffer
		env := localSetup(&out, client)
		env.waitHub = func(ctx context.Context, listen string) {
			waitForLocalHub(ctx, listen)
			_ = os.Mkdir(client, 0o700)
		}
		if code := setup([]string{"--yes", "--hub", "http://" + freeAddress(t)}, env); code != 1 ||
			!strings.Contains(out.String(), "token must be a regular file\n"+advice) {
			t.Fatalf("setup returned %d:\n%s", code, out.String())
		}
	})
}

// Every later run would fail in the same way, with a hub that refuses this computer.
func TestSetupInstallsNoHubWhoseTokenItCannotSave(t *testing.T) {
	for name, occupy := range map[string]func(path string) error{
		"directory": func(path string) error { return os.Mkdir(path, 0o700) },
		// It holds no token, and setup must not write through it.
		"link to nothing": func(path string) error { return os.Symlink(path+".elsewhere", path) },
	} {
		t.Run(name, func(t *testing.T) {
			serviceSandbox(t)
			client := filepath.Join(configDir(t), "hub.token")
			if err := occupy(client); err != nil {
				t.Skipf("this account cannot create a %s", name)
			}
			var out bytes.Buffer
			env := localSetup(&out, client)
			env.installService = func(serviceSettings) error {
				t.Error("setup installed the service")
				return nil
			}
			if code := setup([]string{"--yes", "--hub", "http://" + freeAddress(t)}, env); code != 1 ||
				!strings.Contains(out.String(), "cannot be saved in "+client+": token must be a regular file\nNothing changed. Run iris setup again when") {
				t.Fatalf("setup returned %d:\n%s", code, out.String())
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(client), "client.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("setup wrote client.json: %v", err)
			}
		})
	}
}

// Mail and sessions of this computer can be under its old ID at a hub that has run before, not at a new one.
func TestSetupExplainsANewHostIDAtAHubThatHasRun(t *testing.T) {
	for _, tc := range []struct {
		name, host string
		prepare    func(t *testing.T, dir string)
		explains   bool
	}{
		{"new hub", "workstation", func(*testing.T, string) {}, false},
		{"hub without its service", "workstation", func(t *testing.T, dir string) {
			usedHub(t)
			sharedToken(t, filepath.Join(dir, "owner.token"))
		}, true},
		{"installed hub", "workstation", func(t *testing.T, dir string) {
			if err := saveServiceSettings(serviceSettings{
				Listen: "127.0.0.1:9983", TokenFile: filepath.Join(dir, "owner.token"), RequireHostTokens: true,
			}); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"installed hub and the same ID", "desk", func(t *testing.T, dir string) {
			if err := saveServiceSettings(serviceSettings{Listen: "127.0.0.1:9983", TokenFile: filepath.Join(dir, "owner.token")}); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			tc.prepare(t, dir)
			var out bytes.Buffer
			env := localSetup(&out, filepath.Join(dir, "hub.token"))
			env.in = strings.NewReader("n\n")
			code := setup([]string{"--hub", "http://127.0.0.1:9983", "--host-id", tc.host}, env)
			if text := out.String(); code != 0 || !strings.Contains(text, "for host ID "+tc.host+")\n") ||
				strings.Contains(text, newHostIDStarts+"\n"+oldHostIDEnds+"\n") != tc.explains {
				t.Fatalf("setup returned %d:\n%s", code, text)
			}
		})
	}
}

// IRIS_HUB_URL can name another hub than the one that setup installs.
func TestSetupSendsTheOwnersTokenOnlyToTheHubItInstalled(t *testing.T) {
	serviceSandbox(t)
	managedHub(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("another hub got %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer other.Close()
	client := filepath.Join(configDir(t), "hub.token")
	var out bytes.Buffer
	env := localSetup(&out, client)
	env.getenv = func(key string) string {
		if key == "IRIS_HUB_URL" {
			return other.URL
		}
		return ""
	}
	if code := setup([]string{"--yes", "--hub", "http://" + freeAddress(t)}, env); code != 0 || tokenIn(t, client) == "" {
		t.Fatalf("setup returned %d:\n%s", code, out.String())
	}
}

func TestSetupRefusesANameThatCannotBeAHostID(t *testing.T) {
	for name, hostname := range map[string]func() (string, error){
		"unusable": func() (string, error) { return "unknown", nil },
		"unknown":  func() (string, error) { return "", errors.New("no name") },
	} {
		t.Run(name, func(t *testing.T) {
			serviceSandbox(t)
			client := filepath.Join(configDir(t), "hub.token")
			var out bytes.Buffer
			env := localSetup(&out, client)
			env.hostname = hostname
			env.in = strings.NewReader("y\n")
			env.installService = func(serviceSettings) error {
				t.Error("setup installed the service")
				return nil
			}
			// Nobody has to confirm a plan that cannot work.
			if code := setup([]string{"--hub", "http://127.0.0.1:9983"}, env); code != 1 ||
				!strings.Contains(out.String(), "--host-id ID") || strings.Contains(out.String(), "Proceed?") {
				t.Fatalf("setup returned %d:\n%s", code, out.String())
			}
			if _, err := os.Lstat(filepath.Join(filepath.Dir(client), "client.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("setup wrote client.json: %v", err)
			}
		})
	}
}

func TestSetupEnrollsThisComputerUnderItsSavedOrChosenID(t *testing.T) {
	for _, tc := range []struct {
		name, want, note string
		args             []string
	}{
		{name: "saved", want: "laptop"},
		{name: "chosen", want: "workstation", note: "This replaces host_id laptop.\n", args: []string{"--host-id", "workstation"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			managedHub(t)
			dir := configDir(t)
			client := filepath.Join(dir, "hub.token")
			if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(`{"host_id":"laptop"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			env := localSetup(&out, client)
			env.hostname = func() (string, error) { return "unknown", nil }
			code := setup(append([]string{"--yes", "--hub", "http://" + freeAddress(t)}, tc.args...), env)
			if code != 0 || !strings.Contains(out.String(), "for host ID "+tc.want+")\n"+tc.note) ||
				strings.Contains(out.String(), "This replaces") != (tc.note != "") {
				t.Fatalf("setup returned %d:\n%s", code, out.String())
			}
			if strings.Contains(out.String(), "iris token add") {
				t.Fatalf("setup asks for a token that it has:\n%s", out.String())
			}
			host, err := (hubclient.EnvConfig{Getenv: env.getenv, DefaultTokenFile: client}).Load().EffectiveHost(nil)
			if err != nil || host != tc.want {
				t.Fatalf("setup saved host ID %q (%v)", host, err)
			}
		})
	}
}
