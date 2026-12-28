package gitinfo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ConfigValue reads one key from the repository's own config file, the last
// value winning as in git. Section and key are matched without case, and a
// subsection is not supported. Included files, the user's global config and
// the system config are not read: a hook must not walk beyond the git dir,
// so a value set only there is reported as absent.
func (r Repo) ConfigValue(section, key string) (string, bool) {
	values := configValues(r.CommonDir, section, "", key)
	if len(values) == 0 {
		return "", false
	}
	return configString(values[len(values)-1]), true
}

// configHeader begins a section. Git allows a key or a comment behind it on the same line.
var configHeader = regexp.MustCompile(`^\[([^\]"\s]+)(?:\s+("(?:[^"\\]|\\.)*"))?\](.*)$`)

// configValues finds every value of one key, as it is written there. configString decodes it. The name of a
// section has its quotes, because [core ""] isn't [core]. To git the case of a section and of a key doesn't
// matter, but that of a name does: [remote "Origin"] isn't origin.
func configValues(common, section, name, key string) []string {
	b, err := os.ReadFile(filepath.Join(common, "config"))
	if err != nil {
		return nil
	}
	var values []string
	inside := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			header := configHeader.FindStringSubmatch(line)
			inside = header != nil && strings.EqualFold(header[1], section) && header[2] == name
			if inside {
				line = strings.TrimSpace(header[3])
			}
		}
		k, v, ok := strings.Cut(line, "=")
		if !inside || !strings.EqualFold(strings.TrimSpace(k), key) {
			continue // a comment, too: no key begins with # or ;
		}
		if !ok {
			// A key with no value is true in git.
			v = "true"
		}
		values = append(values, v)
	}
	return values
}

// configString decodes a value as git writes it. Double quotes keep
// whitespace and comment characters, a backslash escapes \, ", n, t and b,
// and # or ; outside quotes starts a comment. git config stores a Windows
// path's backslashes escaped, as C:\\hooks.
func configString(raw string) string {
	var b strings.Builder
	quoted := false
	// Unquoted whitespace is kept only between other characters, so it is
	// held back until something follows it, and dropped before the first.
	pending := ""
	put := func(s string) {
		if b.Len() > 0 {
			b.WriteString(pending)
		}
		pending = ""
		b.WriteString(s)
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '\\' && i+1 < len(raw):
			i++
			put(unescape(raw[i]))
		case c == '"':
			quoted = !quoted
			if b.Len() > 0 {
				b.WriteString(pending)
			}
			pending = ""
		case !quoted && (c == '#' || c == ';'):
			return b.String()
		case !quoted && (c == ' ' || c == '\t'):
			pending += string(c)
		default:
			put(string(c))
		}
	}
	return b.String()
}

func unescape(c byte) string {
	switch c {
	case 'n':
		return "\n"
	case 't':
		return "\t"
	case 'b':
		return "\b"
	}
	return string(c)
}
