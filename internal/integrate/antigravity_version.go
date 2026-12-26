package integrate

import (
	"context"
	"regexp"
	"strconv"
	"time"
)

const antigravityVersionTimeout = 2 * time.Second

var (
	// antigravityMCPWakeMinVersion is the first agy that runs one MCP tool in the background
	// without a time limit. An older one would block the turn on wait_for_attention (ADR 028).
	antigravityMCPWakeMinVersion = [3]uint64{1, 6, 4}
	antigravityVersionPattern    = regexp.MustCompile(`\b([0-9]+)\.([0-9]+)\.([0-9]+)\b`)
)

// AntigravityMCPWakeSupport asks the installed agy for its version and reports whether it can run
// the background waiting tool. known is false when there is no agy, it doesn't answer in time, or
// its answer holds no version.
func AntigravityMCPWakeSupport(l Layout) (version [3]uint64, supported, known bool) {
	bin, err := l.Binary(Antigravity)
	if err != nil {
		return version, false, false
	}
	probe := l.CommandVersion
	if probe == nil {
		probe = CommandVersion
	}
	line, err := probe(context.Background(), bin, antigravityVersionTimeout)
	if err != nil {
		return version, false, false
	}
	parts := antigravityVersionPattern.FindStringSubmatch(line)
	if parts == nil {
		return version, false, false
	}
	for i := range version {
		n, err := strconv.ParseUint(parts[i+1], 10, 64)
		if err != nil {
			return [3]uint64{}, false, false
		}
		version[i] = n
	}
	for i, least := range antigravityMCPWakeMinVersion {
		if version[i] != least {
			return version, version[i] > least, true
		}
	}
	return version, true, true
}
