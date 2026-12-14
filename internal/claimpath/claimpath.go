// Package claimpath defines the hub's path validation rules for claim and touch paths.
// The hub, edit hooks, and MCP server share these functions so clients reject unusable
// paths with the exact same rules the hub enforces.
package claimpath

import (
	"errors"
	"path"
	"strings"

	"github.com/mateusz-klatt/iris/internal/display"
)

// RefuseControl rejects control characters (every C0 and C1 control character, tab included)
// in claim and touch paths.
func RefuseControl(raw string) error {
	if display.HasControl(raw) {
		return errors.New("claim path must not contain control characters such as a newline")
	}
	return nil
}

// CleanTouch validates a literal repository-relative path for pre-edit touches,
// applying the exact control-character and path rules the hub enforces.
func CleanTouch(raw string) (string, error) {
	if err := RefuseControl(raw); err != nil {
		return "", err
	}
	return Clean(raw, false)
}

// CleanExplicit validates an explicit claim path, forbidding control characters,
// glob syntax, and colons, and requiring repo_wide=true for an empty prefix.
func CleanExplicit(raw, kind string, wide bool) (string, error) {
	if err := RefuseControl(raw); err != nil {
		return "", err
	}
	if strings.ContainsAny(raw, "*?[]") {
		return "", errors.New("explicit claim paths cannot contain *, ?, [ or ]. To cover a directory, use a prefix claim with the directory path")
	}
	if strings.Contains(raw, ":") {
		return "", errors.New("explicit claim paths cannot contain a colon")
	}
	p, err := Clean(raw, true)
	if err == nil && p == "" && (kind != "prefix" || !wide) {
		return "", errors.New("empty prefix needs repo_wide=true")
	}
	return p, err
}

// Clean treats paths reported by tools and Git as literal, repository-relative names.
// Only an explicit repository-wide prefix may name the root.
func Clean(raw string, allowRoot bool) (string, error) {
	if strings.ContainsAny(raw, "\\\x00") || path.IsAbs(raw) {
		return "", errors.New("path must be a relative POSIX path")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", errors.New("path must not contain a parent traversal")
		}
	}
	p := path.Clean(raw)
	if hasDrivePrefix(p) {
		return "", errors.New("path must not have a Windows drive prefix")
	}
	if p == "." {
		if !allowRoot {
			return "", errors.New("path must not be empty")
		}
		return "", nil
	}
	return p, nil
}

func hasDrivePrefix(p string) bool {
	return len(p) >= 2 && p[1] == ':' && (('A' <= p[0] && p[0] <= 'Z') || ('a' <= p[0] && p[0] <= 'z'))
}
