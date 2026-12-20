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
// diagnostic leaves Iris through: the CLI's error line, status, doctor, setup, hook failure and
// unknown-tool labels, and MCP tool errors. A token that is not a URL, or a URL with no userinfo,
// is kept, including a dial error that merely contains "@" or "://".
//
// It works in two passes. The first removes the userinfo of every authority that follows "//"
// (outside an opaque URL in the same token whose password carries "//"), with or without a
// scheme, whatever precedes it (a field prefix such as "upstream=") and whatever it contains
// (including "/", "?", "#", a space or "|" in a user:password credential, or an apostrophe).
// The second hides, in each token, an opaque URL that carries "@" (sanitizeToken). Neither pass
// parses, so text that only looks like a URL may lose a part, and credentials in any other form
// are not recognised.
func Sanitize(message string) string {
	return sanitizeTokens(stripAuthorityUserinfo(message))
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

// stripAuthorityUserinfo removes everything up to and including the "@" before the host of each
// authority after "//". An ordinary authority ends at "/", "?" or "#", or at a byte that a URL
// never holds unescaped, such as a space or "|"; a user:password credential whose password holds
// one of those characters continues to the URL's "@host". The scan moves forward only, so it is
// linear in the message. Text such as a path with "//" in it may lose a part that only looks
// like userinfo; a diagnostic rather shows less than a credential.
func stripAuthorityUserinfo(message string) string {
	var b strings.Builder
	var pos, checked, noOpaqueUntil int
	quotes := newQuoteScanner()
	fromAuthority := false
	for {
		i := strings.Index(message[pos:], "//")
		if i < 0 {
			b.WriteString(message[pos:])
			return b.String()
		}
		slash := pos + i
		if end := opaqueTokenEnd(message, pos, slash, fromAuthority, &noOpaqueUntil); end > 0 {
			b.WriteString(message[pos:end])
			pos = end
			fromAuthority = false
			continue
		}
		start := slash + len("//")
		b.WriteString(message[pos:start])
		pos = start + userinfoEndAt(message, pos, slash, &checked, &quotes)
		fromAuthority = true
	}
}

// opaqueTokenEnd returns the end of the token containing message[slash:slash+2] ("//") when an
// opaque scheme:...@ URL starts earlier in that token, so stripAuthorityUserinfo leaves its "@"
// intact for sanitizeTokens.
func opaqueTokenEnd(message string, floor, slash int, fromAuthority bool, noOpaqueUntil *int) int {
	if slash < *noOpaqueUntil {
		return 0
	}
	tokStart := slash
	for tokStart > floor {
		r, width := utf8.DecodeLastRuneInString(message[:tokStart])
		if isURLSeparator(r) {
			break
		}
		tokStart -= width
	}
	scan := 0
	if fromAuthority && tokStart == floor {
		for scan < slash-tokStart && strings.IndexByte("/?#`{}|\\^,;)", message[tokStart+scan]) < 0 {
			scan++
		}
	}
	if !hasOpaqueScheme(message[tokStart+scan : slash]) {
		return 0
	}
	tokEnd := slash + len("//")
	for tokEnd < len(message) {
		r, width := utf8.DecodeRuneInString(message[tokEnd:])
		if isURLSeparator(r) {
			break
		}
		tokEnd += width
	}
	if strings.IndexByte(message[slash+len("//"):tokEnd], '@') < 0 {
		*noOpaqueUntil = tokEnd
		return 0
	}
	return tokEnd
}

func hasOpaqueScheme(s string) bool {
	schemeStart := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case isLetter(c):
			if schemeStart < 0 {
				schemeStart = i
			}
		case c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.':
		case c == ':' && schemeStart >= 0 && i+1 < len(s) && s[i+1] != '/':
			return true
		default:
			schemeStart = -1
		}
	}
	return false
}

// userinfoEndAt returns the length of the userinfo that message[slash+2:], which follows "//",
// starts with, its "@" included, or 0 for none. checked records how far an earlier unsuccessful
// password scan already looked for "@host", keeping repeated "//" prefixes linear.
func userinfoEndAt(message string, floor, slash int, checked *int, quotes *quoteScanner) int {
	start := slash + len("//")
	text := message[start:]
	closeQuote := quotedURLClose(message, floor, slash, start, quotes)
	singleQuoted := closeQuote == '\''
	end := authorityPrefixEnd(text, singleQuoted)
	best := strings.LastIndexByte(text[:end], '@') + 1
	if end == len(text) || singleQuoted && text[end] == '\'' || start < *checked {
		return best
	}
	if best == 0 && !hasUserColon(text[:end]) {
		return 0
	}
	i := end
	earlyStop := false
	for ; i < len(text); i++ {
		c := text[i]
		if c == '"' || c == '<' || c == '>' || c == '\r' || c == '\n' ||
			singleQuoted && c == '\'' && closingSingleQuote(text, i) {
			break
		}
		if c == '/' && i > 0 && i+1 < len(text) && text[i+1] == '/' {
			sep := precedesSeparateURL(text, i)
			if sep || best > 0 && closeQuote == 0 {
				earlyStop = !sep
				break
			}
		}
		if best > 0 && closeQuote == 0 && (c == ',' || c == ';' || c == ')' || isSpaceAt(text, i)) {
			earlyStop = true
			break
		}
		if c == '@' {
			hostEnd := hostSegmentEnd(text, i+1, singleQuoted)
			if rel := strings.LastIndexByte(text[i+1:hostEnd], '@'); rel >= 0 {
				i += 1 + rel
			}
			if validHostSegment(text[i+1:hostEnd], trimsHostAt(text, hostEnd, singleQuoted)) {
				best = i + 1
			}
			if hostEnd > i+1 {
				i = hostEnd - 1
			}
		}
	}
	if !earlyStop {
		*checked = max(*checked, start+i)
	}
	return best
}

func authorityPrefixEnd(text string, singleQuoted bool) int {
	for i, r := range text {
		if endsAuthority(r) || singleQuoted && r == '\'' && closingSingleQuote(text, i) {
			return i
		}
	}
	return len(text)
}

var quoteCloseBytes = [3]byte{'\'', '"', '>'}

type quoteSpan struct {
	checked int
	closeAt int
}

type angleProbe struct {
	checked      int
	pos          int
	endAt        int
	closes       bool
	punctChecked int
}

type quoteScanner struct {
	url   [3]quoteSpan
	skip  [3]quoteSpan
	angle angleProbe
}

func newQuoteScanner() quoteScanner {
	return quoteScanner{
		url:   [3]quoteSpan{{closeAt: -1}, {closeAt: -1}, {closeAt: -1}},
		skip:  [3]quoteSpan{{closeAt: -1}, {closeAt: -1}, {closeAt: -1}},
		angle: angleProbe{pos: -1, endAt: -1},
	}
}

func (q *quoteScanner) scanURL(idx int, message string, start, limit int, want byte) {
	s := &q.url[idx]
	if start <= s.closeAt || start < s.checked {
		return
	}
	for i := max(start, s.checked); i < limit; i++ {
		c := message[i]
		if c == '\r' || c == '\n' || want == '>' && c == '<' {
			s.checked = i + 1
			return
		}
		if c == want && (want != '\'' || closingSingleQuote(message, i)) {
			s.checked = i + 1
			s.closeAt = i
			return
		}
		if want != '"' && c == '"' {
			skipSpan(&q.skip[1], message, i+1, limit, '"')
			if q.skip[1].closeAt <= i {
				s.checked = q.skip[1].checked
				return
			}
			i = q.skip[1].closeAt
			continue
		}
		if want == '>' && c == '\'' && openingSingleQuote(message, i) {
			skipSpan(&q.skip[0], message, i+1, limit, '\'')
			if end := q.skip[0].closeAt; end > i && !q.angleClosesIn(message, i+1, end, limit) {
				i = end
			}
		}
	}
	s.checked = max(s.checked, limit)
}

func skipSpan(s *quoteSpan, message string, start, limit int, want byte) {
	if start <= s.closeAt || start < s.checked {
		return
	}
	for i := max(start, s.checked); i < limit; i++ {
		c := message[i]
		if c == '\r' || c == '\n' {
			s.checked = i + 1
			return
		}
		if c == want && (want != '\'' || closingSingleQuote(message, i)) {
			s.checked = i + 1
			s.closeAt = i
			return
		}
	}
	s.checked = max(s.checked, limit)
}

func (q *quoteScanner) active(start, fallbackEnd int) (byte, int) {
	var best byte
	bestEnd := fallbackEnd
	for idx, want := range quoteCloseBytes {
		if end := q.url[idx].closeAt; start <= end && end <= bestEnd {
			best = want
			bestEnd = end
		}
	}
	return best, bestEnd
}

func quotedURLClose(message string, floor, slash, start int, quotes *quoteScanner) byte {
	_, limit := quotes.active(start, len(message))
	i := slash
	if i > floor && message[i-1] == ':' {
		j := i - 1
		for j > floor {
			c := message[j-1]
			if isLetter(c) || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' {
				j--
				continue
			}
			break
		}
		if j < i-1 && isLetter(message[j]) {
			i = j
		}
	}
	if i > floor {
		switch message[i-1] {
		case '\'':
			quotes.scanURL(0, message, start, limit, '\'')
		case '"':
			quotes.scanURL(1, message, start, limit, '"')
		case '<':
			quotes.scanURL(2, message, start, limit, '>')
		}
	}
	want, _ := quotes.active(start, len(message))
	return want
}

func openingSingleQuote(text string, i int) bool {
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return isURLSeparator(r) || strings.ContainsRune("=([,:;|", r)
}

func (q *quoteScanner) angleClosesIn(message string, from, end, limit int) bool {
	if from > q.angle.pos && from >= q.angle.checked {
		q.angle.pos = -1
		for j := max(from, q.angle.checked); j < limit; j++ {
			if message[j] == '>' {
				q.angle.pos = j
				q.angle.checked = j + 1
				q.angle.endAt = -1
				break
			}
		}
		if q.angle.pos < 0 {
			q.angle.checked = max(q.angle.checked, limit)
		}
	}
	if q.angle.pos < from || q.angle.pos >= end {
		return false
	}
	if q.angle.endAt != end {
		q.angle.endAt = end
		q.angle.closes = urlTokenBeforeAngle(message, q.angle.pos) && q.reopensQuote(message, q.angle.pos, end, limit)
	}
	return q.angle.closes
}

func urlTokenBeforeAngle(message string, anglePos int) bool {
	tokEnd := anglePos
	for {
		r, width := utf8.DecodeLastRuneInString(message[:tokEnd])
		if !unicode.IsSpace(r) {
			break
		}
		tokEnd -= width
	}
	tokStart := tokEnd
	for {
		r, width := utf8.DecodeLastRuneInString(message[:tokStart])
		if isURLSeparator(r) {
			break
		}
		tokStart -= width
	}
	tok := message[tokStart:tokEnd]
	return strings.IndexByte(tok, '@') >= 0 || strings.Contains(tok, "//")
}

func (q *quoteScanner) reopensQuote(message string, anglePos, end, limit int) bool {
	from := anglePos + 1
	for k := from; k < end; k++ {
		c := message[k]
		if c == '"' || c == '\'' && openingSingleQuote(message, k) && !closingSingleQuote(message, k) {
			return true
		}
	}
	return end > from && openingSingleQuote(message, end) && q.hasQuotedSpanAt(message, anglePos, end, limit)
}

func (q *quoteScanner) hasQuotedSpanAt(message string, anglePos, open, limit int) bool {
	if paddedQuoteClosePeriod(message, anglePos, open, limit) {
		return false
	}
	k := q.nextQuoteBoundary(message, open+1, limit)
	return k > open && closingSingleQuote(message, k) && (!openingSingleQuote(message, k) || k == open+2)
}

func paddedQuoteClosePeriod(message string, anglePos, open, limit int) bool {
	r, _ := utf8.DecodeLastRuneInString(message[:anglePos])
	return unicode.IsSpace(r) &&
		strings.TrimSpace(message[anglePos+1:open]) == "" &&
		open+2 < limit && message[open+1] == '.' && isSpaceAt(message, open+2)
}

func (q *quoteScanner) nextQuoteBoundary(message string, from, limit int) int {
	for k := max(from, q.angle.punctChecked); k < limit; k++ {
		switch message[k] {
		case '\r', '\n':
			q.angle.punctChecked = k + 1
			return -1
		case '"':
			skipSpan(&q.skip[2], message, k+1, limit, '"')
			if q.skip[2].closeAt <= k {
				q.angle.punctChecked = q.skip[2].checked
				return -1
			}
			k = q.skip[2].closeAt
		case '\'':
			if openingSingleQuote(message, k) || closingSingleQuote(message, k) {
				q.angle.punctChecked = k + 1
				return k
			}
		}
	}
	q.angle.punctChecked = max(q.angle.punctChecked, limit)
	return -1
}

func precedesSeparateURL(text string, i int) bool {
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return unicode.IsSpace(r) || strings.ContainsRune(":|,;", r)
}

func closingSingleQuote(text string, i int) bool {
	if i+1 == len(text) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[i+1:])
	return isURLSeparator(r) || strings.ContainsRune(".,;:)]|`\\{}^", r)
}

func isSpaceAt(text string, i int) bool {
	r, _ := utf8.DecodeRuneInString(text[i:])
	return unicode.IsSpace(r)
}

func endsAuthority(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("/?#\"<>`{}|\\^", r)
}

// hasUserColon reports whether head, the bytes before the first authority delimiter (with no "@"),
// starts a user:password credential rather than naming a host or host:port.
func hasUserColon(head string) bool {
	colon := strings.IndexByte(head, ':')
	if colon < 0 || strings.ContainsAny(head[:colon], ",;)") {
		return false
	}
	if strings.HasPrefix(head, "[") {
		return !validBracketHost(head)
	}
	return colon == 0 || !isPlainHost(head[:colon]) || !isPort(head[colon+1:])
}

func hostSegmentEnd(text string, from int, singleQuoted bool) int {
	for idx, r := range text[from:] {
		pos := from + idx
		if endsAuthority(r) || r == ',' || r == ';' || r == ')' ||
			singleQuoted && r == '\'' && closingSingleQuote(text, pos) {
			return pos
		}
	}
	return len(text)
}

func trimsHostAt(text string, hostEnd int, singleQuoted bool) bool {
	if hostEnd == len(text) {
		return true
	}
	if singleQuoted && text[hostEnd] == '\'' {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[hostEnd:])
	return isURLSeparator(r) || strings.ContainsRune(",;)", r)
}

func validHostSegment(host string, trim bool) bool {
	if trim {
		cut := ".,;:']"
		if strings.HasPrefix(host, "[") {
			cut = ".,;:'"
		}
		host = strings.TrimRight(host, cut)
	}
	if strings.HasPrefix(host, "[") {
		return validBracketHost(host)
	}
	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		return isPlainHost(host[:colon]) && (colon+1 == len(host) || isPort(host[colon+1:]))
	}
	return isPlainHost(host)
}

func validBracketHost(s string) bool {
	close := strings.IndexByte(s, ']')
	if close <= 1 {
		return false
	}
	for i := 1; i < close; i++ {
		if !isHostByte(s[i]) {
			return false
		}
	}
	return close == len(s)-1 || s[close+1] == ':' && (close+2 == len(s) || isPort(s[close+2:]))
}

func isPlainHost(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && !strings.ContainsRune(".-_%", r) {
			return false
		}
	}
	return true
}

func isPort(s string) bool {
	_, err := strconv.ParseUint(s, 10, 16)
	return err == nil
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
// host and port after "//", whose userinfo stripAuthorityUserinfo has already removed, is stepped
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
			for ; i+1 < lastAt && strings.IndexByte("/?#`{}|\\^,;)", core[i+1]) < 0; i++ {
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
