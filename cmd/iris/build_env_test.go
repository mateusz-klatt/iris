package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type envEntry struct {
	value string
	set   bool
}

// hostHomeKeys are the user-directory variables TestMain replaces (plus XDG_CACHE_HOME)
// that Go consults for implicit GOPATH, GOMODCACHE, GOCACHE, and GOENV locations.
var hostHomeKeys = []string{
	"HOME",
	"USERPROFILE",
	"AppData",
	"LOCALAPPDATA",
	"XDG_CONFIG_HOME",
	"XDG_CACHE_HOME",
	"XDG_STATE_HOME",
}

// hostBuildEnv stores the caller's original host directory environment before TestMain
// redirects HOME and related variables at a temporary client home.
var hostBuildEnv map[string]envEntry

func captureHostEnv(lookup func(string) (string, bool)) map[string]envEntry {
	saved := make(map[string]envEntry, len(hostHomeKeys))
	for _, key := range hostHomeKeys {
		v, ok := lookup(key)
		saved[key] = envEntry{value: v, set: ok}
	}
	return saved
}

func envKeyEqual(goos, a, b string) bool {
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// nestedGoBuildEnv restores host home/config/cache variables for a nested `go build`
// subprocess only, leaving the test process's private client home and any explicit
// GOPATH/GOMODCACHE/GOCACHE/GOENV overrides untouched.
func nestedGoBuildEnv(current []string, host map[string]envEntry, goos string) []string {
	out := make([]string, 0, len(current)+len(hostHomeKeys))
	for _, kv := range current {
		name, _, _ := strings.Cut(kv, "=")
		replace := false
		for _, key := range hostHomeKeys {
			if envKeyEqual(goos, name, key) {
				replace = true
				break
			}
		}
		if !replace {
			out = append(out, kv)
		}
	}
	for _, key := range hostHomeKeys {
		if entry, ok := host[key]; ok && entry.set {
			out = append(out, key+"="+entry.value)
		}
	}
	return out
}

// buildMeasuredBinary compiles ./cmd/iris using the caller's Go caches rather than
// TestMain's temporary client home, avoiding read-only module caches inside the temp dir
// without passing -modcacherw against shared caches.
func buildMeasuredBinary(t *testing.T, output string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-trimpath", "-o", output, ".")
	cmd.Env = nestedGoBuildEnv(os.Environ(), hostBuildEnv, runtime.GOOS)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func TestNestedGoBuildEnv(t *testing.T) {
	t.Run("linux implicit caches restore host home and clear temp XDG dirs", func(t *testing.T) {
		current := []string{
			"PATH=/usr/bin",
			"HOME=/tmp/iris-test-home",
			"USERPROFILE=/tmp/iris-test-home",
			"AppData=/tmp/iris-test-home",
			"LOCALAPPDATA=/tmp/iris-test-home",
			"XDG_CONFIG_HOME=/tmp/iris-test-home",
			"XDG_STATE_HOME=/tmp/iris-test-home",
		}
		host := map[string]envEntry{
			"HOME": {value: "/home/runner", set: true},
		}
		got := envMap(nestedGoBuildEnv(current, host, "linux"))
		if got["HOME"] != "/home/runner" {
			t.Fatalf("HOME = %q, want /home/runner", got["HOME"])
		}
		for _, unset := range []string{"USERPROFILE", "AppData", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
			if _, exists := got[unset]; exists {
				t.Fatalf("%s should be unset, got %q", unset, got[unset])
			}
		}
		if got["PATH"] != "/usr/bin" {
			t.Fatalf("PATH = %q, want /usr/bin", got["PATH"])
		}
	})

	t.Run("linux explicit cache overrides are preserved alongside host home", func(t *testing.T) {
		current := []string{
			"HOME=/tmp/iris-test-home",
			"XDG_CONFIG_HOME=/tmp/iris-test-home",
			"GOPATH=/custom/gopath",
			"GOMODCACHE=/custom/gomod",
			"GOCACHE=/custom/gocache",
			"GOENV=/custom/go/env",
		}
		host := map[string]envEntry{
			"HOME":            {value: "/home/runner", set: true},
			"XDG_CACHE_HOME":  {value: "/home/runner/.cache", set: true},
			"XDG_CONFIG_HOME": {value: "/home/runner/.config", set: true},
		}
		got := envMap(nestedGoBuildEnv(current, host, "linux"))
		want := map[string]string{
			"HOME":            "/home/runner",
			"XDG_CACHE_HOME":  "/home/runner/.cache",
			"XDG_CONFIG_HOME": "/home/runner/.config",
			"GOPATH":          "/custom/gopath",
			"GOMODCACHE":      "/custom/gomod",
			"GOCACHE":         "/custom/gocache",
			"GOENV":           "/custom/go/env",
		}
		for k, w := range want {
			if got[k] != w {
				t.Fatalf("%s = %q, want %q", k, got[k], w)
			}
		}
	})

	t.Run("windows replaces home variables case-insensitively without duplicates", func(t *testing.T) {
		current := []string{
			"APPDATA=C:\\temp",
			"LOCALAPPDATA=C:\\temp",
			"USERPROFILE=C:\\temp",
			"HOME=C:\\temp",
		}
		host := map[string]envEntry{
			"AppData":      {value: "C:\\host\\Roaming", set: true},
			"LOCALAPPDATA": {value: "C:\\host\\Local", set: true},
			"USERPROFILE":  {value: "C:\\host", set: true},
		}
		raw := nestedGoBuildEnv(current, host, "windows")
		counts := map[string]int{}
		for _, kv := range raw {
			k, _, _ := strings.Cut(kv, "=")
			counts[strings.ToLower(k)]++
		}
		for _, k := range []string{"appdata", "localappdata", "userprofile"} {
			if counts[k] != 1 {
				t.Fatalf("%s appeared %d times in %v, want 1", k, counts[k], raw)
			}
		}
		if counts["home"] != 0 {
			t.Fatalf("home should be removed when originally unset, got %v", raw)
		}
		got := envMap(raw)
		if got["AppData"] != "C:\\host\\Roaming" || got["LOCALAPPDATA"] != "C:\\host\\Local" || got["USERPROFILE"] != "C:\\host" {
			t.Fatalf("unexpected windows env: %v", got)
		}
	})
}

func TestNestedGoEnvResolvesCachesOutsideTempHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX HOME/XDG cache conventions")
	}
	privateHome := t.TempDir()
	hostHome := t.TempDir()
	hostEnv := map[string]envEntry{
		"HOME":            {value: hostHome, set: true},
		"XDG_CONFIG_HOME": {value: filepath.Join(hostHome, ".config"), set: true},
		"XDG_CACHE_HOME":  {value: filepath.Join(hostHome, ".cache"), set: true},
	}
	readGoEnv := func(extra ...string) map[string]string {
		t.Helper()
		base := []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + privateHome,
			"XDG_CONFIG_HOME=" + privateHome,
			"XDG_STATE_HOME=" + privateHome,
			"GOENV=off",
		}
		base = append(base, extra...)
		cmd := exec.Command("go", "env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE")
		cmd.Env = nestedGoBuildEnv(base, hostEnv, runtime.GOOS)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go env: %v: %s", err, out)
		}
		var parsed map[string]string
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("unmarshal go env: %v", err)
		}
		return parsed
	}

	implicit := readGoEnv()
	wantGOPATH := filepath.Join(hostHome, "go")
	wantMod := filepath.Join(wantGOPATH, "pkg", "mod")
	if implicit["GOPATH"] != wantGOPATH || implicit["GOMODCACHE"] != wantMod {
		t.Fatalf("implicit GOPATH/GOMODCACHE = (%q, %q), want (%q, %q)", implicit["GOPATH"], implicit["GOMODCACHE"], wantGOPATH, wantMod)
	}
	if strings.HasPrefix(implicit["GOCACHE"], privateHome) {
		t.Fatalf("implicit GOCACHE = %q points inside private home %q", implicit["GOCACHE"], privateHome)
	}

	explicitGOPATH := filepath.Join(t.TempDir(), "gopath")
	explicitMod := filepath.Join(t.TempDir(), "gomod")
	explicitCache := filepath.Join(t.TempDir(), "gocache")
	explicit := readGoEnv(
		"GOPATH="+explicitGOPATH,
		"GOMODCACHE="+explicitMod,
		"GOCACHE="+explicitCache,
	)
	if explicit["GOPATH"] != explicitGOPATH || explicit["GOMODCACHE"] != explicitMod || explicit["GOCACHE"] != explicitCache {
		t.Fatalf("explicit go env = %v, want (%q, %q, %q)", explicit, explicitGOPATH, explicitMod, explicitCache)
	}
	if _, err := os.Stat(filepath.Join(privateHome, "go")); !os.IsNotExist(err) {
		t.Fatalf("private home should not contain go/, got err=%v", err)
	}
	if os.Getenv("HOME") == hostHome {
		t.Fatalf("test process HOME should stay private, got %q", os.Getenv("HOME"))
	}
}
