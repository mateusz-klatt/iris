package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

// setupEnv is the process boundary. Tests fill it so setup never touches the
// real home, the real Claude installer, or the host service manager.
type setupEnv struct {
	in             io.Reader
	out            io.Writer
	errw           io.Writer
	getenv         func(string) string
	hostname       func() (string, error) // nil asks the OS
	layout         integrate.Layout
	detect         func(func(string) (string, error)) []string
	plugins        integrate.Plugins
	installService func(serviceSettings) error
	waitHub        func(context.Context, string)
	runDoctor      func(context.Context, doctor.Options) (doctor.Result, error)
	tokenFile      string
}

// config is the client profile setup previews and writes.
func (env setupEnv) config() hubclient.EnvConfig {
	return hubclient.EnvConfig{Getenv: env.getenv, DefaultTokenFile: env.tokenFile}
}

func runSetup(args []string) int {
	return setup(args, setupEnv{in: os.Stdin, out: os.Stdout, errw: os.Stderr, waitHub: waitForLocalHub})
}

func setup(args []string, env setupEnv) int {
	if env.in == nil {
		env.in = os.Stdin
	}
	if env.out == nil {
		env.out = os.Stdout
	}
	if env.errw == nil {
		env.errw = os.Stderr
	}
	if env.getenv == nil {
		env.getenv = os.Getenv
	}
	if env.detect == nil {
		env.detect = integrate.Detect
	}
	if env.plugins == nil {
		env.plugins = integrate.ExecPlugins{}
	}
	if env.runDoctor == nil {
		env.runDoctor = doctor.Run
	}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(env.errw)
	yes := fs.Bool("yes", false, "do not ask")
	var hubFlag string
	fs.StringVar(&hubFlag, "hub-url", "", "hub base URL (alias for --hub)")
	fs.StringVar(&hubFlag, "hub", "", "hub base URL")
	clientsFlag := fs.String("clients", "", "comma-separated clients to integrate (default: all detected)")
	hostIDFlag := fs.String("host-id", "", "logical host ID to save in client.json as host_id (ADR 040)")
	enroll := fs.Bool("enroll", false, "add this computer to a running hub with a code from its console (ADR 051)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(env.errw, "usage: iris setup [--yes] [--hub-url url] [--clients list] [--host-id id | --enroll]")
		return 2
	}
	hostIDGiven := false
	fs.Visit(func(f *flag.Flag) { hostIDGiven = hostIDGiven || f.Name == "host-id" })
	if hostIDGiven && !config.ValidHostID(*hostIDFlag) {
		_, _ = fmt.Fprintln(env.errw, "invalid --host-id: use 1 to 255 bytes of UTF-8 with no whitespace, control character, /, \\ or :, and not operator or unknown")
		return 2
	}
	if hostIDGiven && *enroll {
		_, _ = fmt.Fprintln(env.errw, "use --enroll without --host-id: the hub chooses the host ID of a computer that it adds")
		return 2
	}
	resolved := env.config().Load()
	if err := resolved.ConfigErr(); err != nil {
		_, _ = fmt.Fprintln(env.errw, err)
		return 1
	}
	tokenFile := resolved.TokenFile
	hubURL := strings.TrimSpace(hubFlag)
	if hubURL == "" {
		hubURL = resolved.HubURL()
	}
	if err := hubclient.ValidateURL(hubURL); err != nil {
		_, _ = fmt.Fprintln(env.errw, err)
		return 2
	}
	listen, local := loopbackListen(hubURL)
	if local {
		// The user gave a URL, not a listen address, so the message names the URL. It is fixed
		// text and never quotes the input.
		if config.CheckListen(listen) != nil {
			_, _ = fmt.Fprintln(env.errw, errSetupHubPort)
			return 2
		}
	}
	again := "iris setup"
	if *enroll {
		again = enrollCommand(hubURL)
		// The hub that made the code already runs. A loopback address can be the end of a tunnel to it.
		local = false
		plan, err := setupServiceSettings("", tokenFile, "")
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "service: %v\n", err)
			return 1
		}
		if plan.installed && sameFile(plan.settings.TokenFile, tokenFile) {
			printSharedOwnerToken(env.errw, tokenFile)
			return 1
		}
	}
	layout := env.layout
	found := env.detect(layout.LookPath)
	var cursorSkipped string
	if strings.TrimSpace(*clientsFlag) != "" {
		selected := map[string]bool{}
		for _, name := range strings.Split(*clientsFlag, ",") {
			name = strings.TrimSpace(name)
			c, ok := integrate.ByName(name)
			if !ok {
				_, _ = fmt.Fprintf(env.errw, "unknown client %q\n", hubclient.Sanitize(name))
				return 2
			}
			selected[c.Name()] = true
		}
		if selected[integrate.Cursor] {
			if repl, replaced := layout.CursorUnifiedGrok(context.Background()); replaced {
				_, _ = fmt.Fprintf(env.errw, "cursor: %s; use --clients grok or run `iris integrate grok` instead (and `iris integrate --remove cursor` to remove old Cursor entries)\n", cursorReplacementDetail(repl))
				return 1
			}
		}
		if selected[integrate.Grok] && !slices.Contains(found, integrate.Grok) && slices.Contains(found, integrate.Cursor) {
			if _, replaced := layout.CursorUnifiedGrok(context.Background()); replaced {
				found = replaceCursorWithGrok(found)
			}
		}
		filtered := []string{}
		for _, name := range found {
			if selected[name] {
				filtered = append(filtered, name)
			}
		}
		found = filtered
	} else if slices.Contains(found, integrate.Cursor) {
		if repl, replaced := layout.CursorUnifiedGrok(context.Background()); replaced {
			found = replaceCursorWithGrok(found)
			cursorSkipped = fmt.Sprintf("Cursor skipped (%s; selecting grok instead; run `iris integrate --remove cursor` to remove old Cursor entries)", cursorReplacementDetail(repl))
		}
	}
	foundSet := map[string]bool{}
	var files []string
	for _, name := range found {
		foundSet[name] = true
		c, ok := integrate.ByName(name)
		if !ok {
			continue
		}
		list, err := c.Files(layout)
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "%s: %v\n", name, err)
			return 1
		}
		files = append(files, list...)
	}
	var localService setupServicePlan
	var serviceCommand string
	_, _ = fmt.Fprintf(env.out, "Hub: %s\n", hubclient.RedactURL(hubURL))
	if local {
		settings, err := setupServiceSettings(listen, tokenFile, "")
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "service: %v\n", err)
			return 1
		}
		localService = settings
		serviceCommand = serveCommand(localService.settings, layout.OS())
		_, _ = fmt.Fprintf(env.out, "Service: %s\n", serviceCommand)
	} else if *enroll {
		_, _ = fmt.Fprintln(env.out, "Service: none, because this hub already runs")
	} else {
		_, _ = fmt.Fprintln(env.out, "Service: remote hub, local service skipped")
	}
	if len(files) == 0 {
		_, _ = fmt.Fprintln(env.out, "Files: none (no client binary found)")
	} else {
		_, _ = fmt.Fprintln(env.out, "Files:")
		for _, f := range files {
			_, _ = fmt.Fprintf(env.out, "  %s\n", f)
		}
	}
	if cursorSkipped != "" {
		_, _ = fmt.Fprintln(env.out, cursorSkipped)
	}
	configFile := resolved.ConfigFile
	_, _ = fmt.Fprintf(env.out, "Client configuration: %s\n", configFile)
	// ConfigErr passed above, so the first call reports only a host_id already in client.json. The
	// second is the ID clients use now. When the OS cannot name the host, it is empty and the plan
	// treats the new ID as a change.
	configured, _ := resolved.EffectiveHost(func() (string, error) { return "", nil })
	current, _ := resolved.EffectiveHost(env.hostname)
	host := first(*hostIDFlag, current)
	if *enroll {
		printEnrollPlan(env.out, tokenFile, terminal(current), resolved.HubURL(), hubURL)
	} else if localService.enroll {
		if !config.ValidHostID(host) {
			_, _ = fmt.Fprintln(env.errw, "this computer's name cannot be its host ID: run iris setup again with --host-id ID")
			return 1
		}
		printLocalTokenPlan(env.out, localService, tokenFile, configured, current, host)
	} else if hostIDGiven {
		printHostIDPlan(env.out, configured, current, *hostIDFlag)
		if local && sameFile(localService.settings.TokenFile, tokenFile) {
			printSharedOwnerToken(env.out, tokenFile)
		}
	}
	if override := strings.TrimSpace(env.getenv("IRIS_HUB_URL")); override != "" && !sameHub(override, hubURL) {
		_, _ = fmt.Fprintf(env.out, "IRIS_HUB_URL is set to %s and overrides this hub for every command that sees it. Unset it to use %s.\n", hubclient.RedactURL(override), hubclient.RedactURL(hubURL))
	}
	if !local && !*enroll && tokenMissing(tokenFile) {
		_, _ = fmt.Fprintf(env.out, "Place the hub bearer token in %s (setup cannot fetch it).\n", tokenFile)
	}
	reader := bufio.NewReader(env.in)
	update := hubclient.FileConfig{Hub: hubURL, TokenFile: tokenFile, HostID: *hostIDFlag}
	var unlockService func()
	defer func() {
		if unlockService != nil {
			unlockService()
		}
	}()
	if !*yes && !confirmSetup(env.out, reader) {
		return 0
	}
	if local {
		var err error
		unlockService, err = lockServiceSettings()
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "service: %v\n", err)
			return 1
		}
		current, err := setupServiceSettings(listen, tokenFile, "")
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "service: %v\n", err)
			return 1
		}
		if current != localService {
			localService = current
			serviceCommand = serveCommand(current.settings, layout.OS())
			_, _ = fmt.Fprintf(env.out, "Service settings changed. Proposed service: %s\n", serviceCommand)
			if !*yes {
				_, _ = fmt.Fprintln(env.out, "Run iris setup again to review the current settings.")
				return 1
			}
		}
	}
	if localService.enroll {
		// Nothing is installed yet. Afterwards this computer could not use the hub without its token.
		if err := checkTokenFile(tokenFile, again); err != nil {
			_, _ = fmt.Fprintln(env.errw, err)
			return 1
		}
		// The token works only for this ID, so a new name of the computer must not change the ID.
		update.HostID = host
	}
	var saveErr error
	switch {
	case *enroll:
		var code string
		if code, saveErr = askForCode(env.out, reader, tokenFile, again); saveErr == nil && !*yes && !resolved.Preview().Current(configFile) {
			saveErr = hubclient.ErrPreviewChanged
		}
		if saveErr == nil {
			saveErr = enrollComputer(env.out, code, configFile, update, configured)
		}
	case *yes:
		saveErr = hubclient.UpdateConfig(configFile, update)
	default:
		saveErr = hubclient.UpdateConfigIfPreviewed(configFile, update, resolved.Preview())
	}
	if errors.Is(saveErr, hubclient.ErrPreviewChanged) {
		_, _ = fmt.Fprintf(env.out, "client.json changed while setup was waiting for confirmation. Run %s again to review the current settings.\n", again)
		return 1
	}
	if saveErr != nil {
		_, _ = fmt.Fprintln(env.errw, saveErr)
		return 1
	}
	code := 0
	var serviceErr error
	if local {
		var err error
		if env.installService != nil {
			err = env.installService(localService.settings)
		} else {
			err = installUserServiceSettings(context.Background(), localService.settings)
		}
		unlockService()
		if err != nil {
			serviceErr = err
			_, _ = fmt.Fprintf(env.errw, "service: %v\n", err)
			code = 1
		} else {
			printOldHub(env.out, localService.saved, localService.settings, runtime.GOOS)
			if localService.enroll && !enrollLocalHost(env, hubURL, listen, localService.settings.TokenFile, tokenFile, host) {
				code = 1
			}
		}
	}
	done := map[string]bool{}
	for _, name := range integrate.Names {
		if !foundSet[name] {
			continue
		}
		// integrate.Names is the only set that reaches this loop, and ByName resolves every one of them.
		c, _ := integrate.ByName(name)
		switched, err := installPlain(c, layout, env.plugins)
		if err != nil {
			_, _ = fmt.Fprintf(env.errw, "%s: %v\n", name, err)
			code = 1
			continue
		}
		if switched {
			_, _ = fmt.Fprintln(env.out, antigravityMCPWakeNotice)
		}
		done[name] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if local && serviceErr == nil && env.waitHub != nil {
		env.waitHub(ctx, listen)
	}
	res, err := env.runDoctor(ctx, doctor.Options{Layout: layout, HubURL: hubURL, TokenFile: tokenFile})
	if err != nil {
		_, _ = fmt.Fprintln(env.errw, terminal(err.Error()))
		code = 1
	} else {
		if local && !res.HubUp && serviceErr == nil {
			serviceErr = fmt.Errorf("hub is unreachable after service installation")
		}
		_, _ = fmt.Fprint(env.out, res.Format())
		if res.ExitCode() != 0 {
			code = 1
		}
	}
	for _, name := range integrate.Names {
		if !done[name] {
			_, _ = fmt.Fprintf(env.out, "Iris inactive on %s\n", name)
			continue
		}
		c, _ := integrate.ByName(name)
		if step := c.Human(); step != "" {
			_, _ = fmt.Fprintf(env.out, "%s: %s\n", name, step)
		}
	}
	if serviceErr != nil && !errors.Is(serviceErr, errServiceInstallRecovery) {
		_, _ = fmt.Fprintf(env.out, "Service could not start: %v\nNext step: %s\n", serviceErr, serviceCommand)
	}
	return code
}

// enrollLocalHost gets the hub's own computer a token bound to its host ID, as `iris token add
// --host-id` does for any other computer, and reports whether it did. The hub enforces host tokens, so
// without one its hooks would allow edits that nobody claims (ADR 040). Each token gets a new name: the
// one of an earlier run may be in use under another client profile.
func enrollLocalHost(env setupEnv, hubURL, listen, ownerFile, tokenFile, host string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if env.waitHub != nil {
		env.waitHub(ctx, listen)
	}
	profile := env.config()
	profile.FlagHubURL = hubURL // the owner's token goes to this hub, whatever IRIS_HUB_URL says
	owner := withOwnerTokenFile(&hubclient.Client{Config: profile.Load()}, ownerFile)
	token, err := issueHostToken(ctx, owner, "setup-"+strings.ToLower(rand.Text()[:8]), host)
	if err == nil {
		err = config.SaveToken(tokenFile, token)
	}
	if err != nil {
		_, _ = fmt.Fprintf(env.errw, "token: %v\nThis computer has no token for the hub yet. Run iris setup again.\n", err)
		return false
	}
	command := shellCommand([]string{"iris", "token", "--owner-token-file", ownerFile, "list"}, env.layout.OS())
	_, _ = fmt.Fprintf(env.out, "This computer has its own token now. iris token, iris admin and iris connector need the owner's, for example: %s\n", command)
	return true
}

func sameHub(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

func replaceCursorWithGrok(found []string) []string {
	present := map[string]bool{integrate.Grok: true}
	for _, name := range found {
		if name != integrate.Cursor {
			present[name] = true
		}
	}
	out := make([]string, 0, len(present))
	for _, name := range integrate.Names {
		if present[name] {
			out = append(out, name)
		}
	}
	return out
}

// waitForLocalHub waits for a hub that the service manager has just started. systemd and launchd
// return once the new process starts, before it binds its listener. On a busy computer a first start
// took more than six seconds, and without the hub setup cannot get this computer its token.
func waitForLocalHub(ctx context.Context, listen string) {
	waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for !localHubReady(waitCtx, listen) {
		select {
		case <-waitCtx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func localHubReady(ctx context.Context, listen string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	u := &url.URL{Scheme: "http", Host: listen, Path: "/v1/status"}
	req := (&http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: make(http.Header)}).WithContext(reqCtx)
	res, err := hubclient.Exchange(nil, req)
	if err != nil {
		return false
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK
}

func confirmSetup(out io.Writer, reader *bufio.Reader) bool {
	_, _ = fmt.Fprint(out, "Proceed? [y/N] ")
	line, _ := reader.ReadString('\n')
	if answer := strings.TrimSpace(strings.ToLower(line)); answer == "y" || answer == "yes" {
		return true
	}
	for _, name := range integrate.Names {
		_, _ = fmt.Fprintf(out, "Iris inactive on %s\n", name)
	}
	return false
}

// printHostIDPlan shows the token command that binds the ID on the hub. That command runs in the
// hub's shell, which setup cannot know, so it is printed ready to run only for an ID that no
// shell needs to quote. Any other ID is printed on its own line for the owner to quote. configured is
// the saved host_id, if any, and current is the ID clients use now: without a saved one, the OS
// hostname. Saving the current ID changes no identity, so the cutover advice is left out.
func printHostIDPlan(out io.Writer, configured, current, proposed string) {
	if unquotedHostID.MatchString(proposed) {
		_, _ = fmt.Fprintf(out, "Host ID: %s (saved as host_id; the hub needs a token bound to it: iris token add --host-id %s NAME)\n", proposed, proposed)
	} else {
		_, _ = fmt.Fprintf(out, "Host ID (saved as host_id):\n%s\nThe hub needs a token bound to it: iris token add --host-id ID NAME, with this ID quoted for the hub's shell.\n", proposed)
	}
	printReplacedHostID(out, configured, proposed)
	if current != proposed {
		_, _ = fmt.Fprintf(out, "Have the matching token ready before saving. %s\n%s\n", newHostIDStarts, oldHostIDEnds)
	}
}

// Advice for a computer that has worked with a hub under another host ID.
const (
	newHostIDStarts = "Hooks use the new ID on the next invocation. Running iris mcp and iris watch switch IDs when they restart."
	oldHostIDEnds   = "Handle this host's mail before saving, and start fresh client sessions afterwards. A session resumed across the change keeps any session proof it saved under the old ID, and the hub then refuses its hooks unless the new ID already has that session at the same or a later generation. One that saved none registers under the new ID as a new session."
)

// printLocalTokenPlan names the two token files of a local hub that gives its own computer a token.
// newServiceOwner turns host tokens on for a new hub only. Any other can have mail and sessions of this
// computer under the ID that its clients use now.
func printLocalTokenPlan(out io.Writer, plan setupServicePlan, tokenFile, configured, current, host string) {
	_, _ = fmt.Fprintf(out, "Owner token: %s\nThis computer's token: %s (from the hub, for host ID %s)\n",
		plan.settings.TokenFile, tokenFile, terminal(host))
	printReplacedHostID(out, configured, host)
	if isNew := !plan.installed && plan.settings.RequireHostTokens; !isNew && current != host {
		_, _ = fmt.Fprintf(out, "%s\n%s\n", newHostIDStarts, oldHostIDEnds)
	}
}

func printReplacedHostID(out io.Writer, configured, proposed string) {
	if configured != "" && configured != proposed {
		_, _ = fmt.Fprintf(out, "This replaces host_id %s.\n", configured)
	}
}

// printSharedOwnerToken warns that the local service and the client share one bearer file. The
// service reads that file as its owner credential when it starts, so a host token installed there
// would replace the owner token at the next restart. Setup does not separate the files itself.
func printSharedOwnerToken(out io.Writer, path string) {
	_, _ = fmt.Fprintf(out, "Warning: the local service reads its owner token from the client token file %s. "+
		"Do not install the host token there: when the service restarts it would read the host token as its owner token, "+
		"and the current owner token would stop working. Setup does not move the owner token. "+
		"First copy it to a separate private file, run iris service install --token-file with that path, "+
		"and check owner access through it (ADR 040).\n", path)
}

// sameFile reports whether two paths name one file, by absolute path or, when both exist, by
// identity. The service plan is absolute, while the client's path can be relative.
func sameFile(a, b string) bool {
	absA, errA := absPath(a)
	absB, errB := absPath(b)
	if errA == nil && errB == nil && absA == absB {
		return true
	}
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}

var unquotedServiceArg = regexp.MustCompile(`^[A-Za-z0-9_./:=+-]+$`)

// unquotedHostID is narrower than unquotedServiceArg because the hub's shell is unknown: zsh
// expands a word that starts with = to a command path, and a leading - reads like an option.
var unquotedHostID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// serveCommand shows the managed arguments in PowerShell or POSIX shell syntax.
func serveCommand(settings serviceSettings, goos string) string {
	return shellCommand(append([]string{"iris"}, serviceServeArgs(settings)...), goos)
}

func shellCommand(args []string, goos string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if unquotedServiceArg.MatchString(arg) {
			quoted[i] = arg
			continue
		}
		if goos == "windows" {
			quoted[i] = integrate.PowerShellQuote(arg)
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
	}
	return strings.Join(quoted, " ")
}

// errSetupHubPort is the only text a local hub URL with an unusable host or port produces.
var errSetupHubPort = errors.New("the hub URL must have a valid host and a decimal port from 0 to 65535")

func loopbackListen(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return "", false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	if host == "::1" {
		return "[::1]:" + port, true
	}
	return host + ":" + port, true
}

// tokenMissing is true when there is no usable token yet, so setup asks for one only then.
func tokenMissing(path string) bool {
	raw, err := os.ReadFile(path)
	return err != nil || strings.TrimSpace(string(raw)) == ""
}
