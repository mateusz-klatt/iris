package gitinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readID(t *testing.T, path string) IndexID {
	t.Helper()
	id, err := ReadIndexID(path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// One unchanged index file has one identity. Replacing it by rename, as git publishes an index,
// gives another, and so does rewriting it in place at the same size, through its last 32
// bytes, where a published index keeps its checksum. A write time that is set back does not reach the
// change time (ADR 018).
func TestAnIndexIDNamesOneGeneration(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "index")
	writeFile(t, p, strings.Repeat("a", 68)+strings.Repeat("c", 32))
	first := readID(t, p)
	if readID(t, p) != first || string(first.Tail[:]) != strings.Repeat("c", 32) || first.Size != 100 {
		t.Fatalf("an unchanged index: %+v", first)
	}
	lock := filepath.Join(dir, "index.lock")
	writeFile(t, lock, strings.Repeat("a", 68)+strings.Repeat("c", 32))
	if err := os.Rename(lock, p); err != nil {
		t.Fatal(err)
	}
	replaced := readID(t, p)
	if replaced == first {
		t.Fatal("a replacement kept the identity")
	}
	writeFile(t, p, strings.Repeat("a", 68)+strings.Repeat("d", 32))
	inPlace := readID(t, p)
	if inPlace.File != replaced.File || inPlace.Tail == replaced.Tail || inPlace == replaced {
		t.Fatalf("an in-place rewrite: %+v after %+v", inPlace, replaced)
	}
	past := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
	if dated := readID(t, p); dated.Modified >= inPlace.Modified || dated.Changed < inPlace.Changed {
		t.Fatalf("a write time that was set back: %+v after %+v", dated, inPlace)
	}
	short := filepath.Join(dir, "short")
	writeFile(t, short, "xyz")
	if id := readID(t, short); id.Size != 3 || string(id.Tail[:3]) != "xyz" || id.Tail[3] != 0 || id.File == readID(t, p).File {
		t.Fatalf("a short file: %+v", id)
	}
}

// A missing index has no identity, so no reduced snapshot rests on it.
func TestAMissingIndexHasNoID(t *testing.T) {
	if _, err := ReadIndexID(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing index has an identity")
	}
}

// Git can publish another index while a hook reads the one before it, which on Windows only works
// because the hook shares the file for deletion. The hook has the identity of the one it opened. On
// Windows this test needs git 2.48 or later and a volume with POSIX renames, as NTFS has.
func TestGitReplacesAnIndexThatIsBeingRead(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "--template=", ".")
	writeFile(t, filepath.Join(root, "a"), "a")
	writeFile(t, filepath.Join(root, "b"), "b")
	git("add", "a")
	index := filepath.Join(root, ".git", "index")
	before, read := readID(t, index), readAt
	t.Cleanup(func() { readAt = read })
	readAt = func(f *os.File, tail []byte, from int64) (int, error) {
		git("add", "b")
		return read(f, tail, from)
	}
	during := readID(t, index)
	readAt = read
	if after := readID(t, index); during != before || after == before {
		t.Fatalf("before %+v, during %+v, after %+v", before, during, after)
	}
}
