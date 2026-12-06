package config

import (
	"strings"
	"testing"
)

func TestValidHostID(t *testing.T) {
	for _, host := range []string{
		"Wsl-Demo", "wsl-demo", "東京", "unKnown", strings.Repeat("x", 255), strings.Repeat("é", 127) + "x",
	} {
		if !ValidHostID(host) {
			t.Errorf("rejected valid host ID %q", host)
		}
	}
	for _, host := range []string{
		"", strings.Repeat("é", 128), string([]byte{0xff}), "x\u2003y", "x\x00y", "x/y", "x\\y", "x:y",
		"operator", "OpErAtOr", "unknown", "UNKNOWN",
	} {
		if ValidHostID(host) {
			t.Errorf("accepted invalid host ID %q", host)
		}
	}
}
