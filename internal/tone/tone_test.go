package tone

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

func parseWebToneNames(src string) ([]string, error) {
	loc := regexp.MustCompile(`export\s+const\s+tones\s*=\s*\{`).FindStringIndex(src)
	if loc == nil {
		return nil, errors.New("missing export const tones in web/src/notificationSound.ts")
	}
	skipSpace := func(pos int) int {
		for pos < len(src) && (src[pos] == ' ' || src[pos] == '\t' || src[pos] == '\r' || src[pos] == '\n') {
			pos++
		}
		return pos
	}
	i := loc[1] - 1
	depth := 0
	var names []string
	for i < len(src) {
		switch src[i] {
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && (src[i] != '*' || src[i+1] != '/') {
					i++
				}
				i += 2
				continue
			}
		case '"', '\'', '`':
			quote := src[i]
			start := i + 1
			i++
			for i < len(src) && src[i] != quote {
				if src[i] == '\\' {
					i++
				}
				i++
			}
			val := src[start:min(i, len(src))]
			if i < len(src) {
				i++
			}
			if depth == 1 && quote != '`' {
				if j := skipSpace(i); j < len(src) && src[j] == ':' {
					names = append(names, val)
					i = j + 1
				}
			}
			continue
		case '{':
			depth++
			i++
			continue
		case '}':
			depth--
			i++
			if depth == 0 {
				return names, nil
			}
			continue
		}
		if depth == 1 && ((src[i] >= 'a' && src[i] <= 'z') || (src[i] >= 'A' && src[i] <= 'Z') || src[i] == '_') {
			start := i
			for i < len(src) && ((src[i] >= 'a' && src[i] <= 'z') || (src[i] >= 'A' && src[i] <= 'Z') || (src[i] >= '0' && src[i] <= '9') || src[i] == '_') {
				i++
			}
			if j := skipSpace(i); j < len(src) && src[j] == ':' {
				names = append(names, src[start:i])
				i = j + 1
			}
			continue
		}
		i++
	}
	return nil, errors.New("unterminated tones object in web/src/notificationSound.ts")
}
