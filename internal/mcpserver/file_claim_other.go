//go:build !windows

package mcpserver

import (
	"path/filepath"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func placeTarget(own gitinfo.Repo, clean string, places map[string]gitinfo.Repo) gitinfo.Repo {
	abs := filepath.Join(own.Worktree, filepath.FromSlash(clean))
	return gitinfo.Place(filepath.Dir(abs), own, gitinfo.Find, places)
}
