package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

const unifiedGrokBanner = "grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]"

func switchedCursorLayout(t *testing.T, home string) (integrate.Layout, string) {
	t.Helper()
	iris, err := integrate.PlaceFake(home, "iris")
	if err != nil {
		t.Fatal(err)
	}
	cursorBin := filepath.Join(home, "bin", "cursor-agent")
	layout := integrate.Layout{
		Home:     home,
		StateDir: filepath.Join(home, "state"),
		Getenv:   func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			switch name {
			case "iris":
				return iris, nil
			case "cursor-agent":
				return cursorBin, nil
			default:
				return "", errors.New("not found")
			}
		},
		CommandVersion: func(context.Context, string, time.Duration) (string, error) {
			return unifiedGrokBanner, nil
		},
	}
	return layout, cursorBin
}

func TestRunIntegrateCursorRefusesUnifiedGrokAndKeepsRemoveAndAllWorking(t *testing.T) {
	home := t.TempDir()
	layout, cursorBin := switchedCursorLayout(t, home)

	origLayout := integrateLayout
	origPlugins := integratePlugins
	t.Cleanup(func() {
		integrateLayout = origLayout
		integratePlugins = origPlugins
	})
	integrateLayout = func() integrate.Layout { return layout }
	integratePlugins = func() integrate.Plugins { return setupPlugins{} }

	// 1. Explicit `iris integrate cursor` (plain, --wake, --no-wake) refuses without writing ~/.cursor/.
	for _, args := range [][]string{{"cursor"}, {"cursor", "--wake"}, {"cursor", "--no-wake"}} {
		var code int
		_, stderr := capture(t, func() {
			code = runIntegrate(args)
		})
		if code != 1 {
			t.Fatalf("runIntegrate(%v) = %d, want 1 (stderr: %s)", args, code, stderr)
		}
		for _, want := range []string{
			"Cursor CLI replaced by Grok Build (unified)",
			cursorBin,
			unifiedGrokBanner,
			"iris integrate grok",
			"iris integrate --remove cursor",
		} {
			if !strings.Contains(stderr, want) {
				t.Errorf("runIntegrate(%v) stderr missing %q:\n%s", args, want, stderr)
			}
		}
		if _, err := os.Stat(filepath.Join(home, ".cursor")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("runIntegrate(%v) wrote ~/.cursor: %v", args, err)
		}
	}

	// 2. `iris integrate --all` skips cursor cleanly, integrates grok instead, and explains why.
	var allCode int
	stdout, stderr := capture(t, func() {
		allCode = runIntegrate([]string{"--all"})
	})
	if allCode != 0 {
		t.Fatalf("runIntegrate(--all) = %d, stderr:\n%s\nstdout:\n%s", allCode, stderr, stdout)
	}
	for _, want := range []string{
		"cursor: skipped",
		"Cursor CLI replaced by Grok Build (unified)",
		"integrating grok instead",
		"iris integrate --remove cursor",
		"integrated grok",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("runIntegrate(--all) stdout missing %q:\n%s", want, stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runIntegrate(--all) wrote ~/.cursor on switched host: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".grok", "hooks", "iris.json")); err != nil {
		t.Fatalf("runIntegrate(--all) did not integrate grok: %v", err)
	}

	// 3. `iris integrate --remove cursor` still removes pre-existing obsolete ~/.cursor/ entries.
	legacyLayout := layout
	legacyLayout.CommandVersion = func(context.Context, string, time.Duration) (string, error) {
		return "2026.11.22-e9042b2", nil
	}
	cursorClient, _ := integrate.ByName(integrate.Cursor)
	if err := cursorClient.Install(legacyLayout, nil); err != nil {
		t.Fatalf("seed legacy cursor: %v", err)
	}
	var removeCode int
	removeOut, removeErr := capture(t, func() {
		removeCode = runIntegrate([]string{"--remove", "cursor"})
	})
	if removeCode != 0 || !strings.Contains(removeOut, "removed cursor") {
		t.Fatalf("runIntegrate(--remove cursor) = %d stdout=%q stderr=%q", removeCode, removeOut, removeErr)
	}
	hooksBody, err := os.ReadFile(filepath.Join(home, ".cursor", "hooks.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if strings.Contains(string(hooksBody), "--client cursor") {
		t.Fatalf("remove left iris cursor hooks behind:\n%s", hooksBody)
	}
}

func TestSetupSkipsUnifiedGrokCursorAndSelectsGrokInstead(t *testing.T) {
	home := t.TempDir()
	layout, cursorBin := switchedCursorLayout(t, home)
	var out, errOut bytes.Buffer

	code := setup([]string{"--yes", "--hub-url", "https://hub.example"}, setupEnv{
		in:       strings.NewReader(""),
		out:      &out,
		errw:     &errOut,
		getenv:   func(string) string { return "" },
		hostname: func() (string, error) { return "test-host", nil },
		layout:   layout,
		// Only cursor was detected (no standalone grok binary): setup must skip cursor and select grok.
		detect:  func(func(string) (string, error)) []string { return []string{integrate.Cursor} },
		plugins: setupPlugins{},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 0 {
		t.Fatalf("setup = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"Cursor skipped",
		"Cursor CLI replaced by Grok Build (unified)",
		cursorBin,
		"selecting grok instead",
		"iris integrate --remove cursor",
		"Iris inactive on cursor\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup stdout missing %q:\n%s", want, out.String())
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup wrote ~/.cursor on switched host: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".grok", "hooks", "iris.json")); err != nil {
		t.Fatalf("setup did not integrate grok: %v", err)
	}
}

func TestSetupExplicitCursorRefusesUnifiedGrok(t *testing.T) {
	home := t.TempDir()
	layout, cursorBin := switchedCursorLayout(t, home)
	var out, errOut bytes.Buffer

	code := setup([]string{"--yes", "--hub-url", "https://hub.example", "--clients", "cursor"}, setupEnv{
		in:        strings.NewReader(""),
		out:       &out,
		errw:      &errOut,
		getenv:    func(string) string { return "" },
		hostname:  func() (string, error) { return "test-host", nil },
		layout:    layout,
		detect:    func(func(string) (string, error)) []string { return []string{integrate.Cursor} },
		plugins:   setupPlugins{},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 1 {
		t.Fatalf("setup --clients cursor = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"Cursor CLI replaced by Grok Build (unified)",
		cursorBin,
		"--clients grok",
		"iris integrate grok",
		"iris integrate --remove cursor",
	} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("setup --clients cursor stderr missing %q:\n%s", want, errOut.String())
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup --clients cursor wrote ~/.cursor: %v", err)
	}
}

func TestSetupExplicitGrokSelectsUnifiedGrokCursorLauncher(t *testing.T) {
	home := t.TempDir()
	layout, _ := switchedCursorLayout(t, home)
	var out, errOut bytes.Buffer

	code := setup([]string{"--yes", "--hub-url", "https://hub.example", "--clients", "grok"}, setupEnv{
		in:       strings.NewReader(""),
		out:      &out,
		errw:     &errOut,
		getenv:   func(string) string { return "" },
		hostname: func() (string, error) { return "test-host", nil },
		layout:   layout,
		// Only cursor-agent (running unified Grok) is on PATH, not standalone grok.
		detect:  func(func(string) (string, error)) []string { return []string{integrate.Cursor} },
		plugins: setupPlugins{},
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{HubUp: true, TokenOK: true}, nil
		},
		tokenFile: filepath.Join(home, "hub.token"),
	})
	if code != 0 {
		t.Fatalf("setup --clients grok = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup --clients grok wrote ~/.cursor: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".grok", "hooks", "iris.json")); err != nil {
		t.Fatalf("setup --clients grok did not integrate grok: %v", err)
	}
}

func TestSetupAutoDetectWithGrokAndOtherClientsDeduplicatesGrok(t *testing.T) {
	got := replaceCursorWithGrok([]string{integrate.Claude, integrate.Cursor, integrate.Grok})
	want := []string{integrate.Claude, integrate.Grok}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("replaceCursorWithGrok = %v, want %v", got, want)
	}
}
