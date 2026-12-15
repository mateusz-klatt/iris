//go:build windows

package hook

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"golang.org/x/sys/windows"
)

func TestExactRecordWindowsReparseAndFileIndexVerification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rec.execution")
	raw, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version:     sessionproof.FormatVersion,
		Origin:      sessionproof.OriginHook,
		Generation:  2,
		ExecutionID: testExecutionID("1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	info, id, err := statExactRecordFile(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("statExactRecordFile = (%v, %+v, %v)", info, id, err)
	}
	f, err := openExactRecordFile(path, id)
	if err != nil {
		t.Fatalf("openExactRecordFile = %v", err)
	}
	_ = f.Close()

	// Volume serial / file index mismatch rejects a file swapped after Lstat.
	if _, err := openExactRecordFile(path, exactRecordID{vol: id.vol + 1, idxHi: id.idxHi, idxLo: id.idxLo}); !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("mismatched volume serial = %v, want ErrInvalidRecord", err)
	}

	origInfo := winExactRecordFileInfo
	origType := winExactRecordFileType
	t.Cleanup(func() {
		winExactRecordFileInfo = origInfo
		winExactRecordFileType = origType
	})
	winExactRecordFileInfo = func(h windows.Handle, bhfi *windows.ByHandleFileInformation) error {
		if err := origInfo(h, bhfi); err != nil {
			return err
		}
		bhfi.FileAttributes |= windows.FILE_ATTRIBUTE_REPARSE_POINT
		return nil
	}
	if _, err := openExactRecordFile(path, id); !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("reparse point open = %v, want ErrInvalidRecord", err)
	}
	if _, _, err := statExactRecordFile(path); !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("reparse point stat = %v, want ErrInvalidRecord", err)
	}
	winExactRecordFileInfo = origInfo
	winExactRecordFileType = func(windows.Handle) (uint32, error) {
		return windows.FILE_TYPE_PIPE, nil
	}
	if _, err := openExactRecordFile(path, id); !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("non-disk handle = %v, want ErrInvalidRecord", err)
	}
	winExactRecordFileType = origType

	// UTF-16 NUL path errors, CreateFile errors, and GetFileInformationByHandle errors.
	if _, _, err := statExactRecordFile("bad\x00.execution"); err == nil {
		t.Fatal("statExactRecordFile accepted NUL byte path")
	}
	if _, err := openExactRecordFile("bad\x00.execution", id); err == nil {
		t.Fatal("openExactRecordFile accepted NUL byte path")
	}

	origCreate := winExactRecordCreateFile
	t.Cleanup(func() { winExactRecordCreateFile = origCreate })
	winExactRecordCreateFile = func(*uint16, uint32, uint32, *windows.SecurityAttributes, uint32, uint32, windows.Handle) (windows.Handle, error) {
		return 0, windows.ERROR_ACCESS_DENIED
	}
	if _, _, err := statExactRecordFile(path); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("statExactRecordFile CreateFile error = %v", err)
	}
	if _, err := openExactRecordFile(path, id); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("openExactRecordFile CreateFile error = %v", err)
	}
	winExactRecordCreateFile = origCreate

	winExactRecordFileInfo = func(windows.Handle, *windows.ByHandleFileInformation) error {
		return windows.ERROR_INVALID_HANDLE
	}
	if _, err := openExactRecordFile(path, id); !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		t.Fatalf("openExactRecordFile GetFileInformationByHandle error = %v", err)
	}
}

func TestWindowsSessionPathAbsentAndParentFileDamaged(t *testing.T) {
	dir := t.TempDir()
	// Missing intermediate directory still counts as absent.
	missingLeaf := filepath.Join(dir, "missing", "sessions")
	if _, err := os.Lstat(missingLeaf); !sessionPathAbsent(missingLeaf, err) {
		t.Fatalf("missing subdir graded non-absent: %v", err)
	}

	// File ancestor (ERROR_PATH_NOT_FOUND) grades as damaged/error, matching Unix ENOTDIR.
	fileParent := filepath.Join(dir, "file")
	if err := os.WriteFile(fileParent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	underFile := filepath.Join(fileParent, "sessions", "rec.execution")
	if _, err := os.Lstat(underFile); sessionPathAbsent(underFile, err) {
		t.Fatalf("file-ancestor path graded absent: %v", err)
	}
	if _, st, err := readExactRecordDeadline(underFile, nil, timeZero); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("readExactRecordDeadline under file ancestor = (%v, %v), want FileDamaged", st, err)
	}
	if _, err := readGenerationDeadline(filepath.Join(fileParent, "gen"), nil, timeZero); !errors.Is(err, ErrInvalidGeneration) {
		t.Fatalf("readGenerationDeadline under file ancestor = %v, want ErrInvalidGeneration", err)
	}

	// Non-ErrNotExist ancestor lstat error and walk to volume root branches.
	origLstat := lstatSessionFile
	t.Cleanup(func() { lstatSessionFile = origLstat })
	pathErr := &os.PathError{Op: "lstat", Path: missingLeaf, Err: windows.ERROR_PATH_NOT_FOUND}
	lstatSessionFile = func(string) (os.FileInfo, error) {
		return nil, os.ErrPermission
	}
	if sessionPathAbsent(missingLeaf, pathErr) {
		t.Fatal("permission error on ancestor graded absent")
	}
	lstatSessionFile = func(string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	if !sessionPathAbsent(missingLeaf, pathErr) {
		t.Fatal("missing ancestors to volume root did not grade absent")
	}
}

func TestReadExactRecordDeadlineWindowsOpenRacesAndDamage(t *testing.T) {
	dir := t.TempDir()
	raw, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version:     sessionproof.FormatVersion,
		Origin:      sessionproof.OriginHook,
		Generation:  4,
		ExecutionID: testExecutionID("f"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Open-time ErrNotExist race where Lstat finds a directory (non-absent) grades FileDamaged.
	vanishDir := filepath.Join(dir, "vanish-dir.execution")
	if err := os.WriteFile(vanishDir, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	origOpen := exactRecordOpen
	t.Cleanup(func() { exactRecordOpen = origOpen })
	exactRecordOpen = func(p string, _ exactRecordID) (*os.File, error) {
		_ = os.Remove(p)
		if mkErr := os.Mkdir(p, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
		return nil, os.ErrNotExist
	}
	if _, st, err := readExactRecordDeadline(vanishDir, nil, timeZero); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("open ErrNotExist directory race = (%v, %v), want FileDamaged/ErrInvalidRecord", st, err)
	}
	exactRecordOpen = origOpen

	// Real NTFS file swapped between statExactRecordFile and openExactRecordFile grades FileDamaged.
	realExec := filepath.Join(dir, "swap.execution")
	otherExec := filepath.Join(dir, "other.execution")
	if err := os.WriteFile(realExec, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherExec, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	origCreate := winExactRecordCreateFile
	t.Cleanup(func() { winExactRecordCreateFile = origCreate })
	swapped := false
	winExactRecordCreateFile = func(name *uint16, access, share uint32, sa *windows.SecurityAttributes, disp, flags uint32, tmpl windows.Handle) (windows.Handle, error) {
		if !swapped && flags == windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT {
			swapped = true
			if rerr := os.Rename(otherExec, realExec); rerr != nil {
				t.Fatal(rerr)
			}
		}
		return origCreate(name, access, share, sa, disp, flags, tmpl)
	}
	if _, st, err := readExactRecordDeadline(realExec, nil, timeZero); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("swapped file identity = (%v, %v), want FileDamaged/ErrInvalidRecord", st, err)
	}
	winExactRecordCreateFile = origCreate

	// Open-time ERROR_ACCESS_DENIED and over-limit (4096-byte) regular file both grade FileDamaged.
	winExactRecordCreateFile = func(name *uint16, access, share uint32, sa *windows.SecurityAttributes, disp, flags uint32, tmpl windows.Handle) (windows.Handle, error) {
		if flags == windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT {
			return 0, windows.ERROR_ACCESS_DENIED
		}
		return origCreate(name, access, share, sa, disp, flags, tmpl)
	}
	if _, st, err := readExactRecordDeadline(realExec, nil, timeZero); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) || !strings.Contains(err.Error(), windows.ERROR_ACCESS_DENIED.Error()) {
		t.Fatalf("open ERROR_ACCESS_DENIED = (%v, %v), want FileDamaged wrapping ErrInvalidRecord + Access is denied", st, err)
	}
	winExactRecordCreateFile = origCreate

	oversized := filepath.Join(dir, "oversized.execution")
	if err := os.WriteFile(oversized, make([]byte, sessionproof.RecordReadLimit), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, st, err := readExactRecordDeadline(oversized, nil, timeZero); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
		t.Fatalf("oversized exact record = (%v, %v), want FileDamaged/ErrInvalidRecord", st, err)
	}
}

func TestReadExactRecordDeadlineWindowsPathNotFoundStopsAtDeadline(t *testing.T) {
	dir := t.TempDir()
	missingLeaf := filepath.Join(dir, "missing", "sessions", "rec.execution")
	pathErr := &os.PathError{Op: "lstat", Path: missingLeaf, Err: windows.ERROR_PATH_NOT_FOUND}

	t.Run("late ERROR_PATH_NOT_FOUND skips ancestor lookups", func(t *testing.T) {
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			clock = deadline
			return nil, exactRecordID{}, pathErr
		}
		ancestorCalls := 0
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			ancestorCalls++
			return origLstat(path)
		}
		if _, _, err := readExactRecordDeadline(missingLeaf, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("late ERROR_PATH_NOT_FOUND = %v, want ErrDeadlineExceeded", err)
		}
		if ancestorCalls != 0 {
			t.Fatalf("ancestor lstatSessionFile calls = %d, want 0 past deadline", ancestorCalls)
		}
	})

	t.Run("mid-walk expiry stops further ancestor lookups", func(t *testing.T) {
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			return nil, exactRecordID{}, pathErr
		}
		ancestorCalls := 0
		lstatSessionFile = func(string) (os.FileInfo, error) {
			ancestorCalls++
			clock = deadline
			return nil, os.ErrNotExist
		}
		if _, _, err := readExactRecordDeadline(missingLeaf, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("mid-walk expiry = %v, want ErrDeadlineExceeded", err)
		}
		if ancestorCalls != 1 {
			t.Fatalf("ancestor lstatSessionFile calls = %d, want 1", ancestorCalls)
		}
	})

	t.Run("late ERROR_ACCESS_DENIED keeps damage", func(t *testing.T) {
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			clock = deadline
			return nil, exactRecordID{}, windows.ERROR_ACCESS_DENIED
		}
		ancestorCalls := 0
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			ancestorCalls++
			return origLstat(path)
		}
		if _, st, err := readExactRecordDeadline(missingLeaf, func() time.Time { return clock }, deadline); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("late ERROR_ACCESS_DENIED = (%v, %v), want (FileDamaged, ErrInvalidRecord)", st, err)
		}
		if ancestorCalls != 0 {
			t.Fatalf("ancestor lstatSessionFile calls = %d, want 0", ancestorCalls)
		}
	})

	t.Run("late terminal directory lookup returns deadline exceeded", func(t *testing.T) {
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		directLeaf := filepath.Join(dir, "rec.execution")
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			return nil, exactRecordID{}, &os.PathError{Op: "lstat", Path: directLeaf, Err: windows.ERROR_PATH_NOT_FOUND}
		}
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			info, err := origLstat(path)
			if path == dir && err == nil {
				clock = deadline
			}
			return info, err
		}
		if _, st, err := readExactRecordDeadline(directLeaf, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) || st != "" {
			t.Fatalf("late terminal dir lookup = (%v, %v), want (\"\", ErrDeadlineExceeded)", st, err)
		}
	})

	t.Run("late terminal file ancestor keeps damage", func(t *testing.T) {
		fileParent := filepath.Join(dir, "file-parent")
		if err := os.WriteFile(fileParent, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		underFile := filepath.Join(fileParent, "rec.execution")
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			return nil, exactRecordID{}, &os.PathError{Op: "lstat", Path: underFile, Err: windows.ERROR_PATH_NOT_FOUND}
		}
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			info, err := origLstat(path)
			if path == fileParent && err == nil {
				clock = deadline
			}
			return info, err
		}
		if _, st, err := readExactRecordDeadline(underFile, func() time.Time { return clock }, deadline); st != sessionproof.FileDamaged || !errors.Is(err, sessionproof.ErrInvalidRecord) {
			t.Fatalf("late terminal file ancestor = (%v, %v), want (FileDamaged, ErrInvalidRecord)", st, err)
		}
	})

	t.Run("late volume root lookup returns deadline exceeded", func(t *testing.T) {
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origStat, origLstat := exactRecordStat, lstatSessionFile
		t.Cleanup(func() {
			exactRecordStat = origStat
			lstatSessionFile = origLstat
		})
		rootLeaf := filepath.Join(filepath.VolumeName(dir)+string(filepath.Separator), "rec.execution")
		exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
			return nil, exactRecordID{}, &os.PathError{Op: "lstat", Path: rootLeaf, Err: windows.ERROR_PATH_NOT_FOUND}
		}
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			if filepath.Dir(path) == path {
				clock = deadline
			}
			return nil, os.ErrNotExist
		}
		if _, st, err := readExactRecordDeadline(rootLeaf, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) || st != "" {
			t.Fatalf("late volume root lookup = (%v, %v), want (\"\", ErrDeadlineExceeded)", st, err)
		}
	})

	t.Run("late open-race ERROR_PATH_NOT_FOUND skips ancestor lookups", func(t *testing.T) {
		raceLeaf := filepath.Join(dir, "open-race.execution")
		if err := os.WriteFile(raceLeaf, []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(1_750_000_000, 0)
		clock := start
		deadline := start.Add(hookLockBudget)
		origOpen, origLstat := exactRecordOpen, lstatSessionFile
		t.Cleanup(func() {
			exactRecordOpen = origOpen
			lstatSessionFile = origLstat
		})
		openCalled := false
		exactRecordOpen = func(string, exactRecordID) (*os.File, error) {
			openCalled = true
			return nil, os.ErrNotExist
		}
		ancestorCalls := 0
		lstatSessionFile = func(path string) (os.FileInfo, error) {
			if !openCalled {
				return origLstat(path)
			}
			if path == raceLeaf {
				clock = deadline
				return nil, &os.PathError{Op: "lstat", Path: raceLeaf, Err: windows.ERROR_PATH_NOT_FOUND}
			}
			ancestorCalls++
			return origLstat(path)
		}
		if _, st, err := readExactRecordDeadline(raceLeaf, func() time.Time { return clock }, deadline); !errors.Is(err, os.ErrDeadlineExceeded) || st != "" {
			t.Fatalf("late open-race ERROR_PATH_NOT_FOUND = (%v, %v), want (\"\", ErrDeadlineExceeded)", st, err)
		}
		if ancestorCalls != 0 {
			t.Fatalf("ancestor lstatSessionFile calls = %d, want 0 past deadline", ancestorCalls)
		}
	})
}
