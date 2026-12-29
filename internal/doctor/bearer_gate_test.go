package doctor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// trapHub fails the test if the doctor makes any request. A dialer that sends
// TLS to a plaintext server never sees an https attempt, so this transport
// rejects the call itself.
type trapTransport struct{ t *testing.T }

func (tr trapTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.t.Error("doctor contacted the hub")
	return nil, errors.New("doctor contacted the hub")
}

func trapHub(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: trapTransport{t: t}}
}

func secretLeaked(text string) bool {
	for _, frag := range []string{"s3cret", "user:", "us%zz", "p@ss", "w0rd", "zzer"} {
		if strings.Contains(text, frag) {
			return true
		}
	}
	return false
}

func runDoctor(t *testing.T, hubURL, dir string, hc *http.Client, getenv func(string) string) Result {
	t.Helper()
	layout := emptyLayout(t)
	if getenv != nil {
		layout.Getenv = getenv
	}
	token := filepath.Join(layout.Home, "hub.token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{
		Layout:    layout,
		HubURL:    hubURL,
		TokenFile: token,
		Dir:       dir,
		HTTP:      hc,
		Host:      "this-host",
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A non-loopback http URL, and anything else ValidateURL rejects, is reported
// and never contacted.
func TestDoctorRefusedHubURLSendsNoRequest(t *testing.T) {
	repo := gitRepoFolding(t, "false")
	for _, tc := range []struct {
		name, hubURL, source string
		getenv               func(string) string
	}{
		{name: "command line cleartext", hubURL: "http://hub.example", source: "command line"},
		{
			name:   "environment cleartext",
			source: "environment (IRIS_HUB_URL)",
			getenv: func(key string) string {
				if key == "IRIS_HUB_URL" {
					return "http://192.0.2.10"
				}
				return ""
			},
		},
		{name: "localhost is not literal loopback", hubURL: "http://localhost:9", source: "command line"},
		{name: "unsupported scheme", hubURL: "ftp://hub.example", source: "command line"},
		{name: "https without a host", hubURL: "https://", source: "command line"},
		{name: "command line credentials", hubURL: "https://user:s3cret@hub.example/", source: "command line"},
		{name: "unparseable userinfo", hubURL: "https://us%zzer:p@ss w0rd@hub.example/", source: "command line"},
		{name: "opaque userinfo", hubURL: "https:u:s3cret@host", source: "command line"},
		{
			name:   "environment credentials",
			source: "environment (IRIS_HUB_URL)",
			getenv: func(key string) string {
				if key == "IRIS_HUB_URL" {
					return "https://user:s3cret@hub.example/"
				}
				return ""
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.hubURL
			if raw == "" {
				raw = tc.getenv("IRIS_HUB_URL")
			}
			want := hubclient.ValidateURL(raw)
			if want == nil {
				t.Fatalf("fixture %s is a hub URL the probe accepts", raw)
			}
			res := runDoctor(t, tc.hubURL, repo, trapHub(t), tc.getenv)
			if res.HubUp || res.TokenOK || res.ExitCode() != 1 || res.HubSource != tc.source || res.HubDetail != want.Error() {
				t.Fatalf("source=%s detail=%s up=%v token=%v exit=%d", res.HubSource, res.HubDetail, res.HubUp, res.TokenOK, res.ExitCode())
			}
			text := res.Format()
			if !strings.Contains(text, "hub: unreachable ("+want.Error()+")") {
				t.Fatal("report omitted the refusal")
			}
			if secretLeaked(text) || secretLeaked(res.HubDetail) {
				t.Fatal("the report echoed hub credentials")
			}
			if (strings.Contains(raw, "us%zz") || strings.Contains(raw, "https:u:")) && !strings.Contains(text, "(hub URL not shown)") {
				t.Fatal("an unparseable hub url was shown")
			}
			if res.Stored || res.StoreError != "" {
				t.Fatalf("stored=%v %s", res.Stored, res.StoreError)
			}
		})
	}
}

// A hub URL stored in client.json is reported without its credentials and is not requested.
func TestDoctorFileHubURLWithCredentialsIsNotPrintedOrSent(t *testing.T) {
	layout := emptyLayout(t)
	token := filepath.Join(layout.Home, "hub.token")
	layout.Getenv = func(key string) string {
		if key == "IRIS_TOKEN_FILE" {
			return token
		}
		return ""
	}
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(layout.Home, "client.json")
	original := []byte(`{"hub_url":"https://user:s3cret@hub.example/"}`)
	if err := os.WriteFile(configPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{Layout: layout, Dir: gitRepoFolding(t, "false"), HTTP: trapHub(t), Host: "this-host"})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Format()
	if res.HubSource != "file ("+configPath+")" || res.HubUp || strings.Contains(text, "s3cret") || strings.Contains(text, "user:") || strings.Contains(res.HubDetail, "s3cret") || strings.Contains(res.HubDetail, "user:") {
		t.Fatal("a configured hub url was sent or echoed")
	}
	if !strings.Contains(text, "https://hub.example/") || !strings.Contains(text, "must not contain credentials") {
		t.Fatal("the report omitted the host or the refusal")
	}
	stored, err := os.ReadFile(configPath)
	if err != nil || string(stored) != string(original) {
		t.Fatal("doctor rewrote client.json")
	}
}

// https and literal loopback http still reach an authenticated hub.
func TestDoctorAcceptsHTTPSAndLoopbackHTTP(t *testing.T) {
	repo := gitRepoFolding(t, "false")
	for _, tc := range []struct {
		name  string
		serve func(http.Handler) *httptest.Server
	}{
		{name: "loopback http", serve: httptest.NewServer},
		{name: "https", serve: httptest.NewTLSServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/status" && r.Header.Get("Authorization") != "Bearer secret" {
					t.Error("bearer mismatch")
				}
				switch r.URL.Path {
				case "/v1/status":
					if r.Header.Get("Authorization") != "" {
						t.Error("status probe carried a bearer")
					}
					w.WriteHeader(http.StatusNoContent)
				case tokenScopePath:
					if r.Method != http.MethodGet || r.URL.Query().Get("host") != "this-host" {
						t.Errorf("scope probe used %s with host %q", r.Method, r.URL.Query().Get("host"))
					}
					writeBoundScope(w)
				case "/v1/guard/check":
					if r.Method != http.MethodPost {
						t.Errorf("policy probe used %s", r.Method)
					}
					_, _ = w.Write([]byte(`{"claim_auto_scope":"repository"}`))
				case "/v1/hooks/seen":
					_, _ = w.Write([]byte(`{"clients":{}}`))
				case "/v1/ui/doctor":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()
			parsed, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "loopback http":
				if parsed.Scheme != "http" || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "::1") {
					t.Fatalf("not loopback http: %s", srv.URL)
				}
			case "https":
				if parsed.Scheme != "https" || parsed.Host == "" {
					t.Fatalf("not https: %s", srv.URL)
				}
			}
			if err := hubclient.ValidateURL(srv.URL); err != nil {
				t.Fatal(err)
			}
			res := runDoctor(t, srv.URL, repo, srv.Client(), nil)
			if !res.HubUp || !res.TokenOK || !res.Stored || res.ExitCode() != 0 {
				t.Fatalf("up=%v token=%v stored=%v exit=%d detail=%s tokenDetail=%s store=%s", res.HubUp, res.TokenOK, res.Stored, res.ExitCode(), res.HubDetail, res.TokenDetail, res.StoreError)
			}
			if !strings.HasPrefix(res.ClaimScope, "repository.") {
				t.Fatalf("doctor policy report: %q", res.ClaimScope)
			}
		})
	}
}

// A probe that does not succeed stops doctor before later authenticated calls.
func TestDoctorStopsAfterFailedProbe(t *testing.T) {
	repo := gitRepoFolding(t, "false")
	t.Run("hub error", func(t *testing.T) {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if r.URL.Path != "/v1/status" {
				t.Errorf("request beyond the probe: %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		res := runDoctor(t, srv.URL, repo, srv.Client(), nil)
		if res.HubUp || res.TokenOK || res.ExitCode() != 1 || !strings.Contains(res.HubDetail, "hub status") {
			t.Fatalf("up=%v token=%v exit=%d detail=%s", res.HubUp, res.TokenOK, res.ExitCode(), res.HubDetail)
		}
		if len(paths) != 1 {
			t.Fatalf("paths %v", paths)
		}
	})
	t.Run("rejected token", func(t *testing.T) {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/v1/status":
				if r.Header.Get("Authorization") != "" {
					t.Error("status probe carried a bearer")
				}
				w.WriteHeader(http.StatusNoContent)
			case tokenScopePath:
				if r.Header.Get("Authorization") != "Bearer secret" {
					t.Error("bearer mismatch")
				}
				w.WriteHeader(http.StatusUnauthorized)
			default:
				t.Errorf("request beyond the probe: %s %s", r.Method, r.URL.Path)
			}
		}))
		defer srv.Close()
		res := runDoctor(t, srv.URL, repo, srv.Client(), nil)
		if !res.HubUp || res.TokenOK || res.ExitCode() != 1 || !strings.Contains(res.Format(), "token: not valid") {
			t.Fatalf("up=%v token=%v exit=%d\n%s", res.HubUp, res.TokenOK, res.ExitCode(), res.Format())
		}
		if len(paths) != 2 || paths[0] != "/v1/status" || paths[1] != tokenScopePath {
			t.Fatalf("paths %v", paths)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		var paths []string
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			paths = append(paths, r.URL.Path)
			if r.URL.Path != "/v1/status" {
				t.Errorf("request beyond the probe: %s", r.URL.Path)
			}
			return nil, errors.New("connection reset")
		})}
		res := runDoctor(t, "https://hub.example", repo, client, nil)
		if res.HubUp || res.TokenOK || res.ExitCode() != 1 || res.HubDetail != "hub unreachable" {
			t.Fatalf("up=%v token=%v exit=%d detail=%s", res.HubUp, res.TokenOK, res.ExitCode(), res.HubDetail)
		}
		if len(paths) != 1 {
			t.Fatalf("paths %v", paths)
		}
	})
	t.Run("outside git", func(t *testing.T) {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if r.URL.Path != "/v1/status" {
				t.Errorf("request beyond the probe: %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		res := runDoctor(t, srv.URL, t.TempDir(), srv.Client(), nil)
		if len(paths) != 1 {
			t.Fatalf("paths %v\n%s", paths, res.Format())
		}
	})
	t.Run("working directory", func(t *testing.T) {
		t.Chdir(repo)
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if r.URL.Path != "/v1/status" {
				t.Errorf("request beyond the probe: %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		res := runDoctor(t, srv.URL, "", srv.Client(), nil)
		if !strings.HasPrefix(res.ClaimScope, "unknown.") {
			t.Fatalf("the current checkout has no scope report: %q", res.ClaimScope)
		}
		if len(paths) != 1 {
			t.Fatalf("paths %v", paths)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every doctor call that carries a bearer goes through hubRequest, which
// refuses a URL the probe refuses before the client is used.
func TestBearerRequestsRefuseAnUnvalidatedURL(t *testing.T) {
	folding := gitRepoFolding(t, "true")
	found, err := gitinfo.Find(folding)
	if err != nil {
		t.Fatal(err)
	}
	folds, ok := found.ConfigValue("core", "ignorecase")
	if !ok || !strings.EqualFold(folds, "true") {
		t.Fatalf("fixture ignorecase=%q present=%v", folds, ok)
	}
	for _, target := range []string{
		"http://hub.example/v1/guard/check",
		"http://localhost/v1/agents",
		"http://127.0.0.1.example/v1/ui/doctor",
		"http://[::ffff:127.0.0.1]/v1/agents",
		"https:///v1/hooks/seen",
		"ftp://hub.example/v1/agents",
	} {
		t.Run(target, func(t *testing.T) {
			_, err := hubRequest(context.Background(), http.MethodPost, target, "secret", strings.NewReader(`{}`), trapHub(t))
			want := hubclient.ValidateURL(target)
			if err == nil || want == nil || err.Error() != want.Error() {
				t.Fatalf("got %v, validate %v", err, want)
			}
		})
	}
	t.Run("repository policy", func(t *testing.T) {
		if got, scope := repositoryPolicyLines(context.Background(), "http://hub.example", "secret", "h", folding, trapHub(t), true); got != "" || !strings.HasPrefix(scope, "unknown.") {
			t.Fatalf("blocked hub reported case %q and scope %q", got, scope)
		}
	})
	t.Run("last hooks", func(t *testing.T) {
		if got := lastHooks(context.Background(), "http://hub.example", "secret", "h", trapHub(t)); got.Clients != nil || got.Wake != nil {
			t.Fatalf("%v", got)
		}
	})
	t.Run("stored report", func(t *testing.T) {
		err := storeReport(context.Background(), "http://hub.example", "secret", Report{}, trapHub(t))
		want := hubclient.ValidateURL("http://hub.example/v1/ui/doctor")
		if err == nil || want == nil || err.Error() != want.Error() {
			t.Fatalf("got %v, validate %v", err, want)
		}
	})
	t.Run("token scope probe", func(t *testing.T) {
		probe := probeHub(context.Background(), "http://hub.example", "secret", "host", nil, trapHub(t))
		want := hubclient.ValidateURL("http://hub.example")
		if probe.up || probe.tokenOK || want == nil || probe.detail != want.Error() {
			t.Fatalf("%+v", probe)
		}
	})
	t.Run("loopback still sends", func(t *testing.T) {
		var hit bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/agents" {
				t.Errorf("path %s", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer secret" {
				t.Error("bearer mismatch")
			}
			hit = true
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()
		res, err := hubRequest(context.Background(), http.MethodGet, srv.URL+"/v1/agents", "secret", nil, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if !hit || res.StatusCode != http.StatusNoContent {
			t.Fatalf("hit=%v status=%d", hit, res.StatusCode)
		}
	})
}

// A credential-bearing Location, and a malformed one, stay out of the error
// doctor prints, and the redirect target is not requested.
func TestHubRequestRedirectOmitsTheLocation(t *testing.T) {
	var reached int
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer target.Close()
	cred, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	cred.User = url.UserPassword("user", "s3cret")
	malformed := "/%zz"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loc := cred.String()
		if r.URL.Path == "/bad" {
			loc = malformed
		}
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()
	for _, path := range []string{"/cred", "/bad"} {
		reached = 0
		_, err := hubRequest(context.Background(), http.MethodGet, hub.URL+path, "secret", nil, hub.Client())
		if err == nil {
			t.Fatalf("%s followed or succeeded", path)
		}
		text := err.Error() + Result{StoreError: err.Error()}.Format()
		if secretLeaked(text) || reached != 0 {
			t.Fatalf("%s hits %d: %s", path, reached, text)
		}
		if path == "/cred" && !errors.Is(err, hubclient.ErrRedirect) {
			t.Fatal(err)
		}
		if err.Error() != hubclient.ErrRedirect.Error() || strings.Contains(err.Error(), "%zz") {
			t.Fatal(err)
		}
	}
	rendered := Result{StoreError: "see https://u:s3cret@x/"}.Format()
	if secretLeaked(rendered) || !strings.Contains(rendered, "https://x/") {
		t.Fatal(rendered)
	}
}
