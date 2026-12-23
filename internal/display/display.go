// Package display makes agent-supplied text safe to put into a line a model reads.
package display

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/mateusz-klatt/iris/internal/budget"
)

// Inline escapes control and format characters, such as newline, carriage return
// and bidirectional overrides, as \u escapes. A value from another agent, such as
// a claim path or a branch, then cannot start a line of its own in Iris's context
// or pass itself off as Iris's own guidance. Everything else is kept as written.
func Inline(s string) string {
	if strings.IndexFunc(s, unsafe) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unsafe(r) {
			fmt.Fprintf(&b, `\u%04x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// InlineShort is Inline for a value that may take at most limit bytes inside a JSON string, with …
// where it was cut. It counts the text as written, because one DEL byte becomes an escape of seven.
// A cut falls between two characters of s, so no escape is left half written.
func InlineShort(s string, limit int) string {
	const mark = "…"
	used, end := 0, 0
	for i, r := range s {
		if used <= limit-budget.Encoded(mark) {
			end = i
		}
		if used += budget.Encoded(Inline(string(r))); used > limit {
			return Inline(s[:end]) + mark
		}
	}
	return Inline(s)
}

// escape is what Inline writes for one character. It has four hex digits, or five for a character
// above U+FFFF, and nothing marks its end, so this takes up to six.
var escape = regexp.MustCompile(`^\\u[0-9a-f]{4,6}`)

// Cut is the start of text in at most n bytes. It is for text in which some values already went
// through Inline, and it splits neither a character nor an escape. Where more hex digits follow an
// escape as ordinary text, a cut among the first of them leaves out the escape too.
func Cut(text string, n int) string {
	if len(text) <= n {
		return text
	}
	end := 0
	for i := range text {
		if i > n {
			break
		}
		end = i
	}
	if from := strings.LastIndexByte(text[:end], '\\'); from >= 0 {
		if span := escape.FindStringIndex(text[from:]); span != nil && from+span[1] > end {
			end = from
		}
	}
	return text[:end]
}

// HasControl reports a C0, DEL or C1 control character, which no claim path needs.
func HasControl(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

func unsafe(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' '
}
