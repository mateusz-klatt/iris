package watch

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// The watch handshake carries the bearer token, so it must not follow a redirect.
func TestTheWatchHandshakeDoesNotFollowARedirect(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1) }))
	defer elsewhere.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer hub.Close()
	var out bytes.Buffer
	cursor, stream := int64(0), ""
	r := &Runner{Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: hub.URL}}}}
	err := r.connect(context.Background(), binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: &out})
	if err == nil || err.Error() != hubclient.ErrRedirect.Error() || reached.Load() != 0 {
		t.Fatalf("err %v, redirect target reached %d times", err, reached.Load())
	}
}

// A redirect, with a credential or a malformed Location, is the fixed redirect
// error, and a dial failure is fixed transport text that keeps its cause.
func TestWatchDialShowsOnlyFixedErrors(t *testing.T) {
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer target.Close()
	cred, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	cred.User = url.UserPassword("u", "s3cret")
	for _, loc := range []string{cred.String(), "/%zz"} {
		reached.Store(0)
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusFound)
		}))
		var out bytes.Buffer
		cursor, stream := int64(0), ""
		r := &Runner{Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: hub.URL}}}}
		err = r.connect(context.Background(), binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: &out})
		hub.Close()
		if err == nil || err.Error() != hubclient.ErrRedirect.Error() || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "%zz") || reached.Load() != 0 {
			t.Fatalf("location %q hits %d: %v", loc, reached.Load(), err)
		}
	}
	cause := errors.New("dial tcp: user@gateway via https://hub.example: i/o timeout")
	var out bytes.Buffer
	cursor, stream := int64(0), ""
	r := &Runner{Resolver: &binding.Resolver{Hub: &hubclient.Client{
		Config: testConfig{url: "http://127.0.0.1:9"},
		HTTP:   &http.Client{Transport: watchTrip{err: cause}},
	}}}
	err = r.connect(context.Background(), binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: &out})
	if errors.Is(err, hubclient.ErrRedirect) || !errors.Is(err, cause) || err.Error() != fixedTransportText {
		t.Fatalf("dial error was not fixed text that keeps its cause: %v", err)
	}
}

const fixedTransportText = "hub unreachable, or its answer was not valid HTTP"

// The handshake goes through net/http, which quotes a header line with a
// forbidden byte before the redirect is stopped. The watch, whose errors reach
// the model, shows only fixed text.
func TestWatchDialDoesNotQuoteAnInvalidHeaderLine(t *testing.T) {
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
		_, _ = conn.Write([]byte("HTTP/1.1 302 Found\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n"))
	}()
	var out bytes.Buffer
	cursor, stream := int64(0), ""
	r := &Runner{Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: "http://" + ln.Addr().String()}}}}
	err = r.connect(context.Background(), binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: &out})
	if err == nil || err.Error() != fixedTransportText || strings.Contains(out.String(), "s3cret") {
		t.Fatalf("%v; output %q", err, out.String())
	}
}

// A handshake answered with neither 101 nor 401 names only its status.
func TestWatchDialNamesAnUnexpectedStatus(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream body https://user:s3cret@x/"))
	}))
	defer hub.Close()
	var out bytes.Buffer
	cursor, stream := int64(0), ""
	r := &Runner{Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: hub.URL}}}}
	err := r.connect(context.Background(), binding.Bound{ExecutionID: "ex"}, &cursor, &stream, &Coalescer{Output: &out})
	var status *hubclient.StatusError
	if !errors.As(err, &status) || status.Path != "/v1/watch" || status.Code != http.StatusServiceUnavailable || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("%v", err)
	}
}

type watchTrip struct{ err error }

func (w watchTrip) RoundTrip(*http.Request) (*http.Response, error) { return nil, w.err }
