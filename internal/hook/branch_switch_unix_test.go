//go:build !windows

package hook

import (
	"context"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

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
