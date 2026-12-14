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

// ResolveAbs resolves path to its canonical absolute path and parent directory using
// root's path family and cwd. Ordinary relative paths fall back to root when cwd is empty;
// Windows drive-relative and drive-rooted paths require a matching cwd and otherwise return
// ErrUnusable so callers never guess a file in the wrong directory.
func ResolveAbs(root, cwd, path string) (abs, dir string, err error) {
	if isWindowsFamily(root) {
		_, pp, err := resolveWindows(root, cwd, path)
		if err != nil {
			return "", "", err
		}
		if pp.kind != winAbs {
			return "", "", ErrUnusable
		}
		abs = formatWindowsPath(pp, pp.parts)
		dirParts := pp.parts
		if len(dirParts) > 0 {
			dirParts = dirParts[:len(dirParts)-1]
		}
		dir = formatWindowsPath(pp, dirParts)
		return abs, dir, nil
	}
	_, pp, err := resolvePOSIX(root, cwd, path)
	if err != nil {
		return "", "", err
	}
	abs = "/" + strings.Join(pp, "/")
	dirParts := pp
	if len(dirParts) > 0 {
		dirParts = dirParts[:len(dirParts)-1]
	}
	dir = "/" + strings.Join(dirParts, "/")
	return abs, dir, nil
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
	kind     winKind
	vol      string
	drive    string
	server   string
	share    string
	verbatim bool
	parts    []string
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
		kind:     winAbs,
		vol:      base.vol,
		drive:    base.drive,
		server:   base.server,
		share:    base.share,
		verbatim: base.verbatim,
		parts:    clean(append(append([]string{}, base.parts...), rel...), true),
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
		wp.verbatim = true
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
		wp.parts = win32Names(clean(strings.Split(tail, `\`), true))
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
			parts:  win32Names(clean(strings.Split(tail, `\`), true)),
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
				parts: win32Names(clean(strings.Split(rest[1:], `\`), true)),
			}, nil
		}
		return winPath{
			kind:  winDriveRel,
			vol:   vol,
			drive: drive,
			parts: win32Names(clean(strings.Split(rest, `\`), false)),
		}, nil
	}
	// Drive-rooted path: single leading \ or /, relative to the current drive's root.
	if len(s) >= 1 && isSlash(s[0]) {
		norm := strings.ReplaceAll(s, "/", `\`)
		return winPath{
			kind:  winRootRel,
			parts: win32Names(clean(strings.Split(norm[1:], `\`), true)),
		}, nil
	}
	// Ordinary relative path.
	norm := strings.ReplaceAll(s, "/", `\`)
	return winPath{
		kind:  winRel,
		parts: win32Names(clean(strings.Split(norm, `\`), false)),
	}, nil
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

func formatWindowsPath(wp winPath, parts []string) string {
	useVerbatim := wp.verbatim && hasTrailingDotOrSpace(parts)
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

func hasTrailingDotOrSpace(parts []string) bool {
	for _, seg := range parts {
		if strings.TrimRight(seg, ". ") != seg {
			return true
		}
	}
	return false
}

// win32Names drops the trailing dots and spaces that Win32 removes from every name.
// A name made only of them is left alone, as Win32 does not reduce it to nothing.
func win32Names(parts []string) []string {
	out := make([]string, len(parts))
	for i, seg := range parts {
		out[i] = seg
		if t := strings.TrimRight(seg, ". "); t != "" {
			out[i] = t
		}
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
