package mcpserver

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/claimpath"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func validateExplicitClaimPath(raw, kind string, wide bool) error {
	if _, err := claimpath.CleanExplicit(raw, kind, wide); err != nil {
		return &hubclient.Error{
			Code:    "bad_request",
			Message: fmt.Sprintf("claim path %q: %s", raw, err),
		}
	}
	return nil
}

func outsideGitError() error {
	return &hubclient.Error{
		Code:    "outside_git",
		Message: "this session runs outside any git checkout, so it takes no claims; start a session in the checkout to claim its files",
	}
}

func olderHubBatchError() error {
	return &hubclient.Error{
		Code:    "unsupported",
		Message: "this hub is older and does not support multi-path batch claims, so nothing was claimed. Upgrade the hub, or cover the paths with one prefix claim. Separate single-path claims are not all-or-nothing: some can be granted while others are refused",
		Details: map[string]any{},
	}
}

func olderHubPeersError() error {
	return &hubclient.Error{
		Code:    "unsupported",
		Message: "this hub is older and cannot filter or page the list of agents, so nothing is listed. Upgrade the hub, or call peers without state, name, name_prefix, before and limit: that lists every agent and can be very long",
		Details: map[string]any{},
	}
}

func placeCheckout(b binding.Bound, raw string, places map[string]gitinfo.Repo) (gitinfo.Repo, string, bool, error) {
	if b.Outside {
		return gitinfo.Repo{}, "", false, outsideGitError()
	}
	if !hubclient.FileClaimsCapable(b.Capabilities.List()) || b.Worktree == "" || strings.ContainsAny(raw, "\\:") {
		return gitinfo.Repo{}, "", false, nil
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return gitinfo.Repo{}, "", false, nil
	}
	if info, err := os.Stat(b.Worktree); err != nil || !info.IsDir() {
		// The hub names the first spelling the host gave this worktree. Placing a path from a
		// directory that is not here would claim a submodule's file in the superproject.
		return gitinfo.Repo{}, "", false, &hubclient.Error{
			Code:    "unavailable",
			Message: "the session's worktree " + b.Worktree + " is not a directory on this host, so the claim cannot be placed in its checkout; end and restart the session from its checkout",
		}
	}
	abs := filepath.Join(b.Worktree, filepath.FromSlash(clean))
	own := gitinfo.Repo{Worktree: b.Worktree}
	place := gitinfo.Place(filepath.Dir(abs), own, gitinfo.Find, places)
	if place.Worktree == own.Worktree {
		return gitinfo.Repo{}, "", false, nil
	}
	// Place stops at the session's worktree, so a checkout it finds lies inside it.
	prefix, err := gitinfo.Relative(own.Worktree, filepath.Join(place.Worktree, ".git"))
	if err != nil {
		return gitinfo.Repo{}, "", false, &hubclient.Error{
			Code:    "bad_request",
			Message: fmt.Sprintf("claim path %q cannot be placed in its checkout: %s", raw, err),
		}
	}
	return place, strings.TrimSuffix(prefix, "/.git"), true, nil
}

// fileClaim places an explicit claim's path, which is relative to the session's repository, in the
// checkout that holds it (ADR 033). When the path lies below another checkout, such as a checked-out
// submodule, and the hub takes grouped claims, it answers that checkout, with where it lies in the
// session's worktree as its prefix. The path itself is sent as given: the hub validates it as it
// does any explicit claim's and only then takes the prefix off. A path at the session's own level,
// the submodule's directory itself included, stays with the session's repository, as does one that
// does not stay inside the worktree, and any path an older hub or an older binding cannot place.
//
// A session outside git takes no claim at all, so its claim is refused before the filesystem is
// read, as the hub would refuse it (ADR 034).
func fileClaim(b binding.Bound, raw string) (map[string]any, bool, error) {
	place, prefix, ok, err := placeCheckout(b, raw, nil)
	if err != nil || !ok {
		return nil, false, err
	}
	checkout := map[string]any{
		"worktree":    place.Worktree,
		"worktree_id": place.WorktreeID,
		"common_dir":  place.CommonDir,
		"remote_url":  place.RemoteURL,
		"root_commit": place.RootCommit,
		"branch":      place.Branch,
		"paths":       []string{},
		"prefix":      prefix,
	}
	return checkout, true, nil
}

// fileClaimBatch splits a multi-path claim call into own-repository entries and checkout groups,
// reusing one gitinfo.Place cache across the batch (ADR 033, ADR 043).
func fileClaimBatch(b binding.Bound, items []ClaimItem) ([]ClaimItem, []map[string]any, error) {
	places := map[string]gitinfo.Repo{}
	var own []ClaimItem
	var groups []map[string]any
	byGroup := map[string]int{}
	for _, item := range items {
		place, prefix, ok, err := placeCheckout(b, item.Path, places)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			own = append(own, item)
			continue
		}
		k := place.Worktree + "\x00" + prefix
		idx, seen := byGroup[k]
		if !seen {
			idx = len(groups)
			byGroup[k] = idx
			groups = append(groups, map[string]any{
				"worktree":    place.Worktree,
				"worktree_id": place.WorktreeID,
				"common_dir":  place.CommonDir,
				"remote_url":  place.RemoteURL,
				"root_commit": place.RootCommit,
				"branch":      place.Branch,
				"prefix":      prefix,
				"claims":      []ClaimItem{item},
			})
		} else {
			groups[idx]["claims"] = append(groups[idx]["claims"].([]ClaimItem), item)
		}
	}
	return own, groups, nil
}
