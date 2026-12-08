package watch

import (
	"bytes"
	"context"
	"errors"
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

func TestWatchDialOmitsLocationAndKeepsDialErrors(t *testing.T) {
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
	if errors.Is(err, hubclient.ErrRedirect) || err == nil || !strings.Contains(err.Error(), "user@gateway") || !strings.Contains(err.Error(), "https://hub.example") || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("dial error was relabelled: %v", err)
	}
}

type watchTrip struct{ err error }

func (w watchTrip) RoundTrip(*http.Request) (*http.Response, error) { return nil, w.err }
