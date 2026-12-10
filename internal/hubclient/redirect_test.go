package hubclient

import (
	"bufio"
	"context"
	"errors"
	"net"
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
	var transport *TransportError
	if errors.Is(err, ErrRedirect) || !errors.As(err, &transport) || !errors.Is(err, cause) || err.Error() != "hub unreachable, or its answer was not valid HTTP" {
		t.Fatalf("dial error was not fixed text that keeps its cause: %v", err)
	}
}

// net/http quotes a malformed header line in its error before the transport sees
// the status, so a 302 whose Location carries a credential and a forbidden byte
// is a transport failure, shown only as fixed text.
func TestMalformedRedirectLocationIsNeverQuoted(t *testing.T) {
	// The forbidden byte is \x01, not NUL: some Windows network filters strip NUL
	// from loopback HTTP, and the redirect would then parse.
	hub := rawHub(t, "HTTP/1.1 302 Found\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n")
	c := &Client{Config: staticConfig{url: hub, token: "secret"}}
	err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	var transport *TransportError
	if !errors.As(err, &transport) || err.Error() != "hub unreachable, or its answer was not valid HTTP" || secretFragment(err.Error()) {
		t.Fatalf("%v", err)
	}
	got := Status(context.Background(), statusConfig{url: hub, token: "t"})
	if got.Error == nil || got.Error.Code != "unreachable" || got.Error.Message != err.Error() {
		t.Fatalf("%+v", got.Error)
	}
	// The cause still holds the quoted line, which is why its text is never rendered.
	if !strings.Contains(transport.Unwrap().Error(), "s3cret") {
		t.Fatalf("the cause did not quote the line, so this test proves nothing: %v", transport.Unwrap())
	}
}

// After a 200, reading a chunked body parses its trailers, and net/http's error
// quotes a malformed trailer line. Do shows only fixed text and keeps the cause.
func TestMalformedTrailerIsNeverQuoted(t *testing.T) {
	hub := rawHub(t, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: Location\r\n\r\n2\r\n{}\r\n0\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\n\r\n")
	c := &Client{Config: staticConfig{url: hub, token: "secret"}}
	err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	var transport *TransportError
	if !errors.As(err, &transport) || err.Error() != "hub unreachable, or its answer was not valid HTTP" || secretFragment(err.Error()) {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(transport.Unwrap().Error(), "s3cret") {
		t.Fatalf("the cause did not quote the trailer, so this test proves nothing: %v", transport.Unwrap())
	}
}

// rawHub answers every connection with response, byte for byte, and returns its
// base URL. httptest cannot write a header that net/http itself would reject.
func rawHub(t *testing.T, response string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// The request has no body, so it ends at the first empty line. Reading it
			// all first means closing sends no reset that could discard the answer.
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = conn.Write([]byte(response))
			_ = conn.Close()
		}
	}()
	return "http://" + ln.Addr().String()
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
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(hub.Close)

	var redirects int
	custom := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		redirects++
		return http.ErrUseLastResponse
	}}
	res, err := NoRedirects(custom).Get(hub.URL)
	if !errors.Is(err, ErrRedirect) || res != nil || redirects != 0 {
		t.Fatal("the transport did not intercept the redirect before the policy callback")
	}

	res, err = custom.Get(hub.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusFound || redirects != 1 {
		t.Fatal("the original client did not apply its redirect policy")
	}
}
