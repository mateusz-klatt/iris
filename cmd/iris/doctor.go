package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/mateusz-klatt/iris/internal/buildinfo"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/display"
	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

func runDoctor(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runDoctorIO(ctx, args, os.Stdin, os.Stdout, os.Stderr, doctor.RunLive)
}

type liveRunner func(context.Context, doctor.LiveOptions, doctor.LivePlan) doctor.LiveResult

func runDoctorIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, live liveRunner) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	liveFlag := fs.Bool("live", false, "run each client headless on a cheap model in a scratch repository (billable)")
	yes := fs.Bool("yes", false, "with --live, do not ask before spending")
	timeout := fs.Duration("timeout", 0, "with --live, the limit for each client (default 3m)")
	only := fs.String("client", "", "with --live, run only this client")
	model := fs.String("model", "", "with --live and --client, the model that client runs on")
	hub := fs.String("hub-url", "", "hub base URL")
	bundle := fs.Bool("bundle", false, "print a diagnostic bundle with no secret in it, to paste where others read it")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// An empty name is refused too: it may be a variable that was never set, and the default it would
	// fall back to may be a model that the operator must not use.
	modelNamed := false
	fs.Visit(func(f *flag.Flag) { modelNamed = modelNamed || f.Name == "model" })
	if fs.NArg() != 0 || (*bundle && *liveFlag) || (modelNamed && (!*liveFlag || *only == "" || *model == "")) {
		_, _ = fmt.Fprintln(stderr, "usage: iris doctor [--hub-url url] [--bundle | --live [--client name [--model name]] [--yes] [--timeout d]]")
		return 2
	}
	offline, cancel := context.WithTimeout(ctx, 3*time.Minute)
	res, err := doctor.Run(offline, doctor.Options{HubURL: *hub})
	cancel()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, terminal(err.Error()))
		return 1
	}
	if *bundle {
		raw, _ := json.MarshalIndent(doctor.NewBundle(res, buildinfo.String(), time.Now()), "", "  ") // plain fields always encode
		_, _ = fmt.Fprintln(stdout, string(raw))
		return res.ExitCode()
	}
	_, _ = fmt.Fprint(stdout, res.Format())
	if !*liveFlag {
		return res.ExitCode()
	}
	_, _ = fmt.Fprintln(stdout, "With --live, exit status reflects live results and hub/token/end-marker health; offline client grades are reported separately.")
	plans, skipped := doctor.LivePlans(integrate.Layout{}, res.Report.Clients, *only)
	for i := range plans {
		plans[i].Model = cmp.Or(*model, plans[i].Model)
	}
	code := liveStage(ctx, plans, skipped, *yes, *timeout, stdin, stdout, stderr, live)
	if !res.HubUp || !res.TokenOK || res.Report.CurrentDamagedEndMarkers > 0 || res.Report.EndMarkerScanIncomplete {
		return 1
	}
	return code
}

// terminal prepares text that doctor did not write for a line of its own: redacted first, because an
// escape's backslash would end the part of a URL that redaction looks at, and then escaped.
func terminal(text string) string { return display.Inline(hubclient.Sanitize(text)) }

// liveStage says which clients it skips and why, shows what will be spent, asks unless yes is set, and runs each
// client in turn. It returns 1 when nothing ran or any client failed.
func liveStage(ctx context.Context, plans []doctor.LivePlan, skipped []string, yes bool, timeout time.Duration, stdin io.Reader, stdout, stderr io.Writer, live liveRunner) int {
	for _, why := range skipped {
		_, _ = fmt.Fprintln(stderr, "iris doctor --live skips "+terminal(why))
	}
	if len(plans) == 0 {
		_, _ = fmt.Fprintln(stderr, "iris doctor --live: no client is ready for a live run")
		return 1
	}
	_, _ = fmt.Fprintln(stderr, "iris doctor --live runs these clients in a scratch repository, and each call may incur a charge:")
	for _, p := range plans {
		_, _ = fmt.Fprintf(stderr, "  %s (%s), model %s\n", p.Client, terminal(p.Binary), terminal(p.Model))
		if p.Requires != "" {
			_, _ = fmt.Fprintf(stderr, "    %s: doctor could not confirm this step; the live run depends on it: %s\n", p.Client, terminal(p.Requires))
		}
	}
	if !yes {
		_, _ = fmt.Fprint(stderr, "Proceed? [y/N] ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			_, _ = fmt.Fprintln(stderr, "live run declined; nothing was run")
			return 1
		}
	}
	code := 0
	for _, p := range plans {
		_, _ = fmt.Fprintf(stderr, "running %s...\n", p.Client)
		r := live(ctx, doctor.LiveOptions{Layout: integrate.Layout{}, Timeout: timeout}, p)
		_, _ = fmt.Fprint(stdout, doctor.FormatLive([]doctor.LiveResult{r}))
		if !r.OK() {
			code = 1
		}
	}
	return code
}
