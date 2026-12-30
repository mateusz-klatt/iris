//go:build !windows

package hook

import "time"

const sessionTempPattern = ".tmp-*"

func sessionPrunePolicy(_ string, cutoff, _ time.Time) (time.Time, func() bool) {
	return cutoff, nil
}
