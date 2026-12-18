package guard

import (
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestAdvisoryTextNamesTheOverlapAndUnknownLocation(t *testing.T) {
	if AdvisoryText(nil) != "" {
		t.Fatal(AdvisoryText(nil))
	}
	one := AdvisoryText([]hubclient.Advisory{{Path: "a.go", Holder: "codex\nwt", Worktree: "/repo/wt", Branch: "feature\x1b\u202e"}})
	if one != `Iris: a.go is also auto-claimed by codex\u000awt in worktree /repo/wt on branch feature\u001b\u202e. This commit is allowed. These edits can still conflict at rebase or merge.` {
		t.Fatal(one)
	}
	two := AdvisoryText([]hubclient.Advisory{{Path: "a.go", Holder: "one"}, {Path: "b.go", Holder: "two", Worktree: "/wt", Branch: "main"}})
	if !strings.Contains(two, "worktree unknown") || !strings.Contains(two, "branch unknown") || !strings.Contains(two, "Iris: b.go") || strings.Count(two, "This commit is allowed") != 1 {
		t.Fatal(two)
	}
}

func TestUncheckedTextNamesAndEscapesSkippedPaths(t *testing.T) {
	if UncheckedText(nil, nil) != "" {
		t.Fatal(UncheckedText(nil, nil))
	}
	one := UncheckedText([]string{"a:1.txt"}, nil)
	if one != "Iris: guard did not check 1 staged path because Iris cannot compare its name against claims: a:1.txt." {
		t.Fatalf("one = %q", one)
	}
	two := UncheckedText([]string{"a:1.txt", "b\\c\nd"}, nil)
	if two != `Iris: guard did not check 2 staged paths because Iris cannot compare their names against claims: a:1.txt, b\c\u000ad.` {
		t.Fatalf("two = %q", two)
	}
	five := 5
	truncated := UncheckedText([]string{"a:1.txt", `b\c`}, &five)
	if truncated != `Iris: guard did not check 5 staged paths because Iris cannot compare their names against claims: a:1.txt, b\c (and 3 more).` {
		t.Fatalf("truncated = %q", truncated)
	}
	three := 3
	countOnly := UncheckedText(nil, &three)
	if countOnly != "Iris: guard did not check 3 staged paths because Iris cannot compare their names against claims." {
		t.Fatalf("countOnly = %q", countOnly)
	}
}
