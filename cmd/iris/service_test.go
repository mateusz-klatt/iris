package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/service"
)

func TestUserServiceDoesNotNeedIrisOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	mgr, err := userService("127.0.0.1:1", filepath.Join(t.TempDir(), "hub.token"))
	if err != nil || mgr == nil {
		t.Fatalf("%v %v", mgr, err)
	}
}

func TestServiceBinary(t *testing.T) {
	missing := func(string) (string, error) { return "", errors.New("not on PATH") }
	self := func() (string, error) { return "/running/iris", nil }

	found := func(name string) (string, error) {
		if name != "iris" {
			t.Fatal(name)
		}
		return "iris-on-path", nil
	}
	want, err := filepath.Abs("iris-on-path")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := serviceBinary(found, self); got != want || err != nil {
		t.Fatalf("PATH wins: %q %v", got, err)
	}
	if got, err := serviceBinary(missing, self); got != "/running/iris" || err != nil {
		t.Fatalf("a logon without iris on PATH: %q %v", got, err)
	}
	broken := errors.New("no executable path")
	if _, err := serviceBinary(missing, func() (string, error) { return "", broken }); !errors.Is(err, broken) {
		t.Fatal(err)
	}
}

// serviceSandbox gives each test its own configuration directory and records the
// command line the manager was built with.
func serviceSandbox(t *testing.T) *[]string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	orig, origAbs := hostService, absPath
	origCreate, origPublish := createServiceSettingsTemp, publishServiceSettings
	t.Cleanup(func() {
		hostService, absPath = orig, origAbs
		createServiceSettingsTemp, publishServiceSettings = origCreate, origPublish
	})
	var argv []string
	hostService = func(_, _ string, got []string) service.Manager {
		argv = got
		return scriptedService{status: service.Status{Installed: true, Active: true}}
	}
	return &argv
}

func saveServiceSettings(settings serviceSettings) error {
	path, staged, err := stageServiceSettings(settings)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged) }()
	return publishServiceSettings(staged, path)
}

type testServiceInstaller struct {
	scriptedService
	install func() error
}

func (s testServiceInstaller) Install(context.Context) error { return s.install() }

func flagValue(argv []string, name string) string {
	for i, arg := range argv {
		if arg == name && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func TestLifecycleCommandsFindTheInstalledHub(t *testing.T) {
	argv := serviceSandbox(t)
	dir := t.TempDir()
	db, token := filepath.Join(dir, "custom.db"), filepath.Join(dir, "custom.token")
	capture(t, func() {
		if code := runService([]string{"install", "--listen", "127.0.0.1:9999", "--db", db, "--token-file", token}); code != 0 {
			t.Fatal(code)
		}
	})
	for _, verb := range []string{"stop", "start", "status", "uninstall"} {
		*argv = nil
		capture(t, func() {
			if code := runService([]string{verb}); code != 0 {
				t.Fatal(verb, code)
			}
		})
		if flagValue(*argv, "--listen") != "127.0.0.1:9999" || flagValue(*argv, "--db") != db || flagValue(*argv, "--token-file") != token {
			t.Fatalf("%s rebuilt other settings: %v", verb, *argv)
		}
	}
	// Uninstalling forgets them, so a later install starts clean.
	saved, err := loadServiceSettings()
	if err != nil || saved != (serviceSettings{}) {
		t.Fatalf("%+v %v", saved, err)
	}
}

func TestServiceReinstallKeepsEnforcedOwnerSettings(t *testing.T) {
	argv := serviceSandbox(t)
	dir := t.TempDir()
	saved := serviceSettings{
		Listen: "127.0.0.1:9999", TokenFile: filepath.Join(dir, "owner credentials", "owner.token"),
		Database: filepath.Join(dir, "managed.db"), RequireHostTokens: true,
	}
	for _, args := range [][]string{
		{"install", "--listen", saved.Listen, "--token-file", saved.TokenFile, "--db", saved.Database, "--require-host-tokens"},
		{"install"},
		{"start"},
		{"status"},
		{"stop"},
		{"uninstall"},
	} {
		*argv = nil
		capture(t, func() {
			if code := runService(args); code != 0 {
				t.Fatal(args[0], code)
			}
		})
		if flagValue(*argv, "--listen") != saved.Listen || flagValue(*argv, "--token-file") != saved.TokenFile ||
			flagValue(*argv, "--db") != saved.Database || !slices.Contains(*argv, "--require-host-tokens") {
			t.Fatalf("%s changed the managed service command: %v", args[0], *argv)
		}
		if args[0] == "install" {
			if got, err := loadServiceSettings(); err != nil || got != saved {
				t.Fatalf("installed settings = %+v, %v", got, err)
			}
			path, err := serviceSettingsPath()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), `"require_host_tokens":true`) {
				t.Fatalf("enforcement setting was not persisted: %s (%v)", raw, err)
			}
		}
	}
}

func TestServiceInstallExplicitlyOverridesPathAndServeFlag(t *testing.T) {
	argv := serviceSandbox(t)
	dir := t.TempDir()
	saved := serviceSettings{
		Listen: "127.0.0.1:9999", TokenFile: filepath.Join(dir, "owner.token"),
		Database: filepath.Join(dir, "managed.db"), RequireHostTokens: true,
	}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}

	updated := saved
	updated.TokenFile = filepath.Join(dir, "next owner.token")
	updated.RequireHostTokens = false
	capture(t, func() {
		if code := runService([]string{"install", "--token-file", updated.TokenFile, "--require-host-tokens=false"}); code != 0 {
			t.Fatal(code)
		}
	})
	if flagValue(*argv, "--token-file") != updated.TokenFile || flagValue(*argv, "--db") != saved.Database ||
		flagValue(*argv, "--listen") != saved.Listen || slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("install did not apply only the requested overrides: %v", *argv)
	}
	if got, err := loadServiceSettings(); err != nil || got != updated {
		t.Fatalf("overridden settings = %+v, %v", got, err)
	}
}

func TestServiceSetupKeepsTheInstalledOwnerCredential(t *testing.T) {
	argv := serviceSandbox(t)
	dir := t.TempDir()
	saved := serviceSettings{
		Listen: "127.0.0.1:9999", TokenFile: filepath.Join(dir, "owner.token"),
		Database: filepath.Join(dir, "managed.db"), RequireHostTokens: true,
	}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	clientToken := filepath.Join(dir, "hub.token")
	resolved, err := setupServiceSettings("", clientToken, "")
	if err != nil || resolved.settings != saved || resolved.saved != saved || !resolved.installed {
		t.Fatalf("setup resolved %+v, %v, want %+v", resolved, err, saved)
	}
	if err := installUserServiceSettings(t.Context(), resolved.settings); err != nil {
		t.Fatal(err)
	}
	if flagValue(*argv, "--token-file") != saved.TokenFile || !slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("setup changed the service credential or enforcement: %v", *argv)
	}
	if got, err := loadServiceSettings(); err != nil || got != saved {
		t.Fatalf("setup changed saved settings: %+v, %v", got, err)
	}

	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("unreadable service settings"), 0o600); err != nil {
		t.Fatal(err)
	}
	*argv = nil
	if _, err := setupServiceSettings("", clientToken, ""); err == nil || *argv != nil {
		t.Fatalf("setup proceeded with unreadable owner settings: %v, %v", *argv, err)
	}
}

func TestServiceSetupKeepsTheLegacyDefaultOwner(t *testing.T) {
	argv := serviceSandbox(t)
	clientToken := sharedToken(t, filepath.Join(t.TempDir(), "client.token"))
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	firstSetup, err := setupServiceSettings("", clientToken, "")
	if err != nil || firstSetup.settings.TokenFile != clientToken || firstSetup.installed {
		t.Fatalf("first setup resolved %+v, %v", firstSetup, err)
	}
	if err := saveServiceSettings(serviceSettings{}); err != nil {
		t.Fatal(err)
	}

	settings, err := setupServiceSettings("", clientToken, "")
	want := serviceSettings{Listen: cfg.Listen, TokenFile: cfg.TokenFile, Database: cfg.Database}
	if err != nil || settings.settings != want || !settings.installed {
		t.Fatalf("legacy service resolved %+v, %v, want %+v", settings, err, want)
	}
	if err := installUserServiceSettings(t.Context(), settings.settings); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal((*argv)[1:], serviceServeArgs(want)) {
		t.Fatalf("setup built a different service command: %v", *argv)
	}
	if got, err := loadServiceSettings(); err != nil || got != want {
		t.Fatalf("legacy defaults were not saved explicitly: %+v, %v", got, err)
	}
}

func TestServiceSetupPlanTracksSavedListenBehindAnOverride(t *testing.T) {
	serviceSandbox(t)
	const plannedListen = "127.0.0.1:9993"
	saved := serviceSettings{Listen: "127.0.0.1:9992", RequireHostTokens: true}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	before, err := setupServiceSettings(plannedListen, "", "")
	if err != nil {
		t.Fatal(err)
	}
	saved.Listen = "127.0.0.1:9991"
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	after, err := setupServiceSettings(plannedListen, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if before.settings != after.settings || before == after || after.saved != saved {
		t.Fatalf("the setup plan hid a saved listen change: %+v -> %+v", before, after)
	}
}

func TestServiceInstallRecoversMalformedSettingsOnlyWithAllFlags(t *testing.T) {
	argv := serviceSandbox(t)
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	invalid := []byte(`{"listen":"legacy","require_host_tokens":"invalid"}`)
	if err := os.WriteFile(path, invalid, 0o600); err != nil {
		t.Fatal(err)
	}
	owner, database := filepath.Join(t.TempDir(), "owner.token"), filepath.Join(t.TempDir(), "restored.db")
	flags := [][]string{
		{"--listen", "127.0.0.1:9998"}, {"--token-file", owner},
		{"--db", database}, {"--require-host-tokens=false"},
	}
	for omitted := range flags {
		args := []string{"install"}
		for i, value := range flags {
			if i != omitted {
				args = append(args, value...)
			}
		}
		capture(t, func() {
			if code := runService(args); code != 1 {
				t.Fatal(args, code)
			}
		})
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, invalid) || *argv != nil {
			t.Fatalf("partial recovery changed existing service settings: %q, %v, %v", got, err, *argv)
		}
	}

	args := []string{"install"}
	for _, value := range flags {
		args = append(args, value...)
	}
	capture(t, func() {
		if code := runService(args); code != 0 {
			t.Fatal(code)
		}
	})
	want := serviceSettings{Listen: "127.0.0.1:9998", TokenFile: owner, Database: database}
	if got, err := loadServiceSettings(); err != nil || got != want {
		t.Fatalf("recovered settings = %+v, %v", got, err)
	}
	if !slices.Equal((*argv)[1:], serviceServeArgs(want)) {
		t.Fatalf("recovered service command = %v", *argv)
	}
}

func TestServiceLifecycleRequiresTheSavedEnforcementMode(t *testing.T) {
	argv := serviceSandbox(t)
	settings := serviceSettings{RequireHostTokens: true}
	if err := saveServiceSettings(settings); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"start", "status", "stop", "uninstall"} {
		_, stderr := capture(t, func() {
			if code := runService([]string{verb, "--require-host-tokens=false"}); code != 1 {
				t.Fatal(verb, code)
			}
		})
		if *argv != nil || !strings.Contains(stderr, "iris service install") {
			t.Fatalf("%s used a mismatched startup mode: %v, %s", verb, *argv, stderr)
		}
	}
	if got, err := loadServiceSettings(); err != nil || got != settings {
		t.Fatalf("lifecycle commands changed saved settings: %+v, %v", got, err)
	}
	capture(t, func() {
		if code := runService([]string{"start", "--require-host-tokens"}); code != 0 {
			t.Fatal(code)
		}
	})
	if !slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("matching autostart flag was lost: %v", *argv)
	}
}

func TestServiceMutationsDoNotReachTheManagerWhenSettingsLockFails(t *testing.T) {
	argv := serviceSandbox(t)
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	saved := serviceSettings{RequireHostTokens: true}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"install", "start", "stop", "uninstall"} {
		_, stderr := capture(t, func() {
			if code := runService([]string{verb}); code != 1 {
				t.Fatal(verb, code)
			}
		})
		if *argv != nil || !strings.Contains(stderr, "lock service settings") {
			t.Fatalf("%s reached the manager or lost the lock error: %v, %s", verb, *argv, stderr)
		}
	}
	if got, err := loadServiceSettings(); err != nil || got != saved {
		t.Fatalf("lock refusal changed settings: %+v, %v", got, err)
	}
	capture(t, func() {
		if code := runService([]string{"status"}); code != 0 {
			t.Fatal(code)
		}
	})
	if !slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("read-only status did not use the saved mode: %v", *argv)
	}
}

func TestServiceStatusDoesNotCreateConfiguration(t *testing.T) {
	serviceSandbox(t)
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	capture(t, func() {
		if code := runService([]string{"status"}); code != 0 {
			t.Fatal(code)
		}
	})
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created a configuration directory: %v", err)
	}
}

func TestServiceSettingsStageFailurePreservesExistingFile(t *testing.T) {
	for _, failure := range []string{"create", "write"} {
		t.Run(failure, func(t *testing.T) {
			argv := serviceSandbox(t)
			path, err := serviceSettingsPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := saveServiceSettings(serviceSettings{RequireHostTokens: true}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			createServiceSettingsTemp = func(dir, pattern string) (*os.File, error) {
				if failure == "create" {
					return nil, os.ErrPermission
				}
				staged, err := os.CreateTemp(dir, pattern)
				if err != nil {
					t.Fatal(err)
				}
				if err := staged.Close(); err != nil {
					t.Fatal(err)
				}
				return staged, nil
			}
			capture(t, func() {
				if code := runService([]string{"install", "--listen", "127.0.0.1:9997"}); code != 1 {
					t.Fatal(code)
				}
			})
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) || *argv != nil {
				t.Fatalf("failed staging changed the service or saved settings: %q, %v, %v", after, err, *argv)
			}
			if staged, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".service-*.json")); err != nil || len(staged) != 0 {
				t.Fatalf("failed staging left temporary files: %v, %v", staged, err)
			}
		})
	}
}

func TestServiceSettingsPublishFailureProvidesExactRecovery(t *testing.T) {
	argv := serviceSandbox(t)
	dir := t.TempDir()
	settings := serviceSettings{
		Listen: "127.0.0.1:9996", TokenFile: filepath.Join(dir, "owner.token"),
		Database: filepath.Join(dir, "managed.db"), RequireHostTokens: true,
	}
	if err := saveServiceSettings(settings); err != nil {
		t.Fatal(err)
	}
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stagedPath string
	publishServiceSettings = func(staged, destination string) error {
		stagedPath = staged
		if destination != path || filepath.Dir(staged) != filepath.Dir(path) {
			t.Fatalf("staging and destination are not in the settings directory: %q, %q", staged, destination)
		}
		info, err := os.Stat(staged)
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("settings were not staged privately: %v, %v", info, err)
		}
		return os.ErrPermission
	}
	next := settings
	next.TokenFile = filepath.Join(dir, "new owner.token")
	installErr := installUserServiceSettings(t.Context(), next)
	if !errors.Is(installErr, errServiceInstallRecovery) || !errors.Is(installErr, errServiceSettingsUnpublished) ||
		!errors.Is(installErr, os.ErrPermission) {
		t.Fatalf("publication failure lost its category or cause: %v", installErr)
	}
	if flagValue(*argv, "--token-file") != next.TokenFile || stagedPath == "" {
		t.Fatalf("the manager did not reach publication with the requested owner: %v", *argv)
	}
	retry := []string{"iris", "service", "install", "--listen", next.Listen, "--token-file", next.TokenFile,
		"--db", next.Database, "--require-host-tokens=true"}
	if !strings.HasSuffix(installErr.Error(), "\nRetry with "+shellCommand(retry, runtime.GOOS)) {
		t.Fatalf("publication failure omitted the exact retry: %s", installErr)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("failed publication changed preserved bytes: %q, %v", after, err)
	}
	if _, err := os.Stat(stagedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed publication left its staging file: %v", err)
	}
}

func TestServiceManagerPartialFailureQuotesCompleteRetry(t *testing.T) {
	serviceSandbox(t)
	dir := t.TempDir()
	saved := serviceSettings{
		Listen: "127.0.0.1:9995", TokenFile: filepath.Join(dir, "owner.token"),
		Database: filepath.Join(dir, "managed.db"), RequireHostTokens: true,
	}
	if err := saveServiceSettings(saved); err != nil {
		t.Fatal(err)
	}
	next := serviceSettings{
		Listen: "127.0.0.1:9994", TokenFile: filepath.Join(dir, "owner's $HOME & next.token"),
		Database: filepath.Join(dir, "my db.sqlite"),
	}
	mgrErr := errors.New("registered the service but readiness failed")
	var attempted [][]string
	hostService = func(_, _ string, argv []string) service.Manager {
		return testServiceInstaller{install: func() error {
			attempted = append(attempted, slices.Clone(argv[1:]))
			if len(attempted) == 1 {
				return mgrErr
			}
			return nil
		}}
	}

	installErr := installUserServiceSettings(t.Context(), next)
	if !errors.Is(installErr, errServiceInstallRecovery) || !errors.Is(installErr, mgrErr) ||
		errors.Is(installErr, errServiceSettingsUnpublished) {
		t.Fatalf("partial manager failure lost its category or cause: %v", installErr)
	}
	retry := []string{"iris", "service", "install", "--listen", next.Listen, "--token-file", next.TokenFile,
		"--db", next.Database, "--require-host-tokens=false"}
	quotedBase := `owner'"'"'s $HOME & next.token`
	if runtime.GOOS == "windows" {
		quotedBase = "owner''s $HOME & next.token"
	}
	message := installErr.Error()
	if !strings.HasSuffix(message, "\nRetry with "+shellCommand(retry, runtime.GOOS)) || !strings.Contains(message, quotedBase) {
		t.Fatalf("partial manager failure returned an unsafe or incomplete retry: %s", message)
	}
	if got, err := loadServiceSettings(); err != nil || got != saved {
		t.Fatalf("partial manager failure changed previous settings: %+v, %v", got, err)
	}
	capture(t, func() {
		if code := runService(retry[2:]); code != 0 {
			t.Fatal(code)
		}
	})
	if len(attempted) != 2 || !slices.Equal(attempted[0], attempted[1]) || !slices.Equal(attempted[1], serviceServeArgs(next)) {
		t.Fatalf("explicit retry did not reconstruct the attempted command: %v", attempted)
	}
	if got, err := loadServiceSettings(); err != nil || got != next {
		t.Fatalf("retry saved %+v, %v, want %+v", got, err, next)
	}
}

func TestAFlagOverridesTheInstalledSettings(t *testing.T) {
	argv := serviceSandbox(t)
	if err := saveServiceSettings(serviceSettings{Listen: "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	capture(t, func() {
		if code := runService([]string{"status", "--listen", "127.0.0.1:2"}); code != 0 {
			t.Fatal(code)
		}
	})
	if got := flagValue(*argv, "--listen"); got != "127.0.0.1:2" {
		t.Fatal(got)
	}
	if slices.Contains(*argv, "--require-host-tokens") {
		t.Fatalf("legacy settings added the enforcement startup flag: %v", *argv)
	}
}

func TestRelativePathsBecomeAbsolute(t *testing.T) {
	argv := serviceSandbox(t)
	t.Chdir(t.TempDir())
	capture(t, func() {
		if code := runService([]string{"install", "--db", "hub.db", "--token-file", "hub.token"}); code != 0 {
			t.Fatal(code)
		}
	})
	for _, name := range []string{"--db", "--token-file"} {
		if got := flagValue(*argv, name); !filepath.IsAbs(got) {
			t.Fatalf("%s saved as %q", name, got)
		}
	}
	saved, err := loadServiceSettings()
	if err != nil || !filepath.IsAbs(saved.Database) || !filepath.IsAbs(saved.TokenFile) {
		t.Fatalf("%+v %v", saved, err)
	}
}

func TestADefaultInstallStaysOnTheDefaults(t *testing.T) {
	serviceSandbox(t)
	cfg, err := config.Default()
	if err != nil {
		t.Fatal(err)
	}
	capture(t, func() {
		if code := runService([]string{"install"}); code != 0 {
			t.Fatal(code)
		}
	})
	saved, err := loadServiceSettings()
	if err != nil || saved != (serviceSettings{Listen: cfg.Listen, TokenFile: cfg.TokenFile, Database: cfg.Database}) {
		t.Fatalf("%+v %v", saved, err)
	}
}

func TestAFailedInstallRecordsNothing(t *testing.T) {
	serviceSandbox(t)
	hostService = func(string, string, []string) service.Manager {
		return scriptedService{err: errors.New("unit failed")}
	}
	capture(t, func() {
		if code := runService([]string{"install", "--listen", "127.0.0.1:1"}); code != 1 {
			t.Fatal(code)
		}
	})
	saved, err := loadServiceSettings()
	if err != nil || saved != (serviceSettings{}) {
		t.Fatalf("%+v %v", saved, err)
	}
}

func TestUnreadableSettingsStopTheCommand(t *testing.T) {
	serviceSandbox(t)
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errText := capture(t, func() {
		if code := runService([]string{"uninstall"}); code != 1 {
			t.Fatal(code)
		}
	})
	if !strings.Contains(errText, "service.json") {
		t.Fatal(errText)
	}
	// A directory there can neither be read nor replaced.
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(path, "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadServiceSettings(); err == nil {
		t.Fatal("read a directory")
	}
	if err = saveServiceSettings(serviceSettings{}); err == nil {
		t.Fatal("wrote over a directory")
	}
	if err = removeServiceSettings(); err == nil {
		t.Fatal("removed a directory with something in it")
	}
}

func TestAnInstallThatCannotRecordItsSettingsFails(t *testing.T) {
	serviceSandbox(t)
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	orig := hostService
	hostService = func(home, xdg string, argv []string) service.Manager {
		if err := os.MkdirAll(filepath.Join(path, "kept"), 0o700); err != nil {
			t.Fatal(err)
		}
		return orig(home, xdg, argv)
	}
	capture(t, func() {
		if code := runService([]string{"install"}); code != 1 {
			t.Fatal(code)
		}
	})
}

func TestUninstallReportsSettingsItCannotRemove(t *testing.T) {
	serviceSandbox(t)
	if err := saveServiceSettings(serviceSettings{}); err != nil {
		t.Fatal(err)
	}
	path, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("{}"), 0o400); err != nil {
		t.Fatal(err)
	}
	// Replace the file with a directory holding something, which Remove refuses,
	// after the read has already succeeded.
	orig := hostService
	hostService = func(home, xdg string, argv []string) service.Manager {
		_ = os.Remove(path)
		_ = os.MkdirAll(filepath.Join(path, "kept"), 0o700)
		return orig(home, xdg, argv)
	}
	capture(t, func() {
		if code := runService([]string{"uninstall"}); code != 1 {
			t.Fatal(code)
		}
	})
}

func TestSettingsWithoutAConfigDirectory(t *testing.T) {
	serviceSandbox(t)
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	if _, err := loadServiceSettings(); err == nil {
		t.Fatal("load")
	}
	if err := saveServiceSettings(serviceSettings{}); err == nil {
		t.Fatal("save")
	}
	if err := removeServiceSettings(); err == nil {
		t.Fatal("remove")
	}
}

func TestSettingsDirectoryThatCannotBeCreated(t *testing.T) {
	serviceSandbox(t)
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", file)
	t.Setenv("AppData", file)
	t.Setenv("HOME", file)
	if err := saveServiceSettings(serviceSettings{}); err == nil {
		t.Fatal("no error")
	}
}

func TestPathsThatCannotBeResolved(t *testing.T) {
	serviceSandbox(t)
	failing := func(name string) func(string) (string, error) {
		return func(p string) (string, error) {
			if strings.Contains(p, name) {
				return "", errors.New("cwd gone")
			}
			return p, nil
		}
	}
	for _, name := range []string{"hub.token", "hub.db"} {
		absPath = failing(name)
		if _, err := userServiceDB("", "", ""); err == nil {
			t.Fatal(name)
		}
	}
	if _, err := setupServiceSettings("", "", ""); err == nil {
		t.Fatal("install built a manager it could not")
	}
}

func TestUninstallWithoutSettingsIsFine(t *testing.T) {
	serviceSandbox(t)
	if err := removeServiceSettings(); err != nil {
		t.Fatal(err)
	}
}

// Without a home folder the service manager cannot be described, though the config folder
// can still be named (Linux and Windows allow that). Each command refuses rather than acting on
// a partial configuration, and install publishes no settings.
func TestServiceCommandsWithoutAHome(t *testing.T) {
	serviceSandbox(t)
	missing := errors.New("no home folder")
	original := serviceHomeDir
	serviceHomeDir = func() (string, error) { return "", missing }
	t.Cleanup(func() { serviceHomeDir = original })
	if _, err := userServiceWithSettings(serviceSettings{Listen: "127.0.0.1:1"}); !errors.Is(err, missing) {
		t.Fatalf("described a service without a home: %v", err)
	}
	dir := t.TempDir()
	if err := installUserServiceSettings(context.Background(), serviceSettings{Listen: "127.0.0.1:9994", TokenFile: filepath.Join(dir, "t"), Database: filepath.Join(dir, "db")}); !errors.Is(err, missing) {
		t.Fatalf("installed a service without a home: %v", err)
	}
	if path, err := serviceSettingsPath(); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("install published settings without a home: %v", err)
	}
	capture(t, func() {
		if code := runService([]string{"status"}); code != 1 {
			t.Fatalf("status without a home = %d", code)
		}
	})
}

// Without any config folder, a command that changes the service cannot take the settings lock.
func TestServiceCommandsWithoutAConfigDirectory(t *testing.T) {
	serviceSandbox(t)
	for _, key := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	_, stderr := capture(t, func() {
		if code := runService([]string{"start"}); code != 1 {
			t.Fatalf("start without a config folder = %d", code)
		}
	})
	if !strings.Contains(stderr, "lock") {
		t.Fatalf("start did not fail at the settings lock: %q", stderr)
	}
}

// A rename that fails while a reader holds service.json open succeeds once the reader lets go,
// and a rename that keeps failing gives up after the bounded number of attempts with its error.
func TestPublishServiceSettingsRetriesABriefRefusal(t *testing.T) {
	origRename, origPause := renameServiceSettings, pauseServiceSettings
	t.Cleanup(func() { renameServiceSettings, pauseServiceSettings = origRename, origPause })
	var pauses []time.Duration
	pauseServiceSettings = func(d time.Duration) { pauses = append(pauses, d) }
	busy := errors.New("in use by another process")
	for _, tc := range []struct {
		name      string
		failures  int
		wantErr   bool
		wantCalls int
	}{
		{"free", 0, false, 1},
		{"briefly held", 2, false, 3},
		{"held throughout", serviceSettingsPublishAttempts, true, serviceSettingsPublishAttempts},
	} {
		pauses = nil
		calls := 0
		renameServiceSettings = func(staged, path string) error {
			calls++
			if staged != "staged" || path != "service.json" {
				t.Fatalf("renamed %q to %q", staged, path)
			}
			if calls <= tc.failures {
				return busy
			}
			return nil
		}
		err := publishServiceSettingsWithRetry("staged", "service.json")
		if (err != nil) != tc.wantErr || tc.wantErr && !errors.Is(err, busy) || calls != tc.wantCalls || len(pauses) != calls-1 {
			t.Fatalf("%s: err %v, calls %d, pauses %v", tc.name, err, calls, pauses)
		}
		for _, d := range pauses {
			if d != serviceSettingsPublishPause {
				t.Fatalf("%s: paused %v", tc.name, d)
			}
		}
	}
}

// The real rename publishes the staged settings over the old ones.
func TestPublishServiceSettingsReplacesTheFile(t *testing.T) {
	dir := t.TempDir()
	staged, path := filepath.Join(dir, "staged"), filepath.Join(dir, "service.json")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishServiceSettingsWithRetry(staged, path); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "new" {
		t.Fatalf("published %q, %v", raw, err)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged file left behind: %v", err)
	}
}

func listenSecret(text string) bool {
	for _, frag := range []string{"us%zz", "p@ss", "w0rd", "zzer", "s3cret"} {
		if strings.Contains(text, frag) {
			return true
		}
	}
	return false
}

// A URL pasted into --listen is refused before settings are staged or the
// service manager is called. The error does not repeat the value.
func TestServiceInstallRefusesAURLPastedAsListen(t *testing.T) {
	argv := serviceSandbox(t)
	const pasted = "https://us%zzer:p@ss w0rd@127.0.0.1:7878/"
	dir := t.TempDir()
	tokenFile, db := filepath.Join(dir, "owner.token"), filepath.Join(dir, "hub.db")
	createServiceSettingsTemp = func(string, string) (*os.File, error) {
		t.Error("settings were staged")
		return nil, errors.New("staged")
	}
	for _, listen := range []string{pasted, "127.0.0.1:7878%40us%zzer:w0rd", "[s3cret]:7878", "127.0.0.1:65536"} {
		stdout, stderr := capture(t, func() {
			if code := dispatch([]string{"service", "install", "--listen", listen, "--token-file", tokenFile, "--db", db, "--require-host-tokens"}); code != 1 {
				t.Fatalf("install exit %d", code)
			}
		})
		if stdout != "" || stderr != config.ErrListen.Error()+"\n" {
			t.Fatal("install did not report the fixed listen error")
		}
	}
	if len(*argv) != 0 {
		t.Fatalf("manager was called: %v", *argv)
	}
	path, pathErr := serviceSettingsPath()
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	if raw, readErr := os.ReadFile(path); !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("settings published: %v %q", readErr, raw)
	}
	unit := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "iris.service")
	if raw, readErr := os.ReadFile(unit); !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("unit written: %v %q", readErr, raw)
	}
}

// Stop, status and uninstall name the installed service. An old listen value
// that is not an address must not block them. Start still refuses it.
func TestStopStatusAndUninstallIgnoreAnInvalidSavedListen(t *testing.T) {
	argv := serviceSandbox(t)
	const pasted = "https://us%zzer:p@ss w0rd@127.0.0.1:7878/"
	dir := t.TempDir()
	settings := serviceSettings{Listen: pasted, TokenFile: filepath.Join(dir, "owner.token"), Database: filepath.Join(dir, "hub.db")}
	if err := saveServiceSettings(settings); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"stop", "status", "uninstall"} {
		*argv = nil
		stdout, stderr := capture(t, func() {
			if code := runService([]string{verb}); code != 0 {
				t.Fatalf("%s exit %d", verb, code)
			}
		})
		if listenSecret(stdout+stderr) || len(*argv) == 0 {
			t.Fatalf("%s argv %v stdout %q stderr %q", verb, *argv, stdout, stderr)
		}
	}
	if err := saveServiceSettings(settings); err != nil {
		t.Fatal(err)
	}
	*argv = nil
	stdout, stderr := capture(t, func() {
		if code := runService([]string{"start"}); code != 1 {
			t.Fatalf("start exit %d", code)
		}
	})
	if listenSecret(stdout+stderr) || len(*argv) != 0 || !strings.Contains(stderr, config.ErrListen.Error()) {
		t.Fatalf("start argv %v stdout %q stderr %q", *argv, stdout, stderr)
	}
}

func TestInstallNamesAHubItMayLeaveRunningOnWindows(t *testing.T) {
	saved := serviceSettings{Listen: "127.0.0.1:7878", Database: `C:\old dir\hub.db`}
	moved := serviceSettings{Listen: "127.0.0.1:7979", Database: `C:\new\hub.db`}
	for _, tc := range []struct {
		name        string
		saved, next serviceSettings
		goos, want  string
	}{
		{"database and address change", saved, moved, "windows", "A hub with the previous database may still run on 127.0.0.1:7878. Stop it with iris service stop --db 'C:\\old dir\\hub.db'\n"},
		{"same address", saved, serviceSettings{Listen: saved.Listen, Database: moved.Database}, "windows", ""},
		{"same database in another case", saved, serviceSettings{Listen: moved.Listen, Database: `c:\OLD dir\hub.db`}, "windows", ""},
		{"first install", serviceSettings{}, moved, "windows", ""},
		{"the service manager replaces the old hub", saved, moved, "linux", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			printOldHub(&out, tc.saved, tc.next, tc.goos)
			if out.String() != tc.want {
				t.Fatalf("got %q, want %q", out.String(), tc.want)
			}
		})
	}
}

func TestServiceReinstallStagesSettingsBeforeRestartAndReportsFailure(t *testing.T) {
	serviceSandbox(t)
	dir := t.TempDir()
	db, token := filepath.Join(dir, "hub.db"), filepath.Join(dir, "owner.token")
	capture(t, func() {
		if code := runService([]string{"install", "--listen", "127.0.0.1:9991", "--db", db, "--token-file", token}); code != 0 {
			t.Fatalf("initial install exit %d", code)
		}
	})
	settingsPath, err := serviceSettingsPath()
	if err != nil {
		t.Fatal(err)
	}

	var installArgv []string
	hostService = func(_, _ string, argv []string) service.Manager {
		installArgv = slices.Clone(argv)
		return testServiceInstaller{install: func() error {
			// During restart, service.json keeps the previous settings while the complete
			// new settings are already staged beside it for atomic publication.
			current, err := loadServiceSettings()
			if err != nil || current.RequireHostTokens {
				t.Errorf("service.json changed before restart completed: %+v (%v)", current, err)
			}
			staged, err := filepath.Glob(filepath.Join(filepath.Dir(settingsPath), ".service-*.json"))
			if err != nil || len(staged) != 1 {
				t.Errorf("expected one staged settings file before restart, got %v (%v)", staged, err)
				return nil
			}
			raw, err := os.ReadFile(staged[0])
			if err != nil || !strings.Contains(string(raw), `"require_host_tokens":true`) {
				t.Errorf("staged settings incomplete before restart: %q (%v)", raw, err)
			}
			return nil
		}}
	}
	stdout, stderr := capture(t, func() {
		if code := runService([]string{"install", "--require-host-tokens"}); code != 0 {
			t.Fatalf("reinstall exit %d", code)
		}
	})
	if stdout != "installed\n" || stderr != "" {
		t.Fatalf("reinstall stdout=%q stderr=%q", stdout, stderr)
	}
	if !slices.Contains(installArgv, "--require-host-tokens") {
		t.Fatalf("restart argv omitted --require-host-tokens: %v", installArgv)
	}
	saved, err := loadServiceSettings()
	if err != nil || !saved.RequireHostTokens || saved.Listen != "127.0.0.1:9991" {
		t.Fatalf("published settings = %+v (%v)", saved, err)
	}

	// A failed reinstall prints no "installed", reports the error and recovery command,
	// and preserves the previously published settings.
	foreignErr := errors.New("another hub is already answering on this address and is not managed by this service; stop that hub and run iris service install again")
	hostService = func(string, string, []string) service.Manager {
		return scriptedService{err: foreignErr}
	}
	stdout, stderr = capture(t, func() {
		if code := runService([]string{"install", "--require-host-tokens=false"}); code != 1 {
			t.Fatalf("failed reinstall exit %d", code)
		}
	})
	if stdout != "" || !strings.Contains(stderr, foreignErr.Error()) || !strings.Contains(stderr, "Retry with iris service install") {
		t.Fatalf("failed reinstall stdout=%q stderr=%q", stdout, stderr)
	}
	saved, err = loadServiceSettings()
	if err != nil || !saved.RequireHostTokens {
		t.Fatalf("failed reinstall modified service.json: %+v (%v)", saved, err)
	}
}
