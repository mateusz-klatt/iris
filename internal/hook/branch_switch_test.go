package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// The branch is read before a status that can take seconds. One that changed meanwhile must be
// reported as unknown: the hub would record the old one on every claim in the checkout.
func TestASnapshotForgetsABranchThatChangedDuringTheStatus(t *testing.T) {
	failed := errors.New("status failed")
	for _, tc := range []struct {
		name, head, want string
		err              error
	}{
		{"unchanged", "ref: refs/heads/main", "main", nil},
		{"switched", "ref: refs/heads/next", "", nil},
		{"detached", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "", nil},
		{"failed status", "ref: refs/heads/main", "main", failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := gitRepo(t)
			repo, err := gitinfo.Find(root)
			if err != nil || repo.Branch != "main" {
				t.Fatalf("setup: %+v, %v", repo, err)
			}
			r := Runner{Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return map[string]string{"a.go": " M"}, errors.Join(tc.err, os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte(tc.head+"\n"), 0o644))
			}}
			taken, err := r.snapshot(t.Context(), &runState{}, &repo, gitinfo.FullScope, &gitinfo.Attempt{})
			if !errors.Is(err, tc.err) || (tc.err == nil) != (taken["a.go"] == " M") {
				t.Fatalf("status: %v, %v", taken, err)
			}
			if repo.Branch != tc.want {
				t.Fatalf("branch %q, want %q", repo.Branch, tc.want)
			}
		})
	}
}
