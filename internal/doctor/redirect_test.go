package doctor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// doctor sends the token to check it and to store the report, so neither call may
// follow a redirect: the token would go wherever the redirect points.
func TestDoctorNeverSendsTheTokenThroughARedirect(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Add(1) }))
	defer elsewhere.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			return
		}
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer hub.Close()
	probe := probeHub(context.Background(), hub.URL, "secret", "host", nil, hub.Client())
	if !probe.up || probe.tokenOK || !probe.unchecked {
		t.Fatalf("%+v", probe)
	}
	if err := putReport(context.Background(), hub.URL, "secret", Report{}, hub.Client()); err == nil {
		t.Fatal("a redirected report was taken as stored")
	}
	if reached.Load() != 0 {
		t.Fatalf("the redirect target was called %d times", reached.Load())
	}
}

// The first probe names a redirect with its fixed text rather than calling the
// hub unreachable, and never shows the Location.
func TestDoctorReportsARedirectedStatusProbe(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer elsewhere.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://user:s3cret@"+elsewhere.Listener.Addr().String()+"/")
		w.WriteHeader(http.StatusFound)
	}))
	defer hub.Close()
	probe := probeHub(context.Background(), hub.URL, "secret", "host", nil, hub.Client())
	if probe.up || probe.detail != hubclient.ErrRedirect.Error() || reached.Load() != 0 {
		t.Fatalf("%+v, target hits %d", probe, reached.Load())
	}
	if text := (Result{HubDetail: probe.detail}).Format(); secretLeaked(text) {
		t.Fatal(text)
	}
}

// net/http keeps a received reason phrase, forbidden bytes and all. A refused
// report upload names the code with Go's own phrase instead.
func TestDoctorReportUploadNeverShowsAReasonPhrase(t *testing.T) {
	for code, want := range map[int]string{
		400: "PUT /v1/ui/doctor: 400 Bad Request: ",
		502: "PUT /v1/ui/doctor: 502 Bad Gateway",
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
			req, _ := http.ReadRequest(bufio.NewReader(conn))
			if req != nil {
				_ = req.Body.Close()
			}
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d see http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n", code)
		}()
		err = putReport(context.Background(), "http://"+ln.Addr().String(), "secret", Report{}, nil)
		if err == nil || !strings.HasPrefix(err.Error(), want) || secretLeaked(err.Error()) || (code == 400) != errors.Is(err, errReportRefused) {
			t.Fatalf("%d: %v", code, err)
		}
	}
}

// A forbidden byte in a credential-bearing Location makes net/http fail while it
// reads the header, and its error quotes the line. Neither the probe nor the
// report upload shows more than fixed text.
func TestDoctorDoesNotQuoteAnInvalidHeaderLine(t *testing.T) {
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
			// Reading the whole request first means closing sends no reset.
			req, _ := http.ReadRequest(bufio.NewReader(conn))
			if req != nil {
				_ = req.Body.Close()
			}
			_, _ = conn.Write([]byte("HTTP/1.1 302 Found\r\nLocation: http://user:s3cret@elsewhere.example/\x01\r\nContent-Length: 0\r\n\r\n"))
			_ = conn.Close()
		}
	}()
	hub := "http://" + ln.Addr().String()
	probe := probeHub(context.Background(), hub, "secret", "host", nil, nil)
	if probe.up || probe.detail != "hub unreachable" {
		t.Fatalf("%+v", probe)
	}
	stored := putReport(context.Background(), hub, "secret", Report{}, nil)
	var transport *hubclient.TransportError
	if !errors.As(stored, &transport) || stored.Error() != "hub unreachable, or its answer was not valid HTTP" {
		t.Fatalf("%v", stored)
	}
	if text := (Result{HubDetail: probe.detail, StoreError: stored.Error()}).Format(); secretLeaked(text) {
		t.Fatal(text)
	}
}
