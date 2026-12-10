package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
			wantErr: "unexpected EOF",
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
		if code := runHealthcheckIO(t.Context(), []string{"--url", deadURL + "/v1/status"}, time.Second, nil, &errOut); code != 1 || errOut.Len() == 0 {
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
		if code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, 20*time.Millisecond, nil, &errOut); code != 1 || !strings.Contains(errOut.String(), "deadline exceeded") {
			t.Fatalf("timeout code=%d stderr=%q", code, errOut.String())
		}
	})
}

type countingHealthTrip struct{ calls int }

func (c *countingHealthTrip) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls++
	return nil, errors.New("sent")
}

// A user name and password in --url would go out as Basic auth, and a dial error
// would quote the user name. The URL is refused before any request exists.
func TestHealthcheckRefusesCredentialsBeforeSending(t *testing.T) {
	for _, target := range []string{
		"http://user:s3cret@127.0.0.1:7878/v1/status",
		"https://s3cret@hub.example/v1/status",
	} {
		trip := &countingHealthTrip{}
		var errOut bytes.Buffer
		code := runHealthcheckIO(t.Context(), []string{"--url", target}, time.Second, &http.Client{Transport: trip}, &errOut)
		if code != 2 || trip.calls != 0 || strings.Contains(errOut.String(), "s3cret") || !strings.Contains(errOut.String(), "user name or password") {
			t.Fatalf("%q: code=%d calls=%d stderr=%q", target, code, trip.calls, errOut.String())
		}
	}
}

// net/http quotes a malformed Location before CheckRedirect runs. The redirect is
// stopped on its status, so the target never reaches stderr.
func TestHealthcheckDoesNotQuoteAMalformedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://user:s3cret@[::1%zz/")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	var errOut bytes.Buffer
	code := runHealthcheckIO(t.Context(), []string{"--url", srv.URL + "/v1/status"}, time.Second, nil, &errOut)
	if code != 1 || strings.Contains(errOut.String(), "s3cret") || !strings.Contains(errOut.String(), hubclient.ErrRedirect.Error()) {
		t.Fatalf("code=%d stderr=%q", code, errOut.String())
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
