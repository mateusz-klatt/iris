package hubclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

// net/http keeps the reason phrase after a valid status code, forbidden bytes
// and all. The error shows the code with Go's own phrase instead.
func TestAReceivedReasonPhraseIsNeverShown(t *testing.T) {
	hub := rawHub(t, "HTTP/1.1 502 see http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n")
	err := (&Client{Config: staticConfig{url: hub, token: "secret"}}).Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusBadGateway || err.Error() != "hub /v1/status: 502 Bad Gateway" {
		t.Fatalf("%v", err)
	}
	got := Status(context.Background(), statusConfig{url: hub, token: "t"})
	if got.Error == nil || got.Error.Code != "hub_error" || got.Error.Message != "hub /v1/status: 502 Bad Gateway" {
		t.Fatalf("%+v", got.Error)
	}
	if StatusLine(599) != "599" {
		t.Fatal(StatusLine(599))
	}
}

// Go reads an idle keep-alive connection in the background and logs whatever
// arrives on it, through the log package, where Iris cannot render it. Hub
// clients keep no connection alive, so bytes sent after a response are never
// read, let alone logged.
func TestBytesAfterAResponseAreNeverLogged(t *testing.T) {
	var logged bytes.Buffer
	var mu sync.Mutex
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logged.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
		time.Sleep(100 * time.Millisecond)
		_, _ = conn.Write([]byte("Location: http://user:s3cret@elsewhere.example/\x01\r\n\r\n"))
		time.Sleep(200 * time.Millisecond)
	}()
	c := &Client{Config: staticConfig{url: "http://" + ln.Addr().String(), token: "secret"}}
	if err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, nil); err != nil {
		t.Fatal(err)
	}
	<-done
	mu.Lock()
	defer mu.Unlock()
	if logged.Len() != 0 {
		t.Fatalf("logged %q", logged.String())
	}
}

// A fresh connection's reader starts before its first request is registered, so
// bytes a peer sends at once can be logged as unsolicited, quoted. The filter iris
// installs on the standard logger replaces that line with fixed text.
func TestUnsolicitedBytesAreLoggedOnlyAsFixedText(t *testing.T) {
	var logged bytes.Buffer
	var mu sync.Mutex
	log.SetOutput(IdleLogFilter{W: writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return logged.Write(p)
	})})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	const leak = "HTTP/1.1 200 OK\r\nX-Where: http://user:s3cret@elsewhere.example/\r\nContent-Length: 0\r\n\r\n"
	serve := func(answerFirst bool) string {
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
				go func() {
					defer func() { _ = conn.Close() }()
					if answerFirst {
						_, _ = http.ReadRequest(bufio.NewReader(conn))
						_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
						time.Sleep(50 * time.Millisecond)
					}
					// Sent before the request is read, or after the answer: either way
					// no request is waiting for it.
					_, _ = conn.Write([]byte(leak))
					time.Sleep(time.Second)
				}()
			}
		}()
		return "http://" + ln.Addr().String()
	}
	// Whether bytes sent on accept arrive before the first request is registered is
	// a race, so this part only checks that nothing is ever quoted.
	hub := serve(false)
	for range 20 {
		_ = (&Client{Config: staticConfig{url: hub, token: "t"}}).Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	}
	// A kept-alive connection logs bytes that follow the answer every time, so this
	// part shows the filter at work on Go's own message.
	keptAlive := &http.Client{Transport: &http.Transport{}}
	res, err := keptAlive.Get(serve(true))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		seen := strings.Contains(logged.String(), "hub sent an unexpected response")
		mu.Unlock()
		if seen {
			break
		}
	}
	log.Print("an unrelated line")
	mu.Lock()
	defer mu.Unlock()
	text := logged.String()
	if secretFragment(text) || !strings.Contains(text, "hub sent an unexpected response\n") || !strings.Contains(text, "an unrelated line\n") {
		t.Fatalf("logged %q", text)
	}
	for line := range strings.Lines(text) {
		if !strings.HasSuffix(line, "hub sent an unexpected response\n") && !strings.HasSuffix(line, "an unrelated line\n") {
			t.Fatalf("unexpected log line %q", line)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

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
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"/elsewhere"}}}, nil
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

// Only a status net/http would follow, with a Location, is a redirect. Any other 3xx is an
// answer, and the diagnostic keeps its status.
func TestOnlyAFollowableAnswerIsARedirect(t *testing.T) {
	for _, tc := range []struct {
		code     int
		location string
		redirect bool
	}{
		{http.StatusNotModified, "", false},
		{http.StatusFound, "", false},
		{http.StatusMultipleChoices, "/elsewhere", false},
		{http.StatusUseProxy, "/elsewhere", false},
		{http.StatusMovedPermanently, "/elsewhere", true},
		{http.StatusSeeOther, "/elsewhere", true},
		{http.StatusTemporaryRedirect, "/elsewhere", true},
		{http.StatusPermanentRedirect, "/elsewhere", true},
	} {
		header := http.Header{}
		if tc.location != "" {
			header.Set("Location", tc.location)
		}
		rt := stopRedirects{base: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.code, Header: header, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		res, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://127.0.0.1/", nil))
		if got := errors.Is(err, ErrRedirect); got != tc.redirect || (res != nil) == tc.redirect {
			t.Errorf("%d with Location %q: res %v err %v", tc.code, tc.location, res, err)
		}
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(hub.Close)
	err := (&Client{Config: staticConfig{url: hub.URL, token: "t"}}).Do(context.Background(), "GET", "/v1/status", nil, nil)
	if err == nil || errors.Is(err, ErrRedirect) || !strings.Contains(err.Error(), "304 Not Modified") {
		t.Fatal(err)
	}
}
