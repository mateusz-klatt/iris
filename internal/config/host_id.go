package config

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidHostID reports whether the exact, case-sensitive logical host ID can
// be configured or enrolled. Reserved names use ASCII case matching.
func ValidHostID(host string) bool {
	if len(host) == 0 || len(host) > 255 || !utf8.ValidString(host) {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' || r == '\\' || r == ':' {
			return false
		}
	}
	if len(host) == utf8.RuneCountInString(host) {
		switch strings.ToLower(host) {
		case "operator", "unknown":
			return false
		}
	}
	return true
}
