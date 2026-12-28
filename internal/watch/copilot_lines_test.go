package watch

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The Copilot extension wakes its session for lines that match this pattern, and one that an older
// Iris installed has no other. So the monitor of Copilot keeps the words that it knows.
func TestTheCopilotExtensionKnowsEveryLine(t *testing.T) {
	source, err := os.ReadFile("../integrate/copilotextension/watcher.mjs")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`return /(\^Iris: .*)/\.test`).FindSubmatch(source)
	if found == nil {
		t.Fatal("the extension has no pattern for the monitor's lines")
	}
	known := regexp.MustCompile(string(found[1]))
	var out bytes.Buffer
	c := Coalescer{Output: &out, Window: time.Second, Paths: true}
	now := time.Now()
	for i, frame := range []struct {
		kind  string
		count int
	}{{"inbox_changed", 1}, {"inbox_changed", 2}, {"claim_available", 1}, {"claim_available", 3}} {
		if err := c.Add(now.Add(time.Duration(i)*time.Minute), frame.kind, frame.count); err != nil {
			t.Fatal(err)
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("lines: %q", lines)
	}
	for _, line := range lines {
		if !known.MatchString(line) {
			t.Errorf("the extension does not know %q", line)
		}
	}
}
