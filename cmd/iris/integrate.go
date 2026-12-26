package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

var (
	integrateLayout              = func() integrate.Layout { return integrate.Layout{} }
	integratePlugins             = func() integrate.Plugins { return integrate.ExecPlugins{} }
	antigravityMCPWakeMinVersion = [3]uint64{1, 6, 4}
	antigravityVersionPattern    = regexp.MustCompile(`\b([0-9]+)\.([0-9]+)\.([0-9]+)\b`)
)

const antigravityVersionTimeout = 2 * time.Second

func probeAntigravityVersion() (string, error) {
	bin, err := exec.LookPath("agy")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), antigravityVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Stdin = strings.NewReader("")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line), nil
}

func parseSemver(text string) ([3]uint64, bool) {
	var v [3]uint64
	parts := antigravityVersionPattern.FindStringSubmatch(text)
	if len(parts) != 4 {
		return v, false
	}
	for i := range v {
		n, err := strconv.ParseUint(parts[i+1], 10, 64)
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func versionOlderThan(got, min [3]uint64) bool {
	for i := range got {
		if got[i] != min[i] {
			return got[i] < min[i]
		}
	}
	return false
}

func antigravityMCPWakeVersionWarning() string {
	raw, err := probeAntigravityVersion()
	if err != nil {
		return ""
	}
	ver, ok := parseSemver(raw)
	if !ok || !versionOlderThan(ver, antigravityMCPWakeMinVersion) {
		return ""
	}
	return fmt.Sprintf("installed agy (%d.%d.%d) is older than 1.6.4; older versions lack per-tool background MCP waiting and may block turns on %s (upgrade agy or switch back with `iris integrate antigravity --wake`)",
		ver[0], ver[1], ver[2], hook.AntigravityWaitTool)
}

func stopAntigravityHelpers(layout integrate.Layout) error {
	dirs, err := integrate.AntigravityConfigDirs(layout)
	for _, dir := range dirs {
		err = errors.Join(err, hook.StopAntigravityWakeHelpers(dir))
	}
	return err
}

func cursorReplacementDetail(r integrate.CursorReplacement) string {
	return "Cursor CLI replaced by Grok Build (unified): " + hubclient.Sanitize(r.Binary) + " reports " + hubclient.Sanitize(r.Version)
}

func runIntegrate(args []string) int {
	fs := flag.NewFlagSet("integrate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	remove := fs.Bool("remove", false, "restore the files Iris wrote")
	all := fs.Bool("all", false, "every supported client")
	wake := fs.Bool("wake", false, "enable the native Iris wake runner for Antigravity, Codex, Cursor, Kimi or Grok")
	noWake := fs.Bool("no-wake", false, "disable the native Iris wake runner for Antigravity, Codex, Cursor, Kimi or Grok")
	mcpWake := fs.Bool("mcp-wake", false, "enable the opt-in Antigravity background MCP waiting tool instead of the detached wake helper")
	if err := fs.Parse(integrateFlagArgs(args)); err != nil {
		return 2
	}
	var wakeSet, noWakeSet bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "wake":
			wakeSet = true
		case "no-wake":
			noWakeSet = true
		}
	})
	if wakeSet && noWakeSet {
		fmt.Fprintln(os.Stderr, "--wake and --no-wake are mutually exclusive")
		return 2
	}
	if *mcpWake && (wakeSet || noWakeSet) {
		fmt.Fprintln(os.Stderr, "--mcp-wake cannot be combined with --wake or --no-wake")
		return 2
	}
	if (wakeSet || noWakeSet) && (*all || *remove) {
		fmt.Fprintln(os.Stderr, "--wake and --no-wake require an Antigravity, Codex, Cursor, Kimi or Grok install without --all or --remove")
		return 2
	}
	if *mcpWake && (*all || *remove) {
		fmt.Fprintln(os.Stderr, "--mcp-wake requires an Antigravity install without --all or --remove")
		return 2
	}
	var names []string
	if *all {
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "usage: iris integrate [--remove] [--all] <client>")
			return 2
		}
		names = append(names, integrate.Names...)
	} else if fs.NArg() == 1 {
		name := integrate.Canonical(fs.Arg(0))
		if name == "" {
			fmt.Fprintf(os.Stderr, "unknown client %q\n", fs.Arg(0))
			return 2
		}
		names = []string{name}
	} else {
		fmt.Fprintln(os.Stderr, "usage: iris integrate [--remove] [--all] <client>")
		return 2
	}
	if (wakeSet || noWakeSet) && names[0] != integrate.Antigravity && names[0] != integrate.Codex && names[0] != integrate.Cursor && names[0] != integrate.Kimi && names[0] != integrate.Grok {
		fmt.Fprintln(os.Stderr, "--wake and --no-wake require Antigravity, Codex, Cursor, Kimi or Grok")
		return 2
	}
	if *mcpWake && names[0] != integrate.Antigravity {
		fmt.Fprintln(os.Stderr, "--mcp-wake requires Antigravity")
		return 2
	}
	layout := integrateLayout()
	plugins := integratePlugins()
	code := 0
	integrated := false
	for _, name := range names {
		// names are Canonical or integrate.Names, both of which ByName resolves.
		c, _ := integrate.ByName(name)
		if !*remove && name == integrate.Cursor {
			if repl, replaced := layout.CursorUnifiedGrok(context.Background()); replaced {
				detail := cursorReplacementDetail(repl)
				if *all {
					fmt.Printf("cursor: skipped (%s; integrating grok instead; run `iris integrate --remove cursor` to remove old Cursor entries)\n", detail)
					continue
				}
				fmt.Fprintf(os.Stderr, "cursor: %s; run `iris integrate grok` instead (and `iris integrate --remove cursor` to remove old Cursor entries)\n", detail)
				code = 1
				continue
			}
		}
		var err error
		if *remove {
			err = c.Remove(layout, plugins)
			if name == integrate.Antigravity {
				err = errors.Join(err, stopAntigravityHelpers(layout))
			}
		} else if *mcpWake {
			err = integrate.InstallAntigravityMCPWake(layout)
			if err == nil {
				err = stopAntigravityHelpers(layout)
			}
		} else if wakeSet || noWakeSet {
			enabled := *wake
			if noWakeSet {
				enabled = !*noWake
			}
			switch name {
			case integrate.Antigravity:
				err = integrate.InstallAntigravityWake(layout, enabled)
				if !enabled {
					err = errors.Join(err, stopAntigravityHelpers(layout))
				}
			case integrate.Kimi:
				err = integrate.InstallKimiWake(layout, enabled)
			case integrate.Grok:
				err = integrate.InstallGrokWake(layout, enabled)
			case integrate.Cursor:
				err = integrate.InstallCursorWake(layout, enabled)
			default:
				err = integrate.InstallCodexWake(layout, enabled)
			}
		} else {
			err = c.Install(layout, plugins)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			code = 1
			continue
		}
		if *remove {
			fmt.Printf("removed %s\n", name)
			continue
		}
		integrated = true
		fmt.Printf("integrated %s\n", name)
		if step := humanStep(c, layout); step != "" {
			fmt.Printf("%s: %s\n", name, step)
		}
		if *mcpWake {
			fmt.Printf("antigravity: any running detached wake helpers were stopped; restart already-open agy sessions (for example, agy -c) to load %s (requires agy 1.6.4+)\n", hook.AntigravityWaitTool)
			if msg := antigravityMCPWakeVersionWarning(); msg != "" {
				fmt.Fprintf(os.Stderr, "antigravity: warning: %s\n", msg)
			}
		}
	}
	if integrated {
		if err := ensureIntegrateConfigDir(layout); err != nil {
			fmt.Fprintf(os.Stderr, "config dir: %v\n", err)
			code = 1
		}
	}
	return code
}

// integrateConfigBudget bounds the client.json read. A person waits for this command, so unlike
// the hook recorder it gives a busy disk time to answer: giving up creates only the default
// directory, and later hook failures beside a relocated token would go unlogged.
const integrateConfigBudget = 2 * time.Second

// ensureIntegrateConfigDir creates the resolved Iris token directory with 0700 in the
// foreground so early hook failures are recorded after standalone `iris integrate`,
// without the hook recorder creating directories from an abandoned goroutine and without
// blocking indefinitely if client.json stalls.
func ensureIntegrateConfigDir(layout integrate.Layout) error {
	dir, err := layout.IrisConfigDir()
	if err != nil {
		return err
	}
	tokenPath, _ := (hubclient.EnvConfig{
		Getenv:           layout.GetenvOr,
		DefaultTokenFile: filepath.Join(dir, "hub.token"),
	}).BoundedTokenPath(integrateConfigBudget, nil)
	return os.MkdirAll(filepath.Dir(tokenPath), 0o700)
}

// humanStep is what a person must still do before the client runs Iris, read as doctor reads it:
// a client that can check whether the step was done says so instead of repeating it.
func humanStep(c integrate.Client, l integrate.Layout) string {
	if r, ok := c.(integrate.Reviewer); ok {
		step, _ := r.Review(l)
		return step
	}
	return c.Human()
}

// Integrate's options are booleans, so they can be collected before the positional client.
// Respect --: anything after it remains positional, as the standard flag parser promises.
func integrateFlagArgs(args []string) []string {
	var flags, positional []string
	for i, arg := range args {
		if arg == "--" {
			positional = append(positional, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
		} else {
			positional = append(positional, arg)
		}
	}
	return append(flags, positional...)
}
