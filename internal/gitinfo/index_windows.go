package gitinfo

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// statFile and readAt are what ReadIndexID reads with, beside fileInformation. Tests replace them to see
// a read fail.
var (
	statFile = (*os.File).Stat
	readAt   = (*os.File).ReadAt
)

var errNoGeneration = errors.New("the file system keeps no number or no change time for a file")

// fileBasicInfo is FILE_BASIC_INFO, which x/sys does not define. The times count 100 ns. Its last field
// is the padding that Windows expects and Go adds only on 64 bits.
type fileBasicInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
	FileAttributes, _                                       uint32
}

// ReadIndexID reads the IndexID of the index file at path. The fields and the tail come from one
// open file, so they belong to one generation even if the path is replaced meanwhile. A missing
// file, one that cannot be read whole, and one whose file system does not keep every field, such as
// FAT, is an error.
//
// It shares the file for deletion, which os.Open does not: git could not replace an index that a
// hook reads in that moment, and `git add` would fail.
func ReadIndexID(path string) (IndexID, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return IndexID{}, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return IndexID{}, err
	}
	f := os.NewFile(uintptr(h), path)
	defer func() { _ = f.Close() }()
	var times fileBasicInfo
	err = fileInformation(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&times)), uint32(unsafe.Sizeof(times)))
	info, statErr := statFile(f)
	if err = errors.Join(err, statErr); err != nil {
		return IndexID{}, err
	}
	id := IndexID{File: fileID(h), Size: info.Size(), Modified: times.LastWriteTime, Changed: times.ChangeTime}
	if id.File == "" || id.Changed == 0 {
		return IndexID{}, errNoGeneration
	}
	n := min(int64(len(id.Tail)), id.Size)
	if _, err = readAt(f, id.Tail[:n], id.Size-n); err != nil {
		return IndexID{}, err
	}
	return id, nil
}
