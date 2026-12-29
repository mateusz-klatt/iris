// Package gitinfo reads worktree identity from git files.
// It never runs the git binary: a hook cannot afford that, especially on Windows.
package gitinfo

import (
	"errors"
	"strings"
)

// ErrEscape means path is outside the worktree or walks out with "..".
var ErrEscape = errors.New("path escapes the worktree")

// ErrUnusable means path cannot be resolved safely to a single file path, so Iris
// refuses to guess and lets the caller report an observation or error instead.
var ErrUnusable = errors.New("path cannot be resolved safely")

// IsAbs reports whether p is an absolute POSIX or Windows path.
// Windows drive-relative paths (C:foo) and drive-rooted paths (\foo) are not absolute.
func IsAbs(p string) bool {
	if isWindowsFamily(p) {
		wp, err := parseWindowsPath(p)
		return err == nil && wp.kind == winAbs
	}
	return strings.HasPrefix(p, "/")
}

// Relative returns path relative to the worktree root, using forward slashes.
// Ordinary relative inputs are resolved against root. ".." that leaves the worktree is rejected.
// The path family (Windows vs POSIX) is determined by root, so both rule sets work on every OS.
func Relative(root, path string) (string, error) {
	return Resolve(root, "", path)
}

// Resolve returns path relative to root, resolving relative, Windows drive-relative, and
// Windows drive-rooted paths against cwd when supplied. On Windows, drive-relative paths
// (such as C:secret.go) resolve only against a cwd on the same drive and never against root;
// on another drive they return ErrEscape. On POSIX roots, backslashes and drive-like names
// (such as c:/x.txt) stay literal relative names.
func Resolve(root, cwd, path string) (string, error) {
	if isWindowsFamily(root) {
		rp, pp, err := resolveWindows(root, cwd, path)
		if err != nil {
			return "", err
		}
		if pp.kind == winDriveRel {
			if pp.vol != rp.vol {
				return "", ErrEscape
			}
			return "", ErrUnusable
		}
		if rp.vol != pp.vol {
			return "", ErrEscape
		}
		rest, ok := matchPrefix(rp.parts, pp.parts, true)
		if !ok || len(rest) == 0 {
			return "", ErrEscape
		}
		return strings.Join(rest, "/"), nil
	}
	rp, pp, err := resolvePOSIX(root, cwd, path)
	if err != nil {
		return "", err
	}
	rest, ok := matchPrefix(rp, pp, false)
	if !ok || len(rest) == 0 {
		return "", ErrEscape
	}
	return strings.Join(rest, "/"), nil
}

// ResolvedPath holds a path that has already been parsed and normalized once under
// its root's Windows or POSIX rules. Carrying it through checkout placement avoids
// re-parsing a formatted string, guaranteeing plain and grouped touches agree on
// the exact repository-relative key.
type ResolvedPath struct {
	windows bool
	win     winPath
	posix   []string
	dir     string
}

// Dir is the parent directory of the resolved path, for checkout discovery (Place).
func (p ResolvedPath) Dir() string { return p.dir }

// RelativeTo returns p relative to root without re-parsing or re-normalizing p's segments.
func (p ResolvedPath) RelativeTo(root string) (string, error) {
	if p.windows {
		if !isWindowsFamily(root) {
			return "", ErrEscape
		}
		rp, err := parseWindowsBase(root)
		if err != nil {
			return "", err
		}
		if rp.vol != p.win.vol {
			return "", ErrEscape
		}
		rest, ok := matchPrefix(rp.parts, p.win.parts, true)
		if !ok || len(rest) == 0 {
			return "", ErrEscape
		}
		return strings.Join(rest, "/"), nil
	}
	if isWindowsFamily(root) || !strings.HasPrefix(root, "/") {
		return "", ErrEscape
	}
	rp := clean(strings.Split(root, "/"), true)
	rest, ok := matchPrefix(rp, p.posix, false)
	if !ok || len(rest) == 0 {
		return "", ErrEscape
	}
	return strings.Join(rest, "/"), nil
}

// ResolvePath resolves path once under root's path family and cwd, returning its
// normalized components and parent directory for checkout placement. Ordinary relative
// paths fall back to root when cwd is empty; Windows drive-relative and drive-rooted
// paths require a matching cwd and otherwise return ErrUnusable.
func ResolvePath(root, cwd, path string) (ResolvedPath, error) {
	if isWindowsFamily(root) {
		_, pp, err := resolveWindows(root, cwd, path)
		if err != nil {
			return ResolvedPath{}, err
		}
		if pp.kind != winAbs {
			return ResolvedPath{}, ErrUnusable
		}
		dirParts := pp.parts
		if len(dirParts) > 0 {
			dirParts = dirParts[:len(dirParts)-1]
		}
		return ResolvedPath{
			windows: true,
			win:     pp,
			dir:     formatWindowsDir(pp, dirParts),
		}, nil
	}
	_, pp, err := resolvePOSIX(root, cwd, path)
	if err != nil {
		return ResolvedPath{}, err
	}
	dirParts := pp
	if len(dirParts) > 0 {
		dirParts = dirParts[:len(dirParts)-1]
	}
	return ResolvedPath{
		posix: pp,
		dir:   "/" + strings.Join(dirParts, "/"),
	}, nil
}

// sameDir reports whether dir names the same directory as root under root's path rules.
func sameDir(root, dir string) bool {
	if isWindowsFamily(root) {
		rp, pp, err := resolveWindows(root, "", dir)
		if err != nil || pp.kind != winAbs || rp.vol != pp.vol {
			return false
		}
		rest, ok := matchPrefix(rp.parts, pp.parts, true)
		return ok && len(rest) == 0
	}
	rp, pp, err := resolvePOSIX(root, "", dir)
	if err != nil {
		return false
	}
	rest, ok := matchPrefix(rp, pp, false)
	return ok && len(rest) == 0
}

// SameWorktree compares recorded worktree spellings. Windows drive and UNC paths
// fold case and separators, while POSIX paths keep case and backslashes. Both
// ignore trailing separators. Verbatim Windows paths keep their distinct prefix
// and their trailing dots and spaces.
func SameWorktree(a, b string) bool {
	windows := func(p string) bool {
		return (len(p) >= 2 && isDriveLetter(p[0]) && p[1] == ':') ||
			strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
	}
	aWindows, bWindows := windows(a), windows(b)
	if aWindows || bWindows {
		if aWindows != bWindows || strings.HasPrefix(a, `\\?\`) != strings.HasPrefix(b, `\\?\`) {
			return false
		}
		fold := func(p string) string { return strings.TrimRight(strings.ReplaceAll(p, "\\", "/"), "/") }
		return strings.EqualFold(fold(a), fold(b))
	}
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func matchPrefix(root, target []string, fold bool) ([]string, bool) {
	if len(target) < len(root) {
		return nil, false
	}
	for i, seg := range root {
		if target[i] != seg && (!fold || !strings.EqualFold(target[i], seg)) {
			return nil, false
		}
	}
	return target[len(root):], true
}

func resolvePOSIX(root, cwd, p string) (rp, pp []string, err error) {
	if !strings.HasPrefix(root, "/") {
		return nil, nil, ErrEscape
	}
	rp = clean(strings.Split(root, "/"), true)
	if p == "" {
		return rp, nil, ErrEscape
	}
	if strings.HasPrefix(p, "/") {
		return rp, clean(strings.Split(p, "/"), true), nil
	}
	base := rp
	if cwd != "" {
		if !strings.HasPrefix(cwd, "/") {
			return nil, nil, ErrUnusable
		}
		base = clean(strings.Split(cwd, "/"), true)
	}
	rel := clean(strings.Split(p, "/"), false)
	return rp, clean(append(append([]string{}, base...), rel...), true), nil
}

type winKind uint8

const (
	winRel winKind = iota
	winAbs
	winDriveRel
	winRootRel
)

type winPath struct {
	kind   winKind
	vol    string
	drive  string
	server string
	share  string
	parts  []string
}

func resolveWindows(root, cwd, p string) (rp, pp winPath, err error) {
	rp, err = parseWindowsBase(root)
	if err != nil {
		return winPath{}, winPath{}, err
	}
	if p == "" {
		return rp, winPath{}, ErrEscape
	}
	pp, err = parseWindowsPath(p)
	if err != nil {
		return winPath{}, winPath{}, err
	}
	switch pp.kind {
	case winRel:
		base := rp
		if cwd != "" {
			base, err = parseWindowsBase(cwd)
			if err != nil {
				return winPath{}, winPath{}, ErrUnusable
			}
		}
		pp = joinWin(base, pp.parts)
	case winDriveRel:
		if cwd != "" {
			base, baseErr := parseWindowsBase(cwd)
			if baseErr != nil {
				return winPath{}, winPath{}, ErrUnusable
			}
			if base.vol == pp.vol {
				pp = joinWin(base, pp.parts)
			}
		}
	case winRootRel:
		if cwd == "" {
			return winPath{}, winPath{}, ErrUnusable
		}
		base, baseErr := parseWindowsBase(cwd)
		if baseErr != nil {
			return winPath{}, winPath{}, ErrUnusable
		}
		pp = winPath{kind: winAbs, vol: base.vol, drive: base.drive, server: base.server, share: base.share, parts: pp.parts}
	}
	if pp.kind == winAbs {
		pp.parts, err = stripWindowsADS(pp.parts, false)
		if err != nil {
			return winPath{}, winPath{}, err
		}
	}
	return rp, pp, nil
}

func parseWindowsBase(s string) (winPath, error) {
	wp, err := parseWindowsPath(s)
	if err != nil {
		return winPath{}, err
	}
	if wp.kind != winAbs {
		return winPath{}, ErrEscape
	}
	wp.parts, err = stripWindowsADS(wp.parts, true)
	if err != nil {
		return winPath{}, err
	}
	return wp, nil
}

func joinWin(base winPath, rel []string) winPath {
	return winPath{
		kind:   winAbs,
		vol:    base.vol,
		drive:  base.drive,
		server: base.server,
		share:  base.share,
		parts:  clean(append(append([]string{}, base.parts...), rel...), true),
	}
}

func isDriveLetter(b byte) bool {
	return ('A' <= b && b <= 'Z') || ('a' <= b && b <= 'z')
}

func isSlash(b byte) bool {
	return b == '\\' || b == '/'
}

func isWindowsFamily(s string) bool {
	return (len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':') || (len(s) >= 2 && isSlash(s[0]) && isSlash(s[1]))
}

func parseWindowsPath(s string) (winPath, error) {
	// Exact verbatim extended-length prefix \\?\ bypasses Win32 normalization:
	// Windows rejects forward slashes, "." and "..", and does not strip trailing dots or spaces.
	if strings.HasPrefix(s, `\\?\`) {
		rest := s[4:]
		if strings.Contains(rest, "/") {
			return winPath{}, ErrUnusable
		}
		wp, tail, err := parseExtendedVolume(rest)
		if err != nil {
			return winPath{}, err
		}
		parts, err := splitVerbatim(tail)
		if err != nil {
			return winPath{}, err
		}
		wp.parts = parts
		return wp, nil
	}
	// Non-verbatim device and forward-slash extended prefixes (\\.\, //?/, //./ and mixed
	// slash variants) go through Win32 normalization before reaching the filesystem.
	if len(s) >= 4 && isSlash(s[0]) && isSlash(s[1]) && (s[2] == '?' || s[2] == '.') && isSlash(s[3]) {
		norm := strings.ReplaceAll(s, "/", `\`)
		wp, tail, err := parseExtendedVolume(norm[4:])
		if err != nil {
			return winPath{}, err
		}
		wp.parts = cleanWindowsTail(tail, true)
		return wp, nil
	}
	// Standard UNC paths (\\server\share or //server/share), also Win32-normalized.
	if len(s) >= 2 && isSlash(s[0]) && isSlash(s[1]) {
		norm := strings.ReplaceAll(s, "/", `\`)
		server, share, tail, err := parseUNC(norm[2:])
		if err != nil {
			return winPath{}, err
		}
		return winPath{
			kind:   winAbs,
			vol:    "unc:" + strings.ToLower(server) + "/" + strings.ToLower(share),
			server: server,
			share:  share,
			parts:  cleanWindowsTail(tail, true),
		}, nil
	}
	// Drive-letter paths: C:\... / C:/... (absolute) or C:... (drive-relative).
	if len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':' {
		norm := strings.ReplaceAll(s, "/", `\`)
		drive := strings.ToUpper(norm[:1])
		vol := "drive:" + drive
		rest := norm[2:]
		if strings.HasPrefix(rest, `\`) {
			return winPath{
				kind:  winAbs,
				vol:   vol,
				drive: drive,
				parts: cleanWindowsTail(rest[1:], true),
			}, nil
		}
		return winPath{
			kind:  winDriveRel,
			vol:   vol,
			drive: drive,
			parts: cleanWindowsTail(rest, false),
		}, nil
	}
	// Drive-rooted path: single leading \ or /, relative to the current drive's root.
	if len(s) >= 1 && isSlash(s[0]) {
		norm := strings.ReplaceAll(s, "/", `\`)
		return winPath{
			kind:  winRootRel,
			parts: cleanWindowsTail(norm[1:], true),
		}, nil
	}
	// Ordinary relative path.
	norm := strings.ReplaceAll(s, "/", `\`)
	return winPath{
		kind:  winRel,
		parts: cleanWindowsTail(norm, false),
	}, nil
}

func cleanWindowsTail(tail string, abs bool) []string {
	trailingSlash := strings.HasSuffix(tail, `\`)
	return WindowsNames(clean(strings.Split(tail, `\`), abs), trailingSlash)
}

func parseExtendedVolume(rest string) (winPath, string, error) {
	if len(rest) >= 3 && isDriveLetter(rest[0]) && rest[1] == ':' && rest[2] == '\\' {
		drive := strings.ToUpper(rest[:1])
		return winPath{kind: winAbs, vol: "drive:" + drive, drive: drive}, rest[3:], nil
	}
	if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
		server, share, tail, err := parseUNC(rest[4:])
		if err != nil {
			return winPath{}, "", err
		}
		return winPath{
			kind:   winAbs,
			vol:    "unc:" + strings.ToLower(server) + "/" + strings.ToLower(share),
			server: server,
			share:  share,
		}, tail, nil
	}
	return winPath{}, "", ErrUnusable
}

func parseUNC(rest string) (server, share, tail string, err error) {
	server, afterServer, ok := strings.Cut(rest, `\`)
	if !ok || !validUNCPart(server) {
		return "", "", "", ErrUnusable
	}
	share, tail, _ = strings.Cut(afterServer, `\`)
	if !validUNCPart(share) {
		return "", "", "", ErrUnusable
	}
	return server, share, tail, nil
}

func validUNCPart(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.Contains(s, ":")
}

func splitVerbatim(tail string) ([]string, error) {
	if tail == "" {
		return nil, nil
	}
	if strings.HasSuffix(tail, `\`) {
		tail = tail[:len(tail)-1]
		if tail == "" {
			return nil, ErrUnusable
		}
	}
	raw := strings.Split(tail, `\`)
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "" || seg == "." || seg == ".." {
			return nil, ErrUnusable
		}
		parts = append(parts, seg)
	}
	return parts, nil
}

// stripWindowsADS resolves NTFS alternate data streams to the file or directory they belong to,
// and rejects stream spellings that cannot be mapped safely.
func stripWindowsADS(parts []string, allDirs bool) ([]string, error) {
	out := make([]string, len(parts))
	for i, seg := range parts {
		base, rest, hasColon := strings.Cut(seg, ":")
		if !hasColon {
			out[i] = seg
			continue
		}
		if strings.TrimRight(base, ". ") == "" {
			return nil, ErrUnusable
		}
		if allDirs || i < len(parts)-1 {
			if !strings.EqualFold(rest, ":$INDEX_ALLOCATION") && !strings.EqualFold(rest, "$I30:$INDEX_ALLOCATION") {
				return nil, ErrUnusable
			}
			out[i] = base
			continue
		}
		name, kind, hasKind := strings.Cut(rest, ":")
		if hasKind {
			if kind == "" || strings.Contains(kind, ":") {
				return nil, ErrUnusable
			}
		} else if name == "" {
			return nil, ErrUnusable
		}
		out[i] = base
	}
	return out, nil
}

// formatWindowsDir builds an OS directory path for Place/os.Lstat. Whenever any
// component ends in a dot or space, it uses the verbatim \\?\ prefix so Win32
// does not strip it and inspect a different directory on disk.
func formatWindowsDir(wp winPath, parts []string) string {
	useVerbatim := hasTrailingDotOrSpace(parts)
	var prefix string
	if wp.drive != "" {
		if useVerbatim {
			prefix = `\\?\` + wp.drive + `:\`
		} else {
			prefix = wp.drive + `:\`
		}
	} else {
		if useVerbatim {
			prefix = `\\?\UNC\` + wp.server + `\` + wp.share
		} else {
			prefix = `\\` + wp.server + `\` + wp.share
		}
		if len(parts) > 0 {
			prefix += `\`
		}
	}
	return prefix + strings.Join(parts, `\`)
}

// verbatimRoot gives a checkout root whose own name ends in a dot or space the \\?\ prefix. Win32
// keeps such an ending in the middle of a path, so .git is found below the plain spelling, but
// strips it at the end, where the root would name its sibling. Any other root stays as it is.
func verbatimRoot(dir string) string {
	if strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, `\\?\`) || strings.TrimRight(dir, ". ") == dir {
		return dir
	}
	// The separator keeps the ending, which a final component would lose.
	wp, err := parseWindowsPath(dir + `\`)
	if err != nil {
		return dir
	}
	return formatWindowsDir(wp, wp.parts)
}

// VerbatimDir returns dir with the Win32 verbatim \\?\ prefix when dir is an
// absolute Windows drive or UNC path containing a component that ends in a dot
// or space, preserving those endings instead of applying Win32 normalization.
// It returns false for POSIX paths, relative paths, and Windows paths with no
// trailing dot or space.
func VerbatimDir(dir string) (string, bool) {
	if strings.HasPrefix(dir, `\\?\`) {
		if hasTrailingDotOrSpace(strings.Split(dir[4:], `\`)) {
			return dir, true
		}
		return "", false
	}
	if len(dir) >= 3 && isDriveLetter(dir[0]) && dir[1] == ':' && isSlash(dir[2]) {
		parts := clean(strings.Split(strings.ReplaceAll(dir[3:], "/", `\`), `\`), true)
		if !hasTrailingDotOrSpace(parts) {
			return "", false
		}
		return `\\?\` + strings.ToUpper(dir[:1]) + `:\` + strings.Join(parts, `\`), true
	}
	if len(dir) >= 2 && isSlash(dir[0]) && isSlash(dir[1]) {
		norm := strings.ReplaceAll(dir, "/", `\`)
		server, share, tail, err := parseUNC(norm[2:])
		if err != nil || server == "?" {
			return "", false
		}
		parts := clean(strings.Split(tail, `\`), true)
		if !hasTrailingDotOrSpace(parts) {
			return "", false
		}
		return `\\?\UNC\` + server + `\` + share + `\` + strings.Join(parts, `\`), true
	}
	return "", false
}

func hasTrailingDotOrSpace(parts []string) bool {
	for _, seg := range parts {
		if strings.TrimRight(seg, ". ") != seg {
			return true
		}
	}
	return false
}

// WindowsNames applies Win32's trailing dot/space normalization (measured on Windows 11):
// intermediate components (and a final component followed by a separator) strip at most
// one trailing '.' when preceded by a non-'.' character and keep trailing spaces intact;
// a final component without a trailing separator strips all trailing dots and spaces
// unless the name is made solely of them.
func WindowsNames(parts []string, trailingSlash bool) []string {
	out := make([]string, len(parts))
	for i, seg := range parts {
		if i < len(parts)-1 || trailingSlash {
			if len(seg) >= 2 && seg[len(seg)-1] == '.' && seg[len(seg)-2] != '.' {
				seg = seg[:len(seg)-1]
			}
		} else if t := strings.TrimRight(seg, ". "); t != "" {
			seg = t
		}
		out[i] = seg
	}
	return out
}

// clean drops "." and applies "..". On an absolute path, ".." at the volume
// root is a no-op. On a relative path it is kept so a later join can see the escape.
func clean(raw []string, abs bool) []string {
	var parts []string
	for _, seg := range raw {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(parts) > 0 && parts[len(parts)-1] != ".." {
				parts = parts[:len(parts)-1]
				continue
			}
			if abs {
				continue
			}
			parts = append(parts, "..")
			continue
		}
		parts = append(parts, seg)
	}
	return parts
}
