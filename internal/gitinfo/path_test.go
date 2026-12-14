package gitinfo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRelativeWindowsADS(t *testing.T) {
	for _, tc := range []struct {
		root, path, want string
	}{
		{`C:\repo`, `C:\repo\file.txt::$DATA`, "file.txt"},
		{`C:\repo`, `C:\repo\file.txt:stream`, "file.txt"},
		{`C:\repo`, `C:\repo\file.txt:stream:$DATA`, "file.txt"},
		{`C:\repo`, `C:\repo\file.txt::$DATA.`, "file.txt"},
		{`C:\repo`, `C:\repo\file.txt::$DATA `, "file.txt"},
		{`C:\repo`, `file.txt:stream`, "file.txt"},
		{`C:\repo`, `C:\repo\dir::$INDEX_ALLOCATION\x.txt`, "dir/x.txt"},
		{`C:\repo`, `C:\repo\dir::$index_allocation\x.txt`, "dir/x.txt"},
		{`C:\repo`, `C:\repo\dir:$I30:$INDEX_ALLOCATION\x.txt`, "dir/x.txt"},
		{`C:\repo`, `C:\repo\dir::$INDEX_ALLOCATION.\x.txt`, "dir/x.txt"},
		{`C:\repo`, `\\?\C:\repo\file.txt::$DATA`, "file.txt"},
		{`C:\repo`, `\\?\C:\repo\file.txt:stream`, "file.txt"},
		{`C:\repo`, `\\?\C:\repo\dir::$INDEX_ALLOCATION\x.txt`, "dir/x.txt"},
		// Win32 strips trailing dots/spaces from the full segment, not before the colon.
		{`C:\repo`, `C:\repo\file.txt.::$DATA`, "file.txt."},
	} {
		got, err := Relative(tc.root, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("Relative(%q, %q) = %q, %v; want %q", tc.root, tc.path, got, err, tc.want)
		}
	}

	for _, bad := range []string{
		`C:\repo\dir:stream\x.txt`,
		`C:\repo\dir::$DATA\x.txt`,
		`C:\repo\:stream`,
		`C:\repo\::$DATA`,
		`C:\repo\file.txt:`,
		`C:\repo\file.txt::`,
		`C:\repo\file.txt:s:`,
		`C:\repo\file.txt:a:b:c`,
		`C:\repo\.:stream`,
		`C:\repo\..:stream`,
		`C:\repo\...:stream`,
	} {
		if got, err := Relative(`C:\repo`, bad); err == nil {
			t.Errorf("Relative(C:\\repo, %q) = %q, want error", bad, got)
		}
	}
}

func TestRelativeWindowsDriveRelative(t *testing.T) {
	if got, err := Relative(`C:\repo`, `D:outside.txt`); !errors.Is(err, ErrEscape) {
		t.Errorf("Relative(C:\\repo, D:outside.txt) = %q, %v; want ErrEscape", got, err)
	}
	if got, err := Relative(`C:\repo`, `C:secret.go`); err == nil {
		t.Errorf("Relative(C:\\repo, C:secret.go) = %q, want error without cwd", got)
	}
}

func TestRelativeWindowsExtendedAndUNC(t *testing.T) {
	for _, tc := range []struct {
		root, path, want string
	}{
		{`C:\repo`, `\\?\C:\repo\held.txt`, "held.txt"},
		{`C:\repo`, `\\?\c:\REPO\held.txt`, "held.txt"},
		{`\\?\C:\repo`, `C:\repo\held.txt`, "held.txt"},
		{`\\?\C:\repo`, `C:\repo\held.txt.`, "held.txt"},
		{`C:\repo`, `\\.\C:\repo\held.txt`, "held.txt"},
		{`C:\repo`, `\\.\C:/repo/held.txt.`, "held.txt"},
		{`C:\repo`, `//?/C:/repo/held.txt`, "held.txt"},
		{`C:\repo`, `//?/C:/repo/held.txt.`, "held.txt"},
		{`C:\repo`, `//./C:/repo/held.txt`, "held.txt"},
		// After verbatim \\?\, Windows does not strip trailing dots or spaces.
		{`C:\repo`, `\\?\C:\repo\held.txt.`, "held.txt."},
		{`C:\repo`, `\\?\C:\repo\held.txt `, "held.txt "},
		// UNC and extended UNC, case-insensitive server/share, and #710 item 6 trailing dot/space.
		{`\\server\share\repo`, `\\?\UNC\server\share\repo\x`, "x"},
		{`\\server\share\repo`, `\\?\unc\SERVER\SHARE\REPO\x`, "x"},
		{`\\server\share\repo`, `\\.\UNC\SERVER\SHARE\REPO\x`, "x"},
		{`\\server\share\repo`, `//?/UNC/SERVER/SHARE/REPO/x`, "x"},
		{`\\server\share\repo`, `//./UNC/SERVER/SHARE/REPO/x`, "x"},
		{`\\server\share\repo`, `//SERVER/SHARE/REPO/x`, "x"},
		{`\\server\share\repo`, `\\SERVER\SHARE\REPO\x`, "x"},
		{`\\server\share\repo`, `\\server\share\repo\file.go.`, "file.go"},
		{`\\server\share\repo`, `//server/share/repo/file.go `, "file.go"},
		{`\\server\share\repo`, `\\?\UNC\server\share\repo\file.go.`, "file.go."},
	} {
		got, err := Relative(tc.root, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("Relative(%q, %q) = %q, %v; want %q", tc.root, tc.path, got, err, tc.want)
		}
	}

	if got, err := Relative(`\\?\C:\repo.`, `C:\repo\held.txt`); !errors.Is(err, ErrEscape) {
		t.Errorf("verbatim root with trailing dot matched non-dot path: %q, %v", got, err)
	}
	if got, err := Relative(`\\server\share\repo`, `\\server\other\repo\x`); !errors.Is(err, ErrEscape) {
		t.Errorf("different UNC share matched: %q, %v", got, err)
	}
	for _, bad := range []string{
		`\\?\C:\repo/held.txt`,
		`\\?\C:\repo\sub\..\held.txt`,
		`\\?\C:\repo\.\held.txt`,
		`\\?\C:\repo\\held.txt`,
		`\\?\Volume{1234}\repo\held.txt`,
	} {
		if got, err := Relative(`C:\repo`, bad); err == nil {
			t.Errorf("Relative(C:\\repo, %q) = %q, want error", bad, got)
		}
	}
}

func TestRelativePOSIXBackslashAndDriveLikeNames(t *testing.T) {
	for _, tc := range []struct {
		root, path, want string
	}{
		{"/worktree", `/worktree/a\b.go`, `a\b.go`},
		{"/worktree", `a\b.go`, `a\b.go`},
		{"/worktree", `c:/x.txt`, "c:/x.txt"},
		{"/worktree", `/worktree/c:/x.txt`, "c:/x.txt"},
		{"/worktree", `/worktree/file.txt::$DATA`, "file.txt::$DATA"},
	} {
		got, err := Relative(tc.root, tc.path)
		if err != nil || got != tc.want {
			t.Errorf("Relative(%q, %q) = %q, %v; want %q", tc.root, tc.path, got, err, tc.want)
		}
	}
}

func TestRelativeOrdinaryPathsTable(t *testing.T) {
	for _, tc := range []struct {
		name, root, path, want string
	}{
		{"posix relative", "/worktree", "src/main.go", "src/main.go"},
		{"posix absolute", "/worktree", "/worktree/src/main.go", "src/main.go"},
		{"posix bracket slug", "/worktree", "/worktree/app/[slug]/page.tsx", "app/[slug]/page.tsx"},
		{"posix spaces", "/worktree", "/worktree/my dir/a b.txt", "my dir/a b.txt"},
		{"posix hash and percent", "/worktree", "/worktree/dir#1/100%20file.txt", "dir#1/100%20file.txt"},
		{"posix non-ASCII", "/worktree", "/worktree/café/straße.go", "café/straße.go"},
		{"posix case preserved", "/worktree", "/worktree/Src/Main.GO", "Src/Main.GO"},
		{"win relative", `C:\repo`, `src\main.go`, "src/main.go"},
		{"win absolute", `C:\repo`, `C:\repo\src\main.go`, "src/main.go"},
		{"win bracket slug", `C:\repo`, `C:\repo\app\[slug]\page.tsx`, "app/[slug]/page.tsx"},
		{"win spaces", `C:\repo`, `C:\repo\my dir\a b.txt`, "my dir/a b.txt"},
		{"win hash and percent", `C:\repo`, `C:\repo\dir#1\100%20file.txt`, "dir#1/100%20file.txt"},
		{"win non-ASCII", `C:\repo`, `C:\repo\café\straße.go`, "café/straße.go"},
		{"win different root case", `C:\Repo`, `c:\repo\Src\Main.GO`, "Src/Main.GO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Relative(tc.root, tc.path)
			if err != nil || got != tc.want {
				t.Fatalf("Relative(%q, %q) = %q, %v; want %q", tc.root, tc.path, got, err, tc.want)
			}
		})
	}
}

func TestWindowsRealFilesADSAndVerbatim(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NTFS ADS and verbatim \\\\?\\ filesystem checks run on Windows")
	}
	root := t.TempDir()
	base := filepath.Join(root, "file.txt")
	if err := os.WriteFile(base, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	adsPath := base + "::$DATA"
	if err := os.WriteFile(adsPath, []byte("after-ads"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotBody, err := os.ReadFile(base)
	if err != nil || string(gotBody) != "after-ads" {
		t.Fatalf("writing %q gave file.txt=%q err=%v", adsPath, gotBody, err)
	}
	if rel, err := Relative(root, adsPath); err != nil || rel != "file.txt" {
		t.Fatalf("Relative(%q, %q) = %q, %v; want file.txt", root, adsPath, rel, err)
	}

	subDir := filepath.Join(root, "dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subFile := filepath.Join(subDir, "x.txt")
	if err := os.WriteFile(subFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	idxPath := subDir + `::$INDEX_ALLOCATION\x.txt`
	if err := os.WriteFile(idxPath, []byte("via-index"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(subFile); err != nil || string(body) != "via-index" {
		t.Fatalf("writing %q gave dir/x.txt=%q err=%v", idxPath, body, err)
	}
	if rel, err := Relative(root, idxPath); err != nil || rel != "dir/x.txt" {
		t.Fatalf("Relative(%q, %q) = %q, %v; want dir/x.txt", root, idxPath, rel, err)
	}

	// Note 4: verbatim \\?\ keeps a trailing dot as a separate file on NTFS.
	dotPath := `\\?\` + base + "."
	if err := os.WriteFile(dotPath, []byte("literal-dot"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dotPath) })
	if body, err := os.ReadFile(base); err != nil || string(body) != "after-ads" {
		t.Fatalf("verbatim trailing dot changed file.txt: %q err=%v", body, err)
	}
	if rel, err := Relative(root, dotPath); err != nil || rel != "file.txt." {
		t.Fatalf("Relative(%q, %q) = %q, %v; want file.txt.", root, dotPath, rel, err)
	}
}

func TestIsAbs(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/worktree", true},
		{"/", true},
		{`C:\repo`, true},
		{"C:/repo", true},
		{`\\server\share\repo`, true},
		{"//server/share/repo", true},
		{`\\?\C:\repo`, true},
		{`\\?\UNC\server\share\repo`, true},
		{`\\.\C:\repo`, true},
		{"//?/C:/repo", true},
		{"//./C:/repo", true},
		{"", false},
		{".", false},
		{"relative/dir", false},
		{`C:secret.go`, false},
		{`D:`, false},
		{`\drive-rooted`, false},
		{`\\?\Volume{1234}\repo`, false},
		{"//server", false},
	} {
		if got := IsAbs(tc.path); got != tc.want {
			t.Errorf("IsAbs(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestResolveWithCWDAndEdgeErrors(t *testing.T) {
	for _, tc := range []struct {
		root, cwd, path, want string
		wantErr               error
	}{
		// Windows drive-relative with and without matching cwd (B2).
		{`C:\repo`, `C:\repo\sub`, `C:secret.go`, "sub/secret.go", nil},
		{`C:\repo`, `C:\repo\sub`, `C:file.txt:stream`, "sub/file.txt", nil},
		{`C:\repo`, `C:\other`, `C:secret.go`, "", ErrEscape},
		{`C:\repo`, `D:\other`, `C:secret.go`, "", ErrUnusable},
		{`C:\repo`, `C:\repo\sub`, `D:outside.txt`, "", ErrEscape},
		{`C:\repo`, `D:\other`, `D:outside.txt`, "", ErrEscape},
		{`C:\repo`, "", `C:secret.go`, "", ErrUnusable},
		// Windows drive-rooted (\... and /...) resolved against cwd's volume.
		{`C:\repo`, `C:\repo\sub`, `\repo\a.go`, "a.go", nil},
		{`C:\repo`, `C:\repo\sub`, "/", "", ErrEscape},
		{`C:\repo`, `D:\other`, `\repo\a.go`, "", ErrEscape},
		{`C:\repo`, "", `\repo\a.go`, "", ErrUnusable},
		{`C:\repo`, "relative", `\repo\a.go`, "", ErrUnusable},
		// Windows ordinary relative and invalid cwd/root/extended spellings.
		{`C:\repo`, `C:\repo\sub`, `a.go`, "sub/a.go", nil},
		{`C:\repo`, "relative", `a.go`, "", ErrUnusable},
		{`C:\repo`, "relative", `C:secret.go`, "", ErrUnusable},
		{`C:\repo`, `C:\repo\sub`, "", "", ErrEscape},
		{`C:rel`, "", `a.go`, "", ErrEscape},
		{`\\?\Volume{1}\repo`, "", `a.go`, "", ErrUnusable},
		{`C:\repo\dir:bad`, "", `a.go`, "", ErrUnusable},
		{`\\?\C:\repo\`, "", `C:\repo\a.go`, "a.go", nil},
		{`\\?\C:\`, "", `C:\a.go`, "a.go", nil},
		{`C:\repo`, "", `\\?\C:\\`, "", ErrUnusable},
		{`C:\repo`, "", `\\.\PhysicalDrive0`, "", ErrUnusable},
		{`\\server\share\repo`, "", `\\server`, "", ErrUnusable},
		{`\\server\share\repo`, "", `\\server\`, "", ErrUnusable},
		{`\\server\share\repo`, "", `\\?\UNC\server\`, "", ErrUnusable},
		{`\\server\share\repo`, "", `\\server\share\repo`, "", ErrEscape},
		{`C:\repo\sub`, "", `C:\repo`, "", ErrEscape},
		// POSIX with subdirectory cwd (B4 & Note 3).
		{"/worktree", "/worktree/nested", "c:/x.txt", "nested/c:/x.txt", nil},
		{"/worktree", "/worktree/nested", `a\b.go`, `nested/a\b.go`, nil},
		{"/worktree", "/worktree/nested", "", "", ErrEscape},
		{"/worktree", "relative", "a.go", "", ErrUnusable},
		{"/worktree", "/other", "a.go", "", ErrEscape},
		{"/worktree", "/other", "/worktree/a.go", "a.go", nil},
	} {
		got, err := Resolve(tc.root, tc.cwd, tc.path)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Resolve(%q, %q, %q) = %q, %v; want error %v", tc.root, tc.cwd, tc.path, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("Resolve(%q, %q, %q) = %q, %v; want %q", tc.root, tc.cwd, tc.path, got, err, tc.want)
		}
	}
}

func TestResolveAbsAndSameDir(t *testing.T) {
	for _, tc := range []struct {
		root, cwd, path, wantAbs, wantDir string
		wantErr                           error
	}{
		{`C:\repo`, `C:\repo\sub`, `C:secret.go`, `C:\repo\sub\secret.go`, `C:\repo\sub`, nil},
		{`C:\repo`, `C:\repo`, "/", `C:\`, `C:\`, nil},
		{`C:\repo`, "", `\\?\C:\repo\held.txt`, `C:\repo\held.txt`, `C:\repo`, nil},
		{`C:\repo`, "", `\\?\C:\repo\held.txt.`, `\\?\C:\repo\held.txt.`, `C:\repo`, nil},
		{`\\server\share\repo`, "", `\\server\share\repo\x`, `\\server\share\repo\x`, `\\server\share\repo`, nil},
		{`\\server\share\repo`, "", `\\server\share`, `\\server\share`, `\\server\share`, nil},
		{`\\server\share\repo`, "", `\\?\UNC\server\share\repo\file.go.`, `\\?\UNC\server\share\repo\file.go.`, `\\server\share\repo`, nil},
		{`C:\repo`, `C:\repo\sub`, `D:outside.txt`, "", "", ErrUnusable},
		{`C:\repo`, "", `C:secret.go`, "", "", ErrUnusable},
		{`C:\repo`, "", `C:\repo\dir:bad\x.txt`, "", "", ErrUnusable},
		{"/worktree", "/worktree/nested", `a\b.go`, `/worktree/nested/a\b.go`, "/worktree/nested", nil},
		{"/worktree", "/worktree/nested", "c:/x.txt", "/worktree/nested/c:/x.txt", "/worktree/nested/c:", nil},
		{"/worktree", "/worktree", "/", "/", "/", nil},
		{"/worktree", "relative", "a.go", "", "", ErrUnusable},
	} {
		abs, dir, err := ResolveAbs(tc.root, tc.cwd, tc.path)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("ResolveAbs(%q, %q, %q) = (%q, %q, %v); want error %v", tc.root, tc.cwd, tc.path, abs, dir, err, tc.wantErr)
			}
			continue
		}
		if err != nil || abs != tc.wantAbs || dir != tc.wantDir {
			t.Errorf("ResolveAbs(%q, %q, %q) = (%q, %q, %v); want (%q, %q)", tc.root, tc.cwd, tc.path, abs, dir, err, tc.wantAbs, tc.wantDir)
		}
	}

	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{`C:\repo`, `c:\REPO`, true},
		{`\\?\C:\repo`, `C:\repo`, true},
		{`\\server\share\repo`, `\\SERVER\SHARE\REPO`, true},
		{`C:\repo`, `D:\repo`, false},
		{`C:\repo`, `C:\repo\sub`, false},
		{`C:\repo`, `C:rel`, false},
		{"/worktree", "/worktree", true},
		{"/worktree", "/worktree/sub", false},
		{"relative", "/worktree", false},
	} {
		if got := sameDir(tc.a, tc.b); got != tc.want {
			t.Errorf("sameDir(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
