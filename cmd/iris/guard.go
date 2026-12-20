package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func runGuard(args []string) error {
	const help = "usage: iris guard install|remove|check\nCooperative, per-repository pre-commit checkpoint: --no-verify bypasses it. Checks staged paths against claims in other worktrees. Hub failures warn and allow. It detects conflicts and cannot undo edits."
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h")) {
		fmt.Println(help)
		return nil
	}
	if len(args) != 1 {
		return errors.New(help) //nolint:staticcheck // usage text for a person, shown as written
	}
	// Find makes this absolute, so a working directory that cannot be named reads as what it is
	// to the guard: not a repository.
	const dir = "."
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	switch args[0] {
	case "install":
		return guard.Install(ctx, dir, guardIris(integrate.Layout{}.Iris(), os.Executable, runtime.GOOS))
	case "remove":
		return guard.Remove(ctx, dir)
	case "check":
		report, err := guard.Classify(ctx, dir, &hubclient.Client{Config: hubclient.NewConfig()})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Iris: guard could not check claims; allowing commit: %v\n", err)
			return nil
		}
		if text := guard.UncheckedText(report.UncheckedPaths, report.UncheckedCount); text != "" {
			fmt.Fprintln(os.Stderr, text)
		}
		if err := guardRefusal(report); err != nil {
			return err
		}
		if text := guard.AdvisoryText(report.Advisories, report.AdvisoryCount, report.AdvisoriesTruncated); text != "" {
			fmt.Fprintln(os.Stderr, text)
		}
		return nil
	default:
		return errors.New(help) //nolint:staticcheck // usage text for a person, shown as written
	}
}

// guardRefusal refuses the commit when the hub found a conflict. A hub that
// sends conflict_count is believed over the listed page. One that omits it,
// as hubs did before the page was capped, is read from the list itself.
func guardRefusal(report guard.Report) error {
	count := len(report.Conflicts)
	if report.ConflictCount != nil {
		count = *report.ConflictCount
	}
	if report.Message == "" && count == 0 {
		return nil
	}
	msg := report.Message
	if omitted := count - len(report.Conflicts); omitted > 0 {
		extra := fmt.Sprintf("%d more conflicts were not listed.", omitted)
		if omitted == 1 {
			extra = "1 more conflict was not listed."
		}
		if msg != "" {
			msg += " "
		}
		msg += extra
	}
	if msg == "" {
		msg = fmt.Sprintf("Iris: %d conflicts block this commit.", count)
	}
	return errors.New(msg)
}

// guardIris is the path the pre-commit hook runs first: the stable command on PATH, as the client
// integrations record it, or this binary when iris is not on PATH. Git runs hooks with its own sh,
// which on Windows reads forward slashes.
func guardIris(onPath string, self func() (string, error), goos string) string {
	p := onPath
	if !filepath.IsAbs(p) {
		if exe, err := self(); err == nil {
			p = exe
		}
	}
	if goos == "windows" {
		p = strings.ReplaceAll(p, `\`, "/")
	}
	return p
}
