package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestListenAllowedHosts(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		bound      string
		want       []string
	}{
		{
			name:       "ipv4-ephemeral",
			configured: "127.0.0.1:0",
			bound:      "127.0.0.1:54321",
			want:       []string{"127.0.0.1:54321"},
		},
		{
			name:       "ipv4-explicit",
			configured: "127.0.0.1:7878",
			bound:      "127.0.0.1:7878",
			want:       []string{"127.0.0.1:7878"},
		},
		{
			name:       "ipv6-ephemeral",
			configured: "[::1]:0",
			bound:      "[::1]:54321",
			want:       []string{"[::1]:54321"},
		},
		{
			name:       "ipv6-case-dedup",
			configured: "[2001:DB8::1]:8443",
			bound:      "[2001:db8::1]:8443",
			want:       []string{"[2001:db8::1]:8443"},
		},
		{
			name:       "named-tls-explicit-port",
			configured: "iris.lan:7878",
			bound:      "192.0.2.10:7878",
			want:       []string{"192.0.2.10:7878", "iris.lan:7878"},
		},
		{
			name:       "named-tls-ephemeral-port",
			configured: "iris.lan:0",
			bound:      "192.0.2.10:54321",
			want:       []string{"192.0.2.10:54321", "iris.lan:54321"},
		},
		{
			name:       "localhost-tls-explicit-port",
			configured: "localhost:7878",
			bound:      "127.0.0.1:7878",
			want:       []string{"127.0.0.1:7878", "localhost:7878"},
		},
		{
			name:       "wildcard-ephemeral",
			configured: ":0",
			bound:      "[::]:54321",
			want:       []string{"[::]:54321"},
		},
		{
			name:       "zero-addr-ephemeral",
			configured: "0.0.0.0:0",
			bound:      "0.0.0.0:54321",
			want:       []string{"0.0.0.0:54321"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := listenAllowedHosts(tc.configured, tc.bound)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("listenAllowedHosts(%q, %q) = %v, want %v", tc.configured, tc.bound, got, tc.want)
			}
		})
	}
}

// startServeForHostTest runs `iris serve` in-process until it announces its
// bound address, then returns that address, the generated token path, and a
// stop helper that shuts the hub down cleanly before os.Stderr is restored.
func startServeForHostTest(t *testing.T, listen string, extraArgs ...string) (boundAddr, tokenPath string, shutdown func()) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))

	dbPath := filepath.Join(dir, "hub.db")
	tokenPath = filepath.Join(dir, "hub.token")

	origCtx := serveContext
	ctx, cancel := context.WithCancel(context.Background())
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	t.Cleanup(func() {
		cancel()
		serveContext = origCtx
	})

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = errW

	const listenPrefix = "Iris listening on "
	addrCh := make(chan string, 1)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		scanner := bufio.NewScanner(errR)
		sent := false
		for scanner.Scan() {
			line := scanner.Text()
			if !sent && strings.HasPrefix(line, listenPrefix) {
				addrCh <- strings.TrimSpace(strings.TrimPrefix(line, listenPrefix))
				sent = true
			}
		}
	}()

	args := append([]string{"serve", "--listen", listen, "--db", dbPath, "--token-file", tokenPath}, extraArgs...)
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(args)
	}()

	stopped := false
	shutdown = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		var runErr error
		select {
		case runErr = <-errCh:
		case <-time.After(hangLimit):
			t.Error("the hub did not stop")
		}
		_ = errW.Close()
		<-drainDone
		_ = errR.Close()
		os.Stderr = origStderr
		if runErr != nil {
			t.Errorf("serve exited with error: %v", runErr)
		}
	}
	t.Cleanup(shutdown)

	select {
	case boundAddr = <-addrCh:
	case runErr := <-errCh:
		stopped = true
		cancel()
		_ = errW.Close()
		<-drainDone
		_ = errR.Close()
		os.Stderr = origStderr
		t.Fatalf("serve exited before listening: %v", runErr)
	case <-time.After(hangLimit):
		t.Fatal("timed out waiting for serve to announce its bound address")
	}
	return boundAddr, tokenPath, shutdown
}

func doHostRequest(t *testing.T, client *http.Client, url, hostHeader, bearer string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hostHeader != "" {
		req.Host = hostHeader
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

const servePassword = "correct synthetic password"

// openConsole prepares a database with one person and a console key, and returns the arguments that
// start a hub on them: a hub that finds both opens its console at once.
func openConsole(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	db, key := filepath.Join(dir, "hub.db"), filepath.Join(dir, "console.key")
	if _, err := config.ConsoleKey(key); err != nil {
		t.Fatal(err)
	}
	hash, err := consoleauth.CreatePassword(servePassword)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateConsoleAccount(t.Context(), store.ConsoleAccountInput{Username: "Person", PasswordHash: hash, Role: "operator"})
	if err = errors.Join(err, s.Close()); err != nil {
		t.Fatal(err)
	}
	return []string{"--db", db, "--console-key-file", key}
}

// signedInSession signs that person in the way the proxy in front of https://host passes a browser
// on, and returns what the console is told about the session.
func signedInSession(t *testing.T, client *http.Client, addr, host string) map[string]any {
	t.Helper()
	var cookies []*http.Cookie
	call := func(method, path, body string, header map[string]string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("X-Forwarded-Proto", "https")
		for name, value := range header {
			req.Header.Set(name, value)
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		cookies = resp.Cookies()
		var out map[string]any
		if err = json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %v %v", method, path, resp.StatusCode, out, err)
		}
		return out
	}
	challenge := call("GET", "/v1/ui/login", "", nil)
	call("POST", "/v1/ui/login", `{"username":"Person","password":"`+servePassword+`"}`, map[string]string{"Origin": "https://" + host, "X-Iris-CSRF": challenge["csrf"].(string)})
	return call("GET", "/v1/ui/session", "", nil)
}

func TestServeUsesItsConfiguredTLSKeyPair(t *testing.T) {
	dir := t.TempDir()
	cert, certPath := certificateFor(t, net.IPv4(127, 0, 0, 1), dir)
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "hub.key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", "--tls-cert", certPath, "--tls-key", keyPath)
	defer shutdown()
	response, err := client.Get("https://" + addr + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || response.ProtoMajor != 2 {
		t.Fatalf("TLS status request got %s over %s", response.Status, response.Proto)
	}
}

type closeHookListener struct {
	net.Listener
	onClose func()
}

func (l *closeHookListener) Close() error {
	err := l.Listener.Close()
	if l.onClose != nil {
		l.onClose()
	}
	return err
}

func TestServeClosesPreflightListenerBeforeOpeningStore(t *testing.T) {
	origListen := serveListen
	t.Cleanup(func() { serveListen = origListen })

	var (
		calls              int
		firstAddr          string
		secondAddr         string
		firstClosed        bool
		dbAbsentAtClose    bool
		tokenAbsentAtClose bool
		dialRefusedAtClose bool
		dbPresentAtSecond  bool
		firstClosedAtTwo   bool
		dir                = t.TempDir()
		dbPath             = filepath.Join(dir, "hub.db")
		tokenPath          = filepath.Join(dir, "hub.token")
	)

	serveListen = func(network, address string) (net.Listener, error) {
		calls++
		l, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}
		if calls == 1 {
			firstAddr = l.Addr().String()
			return &closeHookListener{
				Listener: l,
				onClose: func() {
					firstClosed = true
					_, dbErr := os.Stat(dbPath)
					dbAbsentAtClose = errors.Is(dbErr, os.ErrNotExist)
					_, tokErr := os.Stat(tokenPath)
					tokenAbsentAtClose = errors.Is(tokErr, os.ErrNotExist)
					conn, dialErr := net.DialTimeout("tcp", firstAddr, time.Second)
					if conn != nil {
						_ = conn.Close()
					}
					dialRefusedAtClose = dialErr != nil
				},
			}, nil
		}
		firstClosedAtTwo = firstClosed
		_, dbErr := os.Stat(dbPath)
		dbPresentAtSecond = dbErr == nil
		secondAddr = l.Addr().String()
		return l, nil
	}

	origCtx := serveContext
	ctx, cancel := context.WithCancel(context.Background())
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	t.Cleanup(func() {
		cancel()
		serveContext = origCtx
	})

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = errW
	addrCh := make(chan string, 1)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		scanner := bufio.NewScanner(errR)
		sent := false
		for scanner.Scan() {
			if !sent {
				if addr, ok := strings.CutPrefix(scanner.Text(), "Iris listening on "); ok {
					addrCh <- strings.TrimSpace(addr)
					sent = true
				}
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- run([]string{"serve", "--listen", "127.0.0.1:0", "--db", dbPath, "--token-file", tokenPath})
	}()
	stopHub := func() {
		cancel()
		select {
		case runErr := <-errCh:
			if runErr != nil {
				t.Errorf("serve exited with error: %v", runErr)
			}
		case <-time.After(hangLimit):
			t.Error("the hub did not stop")
		}
		_ = errW.Close()
		<-drainDone
		_ = errR.Close()
		os.Stderr = origStderr
	}

	var announced string
	select {
	case announced = <-addrCh:
	case runErr := <-errCh:
		cancel()
		_ = errW.Close()
		<-drainDone
		_ = errR.Close()
		os.Stderr = origStderr
		t.Fatalf("serve exited before listening: %v", runErr)
	case <-time.After(hangLimit):
		stopHub()
		t.Fatal("timed out waiting for serve to announce its bound address")
	}

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	if code, body := doHostRequest(t, client, "http://"+secondAddr+"/v1/status", "", ""); code != http.StatusOK {
		stopHub()
		t.Fatalf("GET /v1/status on second listener %q = %d %q", secondAddr, code, body)
	}
	if firstAddr != secondAddr {
		if code, body := doHostRequest(t, client, "http://"+secondAddr+"/v1/status", firstAddr, ""); code != http.StatusUnauthorized || !strings.Contains(body, "Host is not allowed") {
			stopHub()
			t.Fatalf("first listener host %q was allowed by second listener %q: %d %q", firstAddr, secondAddr, code, body)
		}
	}
	stopHub()

	if calls != 2 {
		t.Fatalf("serveListen called %d times, want 2", calls)
	}
	if !firstClosed || !dbAbsentAtClose || !tokenAbsentAtClose || !dialRefusedAtClose {
		t.Fatalf("preflight listener was not closed before store opened: closed=%v dbAbsent=%v tokenAbsent=%v dialRefused=%v", firstClosed, dbAbsentAtClose, tokenAbsentAtClose, dialRefusedAtClose)
	}
	if !firstClosedAtTwo || !dbPresentAtSecond || announced != secondAddr {
		t.Fatalf("second bind state mismatch: firstClosed=%v dbPresent=%v announced=%q second=%q", firstClosedAtTwo, dbPresentAtSecond, announced, secondAddr)
	}
}

func TestServeReportsAnUnexpectedListenerFailure(t *testing.T) {
	listen := serveListen
	t.Cleanup(func() { serveListen = listen })
	serveListen = func(network, address string) (net.Listener, error) {
		listener, err := net.Listen(network, address)
		if err != nil {
			t.Fatal(err)
		}
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		return listener, nil
	}
	dir := t.TempDir()
	// Leave serveContext at its real signal.NotifyContext implementation so it runs on every OS,
	// including Windows where a process cannot send itself SIGTERM.
	errCh := make(chan error, 1)
	go func() {
		errCh <- run([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "owner.token")})
	}()
	select {
	case err := <-errCh:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("expected the listener failure to reach the caller, got %v", err)
		}
	case <-time.After(hangLimit):
		t.Fatal("serve did not return after listener failure")
	}
}

func TestServeEphemeralPortAllowsBoundAddressAndRejectsDisallowedHosts(t *testing.T) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
	}

	t.Run("ipv4-loopback", func(t *testing.T) {
		addr, tokenPath, shutdown := startServeForHostTest(t, "127.0.0.1:0")
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host != "127.0.0.1" || port == "" || port == "0" {
			t.Fatalf("unexpected bound address %q (err=%v)", addr, err)
		}
		rawToken, err := os.ReadFile(tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		token := strings.TrimSpace(string(rawToken))

		base := "http://" + addr
		if code, body := doHostRequest(t, client, base+"/v1/status", "", ""); code != http.StatusOK {
			t.Fatalf("GET /v1/status on bound host %q = %d %q, want 200", addr, code, body)
		}
		if code, body := doHostRequest(t, client, base+"/v1/agents", "", token); code != http.StatusOK {
			t.Fatalf("GET /v1/agents on bound host %q = %d %q, want 200", addr, code, body)
		}
		for _, disallowed := range []string{"127.0.0.1:0", "evil.example:" + port, "localhost:" + port} {
			code, body := doHostRequest(t, client, base+"/v1/status", disallowed, "")
			if code != http.StatusUnauthorized || !strings.Contains(body, "Host is not allowed") {
				t.Fatalf("Host %q got %d %q, want 401 Host is not allowed", disallowed, code, body)
			}
		}
		shutdown()
	})

	t.Run("ipv6-loopback", func(t *testing.T) {
		probe, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		_ = probe.Close()

		addr, _, shutdown := startServeForHostTest(t, "[::1]:0")
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host != "::1" || port == "" || port == "0" || !strings.HasPrefix(addr, "[::1]:") {
			t.Fatalf("unexpected IPv6 bound address %q (err=%v)", addr, err)
		}

		base := "http://" + addr
		if code, body := doHostRequest(t, client, base+"/v1/status", "", ""); code != http.StatusOK {
			t.Fatalf("GET /v1/status on IPv6 bound host %q = %d %q, want 200", addr, code, body)
		}
		for _, disallowed := range []string{"[::1]:0", "127.0.0.1:" + port, "evil.example"} {
			code, body := doHostRequest(t, client, base+"/v1/status", disallowed, "")
			if code != http.StatusUnauthorized || !strings.Contains(body, "Host is not allowed") {
				t.Fatalf("IPv6 Host %q got %d %q, want 401 Host is not allowed", disallowed, code, body)
			}
		}
		shutdown()
	})

	t.Run("explicit-allowed-hosts-and-public-url", func(t *testing.T) {
		addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", "--allowed-hosts", "extra.example:443", "--public-url", "https://iris.example")
		base := "http://" + addr

		for _, allowed := range []string{addr, "extra.example:443", "iris.example"} {
			code, body := doHostRequest(t, client, base+"/v1/status", allowed, "")
			if code != http.StatusOK {
				t.Fatalf("allowed Host %q got %d %q, want 200", allowed, code, body)
			}
		}
		for _, disallowed := range []string{"127.0.0.1:0", "evil.example"} {
			code, body := doHostRequest(t, client, base+"/v1/status", disallowed, "")
			if code != http.StatusUnauthorized || !strings.Contains(body, "Host is not allowed") {
				t.Fatalf("disallowed Host %q got %d %q, want 401 Host is not allowed", disallowed, code, body)
			}
		}
		shutdown()
	})

	// Connector routes are unknown paths until --connectors turns them on (ADR 045).
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "connectors-off", true: "connectors-on"}[on], func(t *testing.T) {
			args := []string{"--public-url", "https://iris.example"}
			if on {
				args = append(args, "--connectors")
			}
			addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", args...)
			defer shutdown()
			code, body := doHostRequest(t, client, "http://"+addr+"/.well-known/oauth-authorization-server/mcp", "iris.example", "")
			if on != (code == http.StatusOK && strings.Contains(body, `"issuer":"https://iris.example/mcp"`)) {
				t.Fatalf("connectors %t: discovery answered %d %q", on, code, body)
			}
			if strings.Contains(body, "iris.send") {
				t.Fatalf("sending is offered without --connector-send: %q", body)
			}
		})
	}
	// A person may register an assistant of their own only with --connector-self-register (ADR 050).
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "connector-self-register-off", true: "connector-self-register-on"}[on], func(t *testing.T) {
			args := append([]string{"--public-url", "https://iris.example", "--connectors"}, openConsole(t)...)
			if on {
				args = append(args, "--connector-self-register")
			}
			addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", args...)
			defer shutdown()
			session := signedInSession(t, client, addr, "iris.example")
			if session["connector_self_register"] != on || session["connector_mcp_url"] != "https://iris.example/mcp" {
				t.Fatalf("self-registration %t: the console is told %v at %v", on, session["connector_self_register"], session["connector_mcp_url"])
			}
		})
	}
	// A person may add a computer of their own only with --host-self-register (ADR 051).
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "host-self-register-off", true: "host-self-register-on"}[on], func(t *testing.T) {
			args := append([]string{"--public-url", "https://iris.example"}, openConsole(t)...)
			if on {
				args = append(args, "--host-self-register")
			}
			addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", args...)
			defer shutdown()
			if session := signedInSession(t, client, addr, "iris.example"); session["host_self_register"] != on || session["hub_url"] != "https://iris.example" {
				t.Fatalf("self-registration %t: the console is told %v at %v", on, session["host_self_register"], session["hub_url"])
			}
		})
	}
	for _, people := range []bool{false, true} {
		t.Run(map[bool]string{false: "connector-send-on", true: "connector-people-on"}[people], func(t *testing.T) {
			args := []string{"--public-url", "https://iris.example", "--connectors", "--connector-send"}
			if people {
				args = append(args, "--connector-people")
			}
			addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", args...)
			defer shutdown()
			_, body := doHostRequest(t, client, "http://"+addr+"/.well-known/oauth-authorization-server/mcp", "iris.example", "")
			if !strings.Contains(body, "iris.send") || strings.Contains(body, "iris.people") != people {
				t.Fatalf("people %t: discovery offers %q", people, body)
			}
		})
	}
	for _, updates := range []bool{false, true} {
		t.Run(map[bool]string{false: "connector-handoff-reads", true: "connector-handoff-updates"}[updates], func(t *testing.T) {
			args := []string{"--public-url", "https://iris.example", "--connectors", "--notes", "--connector-handoffs"}
			if updates {
				args = append(args, "--connector-handoff-updates")
			}
			addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0", args...)
			defer shutdown()
			_, body := doHostRequest(t, client, "http://"+addr+"/.well-known/oauth-authorization-server/mcp", "iris.example", "")
			if !strings.Contains(body, "iris.handoffs.read") || strings.Contains(body, "iris.handoffs.update") != updates {
				t.Fatalf("handoff updates %t: discovery offers %q", updates, body)
			}
		})
	}
	t.Run("connector-console-scopes-independent-of-send", func(t *testing.T) {
		addr, _, shutdown := startServeForHostTest(t, "127.0.0.1:0",
			"--public-url", "https://iris.example",
			"--connectors",
			"--connector-mark-read",
			"--connector-operate",
			"--connector-access",
		)
		defer shutdown()
		_, body := doHostRequest(t, client, "http://"+addr+"/.well-known/oauth-authorization-server/mcp", "iris.example", "")
		for _, wantScope := range []string{"iris.mark_read", "iris.operate", "iris.access"} {
			if !strings.Contains(body, wantScope) {
				t.Fatalf("discovery omitted %s: %q", wantScope, body)
			}
		}
		if strings.Contains(body, "iris.send") || strings.Contains(body, "iris.people") {
			t.Fatalf("discovery offered send/people without --connector-send: %q", body)
		}
	})
}

// The codes for --host-self-register come from the console. A hub with a closed one says that it adds no
// computers, and starts: its first account is made on a running hub.
func TestServeSaysThatAClosedConsoleGivesNoCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(t *testing.T) []string
		want bool
	}{
		{"closed", func(*testing.T) []string { return []string{"--host-self-register"} }, true},
		{"closed without the switch", func(*testing.T) []string { return nil }, false},
		{"open", func(t *testing.T) []string { return append(openConsole(t), "--host-self-register") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
				t.Setenv(name, dir)
			}
			// The hub starts, and stops at once.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			original := serveContext
			serveContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
			t.Cleanup(func() { serveContext = original })
			args := append([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "hub.token")}, tc.args(t)...)
			var err error
			_, logs := capture(t, func() { err = run(args) })
			if err != nil || !strings.Contains(logs, "Iris listening on ") || strings.Contains(logs, "Iris: --host-self-register adds no computers while the console is closed") != tc.want {
				t.Errorf("serve returned %v, and the warning is wanted: %t\n%s", err, tc.want, logs)
			}
		})
	}
}

func TestServeRejectsNonLoopbackEphemeralWithoutTLS(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	for _, addr := range []string{"0.0.0.0:0", "localhost:0"} {
		err := run([]string{"serve", "--listen", addr, "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "hub.token")})
		if err == nil || !strings.Contains(err.Error(), "non-loopback") {
			t.Fatalf("serve --listen %s without TLS: got %v, want non-loopback TLS error", addr, err)
		}
	}
}
