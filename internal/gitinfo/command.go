package gitinfo

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/mateusz-klatt/iris/internal/proc"
)

// ErrGitRoot means that git was not started, because Git for Windows can't work in a checkout
// whose path has a name ending in a dot or a space.
var ErrGitRoot = errors.New("git cannot work in a Windows directory whose path has a name ending in a dot or a space")

// Command is git for the checkout at root, found through PATH as the user's shell finds it. Where
// git could answer for another checkout than root, starting the command fails with ErrGitRoot.
func Command(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := proc.OnPath(ctx, "git", args...)
	cmd.Dir = root
	if gitCannotWork(root) {
		cmd.Err = ErrGitRoot
	}
	return cmd
}

// gitCannotWork reports whether root is a Windows directory that has a name ending in a dot or a
// space, its own or one above it. With Git 2.56.1 on Windows 11 no such checkout works, whether git
// gets its path with the \\?\ prefix or without it and whether core.protectNTFS is on or off. If the
// ending is the root's own, or a single dot above it, git answers for the directory without that
// ending where one exists. Otherwise it fails.
func gitCannotWork(root string) bool {
	// Below a leading slash, as on Linux and macOS, such names are ordinary ones.
	if strings.HasPrefix(root, "/") || !isWindowsFamily(root) {
		return false
	}
	return hasTrailingDotOrSpace(windowsDirs(root))
}

// windowsDirs are the names of the directories in a Windows path, as it spells them. The mark of a
// \\?\ or \\.\ prefix is not one, nor are the server and the share of a network path: git works
// below \\.\C:\ and below a server whose name ends in a dot.
func windowsDirs(root string) []string {
	names := strings.FieldsFunc(root, func(r rune) bool { return r == '/' || r == '\\' })
	volume := 0
	switch {
	case len(names) > 1 && (names[0] == "?" || names[0] == "."):
		volume = 1
		if strings.EqualFold(names[1], "UNC") {
			volume = 4
		}
	case isSlash(root[0]):
		volume = 2
	}
	return names[min(volume, len(names)):]
}

// gitCommand is a Command that stops at ctx together with what it started. git status starts
// another git inside each submodule, and killing only the first left that one running after the
// deadline (docs/research/adr018-git-process-index-2026-11-09.md). On Windows ctx stops only the
// first, and EndWithThisProcess the rest.
func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := Command(ctx, root, args...)
	stopDescendants(cmd)
	return cmd
}
