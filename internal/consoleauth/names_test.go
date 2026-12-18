package consoleauth

import (
	"errors"
	"strings"
	"testing"
)

func TestLoginKeyUnicodeAndBounds(t *testing.T) {
	for _, test := range []struct{ name, key string }{
		{"Alice", "alice"}, {"Straße", "strasse"}, {"STRASSE", "strasse"},
		{"A\u030angström", "ångström"}, {"ÅNGSTRÖM", "ångström"},
		{"\u212aelvin", "kelvin"}, {"with space", "with space"},
		{strings.Repeat("\U0001f600", 64), strings.Repeat("\U0001f600", 64)},
	} {
		key, err := LoginKey(test.name)
		if err != nil || key != test.key {
			t.Fatal("Unicode login key normalization or allowed name changed")
		}
	}
	for _, name := range []string{"", "\xff", " leading", "trailing ", "\u2003leading", "trailing\u00a0", "tab\tinside", "line\ninside", "nul\x00inside", "delete\x7f", strings.Repeat("a", 65), strings.Repeat("\U0001f600", 65)} {
		if key, err := LoginKey(name); key != "" || !errors.Is(err, ErrInvalidUsername) {
			t.Fatal("invalid username produced a lookup key")
		}
	}
}

func TestDisplayNameBounds(t *testing.T) {
	for _, name := range []string{"", "Account display name", strings.Repeat("\U0001f600", 128), "\u0645\u06cc\u200c\u0631", "\u05d0\u200f!", "\u200f\u05d0", "\u0915\u094d\u200d", "\u2764\ufe0f", "."} {
		if ValidateDisplayName(name) != nil {
			t.Fatal("bounded display text refused")
		}
	}
	for _, name := range []string{"\xff", strings.Repeat("a", 129), strings.Repeat("\U0001f600", 129), "a\nb", "a\x1b[31m", "a\u2028b", "a\u202eb", "a\u202ab", "a\u2066b", "a\u2069b", " ", "\u00a0\u3000", "\u200b", "\u200d\u200f", "\u3164", "\u115f", "\ufe0f", "\u0301", "\u2800"} {
		if !errors.Is(ValidateDisplayName(name), ErrInvalidDisplayName) {
			t.Fatal("invalid display text accepted")
		}
	}
}

func TestLocalePreferencesRequireCatalogValuesOrExplicitUnset(t *testing.T) {
	for _, locale := range []string{"", "en", "pl", "my-MM", "zh-Hant"} {
		if !ValidLocale(locale) {
			t.Fatal("supported or unset locale refused")
		}
	}
	for _, locale := range []string{"EN", "en-US", " pl", "pl ", "unsupported", "\xff"} {
		if ValidLocale(locale) {
			t.Fatal("unsupported locale silently reinterpreted")
		}
	}
}
