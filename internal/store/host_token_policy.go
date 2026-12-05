package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mateusz-klatt/iris/internal/config"
)

const (
	hostTokenMarkerSuffix = ".host-tokens"
	hostTokenMarker       = "iris-host-tokens-v1:enforced\n"
)

// These file I/O seams let tests report a protection or write failure on a
// real marker file without depending on the test process's OS privileges.
var (
	readHostTokenMarkerFile    = os.ReadFile
	protectHostTokenMarkerFile = config.OwnerOnly
	writeHostTokenMarkerFile   = (*os.File).WriteString
	syncHostTokenMarkerFile    = (*os.File).Sync
)

func (t *transaction) hostTokenMode() (bool, error) {
	var mode string
	if err := t.row("SELECT mode FROM HostTokenPolicy WHERE id=1 AND (SELECT COUNT(*) FROM HostTokenPolicy)=1").Scan(&mode); err != nil {
		return false, fmt.Errorf("read host token policy: %w", err)
	}
	switch mode {
	case "compatibility":
		return false, nil
	case "enforced":
		return true, nil
	default:
		return false, errors.New("invalid host token policy")
	}
}

func (t *transaction) setHostTokensEnforced() error {
	_, err := t.execQuiet("UPDATE HostTokenPolicy SET mode='enforced' WHERE id=1")
	return err
}

func (t *transaction) validateHostTokenStartup(restored bool) error {
	var blocked bool
	if err := t.row("SELECT EXISTS(SELECT 1 FROM HostToken WHERE revoked_ms IS NULL AND (host_id IS NULL OR ?))", restored).Scan(&blocked); err != nil {
		return err
	}
	if !blocked {
		return nil
	}
	if restored {
		return errors.New("an enforced restore requires revocation of all copied host tokens")
	}
	return errors.New("host token enforcement cannot start with active unbound host tokens")
}

// HostTokenMarkerEnforced reads a deployment's external enforcement marker, as iris serve
// reads it at startup: a missing file is not enforced, and a file that is not exactly the
// marker, or a link in its place, is an error, never a relaxed floor. The path is made absolute
// first, as startup makes it, so a ".." after a linked directory names the same file there.
func HostTokenMarkerEnforced(path string) (bool, error) {
	abs, err := filepath.Abs(path)
	enforced := false
	if err == nil {
		enforced, err = readHostTokenMarker(abs)
	}
	return enforced, err
}

func readHostTokenMarker(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect host token enforcement marker: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(hostTokenMarker)) {
		return false, errors.New("invalid host token enforcement marker")
	}
	raw, err := readHostTokenMarkerFile(path)
	if err != nil {
		return false, fmt.Errorf("read host token enforcement marker: %w", err)
	}
	if string(raw) != hostTokenMarker {
		return false, errors.New("invalid host token enforcement marker")
	}
	return true, nil
}

// writeHostTokenMarker publishes a synced, owner-only file without replacing an
// existing policy. The database path lock covers cooperating Iris processes.
func writeHostTokenMarker(path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".host-tokens-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	if err := protectHostTokenMarkerFile(file.Name()); err != nil {
		return err
	}
	if _, err := writeHostTokenMarkerFile(file, hostTokenMarker); err != nil {
		return err
	}
	if err := errors.Join(syncHostTokenMarkerFile(file), file.Close()); err != nil {
		return err
	}
	return publishHostTokenMarkerFile(file.Name(), path)
}
