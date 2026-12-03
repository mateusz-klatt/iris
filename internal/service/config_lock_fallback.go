//go:build !linux && !darwin && !windows

package service

import "errors"

func LockConfiguration(string) (func(), error) {
	return nil, errors.New("iris service configuration locking is not supported on this OS")
}
