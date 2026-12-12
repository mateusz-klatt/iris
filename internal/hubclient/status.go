package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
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
// It works in two passes. The first hides, in each token, an opaque URL that carries "@"
// (sanitizeToken); it goes first because a "//" in such a URL's password would otherwise cost it
// the "@" it is known by. The second removes the userinfo of every authority that follows "//",
// with or without a scheme, whatever precedes it (a field prefix such as "upstream=") and
// whatever it contains (an apostrophe, which Go accepts in userinfo). Neither pass parses, so
// text that only looks like a URL may lose a part, and credentials in any other form are not
// recognised.
func Sanitize(message string) string {
	return stripAuthorityUserinfo(sanitizeTokens(message))
}

// Redact applies Sanitize to every string in a JSON value, map keys included. In a decoded map,
// two keys that redact to the same text are both kept: in sorted order, a later one is
// numbered, as in "key (redacted 1)". Raw JSON, as a hub's error details arrive, is redacted in
// place (redactRaw). Other values are kept as they are.
func Redact(value any) any {
	switch v := value.(type) {
	case json.RawMessage:
		return redactRaw(v)
	case string:
		return Sanitize(v)
	case map[string]any:
		return redactMap(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = Redact(item)
		}
		return out
	}
	return value
}

func redactMap(v map[string]any) map[string]any {
	keys := make([]string, 0, len(v))
	for key := range v {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(v))
	next := map[string]int{}
	for _, key := range keys {
		base := Sanitize(key)
		name := base
		for _, taken := out[name]; taken; _, taken = out[name] {
			next[base]++
			name = base + " (redacted " + strconv.Itoa(next[base]) + ")"
		}
		out[name] = Redact(v[key])
	}
	return out
}

// redactRaw redacts each string literal of raw JSON and leaves every other byte alone, so key
// order, numbers, duplicate keys and the spelling of a clean string do not change. A literal is
// read without its escapes, which could otherwise hide userinfo. No bytes are null, and text
// that is not JSON becomes a redacted string, so the result always marshals.
func redactRaw(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	if !json.Valid(raw) {
		return Sanitize(string(raw))
	}
	out := make(json.RawMessage, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			out = append(out, raw[i])
			continue
		}
		start := i
		for i++; raw[i] != '"'; i++ {
			if raw[i] == '\\' {
				i++
			}
		}
		literal := raw[start : i+1]
		var text string
		_ = json.Unmarshal(literal, &text) // a literal of valid JSON
		// The JSON scanner accepts invalid UTF-8 and lone surrogate escapes, which strict
		// clients reject. Both decode to U+FFFD, so a literal with one is encoded again.
		if clean := Sanitize(text); clean != text || strings.ContainsRune(text, utf8.RuneError) {
			literal, _ = json.Marshal(clean)
		}
		out = append(out, literal...)
	}
	return out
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
		rest = rest[userinfoEnd(rest):]
	}
}

// userinfoEnd returns the length of the userinfo that text, which follows "//", starts with, its
// "@" included, or 0 for none.
func userinfoEnd(text string) int {
	end := strings.IndexFunc(text, endsAuthority)
	if end < 0 {
		end = len(text)
	}
	return strings.LastIndexByte(text[:end], '@') + 1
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

// isURLSeparator reports whether r ends a token. An apostrophe does not, because Go accepts it
// in userinfo; trimURLDecor keeps one that quotes a URL.
func isURLSeparator(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("\"<>", r)
}

// sanitizeToken hides an opaque URL that carries "@", such as "https:user:pass@host", whose
// userinfo has no authority to be cut from. Such a URL is a scheme (a letter, then letters, digits, "+", "-" or "."), a colon
// not followed by "/", and an "@" later in the token. It may start anywhere in the token, as in
// "outer=upstream=https:user:pass@host", and is hidden from its scheme to the token's end. The
// userinfo after "//", which the authority pass removes, or else the host and port, is stepped
// over, so a colon there starts nothing. The scan moves forward only, so it is linear.
func sanitizeToken(token string) string {
	prefix, core, suffix := trimURLDecor(token)
	lastAt := strings.LastIndexByte(core, '@')
	schemeStart := -1
	for i := 0; i < lastAt; i++ {
		c := core[i]
		switch {
		case isLetter(c):
			if schemeStart < 0 {
				schemeStart = i
			}
		case c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.':
		case c == ':' && schemeStart >= 0 && core[i+1] != '/':
			return prefix + core[:schemeStart] + unparsedHubURL + suffix
		case c == '/' && core[i+1] == '/':
			schemeStart = -1
			i++
			if at := userinfoEnd(core[i+1:]); at > 0 {
				i += at
				continue
			}
			for ; i+1 < lastAt && isHostByte(core[i+1]); i++ {
			}
		default:
			schemeStart = -1
		}
	}
	return token
}

// isHostByte reports whether c can be part of a host and port, an IPv6 address included.
func isHostByte(c byte) bool {
	return isLetter(c) || c >= '0' && c <= '9' || strings.IndexByte(".-_:[]%", c) >= 0
}

func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// trimURLDecor splits brackets and punctuation around a URL from it. It moves
// offsets and slices once, so a long run of decoration costs linear time.
func trimURLDecor(token string) (prefix, core, suffix string) {
	start, end := 0, len(token)
	for start < end && strings.IndexByte("(['", token[start]) >= 0 {
		start++
	}
	for end > start && strings.IndexByte(".,;:)]'", token[end-1]) >= 0 {
		end--
	}
	return token[:start], token[start:end], token[end:]
}
