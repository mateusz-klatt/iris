package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Go keeps the Authorization header across a redirect to the same host, whatever
// the scheme or port. A hub URL that passed ValidateURL could otherwise hand the
// token to a cleartext or different endpoint, so no hub request follows one.
func TestTheTokenNeverFollowsARedirect(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("the token followed the redirect")
		}
	}))
	defer elsewhere.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer hub.Close()
	for name, hc := range map[string]*http.Client{"default": nil, "hedged": HedgedClient(), "custom": {}} {
		c := &Client{Config: staticConfig{url: hub.URL, token: "secret"}, HTTP: hc}
		_, err := c.RegisterSession(context.Background(), SessionRequest{SessionID: "s"})
		if !errors.Is(err, ErrRedirect) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if reached.Load() != 0 {
		t.Fatalf("the redirect target was called %d times", reached.Load())
	}
}

// A Location is copied into the client error, and a malformed one is quoted
// before the redirect policy runs. Neither the credential nor any request
// may reach the target.
func TestRedirectErrorsOmitTheLocation(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Add(1)
	}))
	defer target.Close()
	cred, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	cred.User = url.UserPassword("user", "s3cret")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loc := cred.String()
		if r.URL.Path == "/bad" {
			loc = "/%zz"
		}
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()
	c := &Client{Config: staticConfig{url: hub.URL, token: "secret"}}
	for _, path := range []string{"/cred", "/bad"} {
		reached.Store(0)
		err = c.Do(context.Background(), http.MethodGet, path, nil, nil)
		if err == nil || err.Error() != ErrRedirect.Error() || secretFragment(err.Error()) || strings.Contains(err.Error(), "%zz") || reached.Load() != 0 {
			t.Fatalf("%s hits %d: %v", path, reached.Load(), err)
		}
	}
	cause := errors.New("dial tcp: user@gateway via https://hub.example: i/o timeout")
	c.HTTP = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, cause
	})}
	err = c.Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	if errors.Is(err, ErrRedirect) || !strings.Contains(err.Error(), "user@gateway") || !strings.Contains(err.Error(), "https://hub.example") || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("dial error was relabelled: %v", err)
	}
}

func TestStopRedirectsIgnoresABodylessRedirect(t *testing.T) {
	rt := stopRedirects{base: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound}, nil
	})}
	res, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil))
	if res != nil || !errors.Is(err, ErrRedirect) {
		t.Fatalf("res %v err %v", res, err)
	}
}

func TestNoRedirectsLeavesTheCallersClientAlone(t *testing.T) {
	custom := &http.Client{}
	copied := NoRedirects(custom)
	if copied.CheckRedirect == nil || custom.CheckRedirect != nil || custom.Transport != nil {
		t.Fatal("the copy refuses redirects and the original is unchanged")
	}
	if err := copied.CheckRedirect(nil, nil); !errors.Is(err, ErrRedirect) {
		t.Fatal(err)
	}
	if _, ok := copied.Transport.(stopRedirects); !ok {
		t.Fatal("the copy does not intercept a redirect response")
	}
	if NoRedirects(nil).CheckRedirect == nil || http.DefaultClient.CheckRedirect != nil {
		t.Fatal("the default client was changed")
	}
}
