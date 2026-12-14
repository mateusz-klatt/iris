package hook

import (
	"io"
	"os"
	"time"
)

// GenerationReadLimit bounds a generation or end-marker read. A file filling the bound is invalid.
const GenerationReadLimit = 64

var (
	generationFileOpen   = OpenGenerationFile
	statSessionReadFile  = (*os.File).Stat
	closeSessionReadFile = (*os.File).Close
)

func readGenerationBytes(path string) ([]byte, error) {
	return readRegularBoundedBytesDeadline(path, GenerationReadLimit, nil, time.Time{})
}

func deadlineExpired(now func() time.Time, deadline time.Time) bool {
	if deadline.IsZero() {
		return false
	}
	if now == nil {
		now = time.Now
	}
	return !now().Before(deadline)
}

func readRegularBoundedBytesDeadline(path string, limit int64, now func() time.Time, deadline time.Time) ([]byte, error) {
	raw, _, err := readRegularBoundedBytesWithOpenInfoDeadline(path, limit, now, deadline, generationFileOpen)
	return raw, err
}

func readRegularBoundedBytesWithOpenDeadline(path string, limit int64, now func() time.Time, deadline time.Time, open func(string) (*os.File, error)) ([]byte, error) {
	raw, _, err := readRegularBoundedBytesWithOpenInfoDeadline(path, limit, now, deadline, open)
	return raw, err
}

func readRegularBoundedBytesWithOpenInfoDeadline(path string, limit int64, now func() time.Time, deadline time.Time, open func(string) (*os.File, error)) ([]byte, time.Time, error) {
	if deadlineExpired(now, deadline) {
		return nil, time.Time{}, os.ErrDeadlineExceeded
	}
	f, err := open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	if deadlineExpired(now, deadline) {
		_ = f.Close()
		return nil, time.Time{}, os.ErrDeadlineExceeded
	}
	info, statErr := statSessionReadFile(f)
	if statErr != nil {
		_ = f.Close()
		return nil, time.Time{}, statErr
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, time.Time{}, ErrInvalidGeneration
	}
	if deadlineExpired(now, deadline) {
		_ = f.Close()
		return nil, time.Time{}, os.ErrDeadlineExceeded
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, limit))
	_ = closeSessionReadFile(f)
	if deadlineExpired(now, deadline) {
		return nil, time.Time{}, os.ErrDeadlineExceeded
	}
	if readErr != nil {
		return nil, time.Time{}, readErr
	}
	if int64(len(raw)) == limit {
		return nil, time.Time{}, ErrInvalidGeneration
	}
	return raw, info.ModTime(), nil
}
