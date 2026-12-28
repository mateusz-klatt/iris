package hook

import (
	"context"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// Windows takes no reduced snapshot and keeps no breaker (ADR 018): a rename, which the breaker
// file is replaced with, is not documented as atomic there. Every shell reconcile there runs in full
// scope, as before, and nothing about a hub's capabilities is kept.
//
// fromGit says that err came from git status rather than the hub.
func (r Runner) shell(ctx context.Context, hub shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun) (out hubclient.CheckResponse, fromGit bool, err error) {
	return r.shellFull(ctx, hub, ev, repo, state, run, r.newShellCall(ctx, state, ev))
}

func (Runner) learnScope([]string) {}

func (r Runner) startFull(_ *runState, _ gitinfo.Repo, run *shellRun) { run.setFull(r.now()) }

// fullSucceeded keeps no breaker here, but the reconcile still stops when its budget ran out
// during the status, as it does on Unix, so nothing is published after the hook returned.
func (Runner) fullSucceeded(ctx context.Context, _ *runState, _ gitinfo.Repo, _ *shellRun) error {
	return ctx.Err()
}

func (Runner) tripIfSlow(context.Context, context.Context, time.Duration, *runState, *shellRun) {}

func (Runner) tryFull(context.Context, context.Context, time.Duration, Event, *runState, *shellRun, func()) {
}

func (Runner) fullInstead(context.Context, Event, *shellRun) {}
