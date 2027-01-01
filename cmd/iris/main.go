// Command iris coordinates coding agents. See docs/architecture.md.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mateusz-klatt/iris/internal/buildinfo"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/mateusz-klatt/iris/internal/webui"
)

// exitProcess is the process boundary. Tests replace it so main can be called.
var exitProcess = os.Exit

// hookMainAt captures when main() began so failed or late hook runs can report startup_ms
// lazily without adding any OS query to successful hooks.
var hookMainAt time.Time

// serveListen is the listener boundary for tests of serving failures.
var serveListen = net.Listen

// serveContext ends when the hub should stop. It is the process boundary for a signal:
// Windows has no way for a process to send itself one, so a test there ends the hub here.
var serveContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func main() {
	hookMainAt = time.Now()
	// Before any command runs, so every hub request and the Windows probe are covered.
	log.SetOutput(hubclient.IdleLogFilter{W: log.Writer()})
	exitProcess(dispatch(os.Args[1:]))
}

func dispatch(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "hook":
			return runHook(args[1:])
		case "integrate":
			return runIntegrate(args[1:])
		case "setup":
			return runSetup(args[1:])
		case "doctor":
			return runDoctor(args[1:])
		case "service":
			return runService(args[1:])
		case "status":
			return runStatus(args[1:])
		case "healthcheck":
			return runHealthcheck(args[1:])
		}
	}
	if err := run(args); err != nil {
		var status exitStatus
		if errors.As(err, &status) {
			return int(status)
		}
		fmt.Fprintln(os.Stderr, hubclient.Sanitize(err.Error()))
		return 1
	}
	return 0
}

// exitStatus ends a command with its own exit code and nothing more on stderr: the command has
// already said what it had to. Kimi's one-shot watcher reports how it ended this way (ADR 030).
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }
func run(args []string) error {
	if len(args) > 0 && args[0] == "admin" {
		return runAdmin(args[1:])
	}
	if len(args) > 0 && args[0] == "token" {
		return runToken(args[1:])
	}
	if len(args) > 0 && args[0] == "connector" {
		return runConnector(args[1:])
	}
	if len(args) > 0 && args[0] == "guard" {
		return runGuard(args[1:])
	}
	if len(args) > 0 && args[0] == "watch" {
		return runWatch(args[1:])
	}
	if len(args) > 0 && args[0] == "mcp" {
		return runMCP(args[1:])
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println(buildinfo.String())
		return nil
	}
	if len(args) == 0 || args[0] != "serve" {
		return errors.New("usage: iris serve [--listen address] [--db path] [--token-file path] [--console-key-file path] [--tls-cert path --tls-key path] [--allowed-hosts host:port,...] [--require-host-tokens] [--host-token-marker path] | setup | doctor | status | healthcheck | service | token | connector | admin | guard | hook | mcp | watch | integrate | version")
	}
	cfg, err := config.Default()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.StringVar(&cfg.Listen, "listen", cfg.Listen, "HTTP listen address")
	flags.StringVar(&cfg.Database, "db", cfg.Database, "hub-local SQLite file (not a network or drvfs mount)")
	flags.StringVar(&cfg.TokenFile, "token-file", cfg.TokenFile, "owner-only bearer token file")
	consoleKeyFile := flags.String("console-key-file", "", "existing independent console key file (default: database path plus .console.key)")
	requireHostTokens := flags.Bool("require-host-tokens", false, "persist host-bound token enforcement and refuse active unbound credentials")
	hostTokenMarker := flags.String("host-token-marker", "", "host-bound token enforcement marker in the service's state (default: host-tokens beside the token file)")
	flags.StringVar(&cfg.TLSCert, "tls-cert", "", "TLS certificate file")
	flags.StringVar(&cfg.TLSKey, "tls-key", "", "TLS private key file")
	publicURL := flags.String("public-url", "", "public https origin behind a trusted loopback TLS proxy")
	accessLog := flags.Bool("access-log", false, "log every authenticated request, not only each token's first use")
	connectors := flags.Bool("connectors", false, "serve the remote MCP connector's OAuth routes and consent page (needs --public-url; ADR 045)")
	connectorSend := flags.Bool("connector-send", false, "let connectors send mail for a person who allows it (needs --connectors; ADR 045)")
	connectorPeople := flags.Bool("connector-people", false, "let connectors that send also write to people (needs --connector-send; ADR 046)")
	connectorMarkRead := flags.Bool("connector-mark-read", false, "let connectors mark messages read for a person who allows it (needs --connectors; ADR 053)")
	connectorOperate := flags.Bool("connector-operate", false, "let an operator's connector inspect doctor reports, release claims and set agent labels (needs --connectors; ADR 053)")
	connectorAccess := flags.Bool("connector-access", false, "let an operator's connector inspect console accounts and change other accounts' access (needs --connectors; ADR 053)")
	connectorHandoffs := flags.Bool("connector-handoffs", false, "let connectors read project handoffs with consent (needs --connectors and --notes; ADR 057)")
	connectorHandoffUpdates := flags.Bool("connector-handoff-updates", false, "let connectors record project handoffs with consent (needs --connector-handoffs; ADR 057)")
	connectorSelfRegister := flags.Bool("connector-self-register", false, "let a signed-in person register their own assistant in the console (needs --connectors; ADR 050)")
	hostSelfRegister := flags.Bool("host-self-register", false, "let a signed-in person add their own computer in the console (ADR 051)")
	notes := newNoteFlags(flags)
	limits := hub.RateLimitFlags(flags)
	var hosts string
	flags.StringVar(&hosts, "allowed-hosts", "", "additional allowed Host authorities, including ports")
	if err = flags.Parse(args[1:]); err != nil {
		return err
	}
	if err = limits.Validate(); err != nil {
		return err
	}
	if err = notes.validate(); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected serve argument")
	}
	if err = cfg.Validate(); err != nil {
		return err
	}
	if *consoleKeyFile == "" {
		*consoleKeyFile = cfg.Database + ".console.key"
	}
	// The marker belongs to the service, not to the database path, so retargeting the database
	// to a compatibility backup cannot leave enforcement behind (ADR 040).
	if *hostTokenMarker == "" {
		*hostTokenMarker = filepath.Join(filepath.Dir(cfg.TokenFile), "host-tokens")
	}
	// Validate the public origin, and that connectors have one, before creating any state.
	if *publicURL != "" {
		if err = hub.New(nil, "", nil).SetPublicURL(*publicURL); err != nil {
			return err
		}
	}
	if *connectors && *publicURL == "" {
		return hub.New(nil, "", nil).EnableConnectors()
	}
	if *connectorSend && !*connectors {
		return errors.New("--connector-send needs --connectors")
	}
	if *connectorPeople && !*connectorSend {
		return errors.New("--connector-people needs --connector-send")
	}
	if *connectorMarkRead && !*connectors {
		return errors.New("--connector-mark-read needs --connectors")
	}
	if *connectorOperate && !*connectors {
		return errors.New("--connector-operate needs --connectors")
	}
	if *connectorAccess && !*connectors {
		return errors.New("--connector-access needs --connectors")
	}
	if *connectorHandoffs && !*connectors {
		return errors.New("--connector-handoffs needs --connectors")
	}
	if *connectorHandoffs && !notes.on {
		return errors.New("--connector-handoffs needs --notes")
	}
	if *connectorHandoffUpdates && !*connectorHandoffs {
		return errors.New("--connector-handoff-updates needs --connector-handoffs")
	}
	if *connectorSelfRegister && !*connectors {
		return errors.New("--connector-self-register needs --connectors")
	}
	// Two binds: the first keeps a taken port from using up the recovery window or the restore
	// marker, the second keeps clients from waiting on a hub that is still migrating.
	probe, err := serveListen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	_ = probe.Close()
	var tlsConfig *tls.Config
	if cfg.TLSCert != "" {
		pair, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return err
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{pair}}
	}
	// If the marker and token share a new directory, protect it before Token creates it.
	if err = privateMarkerDirectory(filepath.Dir(*hostTokenMarker)); err != nil {
		return err
	}
	token, err := config.Token(cfg.TokenFile)
	if err != nil {
		return err
	}
	s, err := store.OpenWithHostTokens(cfg.Database, nil, *hostTokenMarker, *requireHostTokens)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	if s.Restored() {
		fmt.Fprintln(os.Stderr, "Iris: this database is a restored backup, so the hub runs on a new stream (ADR 006)")
	}
	if err = notes.enable(context.Background(), s, os.Stderr); err != nil {
		return err
	}
	listener, err := serveListen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	allowed := listenAllowedHosts(cfg.Listen, listener.Addr().String())
	for _, host := range strings.Split(hosts, ",") {
		if host = strings.TrimSpace(host); host != "" {
			allowed = append(allowed, host)
		}
	}
	handler := hub.New(s, token, allowed)
	consoleOpen := configureConsole(handler, *consoleKeyFile, cfg.TokenFile, token, os.Stderr)
	handler.Limits = *limits
	handler.AccessLog = *accessLog
	if *publicURL != "" {
		// The same origin was accepted before the store was opened.
		_ = handler.SetPublicURL(*publicURL)
	}
	if *connectorSend {
		handler.EnableConnectorSend()
	}
	if *connectorPeople {
		handler.EnableConnectorPeople()
	}
	if *connectorMarkRead {
		handler.EnableConnectorMarkRead()
	}
	if *connectorOperate {
		handler.EnableConnectorOperate()
	}
	if *connectorAccess {
		handler.EnableConnectorAccess()
	}
	if *connectorHandoffs {
		handler.EnableConnectorHandoffs(*connectorHandoffUpdates)
	}
	if *connectorSelfRegister {
		handler.EnableConnectorSelfRegister()
	}
	if *hostSelfRegister {
		handler.EnableHostSelfRegister()
		if !consoleOpen {
			// The hub starts all the same: the first account is made on a running hub, and a closed
			// console never stops coordination.
			fmt.Fprintln(os.Stderr, "Iris: --host-self-register adds no computers while the console is closed, because the codes come from the console")
		}
	}
	if *connectors {
		// The public origin was checked above, so this cannot fail.
		_ = handler.EnableConnectors()
	}
	handler.SetUI(webui.Handler())
	// Over HTTP/2 a response's write deadline cannot unblock a full socket, so a client that stops
	// reading would hold its handler. This closes a connection that takes no data.
	http2 := &http.HTTP2Config{WriteByteTimeout: 30 * time.Second}
	server := &http.Server{Handler: handler, TLSConfig: tlsConfig, HTTP2: http2, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, stop := serveContext()
	defer stop()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
		case <-done:
		}
	}()
	stopWriterSummaries := handler.StartWriterSummaries(ctx)
	// Retention (ADR 006): sweep at start, then hourly, until the hub stops.
	sweepsCtx, stopSweeps := context.WithCancel(ctx)
	sweepsDone := make(chan struct{})
	go func() {
		defer close(sweepsDone)
		s.RunSweeps(sweepsCtx, time.Hour, os.Stderr)
	}()
	// Notes (ADR 057): finish durable cleanup even when note access is off.
	notesCtx, stopNotes := context.WithCancel(ctx)
	notesDone := make(chan struct{})
	go func() {
		defer close(notesDone)
		s.RunNoteMaintenance(notesCtx, time.Minute, os.Stderr)
	}()
	// Repository search indexes (ADR 048): build pending batches in the background until the hub stops.
	searchCtx, stopSearch := context.WithCancel(ctx)
	searchDone := make(chan struct{})
	go func() {
		defer close(searchDone)
		s.RunRepositorySearchBuilder(searchCtx, 5*time.Second, os.Stderr)
	}()
	fmt.Fprintf(os.Stderr, "Iris listening on %s\n", listener.Addr())
	if tlsConfig != nil {
		err = server.ServeTLS(listener, "", "")
	} else {
		err = server.Serve(listener)
	}
	stopNotes()
	<-notesDone
	stopSearch()
	<-searchDone
	stopSweeps()
	<-sweepsDone
	stopWriterSummaries()
	saveClocks(s, os.Stderr)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// saveClocks keeps the running time counted since the last sweep (ADR 047). The hub's context has
// ended by now, so the save gets a short deadline of its own. A failure does not keep the hub from
// stopping: the next start then resumes the clocks as after a crash.
func saveClocks(s *store.Store, stderr io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.SaveClocks(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "iris: the hub's clocks were not saved, so the next start resumes them as after a crash: %v\n", err)
	}
}

// privateMarkerDirectory makes sure the host-token enforcement marker's directory exists before
// the store may publish into it (ADR 040). One that already exists keeps its permissions: it
// is the operator's, often the token's own directory. One created here is restricted to the
// service account, so on Windows another principal with inherited rights on a shared parent
// cannot delete the marker.
func privateMarkerDirectory(dir string) error {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return config.OwnerOnly(dir)
}

// listenAllowedHosts returns the default Host allowlist entries for a bound
// listener: always the bound address (so ephemeral ports like :0 resolve to
// their real port), plus the configured hostname with the bound port when
// --listen named a non-empty host distinct from the bound IP (for example
// --listen iris.lan:7878 or --listen iris.lan:0 with TLS).
func listenAllowedHosts(configured, bound string) []string {
	allowed := []string{bound}
	origHost, _, origErr := net.SplitHostPort(configured)
	_, boundPort, boundErr := net.SplitHostPort(bound)
	if origErr == nil && boundErr == nil && origHost != "" && boundPort != "" {
		if named := net.JoinHostPort(origHost, boundPort); !strings.EqualFold(named, bound) {
			allowed = append(allowed, named)
		}
	}
	return allowed
}

// consoleConfiguration is the immutable hub setup boundary, before serving any
// request. Fresh owner provisioning or explicit activation prepares the key for
// the next process; its callback never opens the running console.
type consoleConfiguration interface {
	ConfigureConsole([]byte, func() bool, func() bool, func() error) error
}

// configureConsole reports whether the console is open.
func configureConsole(handler consoleConfiguration, keyFile, ownerFile, ownerToken string, logs io.Writer) bool {
	key, err := consoleKeyForHub(keyFile, ownerFile, ownerToken, false)
	if err != nil {
		_, _ = fmt.Fprintln(logs, "Iris console closed: console key unavailable or not independent")
	}
	if err = handler.ConfigureConsole(key, func() bool {
		_, err := os.Lstat(keyFile)
		return errors.Is(err, os.ErrNotExist)
	}, func() bool {
		_, err := consoleKeyForHub(keyFile, ownerFile, ownerToken, false)
		return err == nil
	}, func() error {
		_, err := consoleKeyForHub(keyFile, ownerFile, ownerToken, true)
		return err
	}); err != nil {
		// A database/setup error cannot stop coordination or disclose its details.
		_, _ = fmt.Fprintln(logs, "Iris console closed: account authentication unavailable")
		return false
	}
	if len(key) != 32 {
		return false
	}
	_, _ = fmt.Fprintln(logs, "Iris console open")
	return true
}

// consoleKeyForHub refuses file aliases before protecting or creating a key, and
// copied owner credentials after decoding. The owner token has already passed
// config.Token validation. No file path, key or filesystem diagnostic is returned
// in a failure message. Only the owner setup callback requests creation.
func consoleKeyForHub(keyFile, ownerFile, ownerToken string, create bool) ([]byte, error) {
	ownerInfo, err := os.Stat(ownerFile)
	if err != nil {
		return nil, errors.New("owner credential file unavailable")
	}
	keyInfo, err := os.Stat(keyFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("console key file unavailable")
	}
	if err == nil && os.SameFile(ownerInfo, keyInfo) {
		return nil, errors.New("console key must be independent of owner credential")
	}
	var key []byte
	if create {
		key, err = config.ConsoleKey(keyFile)
	} else {
		key, err = config.LoadConsoleKey(keyFile)
	}
	if err != nil {
		return nil, errors.New("console key file unavailable")
	}
	ownerKey, _ := base64.RawURLEncoding.DecodeString(ownerToken) // config.Token already validated this credential.
	if bytes.Equal(key, ownerKey) {
		return nil, errors.New("console key must be independent of owner credential")
	}
	return key, nil
}
