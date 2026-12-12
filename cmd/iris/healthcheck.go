package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

const (
	defaultHealthcheckURL = "http://127.0.0.1:7878/v1/status"
	healthcheckUsage      = "usage: iris healthcheck [--url url]"
	healthcheckTimeout    = 3 * time.Second
	healthcheckBodyLimit  = 4 << 10
)

func runHealthcheck(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runHealthcheckIO(ctx, args, healthcheckTimeout, nil, os.Stderr)
}

// runHealthcheckIO GETs the hub's unauthenticated status route without reading
// client config or tokens, exiting 0 only on HTTP 200 with {"status":"ok"}.
func runHealthcheckIO(ctx context.Context, args []string, timeout time.Duration, client *http.Client, stderr io.Writer) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("url", defaultHealthcheckURL, "hub status endpoint URL")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, healthcheckUsage)
		return 2
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, *target, nil)
	if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
		_, _ = fmt.Fprintln(stderr, healthcheckUsage)
		return 2
	}
	// Refuse userinfo before the transport can send it as Basic auth or a
	// transport error can quote the user name.
	if req.URL.User != nil {
		_, _ = fmt.Fprintln(stderr, "iris healthcheck: the url must not contain a user name or password")
		return 2
	}
	// Exchange stops a 3xx before net/http parses Location, which it would
	// otherwise quote, credentials included, when the header is malformed.
	res, err := hubclient.Exchange(client, req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "iris healthcheck: %v\n", err)
		return 1
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		_, _ = fmt.Fprintf(stderr, "iris healthcheck: HTTP %d\n", res.StatusCode)
		return 1
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, healthcheckBodyLimit+1))
	if err != nil {
		// Reading the body also parses a chunked answer's trailers, whose error quotes a
		// malformed trailer line, so only fixed text is printed.
		_, _ = fmt.Fprintf(stderr, "iris healthcheck: %v\n", hubclient.RequestError(err))
		return 1
	}
	if len(raw) > healthcheckBodyLimit {
		_, _ = fmt.Fprintln(stderr, "iris healthcheck: response too large")
		return 1
	}
	var doc struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		_, _ = fmt.Fprintf(stderr, "iris healthcheck: %v\n", err)
		return 1
	}
	if doc.Status != "ok" {
		_, _ = fmt.Fprintf(stderr, "iris healthcheck: status=%q\n", hubclient.Sanitize(doc.Status))
		return 1
	}
	return 0
}
