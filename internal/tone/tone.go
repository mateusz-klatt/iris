// Package tone holds the console tone names that an agent may choose (ADR 044). The hub
// stores a tone by name only, never as a URL or audio, and the console synthesises the sound.
// The hub's validator and the MCP tool schema both read this list, and a test keeps it equal,
// name for name and in order, to the tones web/src/notificationSound.ts defines. Migration 036
// carries the same names in its CHECK constraint.
package tone

import "slices"

var names = []string{
	"chime", "low", "high", "soft", "click", "double",
	"rising", "falling", "knock", "pulse", "bell", "sparkle",
}

// Names returns the tone names in their documented order. The caller owns the copy.
func Names() []string {
	return slices.Clone(names)
}

// Valid reports whether name is one of the tones.
func Valid(name string) bool {
	return slices.Contains(names, name)
}
