package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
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
		case <-time.After(10 * time.Second):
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
	case <-time.After(10 * time.Second):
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

func TestServeReportsAnUnexpectedListenerFailure(t *testing.T) {
	listen, shutdown := serveListen, serveContext
	t.Cleanup(func() { serveListen, serveContext = listen, shutdown })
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
	serveContext = func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(t.Context(), 2*time.Second)
	}
	dir := t.TempDir()
	err := run([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "owner.token")})
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected the listener failure to reach the caller, got %v", err)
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
