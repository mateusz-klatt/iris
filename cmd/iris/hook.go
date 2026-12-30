package main

import (
	"context"
	"flag"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// hookShellDeadline is the shell reconcile budget a hook process uses. Zero, as in every real
// hook, leaves it to the hub's address (ReconcileDeadline for a hub on this machine). A test's
// child hook raises it when the test checks what a reduced reconcile does, not how fast a loaded
// machine runs it.
var hookShellDeadline time.Duration

// hookShellTimeout starts that budget. Nil, as in every real hook, leaves it at context.WithTimeout.
// A test's child hook replaces it when the test ends the budget itself.
var hookShellTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)

// hookStatus lets a test's child hook observe git starting while running the real status.
var hookStatus func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error)

// hookAfter, hookLogAfter, and hookConfigAfter replace hook.Runner's deadline, failure-log, and
// failure-config waits in tests. Nil, as in every real hook, leaves each wait at time.After.
var (
	hookAfter       func(time.Duration) <-chan time.Time
	hookLogAfter    func(time.Duration) <-chan time.Time
	hookConfigAfter func(time.Duration) <-chan time.Time
)

// tieGits keeps a late git from going on after the hook on Windows. A process cannot undo it, so
// only the hook command calls it, and a test that runs that command in its own process replaces it.
var tieGits = gitinfo.EndWithThisProcess

func runHook(args []string) int {
	tieGits()
	return runHookIO(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, hook.DefaultDeadline)
}

func runHookIO(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, deadline time.Duration) int {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	client := fs.String("client", "", "agent client")
	event := fs.String("event", "", "hook event name")
	_ = fs.Parse(args)
	// A parse error must not brick the client. Prefer the client named in argv
	// so the allow bytes still match that contract.
	name := *client
	if name == "" {
		name = clientFromArgs(args)
	}
	cfg := hubclient.EnvConfig{Getenv: getenv}
	out := (hook.Runner{
		ClientName: name,
		EventName:  *event,
		Stdin:      stdin,
		Getenv:     getenv,
		// Load client.json inside Run. A stalled or panicking read must stay
		// inside the deadline and the panic recovery, or the hook breaks D3.
		Hub:           &hubclient.Client{Config: cfg, HTTP: hubclient.HedgedClient()},
		Deadline:      deadline,
		MainAt:        hookMainAt,
		ShellDeadline: hookShellDeadline,
		Status:        hookStatus,
	}).WithTestWaits(hookAfter, hookLogAfter, hookConfigAfter).WithTestShellTimeout(hookShellTimeout).Run()
	// An empty write can still wait for the descriptor's write lock.
	if len(out.Stdout) != 0 {
		_, _ = stdout.Write(out.Stdout)
	}
	if len(out.Stderr) != 0 {
		_, _ = stderr.Write(out.Stderr)
	}
	return out.Exit
}

func clientFromArgs(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--client" && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, "--client=") {
			return strings.TrimPrefix(a, "--client=")
		}
	}
	return ""
}
