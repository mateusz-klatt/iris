//go:build !windows

package gitinfo

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// An index that cannot be read whole has no identity, so no reduced snapshot rests on it.
func TestAnIndexThatCannotBeReadHasNoID(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index")
	writeFile(t, p, strings.Repeat("a", 64))
	failed := errors.New("injected")
	realStat, realRead := fstat, readAt
	t.Cleanup(func() { fstat, readAt = realStat, realRead })
	fstat = func(int, *unix.Stat_t) error { return failed }
	if _, err := ReadIndexID(p); !errors.Is(err, failed) {
		t.Fatalf("a failed stat: %v", err)
	}
	fstat = realStat
	readAt = func(*os.File, []byte, int64) (int, error) { return 0, io.ErrUnexpectedEOF }
	if _, err := ReadIndexID(p); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("a failed read: %v", err)
	}
}

// A git that fails after printing part of a listing, even a valid part, gives no set.
func TestAFailedListingGivesNoSet(t *testing.T) {
	fakeGit(t, "printf '160000 "+object40+" 0\\tlib\\000'\nexit 1\n")
	if got, err := Gitlinks(context.Background(), t.TempDir()); err == nil {
		t.Fatalf("a failed ls-files gave %v", got)
	}
}
