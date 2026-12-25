package mcpserver

import (
	"path/filepath"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// placeTarget finds the checkout holding clean below own.Worktree on Windows.
// When any directory component ends in a dot or space, it checks the verbatim
// \\?\ path first so a literal checkout such as \\?\C:\outer\sub. is found
// instead of being folded onto C:\outer\sub by Win32; if no literal checkout
// lies there, it falls back to the Win32-normalized path so aliases such as
// child./x.ts still resolve to child.
func placeTarget(own gitinfo.Repo, clean string, places map[string]gitinfo.Repo) gitinfo.Repo {
	abs := filepath.Join(own.Worktree, filepath.FromSlash(clean))
	dir := filepath.Dir(abs)
	if vdir, ok := gitinfo.VerbatimDir(dir); ok {
		if place := gitinfo.Place(vdir, own, gitinfo.Find, places); place.Worktree != own.Worktree {
			return place
		}
	}
	if rp, err := gitinfo.ResolvePath(own.Worktree, "", clean); err == nil {
		return gitinfo.Place(rp.Dir(), own, gitinfo.Find, places)
	}
	return gitinfo.Place(dir, own, gitinfo.Find, places)
}
