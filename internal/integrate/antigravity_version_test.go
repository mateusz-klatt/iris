package integrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agyLayout is a Linux layout in a scratch home whose agy answers --version as answer says.
func agyLayout(t *testing.T, answer func() (string, error)) (l Layout, marker, mcpConfig string) {
	t.Helper()
	l = testLayout(t)
	look := l.LookPath
	l.LookPath = func(name string) (string, error) {
		if name == "agy" {
			return "/opt/agy", nil
		}
		return look(name)
	}
	l.CommandVersion = func(_ context.Context, bin string, limit time.Duration) (string, error) {
		if bin != "/opt/agy" || limit <= 0 {
			t.Fatalf("probed %q within %v", bin, limit)
		}
		return answer()
	}
	dir, err := l.IrisConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	files, err := antigravityClient{}.Files(l)
	if err != nil {
		t.Fatal(err)
	}
	return l, filepath.Join(dir, antigravityWakeFile), files[1]
}

func TestAntigravityMCPWakeSupportReadsTheInstalledVersion(t *testing.T) {
	for _, tc := range []struct {
		line             string
		err              error
		version          [3]uint64
		supported, known bool
	}{
		{line: "1.6.4", version: [3]uint64{1, 6, 4}, supported: true, known: true},
		{line: "agy 1.6.5 (stable)", version: [3]uint64{1, 6, 5}, supported: true, known: true},
		{line: "1.7.0", version: [3]uint64{1, 7, 0}, supported: true, known: true},
		{line: "2.0.0", version: [3]uint64{2, 0, 0}, supported: true, known: true},
		{line: "1.6.3", version: [3]uint64{1, 6, 3}, known: true},
		{line: "1.5.14", version: [3]uint64{1, 5, 14}, known: true},
		{line: "0.9.9", version: [3]uint64{0, 9, 9}, known: true},
		{line: "dev-build"},
		{line: "1.99999999999999999999999.0"},
		{line: "1.6.4", err: context.DeadlineExceeded},
	} {
		l, _, _ := agyLayout(t, func() (string, error) { return tc.line, tc.err })
		version, supported, known := AntigravityMCPWakeSupport(l)
		if version != tc.version || supported != tc.supported || known != tc.known {
			t.Errorf("%q, %v: %v, %v, %v", tc.line, tc.err, version, supported, known)
		}
	}
	if _, supported, known := AntigravityMCPWakeSupport(testLayout(t)); supported || known {
		t.Error("a computer without agy has a known version")
	}
}

// Without an explicit choice the installed agy decides, and the marker and mcp_config.json name the
// same mode after every install. A version that can't be read changes no recorded default.
func TestAntigravityPlainInstallPicksTheWakeModeByAgyVersion(t *testing.T) {
	version, versionErr := "1.6.3", error(nil)
	l, marker, mcpConfig := agyLayout(t, func() (string, error) { return version, versionErr })
	c, _ := ByName(Antigravity)
	for _, step := range []struct {
		name, version string
		err           error
		drift         int
		marker        string
		mcp           bool
	}{
		{"fresh install, old agy", "1.6.3", nil, 4, "default\n", false},
		{"agy updated", "1.6.4", nil, 2, "default-mcp\n", true},
		{"version unreadable, waiting tool stays", "", errors.New("timeout"), 0, "default-mcp\n", true},
		{"agy downgraded", "1.5.14", nil, 2, "default\n", false},
		{"version unreadable, helper stays", "", errors.New("timeout"), 0, "default\n", false},
	} {
		version, versionErr = step.version, step.err
		if drift, err := l.Drift(c); err != nil || len(drift) != step.drift {
			t.Fatalf("%s: drift %v, %v; want %d files", step.name, drift, err, step.drift)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := string(mustRead(t, marker)); got != step.marker {
			t.Fatalf("%s: marker %q", step.name, got)
		}
		if got := strings.Contains(string(mustRead(t, mcpConfig)), `"--mcp-wake"`); got != step.mcp || AntigravityMCPWake(l) != step.mcp {
			t.Fatalf("%s: mcp_config has the waiting tool: %v, marker selects it: %v", step.name, got, AntigravityMCPWake(l))
		}
		if drift, err := l.Drift(c); err != nil || len(drift) != 0 {
			t.Fatalf("%s: drift after the install: %v, %v", step.name, drift, err)
		}
	}
}

// An explicit choice wins over a new enough agy, which isn't even asked.
func TestAntigravityPlainInstallKeepsExplicitWakeChoices(t *testing.T) {
	l, marker, mcpConfig := agyLayout(t, func() (string, error) {
		t.Error("asked agy for its version despite an explicit choice")
		return "1.6.4", nil
	})
	c, _ := ByName(Antigravity)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	for text, mcp := range map[string]bool{"on\n": false, "off\n": false, "mcp\n": true} {
		if err := os.WriteFile(marker, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatal(err)
		}
		if got := string(mustRead(t, marker)); got != text {
			t.Fatalf("%q became %q", text, got)
		}
		if got := strings.Contains(string(mustRead(t, mcpConfig)), `"--mcp-wake"`); got != mcp {
			t.Fatalf("%q: mcp_config has the waiting tool: %v", text, got)
		}
	}
}

func TestAntigravityWaitingToolDefaultCanBeSwitchedOff(t *testing.T) {
	l, marker, mcpConfig := agyLayout(t, func() (string, error) { return "1.6.4", nil })
	c, _ := ByName(Antigravity)
	if err := c.Install(l, nil); err != nil {
		t.Fatal(err)
	}
	if err := InstallAntigravityWake(l, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mustRead(t, mcpConfig)), "--mcp-wake") || string(mustRead(t, marker)) != "off\n" || AntigravityMCPWake(l) {
		t.Fatal("--no-wake left the waiting tool on")
	}
}

// Removing Iris is no choice about wake. The marker goes with it, whichever mode it names, and a new
// install starts from the default again instead of finding an off that nobody chose.
func TestAntigravityRemoveForgetsTheWakeModeSoThatANewInstallHasTheDefault(t *testing.T) {
	l, marker, _ := agyLayout(t, func() (string, error) { return "1.6.4", nil })
	c, _ := ByName(Antigravity)
	for name, install := range map[string]func() error{
		"default": func() error { return c.Install(l, nil) },
		"chosen":  func() error { return InstallAntigravityMCPWake(l) },
	} {
		if err := install(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := c.Remove(l, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: --remove kept the marker: %v", name, err)
		}
		if err := c.Install(l, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := string(mustRead(t, marker)); got != "default-mcp\n" {
			t.Fatalf("%s: marker after a new install: %q", name, got)
		}
	}
}

func TestAntigravityInstallReportsAnUnreadableWakeMarker(t *testing.T) {
	l, marker, _ := agyLayout(t, func() (string, error) { return "1.6.4", nil })
	c, _ := ByName(Antigravity)
	if err := os.MkdirAll(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Install(l, nil); err == nil {
		t.Fatal("an unreadable marker was not reported")
	}
}
