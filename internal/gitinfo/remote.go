package gitinfo

import (
	"net/url"
	"strings"
)

// StripRemoteCredentials removes HTTP userinfo and passwords on other URL schemes.
// A malformed or opaque remote with apparent userinfo is unusable as identity.
// Git's scp form puts its first @ before the colon, so it remains usable.
func StripRemoteCredentials(raw string) string {
	before, _, hasAt := strings.Cut(raw, "@")
	if !hasAt {
		return raw
	}
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		if strings.Contains(before, ":") || strings.HasPrefix(trimmed, "//") {
			return ""
		}
		return raw
	}
	if u.User == nil {
		return raw
	}
	// Use the original spelling, including escapes and scheme case, so an already
	// credential-free spelling of this remote remains byte-for-byte equivalent.
	start := strings.Index(raw, "//") + 2
	authority := raw[start:]
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	at := start + strings.LastIndexByte(authority, '@')
	if u.Scheme == "http" || u.Scheme == "https" || u.Scheme == "" {
		return raw[:start] + raw[at+1:]
	}
	if colon := strings.IndexByte(raw[start:at], ':'); colon >= 0 {
		return raw[:start+colon] + raw[at:]
	}
	return raw
}
