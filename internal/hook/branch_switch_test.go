package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// Every way a shell status reaches the hub must report a switch during it as an unknown branch.
func TestEveryShellRouteForgetsABranchThatChangedDuringItsStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *scopeFixture)
	}{
		{"one call", func(*scopeFixture) {}},
		{"two calls", func(f *scopeFixture) {
			f.r.Hub = struct {
				Hub
				shellHub
			}{f.hub, f.hub}
		}},
		{"reduced, hub cannot", func(f *scopeFixture) { f.reduced(time.Minute); f.hub.incapable = true }},
		{"reduced, two calls", func(f *scopeFixture) { f.reduced(time.Minute) }},
		{"reduced, one call", func(f *scopeFixture) { f.reduced(time.Minute); f.warm() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			tc.setup(f)
			reads := 0
			f.r.Find = func(string) (gitinfo.Repo, error) {
				reads++
				repo := f.repo
				repo.Branch = map[bool]string{true: "old", false: "new"}[reads == 1]
				return repo, nil
			}
			f.run(f.quickGit(nil), time.Hour)
			sent := []string{}
			for _, r := range f.hub.plain {
				sent = append(sent, r.Branch)
			}
			for _, r := range f.hub.oneCall {
				sent = append(sent, r.Branch)
			}
			for _, r := range f.hub.scoped {
				sent = append(sent, r.Branch)
			}
			for _, r := range f.hub.scopedOneCall {
				sent = append(sent, r.Branch)
			}
			if len(sent) != 1 || sent[0] != "" {
				t.Fatalf("branches sent: %q, want one unknown", sent)
			}
		})
	}
}

// Git has finished, and only the second read of the repository outlives the budget. That is no
// reason to leave out parts of the next status.
func TestASlowBranchReadAfterTheStatusTripsNoBreaker(t *testing.T) {
	f := newScopeFixture(t)
	var budget context.Context
	f.r.shellTimeout = func(p context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		c, cancel := handTimeout(p, d)
		budget = c
		return c, cancel
	}
	release, finished := make(chan struct{}), make(chan struct{})
	f.r.shellFinished = finished
	defer func() { close(release); <-finished }()
	reads := 0
	f.r.Find = func(string) (gitinfo.Repo, error) {
		if reads++; reads > 1 {
			passDeadline(budget)
			<-release
		}
		return f.repo, nil
	}
	out, _ := f.run(f.quickGit(nil), tripBudget)
	if b, tripped := f.breaker(); tripped || !isAllow(out) {
		t.Fatalf("output %s, tripped %t: %+v", out.Stdout, tripped, b)
	}
}
