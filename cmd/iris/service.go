package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/service"
	"github.com/mateusz-klatt/iris/internal/store"
)

// hostService is the process boundary for the user service manager.
var hostService = service.Host

// absPath is the process boundary for making the service binary absolute.
var absPath = filepath.Abs

var (
	errMalformedServiceSettings   = errors.New("invalid service settings")
	errServiceInstallRecovery     = errors.New("managed service install needs a retry")
	errServiceSettingsUnpublished = errors.New("service installed but its settings could not be published")
	createServiceSettingsTemp     = os.CreateTemp
	publishServiceSettings        = publishServiceSettingsWithRetry
	renameServiceSettings         = os.Rename
	pauseServiceSettings          = time.Sleep
	serviceHomeDir                = os.UserHomeDir
)

// A reader that does not take the settings lock, such as status, can hold service.json open
// while install publishes it. On Windows that makes the rename fail with a sharing violation
// until the reader closes the file, which takes milliseconds. The rename is retried a bounded
// number of times on every error; one that persists, such as a permission refusal, still ends
// in the recovery message after about half a second.
const (
	serviceSettingsPublishAttempts = 6
	serviceSettingsPublishPause    = 100 * time.Millisecond
)

func publishServiceSettingsWithRetry(staged, path string) error {
	err := renameServiceSettings(staged, path)
	for attempt := 1; err != nil && attempt < serviceSettingsPublishAttempts; attempt++ {
		pauseServiceSettings(serviceSettingsPublishPause)
		err = renameServiceSettings(staged, path)
	}
	return err
}

func runService(args []string) int {
	if len(args) == 0 || (args[0] != "install" && args[0] != "uninstall" && args[0] != "status" && args[0] != "start" && args[0] != "stop") {
		fmt.Fprintln(os.Stderr, "usage: iris service install|uninstall|status|start|stop")
		return 2
	}
	fs := flag.NewFlagSet("service", flag.ContinueOnError)
	listen := fs.String("listen", "", "hub listen address")
	token := fs.String("token-file", "", "owner-only bearer token file")
	db := fs.String("db", "", "database file")
	requireHostTokens := fs.Bool("require-host-tokens", false, "start the hub with host-bound token enforcement")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return 2
	}
	modeSpecified := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "require-host-tokens" {
			modeSpecified = true
		}
	})
	install := args[0] == "install"
	completeInstall := install && modeSpecified && *listen != "" && *token != "" && *db != ""
	if args[0] != "status" {
		unlock, err := lockServiceSettings()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer unlock()
	}
	saved, err := loadServiceSettings()
	if err != nil && (!completeInstall || !errors.Is(err, errMalformedServiceSettings)) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if !install && modeSpecified && *requireHostTokens != saved.RequireHostTokens {
		fmt.Fprintln(os.Stderr, "host-token startup setting differs from the installed service. Use iris service install with the desired --require-host-tokens value.")
		return 1
	}
	settings := serviceSettings{
		Listen:            first(*listen, saved.Listen),
		TokenFile:         first(*token, saved.TokenFile),
		Database:          first(*db, saved.Database),
		RequireHostTokens: saved.RequireHostTokens,
	}
	if modeSpecified {
		settings.RequireHostTokens = *requireHostTokens
	}
	settings, err = effectiveServiceSettings(settings)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx := context.Background()
	// Install and start use the listen address. Stop, status and uninstall name the
	// service, so an old invalid address must not block them.
	if install || args[0] == "start" {
		if err := config.CheckListen(settings.Listen); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	if install {
		if err := installUserServiceSettings(ctx, settings); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("installed")
		printOldHub(os.Stdout, saved, settings, runtime.GOOS)
		return 0
	}
	mgr, err := userServiceWithSettings(settings)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "start":
		if err := mgr.Start(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "stop":
		if err := mgr.Stop(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "uninstall":
		if err := mgr.Uninstall(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := removeServiceSettings(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("uninstalled")
	case "status":
		st, err := mgr.Status(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("installed: %v\nactive: %v\n", st.Installed, st.Active)
		if st.Detail != "" {
			fmt.Println(st.Detail)
		}
		return statusExit(st)
	}
	return 0
}

// statusExit follows systemctl and LSB, so that scripts can tell the states
// apart on every OS: 0 running, 3 installed but not running, 4 not installed.
// A status that could not be read at all is 1, as for the other commands.
func statusExit(st service.Status) int {
	switch {
	case !st.Installed:
		return 4
	case !st.Active:
		return 3
	}
	return 0
}

// serviceSettings persist the managed service command line for reinstalls and lifecycle commands.
type serviceSettings struct {
	Listen            string `json:"listen,omitempty"`
	TokenFile         string `json:"token_file,omitempty"`
	Database          string `json:"database,omitempty"`
	RequireHostTokens bool   `json:"require_host_tokens,omitempty"`
}

func serviceSettingsPath() (string, error) {
	cfg, err := config.Default()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cfg.TokenFile), "service.json"), nil
}

func lockServiceSettings() (func(), error) {
	path, err := serviceSettingsPath()
	var unlock func()
	if err == nil {
		unlock, err = service.LockConfiguration(path)
	}
	if err != nil {
		return nil, fmt.Errorf("lock service settings: %w", err)
	}
	return unlock, nil
}

func loadServiceSettings() (serviceSettings, error) {
	saved, _, err := readServiceSettings()
	return saved, err
}

func readServiceSettings() (serviceSettings, bool, error) {
	path, err := serviceSettingsPath()
	if err != nil {
		return serviceSettings{}, false, err
	}
	raw, err := service.ReadConfiguration(path)
	if errors.Is(err, os.ErrNotExist) {
		return serviceSettings{}, false, nil
	}
	if err != nil {
		return serviceSettings{}, false, err
	}
	var saved *serviceSettings
	if err = json.Unmarshal(raw, &saved); err != nil || saved == nil {
		return serviceSettings{}, false, fmt.Errorf("read %s: %w", path, errMalformedServiceSettings)
	}
	return *saved, true, nil
}

func stageServiceSettings(saved serviceSettings) (string, string, error) {
	path, err := serviceSettingsPath()
	if err != nil {
		return "", "", err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", "", err
	}
	temp, err := createServiceSettingsTemp(filepath.Dir(path), ".service-*.json")
	if err != nil {
		return "", "", err
	}
	raw, _ := json.Marshal(saved) // strings and booleans always encode
	if err = config.OwnerOnly(temp.Name()); err == nil {
		_, err = temp.Write(raw)
	}
	if err == nil {
		err = temp.Sync()
	}
	if err = errors.Join(err, temp.Close()); err != nil {
		_ = os.Remove(temp.Name())
		return "", "", err
	}
	return path, temp.Name(), nil
}

func removeServiceSettings() error {
	path, err := serviceSettingsPath()
	if err != nil {
		return err
	}
	if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type setupServicePlan struct {
	settings  serviceSettings
	saved     serviceSettings
	installed bool
	// enroll is whether setup gets this computer a token from the hub: the client has none, and the
	// owner's is in another file.
	enroll bool
}

// setupServiceSettings retains the saved snapshot for confirmation-time
// comparison. A saved empty token_file names the legacy service's default owner file.
func setupServiceSettings(listen, clientTokenFile, database string) (setupServicePlan, error) {
	saved, installed, err := readServiceSettings()
	if err != nil {
		return setupServicePlan{}, err
	}
	settings := saved
	settings.Listen = first(listen, saved.Listen)
	settings.Database = first(database, saved.Database)
	if !installed {
		settings.TokenFile, settings.RequireHostTokens = newServiceOwner(clientTokenFile, settings.Database)
	}
	settings, err = effectiveServiceSettings(settings)
	if err != nil {
		return setupServicePlan{}, err
	}
	enroll := tokenMissing(clientTokenFile) && !sameFile(settings.TokenFile, clientTokenFile)
	return setupServicePlan{settings: settings, saved: saved, installed: installed, enroll: enroll}, nil
}

// newServiceOwner chooses the owner's token file for a service that isn't installed yet, and whether
// its hub starts enforced (ADR 040). Only a new hub does: it has no database, and the client has no
// token for it. If the hub has run before, the client's token can be the only one that opens its
// database, so the service shares that file. An owner.token that is there is used again. It can be
// from a first start that failed, so it alone doesn't make the hub an old one. If the host-tokens
// marker beside it is enforced or unreadable, setup keeps RequireHostTokens true.
func newServiceOwner(clientTokenFile, database string) (string, bool) {
	cfg, _ := config.Default() // the caller has just found service.json in the same directory
	dir := filepath.Dir(cfg.TokenFile)
	owner := filepath.Join(dir, config.OwnerTokenName)
	_, err := os.Lstat(first(database, cfg.Database))
	isNew := errors.Is(err, os.ErrNotExist) && tokenMissing(clientTokenFile) && !sameFile(owner, clientTokenFile)
	if isNew {
		return owner, true
	}
	if cfg.TokenFile == owner {
		enforced, err := store.HostTokenMarkerEnforced(filepath.Join(dir, "host-tokens"))
		return owner, err != nil || enforced
	}
	return clientTokenFile, false
}

// installUserServiceSettings takes a resolved command while the caller holds
// the settings lock. Publication follows a successful manager install.
func installUserServiceSettings(ctx context.Context, settings serviceSettings) error {
	path, staged, err := stageServiceSettings(settings)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged) }()
	mgr, err := userServiceWithSettings(settings)
	if err != nil {
		return err
	}
	if err = mgr.Install(ctx); err != nil {
		return serviceInstallRecovery(settings, err)
	}
	if err := publishServiceSettings(staged, path); err != nil {
		return serviceInstallRecovery(settings, fmt.Errorf("%w: %w", errServiceSettingsUnpublished, err))
	}
	return nil
}

// printOldHub names a hub that an install on Windows may leave running. The managed hub is found
// there beside its database, so a new database and a new address together hide the old one.
func printOldHub(w io.Writer, saved, settings serviceSettings, goos string) {
	if goos != "windows" || saved.Database == "" || strings.EqualFold(saved.Database, settings.Database) || saved.Listen == settings.Listen {
		return
	}
	stop := shellCommand([]string{"iris", "service", "stop", "--db", saved.Database}, goos)
	_, _ = fmt.Fprintf(w, "A hub with the previous database may still run on %s. Stop it with %s\n", saved.Listen, stop)
}

func serviceInstallRecovery(settings serviceSettings, err error) error {
	args := []string{"iris", "service", "install", "--listen", settings.Listen, "--token-file", settings.TokenFile,
		"--db", settings.Database, "--require-host-tokens=" + strconv.FormatBool(settings.RequireHostTokens)}
	return fmt.Errorf("%w: %w\nRetry with %s", errServiceInstallRecovery, err, shellCommand(args, runtime.GOOS))
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// userService builds the per-user manager. listen and tokenFile override the
// defaults from config when setup points the hub at a specific loopback URL.
func userService(listen, tokenFile string) (service.Manager, error) {
	return userServiceDB(listen, tokenFile, "")
}

// serviceBinary prefers iris on PATH, which survives an upgrade. A Windows logon can
// start the autostart command before PATH is complete, so the running binary is the
// fallback, not a failure.
func serviceBinary(look func(string) (string, error), self func() (string, error)) (string, error) {
	if bin, err := look("iris"); err == nil {
		return absPath(bin)
	}
	return self()
}

func userServiceDB(listen, tokenFile, database string) (service.Manager, error) {
	settings, err := effectiveServiceSettings(serviceSettings{Listen: listen, TokenFile: tokenFile, Database: database})
	if err != nil {
		return nil, err
	}
	return userServiceWithSettings(settings)
}

func effectiveServiceSettings(settings serviceSettings) (serviceSettings, error) {
	cfg, err := config.Default()
	if err != nil {
		return serviceSettings{}, err
	}
	settings.Listen = first(settings.Listen, cfg.Listen)
	// The autostart command runs from another directory.
	if settings.TokenFile, err = absPath(first(settings.TokenFile, cfg.TokenFile)); err != nil {
		return serviceSettings{}, err
	}
	if settings.Database, err = absPath(first(settings.Database, cfg.Database)); err != nil {
		return serviceSettings{}, err
	}
	return settings, nil
}

func serviceServeArgs(settings serviceSettings) []string {
	argv := []string{"serve", "--listen", settings.Listen, "--token-file", settings.TokenFile, "--db", settings.Database}
	if settings.RequireHostTokens {
		argv = append(argv, "--require-host-tokens")
	}
	return argv
}

func userServiceWithSettings(settings serviceSettings) (service.Manager, error) {
	bin, err := serviceBinary(exec.LookPath, os.Executable)
	home, homeErr := serviceHomeDir()
	if err = errors.Join(err, homeErr); err != nil {
		return nil, err
	}
	return hostService(home, os.Getenv("XDG_CONFIG_HOME"), append([]string{bin}, serviceServeArgs(settings)...)), nil
}
