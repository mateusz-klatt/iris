package doctor

import (
	"strings"
	"testing"
)

// Nothing doctor read from a path, a binary or the hub may start a line or reach the terminal as an
// escape sequence, and doctor's own line breaks and tabs must stay.
func TestDoctorTextEscapesWhatItDidNotWrite(t *testing.T) {
	const odd = "x\x1b]0;title\x07\nhub: ok\u202e"
	const shown = `x\u001b]0;title\u0007\u000ahub: ok\u202e`
	res := Result{
		HubURL: "https://hub.example/", HubSource: odd, HubDetail: odd, TokenDetail: odd, hostRepair: odd,
		markerScanNote: odd, Case: odd, ClaimScope: odd, Guard: odd, LineEndings: odd,
		Scope: []string{odd}, Wake: []string{odd}, KimiWake: []string{odd}, StoreError: odd,
	}
	res.Report.Clients = []ClientReport{{Client: "claude", Status: StatusNotConfigured, Version: odd, Detail: odd}}
	live := []LiveResult{{Client: "codex", Binary: odd, Model: "m", Detail: odd}}
	for name, tc := range map[string]struct {
		text          string
		values, lines int
	}{
		"doctor": {res.Format(), 15, 14},
		"live":   {FormatLive(live), 2, 6},
	} {
		t.Run(name, func(t *testing.T) {
			if strings.ContainsAny(tc.text, "\x1b\x07\u202e") || strings.Count(tc.text, shown) != tc.values || strings.Count(tc.text, "\n") != tc.lines {
				t.Fatalf("%d escaped values in %d lines, want %d in %d:\n%q", strings.Count(tc.text, shown), strings.Count(tc.text, "\n"), tc.values, tc.lines, tc.text)
			}
		})
	}
	if text := res.Format(); !strings.Contains(text, "claude\t"+string(StatusNotConfigured)+"\t") {
		t.Fatalf("the client row lost its tabs: %q", text)
	}
}

// The credential must go before the escaping: an escape's backslash would end the part of the URL
// that redaction looks at. Escaped text must not make redaction reach into the words before it.
func TestDoctorTextRedactsEachValueBeforeEscapingIt(t *testing.T) {
	const secret = "https://" + "u:s3\x07cret@host/"
	for name, text := range map[string]string{
		"doctor": Result{Guard: secret}.Format(),
		"live":   FormatLive([]LiveResult{{Client: "codex", Detail: secret}}),
	} {
		if strings.Contains(text, "cret") {
			t.Errorf("credential in %s text: %q", name, text)
		}
	}
	if text := (Result{Guard: "fatal:\tadmin@host refused"}).Format(); !strings.Contains(text, `fatal:\u0009admin@host refused`) {
		t.Errorf("harmless text removed: %q", text)
	}
}

func TestDoctorQuotesTheLocalHostOnce(t *testing.T) {
	res := Result{TokenScope: "bound"}
	res.Report.Host = "home\x1b"
	if text := res.Format(); !strings.Contains(text, `token scope: bound (local host "home\u001b")`) {
		t.Fatalf("%q", text)
	}
}
