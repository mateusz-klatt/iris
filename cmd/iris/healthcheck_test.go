package main

import (
	"bufio"
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestHealthcheckSuccessAndRecoveryWindow(t *testing.T) {
	t.Run("ok prints nothing and reads no config or token", func(t *testing.T) {
		badHome := t.TempDir()
		for _, key := range []string{"HOME", "USERPROFILE", "AppData", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
			t.Setenv(key, badHome)
		}
		cfgDir := filepath.Join(badHome, "iris")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "client.json"), []byte("not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("IRIS_HUB_URL", "http://127.0.0.1:1")
		t.Setenv("IRIS_TOKEN_FILE", filepath.Join(badHome, "missing.token"))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/status" || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected healthcheck request: %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		t.Cleanup(srv.Close)

		var errOut bytes.Buffer
		if code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, time.Second, nil, &errOut); code != 0 || errOut.Len() != 0 {
			t.Fatalf("code=%d stderr=%q", code, errOut.String())
		}
		stdout, stderr := capture(t, func() {
			if code := dispatch([]string{"healthcheck", "--url", srv.URL + "/v1/status"}); code != 0 {
				t.Fatalf("dispatch code=%d", code)
			}
		})
		if stdout != "" || stderr != "" {
			t.Fatalf("expected silent healthcheck, got stdout=%q stderr=%q", stdout, stderr)
		}
	})

	t.Run("hub in 120s startup recovery answers ok without creating a session", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "hub.db")
		s, err := store.Open(dbPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Call(t.Context(), "sessions", store.Request{
			Client: "claude", Host: "hub-host", SessionID: "recovering", Cwd: "/repo", Worktree: "/repo", Source: "hook",
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		// Reopen to advance boot_epoch and place the active Execution into its 120s recovery window.
		s, err = store.Open(dbPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })

		srv := httptest.NewUnstartedServer(nil)
		srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
		srv.Start()
		t.Cleanup(srv.Close)

		var errOut bytes.Buffer
		if code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, time.Second, nil, &errOut); code != 0 || errOut.Len() != 0 {
			t.Fatalf("recovering hub healthcheck failed: code=%d stderr=%q", code, errOut.String())
		}
		status, err := s.Call(t.Context(), "status", store.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if counts := status["counts"].(map[string]int); counts["Execution"] != 1 {
			t.Fatalf("healthcheck changed Execution count: %+v", counts)
		}
	})
}

func TestHealthcheckFailures(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "non-200 status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			},
			wantErr: "HTTP 503",
		},
		{
			name: "redirect refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/other", http.StatusFound)
			},
			wantErr: "does not follow redirects",
		},
		{
			name: "status not ok",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"starting"}`))
			},
			wantErr: `status="starting"`,
		},
		{
			name: "status with credentials",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"status":"down: https://user:s3cret@db.example/"}`))
			},
			wantErr: `status="down: https://db.example/"`,
		},
		{
			name: "missing status field",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"stream":"s1"}`))
			},
			wantErr: `status=""`,
		},
		{
			name: "bad json",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`not json`))
			},
			wantErr: "invalid character",
		},
		{
			name: "oversized body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(strings.Repeat(" ", healthcheckBodyLimit+1)))
			},
			wantErr: "response too large",
		},
		{
			name: "truncated body read error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{"))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				panic(http.ErrAbortHandler)
			},
			wantErr: "hub unreachable, or its answer was not valid HTTP",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			var errOut bytes.Buffer
			if code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, time.Second, nil, &errOut); code != 1 || !strings.Contains(errOut.String(), tc.wantErr) {
				t.Fatalf("code=%d stderr=%q, want exit 1 containing %q", code, errOut.String(), tc.wantErr)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL
		dead.Close()
		var errOut bytes.Buffer
		if code := runHealthcheckIO(t.Context(), []string{"--url", deadURL + "/v1/status"}, time.Second, nil, &errOut); code != 1 || !slices.Contains(fixedTransportLines, errOut.String()) {
			t.Fatalf("unreachable code=%d stderr=%q", code, errOut.String())
		}
	})

	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
			<-release
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })
		var errOut bytes.Buffer
		if code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, 20*time.Millisecond, nil, &errOut); code != 1 || errOut.String() != "iris healthcheck: hub request timed out\n" {
			t.Fatalf("timeout code=%d stderr=%q", code, errOut.String())
		}
	})
}

// fixedTransportLines are the only lines a failed connection prints. Windows
// retries a refused loopback connection for about two seconds, so a closed port
// may end as a timeout there.
var fixedTransportLines = []string{
	"iris healthcheck: hub unreachable, or its answer was not valid HTTP\n",
	"iris healthcheck: hub request timed out\n",
}

type countingHealthTrip struct{ calls int }

func (c *countingHealthTrip) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, errors.New("sent")
}

// Refusing userinfo before the transport keeps both valid and malformed
// credential URLs out of the request and its diagnostics.
func TestHealthcheckRefusesCredentialsBeforeSending(t *testing.T) {
	const refusal = "iris healthcheck: the url must not contain a user name or password\n"
	for _, tc := range []struct{ target, want string }{
		{"http://user:s3cret@127.0.0.1:7878/v1/status", refusal},
		{"https://s3cret@hub.example/v1/status", refusal},
		{"http://s3cret%zz@127.0.0.1:7878/v1/status", healthcheckUsage + "\n"},
	} {
		trip := &countingHealthTrip{}
		var errOut bytes.Buffer
		code := runHealthcheckIO(t.Context(), []string{"--url", tc.target}, time.Second, &http.Client{Transport: trip}, &errOut)
		if code != 2 || trip.calls != 0 || errOut.String() != tc.want {
			t.Fatalf("exit %d, transport calls %d, expected fixed stderr", code, trip.calls)
		}
	}
}

// net/http quotes a malformed Location before CheckRedirect runs. The redirect is
// stopped on its status, so the target never reaches stderr.
func TestHealthcheckDoesNotQuoteAMalformedRedirect(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Location", "http://user:s3cret@[::1%zz/")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	var errOut bytes.Buffer
	code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, time.Second, nil, &errOut)
	if code != 1 || requests.Load() != 1 || errOut.String() != "iris healthcheck: "+hubclient.ErrRedirect.Error()+"\n" {
		t.Fatalf("exit %d, requests %d, expected fixed redirect error", code, requests.Load())
	}
}

// A forbidden byte in a credential-bearing Location makes net/http fail while it
// reads the header, before the redirect is stopped, or while it reads a chunked
// body's trailers after a 200. Either error quotes the line. Healthcheck prints
// only the fixed transport text.
func TestHealthcheckDoesNotQuoteAnInvalidHeaderLine(t *testing.T) {
	for name, response := range map[string]string{
		"header":  "HTTP/1.1 302 Found\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n",
		"trailer": "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: Location\r\n\r\n10\r\n{\"status\":\"ok\"}\n\r\n0\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\n\r\n",
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Reading the whole request first means closing sends no reset.
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = conn.Write([]byte(response))
		}()
		var errOut bytes.Buffer
		code := runHealthcheckIO(t.Context(), []string{"--url", "http://" + ln.Addr().String() + "/v1/status"}, 5*time.Second, nil, &errOut)
		if code != 1 || errOut.String() != "iris healthcheck: hub unreachable, or its answer was not valid HTTP\n" || strings.Contains(errOut.String(), "s3cret") {
			t.Fatalf("%s: exit %d, stderr %q", name, code, errOut.String())
		}
	}
}

func TestHealthcheckUsage(t *testing.T) {
	for _, args := range [][]string{
		{"--bogus"},
		{"extra"},
		{"--url"},
		{"--url", ""},
		{"--url", "://bad"},
		{"--url", "ftp://127.0.0.1:7878/v1/status"},
		{"--url", "http:///v1/status"},
	} {
		var errOut bytes.Buffer
		if code := runHealthcheckIO(t.Context(), args, time.Second, nil, &errOut); code != 2 || errOut.Len() == 0 {
			t.Fatalf("args=%v code=%d stderr=%q, want exit 2", args, code, errOut.String())
		}
	}
}
