package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// StatusTimeout bounds the one request Status makes.
var StatusTimeout = 10 * time.Second

// StatusFailure is why Status has no document. Code is stable for scripts: config, no_token,
// unreachable, token_rejected or hub_error.
type StatusFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StatusReport is what iris status --json prints: the hub it asked, with any credentials in its
// URL removed, and either the hub's document as the hub sent it or why there is none.
type StatusReport struct {
	Hub    string         `json:"hub"`
	Status map[string]any `json:"status,omitempty"`
	Error  *StatusFailure `json:"error,omitempty"`
}

// Status asks the configured hub for GET /v1/status with the client's token. A hub answers a
// missing or rejected token with only {"status":"ok"} and 200, never 401, so an answer without
// "stream" after a token was sent is read as a rejected token. The token is never part of the
// report, and neither are credentials written into the hub URL.
func Status(ctx context.Context, cfg Config) StatusReport {
	return statusReport(ctx, cfg, nil)
}

func statusReport(ctx context.Context, cfg Config, hc *http.Client) StatusReport {
	hub := cfg.HubURL()
	report := StatusReport{Hub: RedactURL(hub)}
	doc, failure := status(ctx, cfg, hub, hc)
	if failure != nil {
		report.Error = failure
	} else {
		report.Status = doc
	}
	return report
}

func status(ctx context.Context, cfg Config, hub string, hc *http.Client) (map[string]any, *StatusFailure) {
	token, err := cfg.Token()
	if err != nil {
		return nil, &StatusFailure{"config", err.Error()}
	}
	if hub == "" {
		return nil, &StatusFailure{"config", "no hub URL is configured"}
	}
	if err := ValidateURL(hub); err != nil {
		return nil, &StatusFailure{"config", err.Error()}
	}
	if token == "" {
		return nil, &StatusFailure{"no_token", "no token is configured, and without one the hub says only that it is up"}
	}
	ctx, cancel := context.WithTimeout(ctx, StatusTimeout)
	defer cancel()
	var doc map[string]any
	err = (&Client{Config: cfg, HTTP: hc}).Do(ctx, "GET", "/v1/status", nil, &doc)
	var transport *url.Error
	switch {
	case errors.As(err, &transport):
		return nil, &StatusFailure{"unreachable", Sanitize(err.Error())}
	case err != nil: // an error status, an answer too large, or one that is not JSON
		return nil, &StatusFailure{"hub_error", Sanitize(err.Error())}
	case doc["stream"] == nil:
		return nil, &StatusFailure{"token_rejected", "the hub is up but did not accept the token"}
	}
	return doc, nil
}

// unparsedHubURL is what a report shows instead of a hub URL that does not parse
// or has no authority. The input is omitted.
const unparsedHubURL = "(hub URL not shown)"

// RedactURL returns hub with any user name and password removed. A value that
// does not parse, or that has no authority, is replaced with unparsedHubURL.
func RedactURL(hub string) string {
	u, err := url.Parse(hub)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return unparsedHubURL
	}
	if u.User != nil {
		u.User = nil
		return u.String()
	}
	return hub
}

// Sanitize removes userinfo from URL tokens in a diagnostic. Status, doctor and
// setup run rendered response and transport text through it. A token that is not
// a URL, or a URL with no userinfo, is kept, including a dial error that merely
// contains "@" or "://".
func Sanitize(message string) string {
	var b strings.Builder
	start := 0
	for i, r := range message {
		if !isURLSeparator(r) {
			continue
		}
		if i > start {
			b.WriteString(sanitizeToken(message[start:i]))
		}
		b.WriteRune(r)
		start = i + utf8.RuneLen(r)
	}
	if start < len(message) {
		b.WriteString(sanitizeToken(message[start:]))
	}
	return b.String()
}

func isURLSeparator(r rune) bool {
	return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>'
}

func sanitizeToken(token string) string {
	prefix, core, suffix := trimURLDecor(token)
	if core == "" {
		return token
	}
	u, err := url.Parse(core)
	if err != nil || !carriesUserinfo(u) {
		return token
	}
	if u.Host == "" || u.Opaque != "" {
		return prefix + unparsedHubURL + suffix
	}
	u.User = nil
	return prefix + u.String() + suffix
}

func carriesUserinfo(u *url.URL) bool {
	if u.User != nil {
		return true
	}
	return u.Opaque != "" && strings.Contains(u.Opaque, "@")
}

// trimURLDecor splits brackets and punctuation around a URL from it. It moves
// offsets and slices once, so a long run of decoration costs linear time.
func trimURLDecor(token string) (prefix, core, suffix string) {
	start, end := 0, len(token)
	for start < end && strings.IndexByte("([", token[start]) >= 0 {
		start++
	}
	for end > start && strings.IndexByte(".,;:)]", token[end-1]) >= 0 {
		end--
	}
	return token[:start], token[start:end], token[end:]
}
