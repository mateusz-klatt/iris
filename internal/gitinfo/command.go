package gitinfo

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/mateusz-klatt/iris/internal/proc"
)

// ErrVerbatimGitRoot is returned when a Windows checkout path has a directory component ending in
// a dot or space: Git for Windows either fails to start there or silently runs in a sibling
// directory without the trailing dot or space (#768).
var ErrVerbatimGitRoot = errors.New("git cannot run in a Windows checkout whose name ends in a dot or space")

// NeedsVerbatimRoot reports whether root is a Windows checkout path containing a directory
// component whose name ends in a dot or space (with or without the \\?\ prefix). POSIX paths
// starting with "/" return false.
func NeedsVerbatimRoot(root string) bool {
	if strings.HasPrefix(root, "/") || !isWindowsFamily(root) {
		return false
	}
	if strings.HasPrefix(root, `\\?\`) {
		wp, err := parseWindowsPath(root)
		return err == nil && hasTrailingDotOrSpace(wp.parts)
	}
	for _, seg := range strings.Split(strings.ReplaceAll(root, `\`, "/"), "/") {
		if seg != "" && seg != "." && seg != ".." && strings.TrimRight(seg, ". ") != seg {
			return true
		}
	}
	return false
}

// gitCommand is a git command that stops at ctx together with what it started. git status starts
// another git inside each submodule, and killing only the first left that one running after the
// deadline (docs/research/adr018-git-process-index-2026-11-09.md).
//
// git is found through PATH, as the user's shell finds it.
func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := proc.OnPath(ctx, "git", args...)
	cmd.Dir = root
	stopDescendants(cmd)
	return cmd
}
