package hook

import (
	"strings"
	"testing"
)

func TestParsePatch(t *testing.T) {
	text := "" +
		"*** Begin Patch\n" +
		"*** Update File: src/old.go\n" +
		"*** Move to: src/new.go\n" +
		"@@\n" +
		"-a\n" +
		"+b\n" +
		"*** Delete File: src/gone.go\n" +
		"*** Add File: src/fresh.go\n" +
		"+x\n" +
		"*** End Patch\n"
	paths, from, to := parsePatch(text)
	want := []string{"src/old.go", "src/new.go", "src/gone.go", "src/fresh.go"}
	if len(paths) != len(want) {
		t.Fatalf("paths %v", paths)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Fatalf("paths %v", paths)
		}
	}
	if from != "src/old.go" || to != "src/new.go" {
		t.Fatalf("rename %s -> %s", from, to)
	}
}

func TestParsePatchReadsIndentedHeadersOutsideAnUpdate(t *testing.T) {
	for _, tc := range []struct{ name, text, want, from, to string }{
		{"indented headers", "*** Begin Patch\n  *** Add File: a.go\n+x\n\t*** Delete File: b.go\n *** Update File: c.go\n@@\n-a\n+b\n*** End Patch", "a.go,b.go,c.go", "", ""},
		{"context of an update is not a header", "*** Update File: doc.md\n@@\n *** Add File: example.go\n-a\n+b\n*** Add File: real.go\n+x", "doc.md,real.go", "", ""},
		{"added text is not a header", "*** Add File: doc.md\n+*** Add File: example.go", "doc.md", "", ""},
		{"a move after an indented update", " *** Update File: old.go\n*** Move to: new.go\n@@", "old.go,new.go", "old.go", "new.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, from, to := parsePatch(tc.text)
			if got := strings.Join(paths, ","); got != tc.want || from != tc.from || to != tc.to {
				t.Fatalf("paths %s, rename %q -> %q; want %s, %q -> %q", got, from, to, tc.want, tc.from, tc.to)
			}
		})
	}
}
