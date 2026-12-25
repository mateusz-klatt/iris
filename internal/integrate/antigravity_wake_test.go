package integrate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/config"
)

func TestAntigravityWakeDefaultOnThreeStateNoCommandAllowRuleAndRemove(t *testing.T) {
	l := testLayout(t)
	c, _ := ByName(Antigravity)
	configDir, err := l.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(configDir, antigravityWakeFile)

	// Before Install, AntigravityWake is false (missing marker is unconfigured).
	if enabled, err := AntigravityWake(l); err != nil || enabled {
		t.Fatalf("before install: enabled=%v err=%v", enabled, err)
	}

	// Fresh plain Install writes "default\n" (no explicit choice, wake active), has zero drift,
	// and never writes a command(...) allow rule to settings.json.
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	enabled, err := AntigravityWake(l)
	if err != nil || !enabled {
		t.Fatalf("fresh install: enabled=%v err=%v", enabled, err)
	}
	if got := string(mustRead(t, markerPath)); got != "default\n" {
		t.Fatalf("fresh install marker = %q, want default", got)
	}
	if drifted, err := l.Drift(c); err != nil || len(drifted) != 0 {
		t.Fatalf("drift after fresh install = %v, %v", drifted, err)
	}
	settingsPath, err := AgySettings(l)
	if err != nil {
		t.Fatal(err)
	}
	settingsText := string(mustRead(t, settingsPath))
	if strings.Contains(settingsText, "command(") || !strings.Contains(settingsText, AgyAllowRule) {
		t.Fatalf("unexpected settings.json:\n%s", settingsText)
	}

	// An older pre-default-on installation without antigravity-wake maps to "no choice":
	// Drift flags the missing marker, and plain re-install writes "default\n" turning wake on.
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	if drifted, err := l.Drift(c); err != nil || len(drifted) != 1 || drifted[0] != markerPath {
		t.Fatalf("drift with missing marker = %v, %v", drifted, err)
	}
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if got := string(mustRead(t, markerPath)); got != "default\n" {
		t.Fatalf("re-install from missing marker = %q, want default", got)
	}

	// Explicit --wake writes "on\n" (distinct from "default\n"), has zero drift, and survives plain Install.
	if err := InstallAntigravityWake(l, true); err != nil {
		t.Fatal(err)
	}
	if enabled, err = AntigravityWake(l); err != nil || !enabled {
		t.Fatalf("--wake: enabled=%v err=%v", enabled, err)
	}
	if got := string(mustRead(t, markerPath)); got != "on\n" {
		t.Fatalf("--wake marker = %q, want on", got)
	}
	if drifted, err := l.Drift(c); err != nil || len(drifted) != 0 {
		t.Fatalf("drift with explicit on = %v, %v", drifted, err)
	}
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if got := string(mustRead(t, markerPath)); got != "on\n" {
		t.Fatalf("plain reinstall overwrote explicit on: %q", got)
	}

	// Explicit --no-wake writes "off\n", has zero drift, and survives plain Install.
	if err := InstallAntigravityWake(l, false); err != nil {
		t.Fatal(err)
	}
	if enabled, err = AntigravityWake(l); err != nil || enabled {
		t.Fatalf("--no-wake: enabled=%v err=%v", enabled, err)
	}
	if got := string(mustRead(t, markerPath)); got != "off\n" {
		t.Fatalf("--no-wake marker = %q, want off", got)
	}
	if drifted, err := l.Drift(c); err != nil || len(drifted) != 0 {
		t.Fatalf("drift with explicit off = %v, %v", drifted, err)
	}
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if enabled, err = AntigravityWake(l); err != nil || enabled {
		t.Fatalf("plain reinstall cleared off: enabled=%v err=%v", enabled, err)
	}
	if got := string(mustRead(t, markerPath)); got != "off\n" {
		t.Fatalf("plain reinstall overwrote explicit off: %q", got)
	}

	// Unrecognized text in antigravity-wake fails closed on AntigravityWake, is reported as
	// ErrBroken by plain Install and Drift rather than silently overwritten, and is preserved on Remove.
	if err := os.WriteFile(markerPath, []byte("custom-user-note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if enabled, err = AntigravityWake(l); err != nil || enabled {
		t.Fatalf("unrecognized marker: enabled=%v err=%v", enabled, err)
	}
	if err := c.Install(l, nil); !errors.Is(err, ErrBroken) {
		t.Fatalf("plain install on unrecognized marker = %v, want ErrBroken", err)
	}
	if _, err := l.Drift(c); !errors.Is(err, ErrBroken) {
		t.Fatalf("Drift on unrecognized marker = %v, want ErrBroken", err)
	}
	if err := c.Remove(l, nil); err != nil {
		t.Fatal(err)
	}
	if got := string(mustRead(t, markerPath)); got != "custom-user-note\n" {
		t.Fatalf("Remove altered user text in wake marker: %q", got)
	}
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}

	// Remove deletes Iris's "default\n" wake marker alongside hooks, MCP entry and mcp(iris/*).
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(l, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove kept default wake marker: %v", err)
	}
}

func TestAntigravityConfigDirVariantsAndErrors(t *testing.T) {
	home := t.TempDir()
	// IRIS_TOKEN_FILE wins.
	tokLayout := Layout{Home: home, Getenv: func(k string) string {
		if k == "IRIS_TOKEN_FILE" {
			return filepath.Join(home, "custom-cfg", "hub.token")
		}
		return ""
	}}
	if got, err := tokLayout.IrisConfigDir(); err != nil || got != filepath.Join(home, "custom-cfg") {
		t.Fatalf("IRIS_TOKEN_FILE = %q, %v", got, err)
	}
	// Windows with APPDATA vs fallback under Home.
	winEnv := Layout{Home: home, GOOS: "windows", Getenv: func(k string) string {
		if k == "APPDATA" {
			return filepath.Join(home, "WinAppData")
		}
		return ""
	}}
	if got, err := winEnv.IrisConfigDir(); err != nil || got != filepath.Join(home, "WinAppData", "iris") {
		t.Fatalf("windows APPDATA = %q, %v", got, err)
	}
	winFallback := Layout{Home: home, GOOS: "windows", Getenv: func(string) string { return "" }}
	if got, err := winFallback.IrisConfigDir(); err != nil || got != filepath.Join(home, "AppData", "Roaming", "iris") {
		t.Fatalf("windows fallback = %q, %v", got, err)
	}
	// macOS.
	macLayout := Layout{Home: home, GOOS: "darwin", Getenv: func(string) string { return "" }}
	if got, err := macLayout.IrisConfigDir(); err != nil || got != filepath.Join(home, "Library", "Application Support", "iris") {
		t.Fatalf("darwin = %q, %v", got, err)
	}
	// Linux XDG_CONFIG_HOME.
	xdgLayout := Layout{Home: home, GOOS: "linux", Getenv: func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return filepath.Join(home, "xdg")
		}
		return ""
	}}
	if got, err := xdgLayout.IrisConfigDir(); err != nil || got != filepath.Join(home, "xdg", "iris") {
		t.Fatalf("XDG = %q, %v", got, err)
	}

	// Homeless / broken files / unreadable marker errors.
	nowhere := homeless(t)
	if err := InstallAntigravityWake(nowhere, true); err == nil {
		t.Fatal("InstallAntigravityWake without home succeeded")
	}
	if _, err := AntigravityWake(nowhere); err == nil {
		t.Fatal("AntigravityWake without home succeeded")
	}

	brokenInstall := testLayout(t)
	files, _ := (antigravityClient{}).Files(brokenInstall)
	if err := os.MkdirAll(files[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravityWake(brokenInstall, true); err == nil {
		t.Fatal("broken hooks.json install succeeded")
	}

	badMarker := testLayout(t)
	cfgDir, _ := badMarker.IrisConfigDir()
	if err := os.MkdirAll(filepath.Join(cfgDir, antigravityWakeFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravityWake(badMarker, true); err == nil {
		t.Fatal("directory at wake marker path succeeded on update")
	}
	if _, err := AntigravityWake(badMarker); err == nil {
		t.Fatal("directory at wake marker path succeeded on read")
	}
}

func TestAntigravityConfigDirSplitAndPinnedFallback(t *testing.T) {
	c, _ := ByName(Antigravity)

	// 1. Default PinnedConfigDir (nil seam -> hubclient.PinnedConfigDir) refuses --wake when Layout.Home is a temp dir, naming both paths without writing files.
	tempHome := t.TempDir()
	defaultPinned := Layout{
		Home:     tempHome,
		StateDir: filepath.Join(tempHome, "state"),
		Getenv:   func(string) string { return "" },
		GOOS:     "linux",
	}
	wantEnvCfg := filepath.Join(tempHome, ".config", "iris")
	err := InstallAntigravityWake(defaultPinned, true)
	if err == nil || !strings.Contains(err.Error(), wantEnvCfg) {
		t.Fatalf("expected split-dir refusal naming %q, got %v", wantEnvCfg, err)
	}
	if _, statErr := os.Stat(wantEnvCfg); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("refused --wake created %s: %v", wantEnvCfg, statErr)
	}

	// 2. PinnedConfigDir error fails closed on --wake, --no-wake and --remove.
	pinErrLayout := testLayout(t)
	pinErrLayout.PinnedConfigDir = func() (string, error) { return "", errors.New("pinned lookup failed") }
	if err := InstallAntigravityWake(pinErrLayout, true); err == nil || !strings.Contains(err.Error(), "pinned lookup failed") {
		t.Fatalf("--wake pinnedErr = %v", err)
	}
	if err := InstallAntigravityWake(pinErrLayout, false); err == nil || !strings.Contains(err.Error(), "pinned lookup failed") {
		t.Fatalf("--no-wake pinnedErr = %v", err)
	}
	if err := c.Remove(pinErrLayout, nil); err == nil || !strings.Contains(err.Error(), "pinned lookup failed") {
		t.Fatalf("--remove pinnedErr = %v", err)
	}

	// 3. Windows case-insensitive config dir equality succeeds on --wake.
	winHome := t.TempDir()
	winCfg := filepath.Join(winHome, "AppData", "Roaming", "iris")
	winLayout := testLayout(t)
	winLayout.Home = winHome
	winLayout.StateDir = filepath.Join(winHome, "state")
	winLayout.GOOS = "windows"
	winLayout.PinnedConfigDir = func() (string, error) { return strings.ToUpper(winCfg), nil }
	if err := InstallAntigravityWake(winLayout, true); err != nil {
		t.Fatalf("windows case-insensitive --wake failed: %v", err)
	}

	// 4. Split directories: plain Install installs client files without writing a wake marker,
	// --wake refuses naming both paths, and --no-wake and --remove both write "off\n" to pinnedDir idempotently.
	pinnedDir := filepath.Join(t.TempDir(), "pinned-iris")
	if err := os.MkdirAll(pinnedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pinnedDir, antigravityWakeFile), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	splitLayout := testLayout(t)
	splitCfg, _ := splitLayout.IrisConfigDir()
	splitLayout.PinnedConfigDir = func() (string, error) { return pinnedDir, nil }

	if err := c.Install(splitLayout, nil); err != nil {
		t.Fatalf("split plain Install failed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(splitCfg, antigravityWakeFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("split plain Install wrote wake marker in %s: %v", splitCfg, statErr)
	}

	err = InstallAntigravityWake(splitLayout, true)
	if err == nil || !strings.Contains(err.Error(), pinnedDir) || !strings.Contains(err.Error(), splitCfg) {
		t.Fatalf("split --wake error must name both %q and %q, got %v", pinnedDir, splitCfg, err)
	}

	for i := 0; i < 2; i++ {
		if err := InstallAntigravityWake(splitLayout, false); err != nil {
			t.Fatalf("split --no-wake pass %d: %v", i, err)
		}
	}
	if got := string(mustRead(t, filepath.Join(pinnedDir, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("pinned marker after split --no-wake = %q", got)
	}
	if got := string(mustRead(t, filepath.Join(splitCfg, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("env marker after split --no-wake = %q", got)
	}

	// Re-seed pinned marker to "on\n" and verify split --remove also writes "off\n" to pinnedDir idempotently.
	if err := os.WriteFile(filepath.Join(pinnedDir, antigravityWakeFile), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := c.Remove(splitLayout, nil); err != nil {
			t.Fatalf("split --remove pass %d: %v", i, err)
		}
	}
	if got := string(mustRead(t, filepath.Join(pinnedDir, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("pinned marker after split --remove = %q", got)
	}

	// 5. Same configDir with a separate StateDir (where unwire did not track antigravity-wake)
	// still turns both "on" and "default" to "off\n" on Remove.
	for _, untracked := range []string{"on\n", "default\n"} {
		samePinned := testLayout(t)
		sameCfg, _ := samePinned.IrisConfigDir()
		if err := os.MkdirAll(sameCfg, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sameCfg, antigravityWakeFile), []byte(untracked), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Remove(samePinned, nil); err != nil {
			t.Fatalf("same-dir untracked %q Remove: %v", untracked, err)
		}
		if got := string(mustRead(t, filepath.Join(sameCfg, antigravityWakeFile))); got != "off\n" {
			t.Fatalf("same-dir untracked %q after Remove = %q", untracked, got)
		}
	}
	samePinned := testLayout(t)

	// 6. Homeless --no-wake and --remove still disable pinnedDir while returning the IrisConfigDir error on --no-wake;
	// broken Install on split --no-wake and non-regular pinned marker path also return errors cleanly.
	if err := os.WriteFile(filepath.Join(pinnedDir, antigravityWakeFile), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	homelessPinned := homeless(t)
	homelessPinned.PinnedConfigDir = func() (string, error) { return pinnedDir, nil }
	if err := InstallAntigravityWake(homelessPinned, false); err == nil {
		t.Fatal("homeless --no-wake succeeded")
	}
	if got := string(mustRead(t, filepath.Join(pinnedDir, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("homeless --no-wake did not disable pinned marker: %q", got)
	}
	if err := os.WriteFile(filepath.Join(pinnedDir, antigravityWakeFile), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(homelessPinned, nil); err == nil {
		t.Fatal("homeless Remove succeeded without state dir")
	}
	if got := string(mustRead(t, filepath.Join(pinnedDir, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("homeless Remove did not disable pinned marker: %q", got)
	}
	if dirs, err := AntigravityConfigDirs(homelessPinned); err == nil || len(dirs) != 1 || dirs[0] != pinnedDir {
		t.Fatalf("AntigravityConfigDirs(homelessPinned) = %v, %v", dirs, err)
	}
	if dirs, err := AntigravityConfigDirs(splitLayout); err != nil || len(dirs) != 2 {
		t.Fatalf("AntigravityConfigDirs(splitLayout) = %v, %v", dirs, err)
	}
	if dirs, err := AntigravityConfigDirs(samePinned); err != nil || len(dirs) != 1 {
		t.Fatalf("AntigravityConfigDirs(samePinned) = %v, %v", dirs, err)
	}

	brokenNoWake := testLayout(t)
	brokenNoWake.PinnedConfigDir = func() (string, error) { return pinnedDir, nil }
	brokenFiles, _ := c.Files(brokenNoWake)
	if err := os.MkdirAll(brokenFiles[0], 0o700); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravityWake(brokenNoWake, false); err == nil {
		t.Fatal("broken hooks.json --no-wake succeeded")
	}

	badPinnedDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badPinnedDir, antigravityWakeFile), 0o700); err != nil {
		t.Fatal(err)
	}
	badPinnedLayout := testLayout(t)
	badPinnedLayout.PinnedConfigDir = func() (string, error) { return badPinnedDir, nil }
	if err := InstallAntigravityWake(badPinnedLayout, false); err == nil {
		t.Fatal("directory at pinned marker path succeeded on --no-wake")
	}
}

func TestAntigravityNilPinnedInjectionIsolatesRemoveAndNoWake(t *testing.T) {
	c, _ := ByName(Antigravity)
	isolatedPinned, err := config.PinnedDir()
	if err != nil || !strings.HasPrefix(filepath.Clean(isolatedPinned), filepath.Clean(os.TempDir())) {
		t.Fatalf("TestMain PinnedDir = %q, %v (temp %q)", isolatedPinned, err, os.TempDir())
	}
	if err := os.MkdirAll(isolatedPinned, 0o700); err != nil {
		t.Fatal(err)
	}

	outsideAccount := filepath.Join(t.TempDir(), "outside-account-iris")
	if err := os.MkdirAll(outsideAccount, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideMarker := filepath.Join(outsideAccount, antigravityWakeFile)
	if err := os.WriteFile(outsideMarker, []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(outsideMarker)
	if err != nil {
		t.Fatal(err)
	}

	seedIsolatedOn := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(isolatedPinned, antigravityWakeFile), []byte("on\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	assertIsolatedOffAndOutsideUntouched := func(step string) {
		t.Helper()
		if got := string(mustRead(t, filepath.Join(isolatedPinned, antigravityWakeFile))); got != "off\n" {
			t.Fatalf("%s: isolated marker = %q, want off", step, got)
		}
		afterInfo, statErr := os.Stat(outsideMarker)
		if statErr != nil || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || string(mustRead(t, outsideMarker)) != "on\n" {
			t.Fatalf("%s: outside account marker changed (%v, mtime %v -> %v)", step, statErr, beforeInfo.ModTime(), afterInfo.ModTime())
		}
	}

	// 1. Homeless Layout with nil PinnedConfigDir on --no-wake and Remove touches only TestMain's isolatedPinned.
	seedIsolatedOn()
	if err := InstallAntigravityWake(homeless(t), false); err == nil {
		t.Fatal("homeless --no-wake succeeded")
	}
	assertIsolatedOffAndOutsideUntouched("homeless --no-wake")

	seedIsolatedOn()
	if err := c.Remove(homeless(t), nil); err == nil {
		t.Fatal("homeless Remove succeeded")
	}
	assertIsolatedOffAndOutsideUntouched("homeless Remove")

	// 2. Normal temp-Home Layout with nil PinnedConfigDir on --no-wake and Remove touches only tempHome and isolatedPinned.
	tempHome := t.TempDir()
	nilPinnedLayout := Layout{
		Home:     tempHome,
		StateDir: filepath.Join(tempHome, "state"),
		Getenv:   func(string) string { return "" },
		GOOS:     "linux",
		LookPath: func(name string) (string, error) {
			if name == "iris" {
				return "/usr/local/bin/iris", nil
			}
			return "", errors.New("not found")
		},
	}
	seedIsolatedOn()
	if err := InstallAntigravityWake(nilPinnedLayout, false); err != nil {
		t.Fatalf("nilPinnedLayout --no-wake: %v", err)
	}
	assertIsolatedOffAndOutsideUntouched("nilPinnedLayout --no-wake")

	seedIsolatedOn()
	if err := c.Remove(nilPinnedLayout, nil); err != nil {
		t.Fatalf("nilPinnedLayout Remove: %v", err)
	}
	assertIsolatedOffAndOutsideUntouched("nilPinnedLayout Remove")
}

// The marker's text comes back only for the account's default directory, because the hooks ignore a
// marker anywhere else. A missing marker is no error.
func TestAntigravityWakePreferenceReadsOnlyTheDefaultDirectory(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	l := Layout{PinnedConfigDir: func() (string, error) { return dir, nil }}
	check := func(configDir, want string, wantDefault bool) {
		t.Helper()
		got, inDefaultDir, err := AntigravityWakePreference(l, configDir)
		if err != nil || got != want || inDefaultDir != wantDefault {
			t.Fatalf("%s: %q, %v, %v; want %q, %v", configDir, got, inDefaultDir, err, want, wantDefault)
		}
	}
	check(dir, "", true)
	for _, d := range []string{dir, other} {
		if err := os.WriteFile(filepath.Join(d, antigravityWakeFile), []byte("off\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check(dir, "off", true)
	check(other, "", false)
	l.PinnedConfigDir = func() (string, error) { return "", errors.New("no account directory") }
	if _, _, err := AntigravityWakePreference(l, dir); err == nil {
		t.Fatal("an unknown default directory was not reported")
	}
}

func TestAntigravityMCPWakeInstallPreservesChoiceAndSwitchesCleanly(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "iris")
	l := Layout{
		Home:            home,
		StateDir:        filepath.Join(home, "state"),
		GOOS:            "linux",
		Getenv:          func(string) string { return "" },
		PinnedConfigDir: func() (string, error) { return cfg, nil },
		LookPath: func(name string) (string, error) {
			if name == "iris" {
				return "/usr/local/bin/iris", nil
			}
			return "", errors.New("not found")
		},
	}
	c, _ := ByName(Antigravity)
	files, err := c.Files(l)
	if err != nil {
		t.Fatal(err)
	}

	// Default install keeps --mcp-wake off.
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if raw := string(mustRead(t, files[1])); strings.Contains(raw, "--mcp-wake") || strings.Contains(raw, antigravityWaitTool) {
		t.Fatalf("default install unexpectedly wrote mcp-wake config: %s", raw)
	}

	// Opting into --mcp-wake writes "mcp", --mcp-wake arg, timeoutSeconds: -1 and background: always.
	if err := InstallAntigravityMCPWake(l); err != nil {
		t.Fatalf("InstallAntigravityMCPWake: %v", err)
	}
	if got := string(mustRead(t, filepath.Join(cfg, antigravityWakeFile))); got != "mcp\n" {
		t.Fatalf("wake marker = %q, want mcp", got)
	}
	mcpRaw := string(mustRead(t, files[1]))
	for _, want := range []string{`"--mcp-wake"`, `"timeoutSeconds": -1`, `"` + antigravityWaitTool + `"`, `"eager": true`, `"background": "always"`} {
		if !strings.Contains(mcpRaw, want) {
			t.Fatalf("mcp_config.json missing %s:\n%s", want, mcpRaw)
		}
	}

	// Reintegration and Drift preserve explicit mcp mode with zero drift.
	if drift, err := l.Drift(c); err != nil || len(drift) != 0 {
		t.Fatalf("Drift after mcp-wake install = %v, %v", drift, err)
	}
	if err := c.Install(l, nil); err != nil {
		t.Fatalf("re-install in mcp mode: %v", err)
	}
	if got := string(mustRead(t, filepath.Join(cfg, antigravityWakeFile))); got != "mcp\n" {
		t.Fatalf("re-install overwrote mcp marker: %q", got)
	}

	// Switching to --wake strips mcp-wake settings cleanly.
	if err := InstallAntigravityWake(l, true); err != nil {
		t.Fatalf("switch back to --wake: %v", err)
	}
	if raw := string(mustRead(t, files[1])); strings.Contains(raw, "--mcp-wake") || strings.Contains(raw, "timeoutSeconds") {
		t.Fatalf("--wake left mcp-wake fields in mcp_config.json:\n%s", raw)
	}

	// Untracked mcp marker in pinned dir is disabled to off on Remove.
	if err := os.WriteFile(filepath.Join(cfg, antigravityWakeFile), []byte("mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	untracked := l
	untracked.StateDir = filepath.Join(home, "fresh-state")
	if err := c.Remove(untracked, nil); err != nil {
		t.Fatalf("Remove with untracked mcp marker: %v", err)
	}
	if got := string(mustRead(t, filepath.Join(cfg, antigravityWakeFile))); got != "off\n" {
		t.Fatalf("Remove did not disable untracked mcp marker: %q", got)
	}

	// Error paths: PinnedConfigDir error, IrisConfigDir error, split dir, and broken mcp_config.json.
	badPin := l
	badPin.PinnedConfigDir = func() (string, error) { return "", errors.New("no pinned") }
	if err := InstallAntigravityMCPWake(badPin); err == nil {
		t.Fatal("InstallAntigravityMCPWake ignored PinnedConfigDir error")
	}
	badCfg := homeless(t)
	badCfg.PinnedConfigDir = func() (string, error) { return cfg, nil }
	if err := InstallAntigravityMCPWake(badCfg); err == nil {
		t.Fatal("InstallAntigravityMCPWake ignored IrisConfigDir error")
	}
	split := l
	split.PinnedConfigDir = func() (string, error) { return filepath.Join(home, "other"), nil }
	if err := InstallAntigravityMCPWake(split); err == nil || !strings.Contains(err.Error(), "default Iris configuration directory") {
		t.Fatalf("split InstallAntigravityMCPWake = %v", err)
	}
	if err := os.WriteFile(files[1], []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravityMCPWake(l); err == nil {
		t.Fatal("InstallAntigravityMCPWake ignored broken mcp_config.json")
	}
}
