//go:build !linux && !darwin && !windows

package service

import (
	"errors"
	"os"
)

func LockConfiguration(string) (func(), error) {
	return nil, errors.New("iris service configuration locking is not supported on this OS")
}

// ReadConfiguration reads service settings on an OS without the protected reader.
func ReadConfiguration(path string) ([]byte, error) {
	return os.ReadFile(path)
}
