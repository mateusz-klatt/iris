package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type statusConfig struct {
	url, token string
	err        error
}

func (c statusConfig) HubURL() string         { return c.url }
func (c statusConfig) Token() (string, error) { return c.token, c.err }

// A hub answers the right token with its document and any other with only that it is up.
func TestStatusReturnsTheHubsDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" && r.Header.Get("Authorization") == "Bearer right" {
			_, _ = w.Write([]byte(`{"stream":"s1","counts":{"Agent":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "right"})
	if got.Hub != srv.URL || got.Error != nil || got.Status["stream"] != "s1" {
		t.Fatalf("%+v", got)
	}
	got = Status(context.Background(), statusConfig{url: srv.URL, token: "wrong"})
	if got.Status != nil || got.Error == nil || got.Error.Code != "token_rejected" {
		t.Fatalf("%+v", got)
	}
}

// Each way of having no document says which it is, with a stable code.
func TestStatusNamesEachFailure(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("Authorization"), "envelope") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"database is locked"}}`))
			return
		}
		_, _ = w.Write([]byte(`not json`))
	}))
	defer broken.Close()
	cases := []struct {
		name       string
		cfg        statusConfig
		code, says string
	}{
		{"no token", statusConfig{url: broken.URL}, "no_token", "no token is configured"},
		{"unreadable config", statusConfig{url: broken.URL, err: errors.New("read client.json: bad")}, "config", "client.json"},
		{"no hub URL", statusConfig{token: "t"}, "config", "no hub URL"},
		{"cleartext remote hub", statusConfig{url: "http://hub.example", token: "t"}, "config", "refusing cleartext"},
		{"credentials and no token", statusConfig{url: "https://user:s3cret@hub.example/"}, "config", "must not contain credentials"},
		{"hub error", statusConfig{url: broken.URL, token: "envelope"}, "hub_error", "database is locked"},
		{"not JSON", statusConfig{url: broken.URL, token: "t"}, "hub_error", "invalid character"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Status(context.Background(), tc.cfg)
			if got.Status != nil || got.Error == nil || got.Error.Code != tc.code || !strings.Contains(got.Error.Message, tc.says) {
				t.Fatalf("%+v %+v", got, got.Error)
			}
		})
	}
}

// Credentials written into the hub URL are refused before a request. They appear neither in the
// report's hub nor in the error, which names the problem and the host.
func TestStatusNeverShowsCredentialsInTheHubURL(t *testing.T) {
	const secretURL = "https://user:s3cret@hub.example/"
	var requested []string
	got := Status(context.Background(), statusConfig{url: secretURL, token: "t"})
	if got.Hub != "https://hub.example/" || got.Error == nil || got.Error.Code != "config" {
		t.Fatalf("hub %q code %v", got.Hub, got.Error)
	}
	if strings.Contains(got.Error.Message, "s3cret") || strings.Contains(got.Error.Message, "user:") || !strings.Contains(got.Error.Message, "hub.example") {
		t.Fatalf("message leaked or omitted the host")
	}
	const broken = "https://us%zzer:p@ss w0rd@hub.example/"
	hidden := Status(context.Background(), statusConfig{url: broken, token: "t"})
	if hidden.Hub != unparsedHubURL || hidden.Error == nil || hidden.Error.Code != "config" || hidden.Error.Message != "hub url is not valid" || secretFragment(hidden.Hub) || secretFragment(hidden.Error.Message) {
		t.Fatalf("unparseable hub leaked: %+v", hidden)
	}
	tokenless := Status(context.Background(), statusConfig{url: "https://user:s3cret@hub.example/"})
	if tokenless.Error == nil || tokenless.Error.Code != "config" || secretFragment(tokenless.Error.Message) || secretFragment(tokenless.Hub) {
		t.Fatalf("tokenless credential url was not a config failure: %+v", tokenless)
	}
	err := (&Client{Config: statusConfig{url: secretURL, token: "t"}, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		requested = append(requested, r.URL.String())
		return nil, errors.New("sent")
	})}}).Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "user:") || len(requested) != 0 {
		t.Fatalf("request %v error leaked", requested)
	}
}

// A hub error body is a diagnostic. Userinfo in it is removed before either
// status rendering, and a dial error that merely mentions @ or :// stays a
// transport failure.
func TestStatusStripsUserinfoFromDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"see (https://u:s3cret@x/)."}}`))
	}))
	defer srv.Close()
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "t"})
	if got.Error == nil || got.Error.Code != "hub_error" || secretFragment(got.Error.Message) || !strings.Contains(got.Error.Message, "see (https://x/).") {
		t.Fatalf("%+v", got.Error)
	}
	opaque := Sanitize("see https:u:s3cret@host")
	if secretFragment(opaque) || !strings.Contains(opaque, unparsedHubURL) {
		t.Fatal(opaque)
	}
	const cause = "dial tcp: user@gateway via https://hub.example: i/o timeout"
	dialed := statusReport(context.Background(), statusConfig{url: "http://127.0.0.1:9", token: "t"}, &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New(cause)
	})})
	if dialed.Error == nil || dialed.Error.Code != "unreachable" || !strings.Contains(dialed.Error.Message, "user@gateway") || !strings.Contains(dialed.Error.Message, "https://hub.example") || !strings.Contains(dialed.Error.Message, "i/o timeout") || strings.Contains(dialed.Error.Message, "does not follow") {
		t.Fatalf("%+v", dialed.Error)
	}
	if Sanitize(".") != "." {
		t.Fatal(Sanitize("."))
	}
}

// A hub that does not answer in time is unreachable, not a hang.
func TestStatusGivesUpOnASilentHub(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	old := StatusTimeout
	StatusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { StatusTimeout = old })
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "t"})
	if got.Error == nil || got.Error.Code != "unreachable" || !strings.Contains(got.Error.Message, "deadline exceeded") {
		t.Fatalf("%+v", got.Error)
	}
}
