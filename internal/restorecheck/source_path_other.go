//go:build !windows

package restorecheck

import "path/filepath"

func resolveBackupPath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
