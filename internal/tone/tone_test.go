package tone

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The hub's list is the console's list: the same names in the same order as the tones
// web/src/notificationSound.ts synthesises. Names returns a copy the caller may change.
func TestNamesMatchTheConsoleTones(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "notificationSound.ts"))
	if err != nil {
		t.Fatal(err)
	}
	webTones, err := parseWebToneNames(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	names := Names()
	if len(names) == 0 || !slices.Equal(names, webTones) {
		t.Fatalf("Names() %v != web notificationSound.ts tones %v", names, webTones)
	}
	names[0] = "mutated"
	if !slices.Equal(Names(), webTones) {
		t.Fatal("changing the returned slice changed the list")
	}
	for _, name := range webTones {
		if !Valid(name) {
			t.Fatalf("Valid(%q) = false", name)
		}
	}
	for _, name := range []string{"", "Chime", " chime", "https://example.test/a.mp3", "mutated"} {
		if Valid(name) {
			t.Fatalf("Valid(%q) = true", name)
		}
	}
}

// parseWebToneNames reads the keys of web/src/notificationSound.ts's exported tones object.
// It accepts one shape only: exactly one `export const tones = {` outside comments, whose
// top-level entries are each a plain identifier, a colon and a braced value. Anything else at
// the top level (a spread, a computed or quoted key, a second declaration) is an error, so the
// test fails rather than passing on a list it could not read.
func parseWebToneNames(src string) ([]string, error) {
	code := stripComments(src)
	decl := regexp.MustCompile(`export\s+const\s+tones\s*=\s*\{`).FindAllStringIndex(code, -1)
	if len(decl) != 1 {
		return nil, fmt.Errorf("want one export const tones declaration, found %d", len(decl))
	}
	i := decl[0][1]
	var names []string
	for {
		i = skipSpace(code, i)
		if i >= len(code) {
			return nil, errors.New("unterminated tones object")
		}
		if code[i] == '}' {
			return names, nil
		}
		start := i
		for i < len(code) && (isIdentStart(code[i]) || (i > start && code[i] >= '0' && code[i] <= '9')) {
			i++
		}
		if i == start {
			return nil, fmt.Errorf("unsupported tones entry at %q", snippet(code, start))
		}
		name := code[start:i]
		i = skipSpace(code, i)
		if i >= len(code) || code[i] != ':' {
			return nil, fmt.Errorf("tone %q is not followed by a colon", name)
		}
		i = skipSpace(code, i+1)
		if i >= len(code) || code[i] != '{' {
			return nil, fmt.Errorf("tone %q does not have a braced value", name)
		}
		end, err := closingBrace(code, i)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		i = skipSpace(code, end+1)
		if i < len(code) && code[i] == ',' {
			i++
		}
	}
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func skipSpace(code string, i int) int {
	for i < len(code) && strings.ContainsRune(" \t\r\n", rune(code[i])) {
		i++
	}
	return i
}

func snippet(code string, i int) string {
	return code[i:min(i+20, len(code))]
}

// closingBrace returns the index of the brace that closes the one at open, skipping strings.
func closingBrace(code string, open int) (int, error) {
	depth := 0
	for i := open; i < len(code); i++ {
		switch c := code[i]; c {
		case '"', '\'', '`':
			for i++; i < len(code) && code[i] != c; i++ {
				if code[i] == '\\' {
					i++
				}
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return 0, errors.New("unterminated tone value")
}

// stripComments blanks // and /* */ comments outside string literals, keeping offsets.
func stripComments(src string) string {
	b := []byte(src)
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '"' || c == '\'' || c == '`':
			for i++; i < len(b) && b[i] != c; i++ {
				if b[i] == '\\' {
					i++
				}
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for ; i < len(b) && b[i] != '\n'; i++ {
				b[i] = ' '
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			for ; i < len(b) && !(b[i] == '*' && i+1 < len(b) && b[i+1] == '/'); i++ {
				if b[i] != '\n' {
					b[i] = ' '
				}
			}
			if i+1 < len(b) {
				b[i], b[i+1] = ' ', ' '
				i++
			}
		}
	}
	return string(b)
}

// The reader refuses the shapes it cannot read instead of returning a short list, ignores a
// commented-out copy, and does not count keys nested inside a tone's value.
func TestParseWebToneNamesRefusesWhatItCannotRead(t *testing.T) {
	ok := `// export const tones = { stale: {} };
export const tones = {
  chime: { notes: [{ hz: 880, wave: "sine" }] }, // a note: {}
  /* low: {}, */
  high: { inner: { deep: 1 } },
};`
	if got, err := parseWebToneNames(ok); err != nil || !slices.Equal(got, []string{"chime", "high"}) {
		t.Fatalf("parse = %v, %v", got, err)
	}
	for name, src := range map[string]string{
		"spread":       `export const tones = { chime: {}, ...{ ding: {} } };`,
		"computed key": `export const tones = { ["ding"]: {} };`,
		"quoted key":   `export const tones = { "ding": {} };`,
		"no colon":     `export const tones = { chime };`,
		"value":        `export const tones = { chime: base };`,
		"two exports":  "export const tones = { a: {} };\nexport const tones = { b: {} };",
		"missing":      `const tones = { a: {} };`,
		"unterminated": `export const tones = { a: {}`,
		"open value":   `export const tones = { a: { "x" `,
	} {
		if got, err := parseWebToneNames(src); err == nil {
			t.Errorf("%s: parsed %v, want an error", name, got)
		}
	}
}
