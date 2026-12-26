package integrate

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

// CursorVersionTimeout bounds the --version probe used to tell genuine Cursor CLI
// from unified Grok Build (ADR 042).
const CursorVersionTimeout = 2 * time.Second

// UnifiedGrokVersion reports whether the first line of a --version response identifies
// unified Grok Build rather than genuine Cursor CLI (ADR 042).
func UnifiedGrokVersion(line string) bool {
	return strings.HasPrefix(line, "grok ") || strings.Contains(line, "[unified]")
}

// CommandVersion runs bin --version within limit and returns its trimmed first line.
// Stdin is closed immediately so an interactive launcher cannot block.
func CommandVersion(ctx context.Context, bin string, limit time.Duration) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "--version")
	cmd.Stdin = bytes.NewReader(nil)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if cctx.Err() != nil {
		return "", cctx.Err()
	}
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(out))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	return line, nil
}

// CursorReplacement describes a Cursor CLI launcher that now runs unified Grok Build (ADR 042).
type CursorReplacement struct {
	Binary  string
	Version string
}

// CursorUnifiedGrok checks whether the resolved Cursor binary reports unified Grok Build
// via a bounded --version probe (ADR 042). Missing binaries, timeouts, and non-Grok banners
// return ok=false so legacy Cursor CLI and unmeasured Cursor IDE setups keep working.
func (l Layout) CursorUnifiedGrok(ctx context.Context) (CursorReplacement, bool) {
	bin, err := l.Binary(Cursor)
	if err != nil {
		return CursorReplacement{}, false
	}
	probe := l.CommandVersion
	if probe == nil {
		probe = CommandVersion
	}
	version, err := probe(ctx, bin, CursorVersionTimeout)
	if err != nil || !UnifiedGrokVersion(version) {
		return CursorReplacement{}, false
	}
	return CursorReplacement{Binary: bin, Version: version}, true
}
