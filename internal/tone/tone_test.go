package tone

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// names.json is the list both halves check against: this test holds the hub to it, and the
// console's test in web/src/notificationSound.test.ts holds the tones it can actually play to
// it, by their runtime keys. Names returns a copy the caller may change.
func TestNamesMatchTheSharedList(t *testing.T) {
	raw, err := os.ReadFile("names.json")
	if err != nil {
		t.Fatal(err)
	}
	var shared []string
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	names := Names()
	if len(names) == 0 || !slices.Equal(names, shared) {
		t.Fatalf("Names() %v != names.json %v", names, shared)
	}
	names[0] = "mutated"
	if !slices.Equal(Names(), shared) {
		t.Fatal("changing the returned slice changed the list")
	}
	for _, name := range shared {
		if !Valid(name) {
			t.Fatalf("Valid(%q) = false", name)
		}
	}
	for _, name := range []string{"", "Chime", " chime", "https://example.test/a.mp3", "mutated"} {
		if Valid(name) {
			t.Fatalf("Valid(%q) = true", name)
		}
	}
}
