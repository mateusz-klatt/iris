package claimpath

import (
	"strings"
	"testing"
)

func TestCleanTouch(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"ok.go", "ok.go"},
		{"app/[slug]/page.tsx", "app/[slug]/page.tsx"},
		{"nested/c:/x.txt", "nested/c:/x.txt"},
		{"dir:part/file*?.txt", "dir:part/file*?.txt"},
		{"1:/file", "1:/file"},
		{"dir/", "dir"},
	} {
		got, err := CleanTouch(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("CleanTouch(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		in, wantErr string
	}{
		{"a\tb.go", "control characters"},
		{"a\nb.go", "control characters"},
		{`a\b.go`, "relative POSIX path"},
		{"a\x00b", "control characters"},
		{"/abs", "relative POSIX path"},
		{"../escape", "parent traversal"},
		{"a/../b", "parent traversal"},
		{"c:/x.txt", "Windows drive prefix"},
		{"./C:/drive", "Windows drive prefix"},
		{"", "must not be empty"},
		{".", "must not be empty"},
	} {
		got, err := CleanTouch(tc.in)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("CleanTouch(%q) = %q, %v; want error containing %q", tc.in, got, err, tc.wantErr)
		}
	}

	// Clean itself also refuses NUL when called without RefuseControl (as shell status does).
	if _, err := Clean("nul\x00", false); err == nil || !strings.Contains(err.Error(), "relative POSIX path") {
		t.Fatalf("Clean(nul) = %v, want relative POSIX path error", err)
	}
}

func TestCleanExplicit(t *testing.T) {
	for _, tc := range []struct {
		in, kind string
		wide     bool
		want     string
	}{
		{"src/a.go", "exact", false, "src/a.go"},
		{"src/", "prefix", false, "src"},
		{"", "prefix", true, ""},
		{".", "prefix", true, ""},
	} {
		got, err := CleanExplicit(tc.in, tc.kind, tc.wide)
		if err != nil || got != tc.want {
			t.Errorf("CleanExplicit(%q, %q, %v) = %q, %v; want %q", tc.in, tc.kind, tc.wide, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		in, kind string
		wide     bool
		wantErr  string
	}{
		{"a\nb", "exact", false, "control characters"},
		{"app/[slug]/page.tsx", "exact", false, "use a prefix claim"},
		{"src/*", "prefix", false, "use a prefix claim"},
		{"dir/a:b.txt", "exact", false, "colon"},
		{"c:/x.txt", "exact", false, "colon"},
		{`a\b.go`, "exact", false, "relative POSIX path"},
		{"", "prefix", false, "repo_wide=true"},
		{"", "exact", true, "repo_wide=true"},
	} {
		got, err := CleanExplicit(tc.in, tc.kind, tc.wide)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("CleanExplicit(%q, %q, %v) = %q, %v; want error containing %q", tc.in, tc.kind, tc.wide, got, err, tc.wantErr)
		}
	}
}
