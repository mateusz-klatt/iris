package integrate

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUnifiedGrokVersion(t *testing.T) {
	for _, tc := range []struct {
		line string
		want bool
	}{
		{"grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]", true},
		{"grok 2.0.13", true},
		{"agent-host 2.0.6 [unified]", true},
		{"2026.11.22-e9042b2", false},
		{"Grok Build TUI", false},
		{"", false},
	} {
		if got := UnifiedGrokVersion(tc.line); got != tc.want {
			t.Errorf("UnifiedGrokVersion(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestCommandVersion(t *testing.T) {
	bin, err := PlaceFake(t.TempDir(), "cursor-agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_FAKE_EXIT", "0")
	t.Setenv("IRIS_FAKE_STDOUT", "  grok 2.0.5 [unified] \nsecond line\n")
	if got, err := CommandVersion(context.Background(), bin, time.Minute); err != nil || got != "grok 2.0.5 [unified]" {
		t.Fatalf("multi-line = (%q, %v)", got, err)
	}
	t.Setenv("IRIS_FAKE_STDOUT", "2026.11.22-e9042b2")
	if got, err := CommandVersion(context.Background(), bin, time.Minute); err != nil || got != "2026.11.22-e9042b2" {
		t.Fatalf("single-line = (%q, %v)", got, err)
	}
	t.Setenv("IRIS_FAKE_EXIT", "1")
	if _, err := CommandVersion(context.Background(), bin, time.Minute); err == nil {
		t.Fatal("non-zero exit unexpectedly succeeded")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CommandVersion(canceled, bin, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context = %v, want context.Canceled", err)
	}
}

func TestLayoutCursorUnifiedGrok(t *testing.T) {
	bin, err := PlaceFake(t.TempDir(), "cursor-agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_FAKE_EXIT", "0")
	t.Setenv("IRIS_FAKE_STDOUT", "grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]\n")

	// Missing cursor binary returns false without probing.
	missing := Layout{
		LookPath: func(string) (string, error) { return "", errors.New("missing") },
		Getenv:   func(string) string { return "" },
	}
	if _, ok := missing.CursorUnifiedGrok(context.Background()); ok {
		t.Fatal("missing cursor binary reported replacement")
	}

	// Default CommandVersion (nil field) runs real bounded probe and detects unified Grok.
	switched := Layout{
		LookPath: func(name string) (string, error) {
			if name == "cursor-agent" {
				return bin, nil
			}
			return "", errors.New("missing")
		},
		Getenv: func(string) string { return "" },
	}
	repl, ok := switched.CursorUnifiedGrok(context.Background())
	if !ok || repl.Binary != bin || repl.Version != "grok 2.0.5 (d7d7ffad0170, public 1.0.96) [unified]" {
		t.Fatalf("switched = (%+v, %v)", repl, ok)
	}

	// Genuine Cursor CLI version banner returns false.
	genuine := switched
	genuine.CommandVersion = func(context.Context, string, time.Duration) (string, error) {
		return "2026.11.22-e9042b2", nil
	}
	if _, ok := genuine.CursorUnifiedGrok(context.Background()); ok {
		t.Fatal("genuine Cursor reported replacement")
	}

	// Probe error fails open to false so legacy Cursor remains usable.
	failing := switched
	failing.CommandVersion = func(context.Context, string, time.Duration) (string, error) {
		return "", errors.New("probe failed")
	}
	if _, ok := failing.CursorUnifiedGrok(context.Background()); ok {
		t.Fatal("failing probe reported replacement")
	}

	// Grok's own ~/.grok/bin/agent launcher is excluded by Binary(Cursor) and never triggers Cursor replacement.
	for _, tc := range []struct {
		goos string
		path string
	}{
		{"linux", "/home/user/.grok/bin/agent"},
		{"windows", `C:\Users\user\.grok\bin\agent.exe`},
	} {
		grokOnly := Layout{
			GOOS: tc.goos,
			LookPath: func(name string) (string, error) {
				if name == "agent" {
					return tc.path, nil
				}
				return "", errors.New("missing")
			},
			Getenv: func(string) string { return "" },
			CommandVersion: func(context.Context, string, time.Duration) (string, error) {
				t.Fatalf("should not probe Grok's own agent launcher %q for Cursor", tc.path)
				return "", nil
			},
		}
		if _, ok := grokOnly.CursorUnifiedGrok(context.Background()); ok {
			t.Fatalf("Grok's own agent launcher (%s) reported Cursor replacement", tc.goos)
		}
	}
}
