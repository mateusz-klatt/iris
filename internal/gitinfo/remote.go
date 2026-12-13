package gitinfo

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	// A remote helper, as in codecommit::region://profile@repo. The address after it is its own.
	remoteHelper = regexp.MustCompile(`^[A-Za-z0-9-]+::`)
	remoteScheme = regexp.MustCompile(`^(?:([A-Za-z][A-Za-z0-9+.-]*):)?//`)
	localPath    = regexp.MustCompile(`^(?:/|\\\\|[A-Za-z]:[\\/])`)
	numericPort  = regexp.MustCompile(`^(?:[^:]*|\[[^\]]*\])(?::[0-9]*)?$`)
)

// StripRemoteCredentials removes the userinfo of a Git remote. SSH keeps its login name, which
// is part of the address, and loses a password. A remote whose credentials cannot be told from
// its address is unusable as identity and becomes empty. The rest keeps its exact spelling.
func StripRemoteCredentials(raw string) string {
	if !strings.Contains(raw, "@") {
		return raw
	}
	trimmed := strings.TrimSpace(raw)
	if helper := remoteHelper.FindString(trimmed); helper != "" {
		if rest := StripRemoteCredentials(trimmed[len(helper):]); rest != "" {
			return helper + rest
		}
		return ""
	}
	if prefix := remoteScheme.FindStringSubmatch(trimmed); prefix != nil {
		return stripURL(raw, trimmed, prefix[0], strings.ToLower(prefix[1]))
	}
	if localPath.MatchString(trimmed) {
		return raw
	}
	// Git's scp form has a colon before any slash. Without one this is a relative path.
	host, rest, ok := strings.Cut(trimmed, ":")
	if !ok || strings.Contains(host, "/") {
		return raw
	}
	first, _, _ := strings.Cut(rest, "/")
	_, after, hasAt := strings.Cut(first, "@")
	if hasAt && (!strings.Contains(host, "@") || strings.Contains(after, ":")) {
		return "" // user:password@host, or a login and password in front of an scp address
	}
	return raw
}

func stripURL(raw, trimmed, prefix, scheme string) string {
	authority, rest := trimmed[len(prefix):], ""
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority, rest = authority[:end], authority[end:]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		// An unescaped delimiter in a password ends the authority early. The @ comes after it.
		delimiter := strings.IndexAny(rest, "?#")
		if !numericPort.MatchString(authority) || delimiter >= 0 && strings.Contains(rest[delimiter:], "@") {
			return ""
		}
		return raw
	}
	if _, err := url.Parse(trimmed); err != nil {
		return ""
	}
	login := ""
	if strings.Contains(scheme, "ssh") {
		if login, _, _ = strings.Cut(authority[:at], ":"); login != "" {
			login += "@"
		}
	}
	if login == authority[:at+1] {
		return raw
	}
	return prefix + login + authority[at+1:] + rest
}
