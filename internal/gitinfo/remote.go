package gitinfo

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	// git-remote-ext runs its address as a command, and any argument of a command can be a secret.
	remoteCommand = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+._-])ext::`)
	// Remote helpers, as in codecommit::region://profile@repo. The address after them is its own.
	// A name with another character is not read as one: older hubs took it for a host, and what
	// they stored still matches only if the remote counts as absent.
	remoteHelpers = regexp.MustCompile(`^(?:[A-Za-z0-9-]+::)+`)
	// A URL and an @ behind it, each character as it is or percent-encoded, also when the % is
	// encoded again. An encoded digit, as in %25%33A, is not read.
	innerLogin   = regexp.MustCompile(`(?i)(?s)(?::|%(?:25)*3a)(?:/|%(?:25)*2f){2}.*(?:@|%(?:25)*40)`)
	remoteScheme = regexp.MustCompile(`^(?:([A-Za-z][A-Za-z0-9+.-]*):)?//`)
	localPath    = regexp.MustCompile(`^(?:/|\\\\|[A-Za-z]:[\\/])`)
	httpClient   = regexp.MustCompile(`^(?:https?|ftps?)$`)
	numericPort  = regexp.MustCompile(`^(?:[^:]*|\[[^\]]*\])(?::[0-9]*)?$`)
)

// StripRemoteCredentials removes the userinfo of a Git remote. SSH keeps its login name, which
// is part of the address, and loses a password. A remote whose credentials cannot be told from
// its address is unusable as identity and becomes empty. The rest keeps its exact spelling.
func StripRemoteCredentials(raw string) string {
	if remoteCommand.MatchString(raw) {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	helpers := remoteHelpers.FindString(trimmed)
	address := strings.TrimSpace(trimmed[len(helpers):])
	switch clean := stripAddress(address); clean {
	case address:
		return raw
	case "":
		return ""
	default:
		return helpers + clean
	}
}

func stripAddress(address string) string {
	prefix, scheme := "", ""
	if match := remoteScheme.FindStringSubmatch(address); match != nil {
		prefix, scheme = match[0], strings.ToLower(match[1])
	}
	// A URL further on is not the address, and its @ can end a credential. It stands behind a
	// quote, a mirror's own address or another helper name, or in a comment, which Iris does not
	// cut off. A mirror can have it encoded in its path, and an alias holds that path decoded.
	if innerLogin.MatchString(address[len(prefix):]) {
		return ""
	}
	if !strings.Contains(address, "@") {
		return address
	}
	if prefix != "" {
		return stripURL(address, prefix, scheme)
	}
	if localPath.MatchString(address) {
		return address
	}
	// Git's scp form has a colon before any slash. Without one this is a relative path.
	host, rest, ok := strings.Cut(address, ":")
	if !ok || strings.Contains(host, "/") {
		return address
	}
	first, _, _ := strings.Cut(rest, "/")
	_, after, hasAt := strings.Cut(first, "@")
	if hasAt && (!strings.Contains(host, "@") || strings.Contains(after, ":")) {
		// user:password@host, or a login and password in front of an scp address. A repository
		// named like repo@old reads the same after a host that has no login name.
		return ""
	}
	return address
}

func stripURL(address, prefix, scheme string) string {
	authority, rest := address[len(prefix):], ""
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority, rest = authority[:end], authority[end:]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		// Git's HTTP client skips a third slash, so https:///user:password@host is an address that
		// works. With another scheme, such as file, this is a path.
		if authority == "" && httpClient.MatchString(scheme) && strings.Contains(rest, "@") {
			return ""
		}
		// An unescaped delimiter in a password ends the authority early. The @ comes after it.
		delimiter := strings.IndexAny(rest, "?#")
		if !numericPort.MatchString(authority) || delimiter >= 0 && strings.Contains(rest[delimiter:], "@") {
			return ""
		}
		return address
	}
	if _, err := url.Parse(address); err != nil {
		return ""
	}
	login := ""
	if strings.Contains(scheme, "ssh") {
		if login, _, _ = strings.Cut(authority[:at], ":"); login != "" {
			login += "@"
		}
	}
	if login == authority[:at+1] {
		return address
	}
	// Judged again without the userinfo, so that cleaning the result later changes nothing.
	return stripURL(prefix+login+authority[at+1:]+rest, prefix, scheme)
}
