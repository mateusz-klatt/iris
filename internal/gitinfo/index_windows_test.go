package gitinfo

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// An index has no identity where one part of it cannot be read or the file system does not keep it,
// so no reduced snapshot rests on it. FAT keeps no change time. A file system without the 128-bit
// number still has the 64-bit one.
func TestAnIndexThatCannotBeReadHasNoID(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index")
	writeFile(t, p, strings.Repeat("a", 64))
	failed := errors.New("injected")
	realInformation, realStat, realRead, realReaders := fileInformation, statFile, readAt, idReaders
	restore := func() {
		fileInformation, statFile, readAt, idReaders = realInformation, realStat, realRead, realReaders
	}
	t.Cleanup(restore)
	for _, tc := range []struct {
		name    string
		replace func()
		want    error
	}{
		{"no times", func() { fileInformation = func(windows.Handle, uint32, *byte, uint32) error { return failed } }, failed},
		{"no change time", func() { fileInformation = func(windows.Handle, uint32, *byte, uint32) error { return nil } }, errNoGeneration},
		{"no size", func() { statFile = func(*os.File) (os.FileInfo, error) { return nil, failed } }, failed},
		{"no number", func() { idReaders = nil }, errNoGeneration},
		{"no tail", func() { readAt = func(*os.File, []byte, int64) (int, error) { return 0, io.ErrUnexpectedEOF } }, io.ErrUnexpectedEOF},
		{"no 128-bit number", func() { idReaders = idReaders[1:] }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer restore()
			tc.replace()
			if id, err := ReadIndexID(p); !errors.Is(err, tc.want) || (err == nil) != (id.File != "") {
				t.Fatalf("%+v, %v; want %v", id, err, tc.want)
			}
		})
	}
	if _, err := ReadIndexID("bad\x00path"); err == nil {
		t.Fatal("an unusable path has an identity")
	}
}

// The index of a checkout deep in the file system, past the 260 characters of old Windows paths, has one.
func TestAnIndexWithALongPathHasAnID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 100), strings.Repeat("b", 100), strings.Repeat("c", 100))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "index")
	writeFile(t, p, strings.Repeat("a", 64))
	if id := readID(t, p); id.Size != 64 || directoryID(dir) == "" {
		t.Fatalf("%+v, its directory %q", id, directoryID(dir))
	}
}

// An index that another program has open for writing can be read all the same.
func TestAnIndexThatIsBeingWrittenHasAnID(t *testing.T) {
	p := filepath.Join(t.TempDir(), "index")
	writeFile(t, p, strings.Repeat("a", 64))
	writer, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	if id := readID(t, p); id.Size != 64 {
		t.Fatalf("%+v", id)
	}
}
