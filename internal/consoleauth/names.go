package consoleauth

import (
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// ValidLocale accepts the console's supported catalog or an unset preference.
// Import mappings must choose one explicitly for unsupported source locales.
func ValidLocale(locale string) bool {
	return locale == "" || slices.Contains(strings.Fields("ar bn bs cs da de el en es fa fi fil fr ga he hi hr hu hy id is it ja ko lt lv ms my-MM nl no pl pt ro ru sk sq sr sv sw th tr uk vi zh-Hant zh"), locale)
}

var (
	ErrInvalidUsername    = errors.New("invalid username")
	ErrInvalidDisplayName = errors.New("invalid display name")
)

// LoginKey validates a display username and computes its unique lookup key using
// the Unicode behavior of the pinned x/text dependency: NFC, case fold, NFC.
// It never trims or rewrites the username saved for display.
func LoginKey(username string) (string, error) {
	if username == "" || !utf8.ValidString(username) || utf8.RuneCountInString(username) > 64 || strings.TrimSpace(username) != username {
		return "", ErrInvalidUsername
	}
	for _, c := range username {
		if unicode.IsControl(c) {
			return "", ErrInvalidUsername
		}
	}
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(username))), nil
}

// ValidateDisplayName bounds text saved for display. An empty display name uses
// the username in views; profile text never supplies authority. Control characters and the
// direction embeddings, overrides and isolates are refused, because they reorder or break the
// text around the name. Joiners and direction marks stay, since ordinary names need them, but a
// name that shows nothing at all is refused.
func ValidateDisplayName(name string) error {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 128 || strings.ContainsFunc(name, breaksLine) ||
		(name != "" && !strings.ContainsFunc(name, shows)) {
		return ErrInvalidDisplayName
	}
	return nil
}

// shows reports whether a character leaves a mark of its own. Marks that only combine with or select
// a form of another character don't, nor do spaces, format characters, the Hangul fillers and the
// blank Braille pattern.
func shows(r rune) bool {
	return r != '\u2800' && !unicode.In(r, unicode.Cf, unicode.M, unicode.Z, unicode.Other_Default_Ignorable_Code_Point)
}

func breaksLine(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069')
}
