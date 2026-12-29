package gitinfo

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSameWorktreeKeepsPathSpellingRules(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{`C:\Repo`, "c:/repo/", true},
		{"/src/app", "/src/app/", true},
		{"/src/App", "/src/app", false},
		{`C:\Repo`, `D:\Repo`, false},
		{`\\server\share\Repo`, "//SERVER/share/repo/", true},
		{`\\server\share\Repo`, `\\server\second\Repo`, false},
		{`\\?\C:\outer\child `, `\\?\c:\Outer\child \`, true},
		{`\\?\C:\outer\child `, `\\?\C:\outer\child.`, false},
		{`\\?\C:\outer\child `, `C:\outer\child`, false},
		{`\\?\C:\outer\child `, `//?/C:/outer/child `, false},
		{`\\srv\share`, `/\srv\share`, false},
		{`/\srv\share`, `\\srv\share`, false},
		{`/src/a\b`, "/src/a/b", false},
	} {
		if got := SameWorktree(c.a, c.b); got != c.same {
			t.Errorf("SameWorktree(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}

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
	if got, err := Relative(`\\server\share\repo`, `\\server\alt\repo\x`); !errors.Is(err, ErrEscape) {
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

func TestRelativeWindowsIntermediateTrailingSpaceAndDot(t *testing.T) {
	// Measured on Windows 11: intermediate components never lose trailing spaces or
	// multiple dots, and only lose a single trailing dot when not preceded by a dot.
	for _, tc := range []struct {
		root, path, want string
		wantErr          error
	}{
		{`C:\repo`, `C:\repo \a.txt`, "", ErrEscape},
		{`C:\repo`, `\\.\C:\repo \a.txt`, "", ErrEscape},
		{`C:\repo`, `//?/C:/repo /a.txt`, "", ErrEscape},
		{`\\server\share\repo`, `\\server\share\repo \a.txt`, "", ErrEscape},
		{`\\server\share\repo`, `//?/UNC/server/share/repo /a.txt`, "", ErrEscape},
		{`C:\repo`, `C:\repo.\a.txt`, "a.txt", nil},
		{`C:\repo`, `C:\repo..\a.txt`, "", ErrEscape},
		{`C:\repo`, `C:\repo .\a.txt`, "", ErrEscape},
		{`C:\repo`, `C:\repo. \a.txt`, "", ErrEscape},
		{`C:\repo`, `C:\repo\d . \x.go. .`, "d . /x.go", nil},
		{`C:\repo`, `C:\repo\d.\x.go. .`, "d/x.go", nil},
	} {
		got, err := Relative(tc.root, tc.path)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("Relative(%q, %q) = %q, %v; want error %v", tc.root, tc.path, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("Relative(%q, %q) = %q, %v; want %q", tc.root, tc.path, got, err, tc.want)
		}
	}
}

func TestWindowsRealDirectoriesTrailingSpaceAndDot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NTFS trailing-space and trailing-dot directory check runs on Windows")
	}
	base := t.TempDir()
	dirPlain := filepath.Join(base, "repo")
	dirSpace := `\\?\` + base + `\repo `
	dirDot := `\\?\` + base + `\repo.`
	t.Cleanup(func() {
		_ = os.RemoveAll(dirSpace)
		_ = os.RemoveAll(dirDot)
	})
	for _, d := range []string{dirPlain, dirSpace, dirDot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, body := range map[string]string{
		filepath.Join(dirPlain, "a.txt"): "PLAIN",
		dirSpace + `\a.txt`:              "SPACE",
		dirDot + `\a.txt`:                "DOT",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	slashBase := filepath.ToSlash(base)
	uncBase := `\\localhost\` + base[:1] + `$` + base[2:]
	for _, sp := range []struct {
		name, root, repoRoot, sep string
	}{
		{"plain", base, dirPlain, `\`},
		{"dev", `\\.\` + base, dirPlain, `\`},
		{"fwd-ext", `//?/` + slashBase, dirPlain, `/`},
		{"unc", uncBase, uncBase + `\repo`, `\`},
	} {
		t.Run(sp.name, func(t *testing.T) {
			spaceFile := sp.root + sp.sep + "repo " + sp.sep + "a.txt"
			if body, err := os.ReadFile(spaceFile); err != nil || string(body) != "SPACE" {
				t.Fatalf("ReadFile(%q) = %q, %v; want SPACE", spaceFile, body, err)
			}
			if got, err := Relative(sp.repoRoot, spaceFile); !errors.Is(err, ErrEscape) {
				t.Fatalf("Relative(%q, %q) = %q, %v; want ErrEscape (must not map repo  into repo)", sp.repoRoot, spaceFile, got, err)
			}

			dotDirFile := sp.root + sp.sep + "repo." + sp.sep + "a.txt"
			if body, err := os.ReadFile(dotDirFile); err != nil || string(body) != "PLAIN" {
				t.Fatalf("ReadFile(%q) = %q, %v; want PLAIN", dotDirFile, body, err)
			}
			if got, err := Relative(sp.repoRoot, dotDirFile); err != nil || got != "a.txt" {
				t.Fatalf("Relative(%q, %q) = %q, %v; want a.txt", sp.repoRoot, dotDirFile, got, err)
			}

			for _, leaf := range []string{"a.txt.", "a.txt "} {
				p := sp.root + sp.sep + "repo" + sp.sep + leaf
				if body, err := os.ReadFile(p); err != nil || string(body) != "PLAIN" {
					t.Fatalf("ReadFile(%q) = %q, %v; want PLAIN", p, body, err)
				}
				if got, err := Relative(sp.repoRoot, p); err != nil || got != "a.txt" {
					t.Fatalf("Relative(%q, %q) = %q, %v; want a.txt", sp.repoRoot, p, got, err)
				}
			}
		})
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
		{`C:\repo`, `C:\work`, `C:secret.go`, "", ErrEscape},
		{`C:\repo`, `D:\work`, `C:secret.go`, "", ErrUnusable},
		{`C:\repo`, `C:\repo\sub`, `D:outside.txt`, "", ErrEscape},
		{`C:\repo`, `D:\work`, `D:outside.txt`, "", ErrEscape},
		{`C:\repo`, "", `C:secret.go`, "", ErrUnusable},
		// Windows drive-rooted (\... and /...) resolved against cwd's volume.
		{`C:\repo`, `C:\repo\sub`, `\repo\a.go`, "a.go", nil},
		{`C:\repo`, `C:\repo\sub`, "/", "", ErrEscape},
		{`C:\repo`, `D:\work`, `\repo\a.go`, "", ErrEscape},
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

func TestResolvePathAndSameDir(t *testing.T) {
	for _, tc := range []struct {
		root, cwd, path, wantDir, relRoot, wantRel string
		wantErr, relErr                            error
	}{
		{`C:\repo`, `C:\repo\sub`, `C:secret.go`, `C:\repo\sub`, `C:\repo`, "sub/secret.go", nil, nil},
		{`C:\repo`, `C:\repo`, "/", `C:\`, `C:\repo`, "", nil, ErrEscape},
		{`C:\repo`, "", `\\?\C:\repo\held.txt`, `C:\repo`, `C:\repo`, "held.txt", nil, nil},
		{`C:\repo`, "", `\\?\C:\repo\held.txt.`, `C:\repo`, `C:\repo`, "held.txt.", nil, nil},
		{`C:\repo`, "", `C:\repo\file.txt.::$DATA`, `C:\repo`, `C:\repo`, "file.txt.", nil, nil},
		{`C:\repo`, "", `C:\repo\file.txt ::$DATA`, `C:\repo`, `C:\repo`, "file.txt ", nil, nil},
		{`C:\repo`, "", `C:\repo \a.txt`, `\\?\C:\repo `, `C:\repo`, "", nil, ErrEscape},
		{`\\server\share\repo`, "", `\\server\share\repo\x`, `\\server\share\repo`, `\\server\share\repo`, "x", nil, nil},
		{`\\server\share\repo`, "", `\\server\share`, `\\server\share`, `\\server\share\repo`, "", nil, ErrEscape},
		{`\\server\share\repo`, "", `\\server\share\repo \x`, `\\?\UNC\server\share\repo `, `\\server\share\repo`, "", nil, ErrEscape},
		{`\\server\share\repo`, "", `\\?\UNC\server\share\repo\file.go.`, `\\server\share\repo`, `\\server\share\repo`, "file.go.", nil, nil},
		{`C:\repo`, `C:\repo\sub`, `D:outside.txt`, "", "", "", ErrUnusable, nil},
		{`C:\repo`, "", `C:secret.go`, "", "", "", ErrUnusable, nil},
		{`C:\repo`, "", `C:\repo\dir:bad\x.txt`, "", "", "", ErrUnusable, nil},
		{"/worktree", "/worktree/nested", `a\b.go`, "/worktree/nested", "/worktree", `nested/a\b.go`, nil, nil},
		{"/worktree", "/worktree/nested", "c:/x.txt", "/worktree/nested/c:", "/worktree", "nested/c:/x.txt", nil, nil},
		{"/worktree", "/worktree", "/", "/", "/worktree", "", nil, ErrEscape},
		{"/worktree", "relative", "a.go", "", "", "", ErrUnusable, nil},
	} {
		rp, err := ResolvePath(tc.root, tc.cwd, tc.path)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("ResolvePath(%q, %q, %q) = %+v, %v; want error %v", tc.root, tc.cwd, tc.path, rp, err, tc.wantErr)
			}
			continue
		}
		if err != nil || rp.Dir() != tc.wantDir {
			t.Errorf("ResolvePath(%q, %q, %q) dir = %q, err = %v; want dir %q", tc.root, tc.cwd, tc.path, rp.Dir(), err, tc.wantDir)
			continue
		}
		gotRel, relErr := rp.RelativeTo(tc.relRoot)
		if tc.relErr != nil {
			if !errors.Is(relErr, tc.relErr) {
				t.Errorf("RelativeTo(%q) = %q, %v; want error %v", tc.relRoot, gotRel, relErr, tc.relErr)
			}
			continue
		}
		if relErr != nil || gotRel != tc.wantRel {
			t.Errorf("RelativeTo(%q) = %q, %v; want %q", tc.relRoot, gotRel, relErr, tc.wantRel)
		}
	}

	// Cross-family and invalid-root RelativeTo rejections.
	winRP, err := ResolvePath(`C:\repo`, "", `C:\repo\a.go`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := winRP.RelativeTo("/worktree"); !errors.Is(err, ErrEscape) {
		t.Errorf("win RelativeTo POSIX = %v, want ErrEscape", err)
	}
	if _, err := winRP.RelativeTo(`\\?\Volume{1}\repo`); !errors.Is(err, ErrUnusable) {
		t.Errorf("win RelativeTo Volume = %v, want ErrUnusable", err)
	}
	if _, err := winRP.RelativeTo(`D:\repo`); !errors.Is(err, ErrEscape) {
		t.Errorf("win RelativeTo D: = %v, want ErrEscape", err)
	}
	posixRP, err := ResolvePath("/worktree", "", "/worktree/a.go")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := posixRP.RelativeTo(`C:\repo`); !errors.Is(err, ErrEscape) {
		t.Errorf("POSIX RelativeTo Windows = %v, want ErrEscape", err)
	}
	if _, err := posixRP.RelativeTo("relative"); !errors.Is(err, ErrEscape) {
		t.Errorf("POSIX RelativeTo relative = %v, want ErrEscape", err)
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

func TestVerbatimRootPrefixesOnlyANameThatWin32WouldStrip(t *testing.T) {
	for _, tc := range []struct{ dir, want string }{
		{`C:\outer\child `, `\\?\C:\outer\child `},
		{`c:\outer\child..`, `\\?\C:\outer\child..`},
		{`C:\my \child `, `\\?\C:\my \child `},
		{`\\server\share\child `, `\\?\UNC\server\share\child `},
		{`\\.\C:\outer\child `, `\\?\C:\outer\child `},
		{`C:\my \repo`, `C:\my \repo`},
		{`c:\outer\child`, `c:\outer\child`},
		{`C:\`, `C:\`},
		{`\\?\C:\outer\child `, `\\?\C:\outer\child `},
		{`\\.\pipe\child `, `\\.\pipe\child `},
		{"/outer/child ", "/outer/child "},
		{`/\server\share/child `, `/\server\share/child `},
	} {
		if got := verbatimRoot(tc.dir); got != tc.want {
			t.Errorf("verbatimRoot(%q) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}

func TestVerbatimDirPreservesTrailingDotsAndSpacesWithoutWin32Normalization(t *testing.T) {
	for _, tc := range []struct {
		dir  string
		want string
		ok   bool
	}{
		{`C:\outer\sub.`, `\\?\C:\outer\sub.`, true},
		{`c:\outer\sub.\deep`, `\\?\C:\outer\sub.\deep`, true},
		{`C:\outer\child `, `\\?\C:\outer\child `, true},
		{`C:\outer\sub`, "", false},
		{`\\?\C:\outer \sub.`, `\\?\C:\outer \sub.`, true},
		{`\\?\C:\outer\sub`, "", false},
		{`\\server\share\outer\sub.`, `\\?\UNC\server\share\outer\sub.`, true},
		{`//server/share/outer/child `, `\\?\UNC\server\share\outer\child `, true},
		{`\\server\share\outer\sub`, "", false},
		{`\\.\C:\outer\sub.`, "", false},
		{`//?/C:/outer/sub.`, "", false},
		{"/outer/sub.", "", false},
		{`relative\sub.`, "", false},
	} {
		got, ok := VerbatimDir(tc.dir)
		if got != tc.want || ok != tc.ok {
			t.Errorf("VerbatimDir(%q) = (%q, %v), want (%q, %v)", tc.dir, got, ok, tc.want, tc.ok)
		}
	}
}
