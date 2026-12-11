package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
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
		report.Status = Redact(doc).(map[string]any)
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
	var transport *TransportError
	switch {
	case errors.As(err, &transport):
		return nil, &StatusFailure{"unreachable", err.Error()}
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

// Sanitize removes userinfo from URLs in a diagnostic. It is the one redaction step every
// diagnostic leaves Iris through: the CLI's error line, status, doctor, setup and MCP tool
// errors. A token that is not a URL, or a URL with no userinfo, is kept, including a dial error
// that merely contains "@" or "://".
//
// It works in two passes. The first removes the userinfo of every authority that follows "//",
// with or without a scheme, whatever precedes it (a field prefix such as "upstream=") and
// whatever it contains (an apostrophe, which Go accepts in userinfo). The second parses each
// token, split also at "=", and hides an opaque URL that carries "@", which has no authority to
// cut. Text that does not parse as a URL is not recognised as one.
func Sanitize(message string) string {
	return sanitizeTokens(stripAuthorityUserinfo(message))
}

// Redact applies Sanitize to every string in a value decoded from JSON, map keys included,
// and returns a copy. Raw JSON, as a hub's error details arrive, is decoded first, keeping
// numbers exact; text that is not JSON becomes a redacted string. Two keys that redact to the same text are both kept: the later one in sorted
// order gets " (redacted)" appended until it is free. Other values are kept as they are.
func Redact(value any) any {
	switch v := value.(type) {
	case json.RawMessage:
		decoder := json.NewDecoder(bytes.NewReader(v))
		decoder.UseNumber()
		var decoded any
		if decoder.Decode(&decoded) != nil {
			// Not JSON after all: it is kept as redacted text, which always marshals.
			return Sanitize(string(v))
		}
		return Redact(decoded)
	case string:
		return Sanitize(v)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(v))
		for _, key := range keys {
			redacted := Sanitize(key)
			for _, taken := out[redacted]; taken; _, taken = out[redacted] {
				redacted += " (redacted)"
			}
			out[redacted] = Redact(v[key])
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = Redact(item)
		}
		return out
	}
	return value
}

// stripAuthorityUserinfo removes everything up to and including the last "@" of each
// authority after "//". An authority ends at "/", "?" or "#", or at a byte that a URL never
// holds unescaped, such as a space or a quotation mark. The scan moves forward only, so it is
// linear in the message. Text such as a path with "//" in it may lose a part that only looks
// like userinfo; a diagnostic rather shows less than a credential.
func stripAuthorityUserinfo(message string) string {
	var b strings.Builder
	rest := message
	for {
		i := strings.Index(rest, "//")
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		start := i + len("//")
		b.WriteString(rest[:start])
		rest = rest[start:]
		end := strings.IndexFunc(rest, endsAuthority)
		if end < 0 {
			end = len(rest)
		}
		if at := strings.LastIndexByte(rest[:end], '@'); at >= 0 {
			rest = rest[at+1:]
		}
	}
}

func endsAuthority(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("/?#\"<>`{}|\\^", r)
}

func sanitizeTokens(message string) string {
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
	return unicode.IsSpace(r) || strings.ContainsRune("\"'<>", r)
}

// sanitizeToken hides an opaque URL that carries "@", such as "https:user:pass@host", whose
// userinfo has no authority to be cut from. The authority pass has already removed every
// other userinfo. The URL may be the whole token or follow its first or last "=", as in
// "upstream=https:user:pass@host"; three parses keep it linear.
func sanitizeToken(token string) string {
	prefix, core, suffix := trimURLDecor(token)
	for _, at := range []int{0, strings.IndexByte(core, '=') + 1, strings.LastIndexByte(core, '=') + 1} {
		if u, err := url.Parse(core[at:]); err == nil && strings.Contains(u.Opaque, "@") {
			return prefix + core[:at] + unparsedHubURL + suffix
		}
	}
	return token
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
