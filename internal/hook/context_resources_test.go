package hook

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// A session learns at its start which shared resources there are and who holds them (ADR 056).
func TestSessionTextNamesTheSharedResources(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{
		Handle: "ex_1",
		Resources: []hubclient.Resource{
			{Name: "home/browser-9222"},
			{Name: "home/heavy", Holder: "claude-home-snapper", ExpiresAt: "2026-12-28T14:00:59.5+01:00"},
			{Name: "laptop/heavy", Holder: "codex\nlaptop", ExpiresAt: "soon"},
		},
	})
	want := "Iris handle: ex_1.\n" +
		"Unread messages: 0.\n" +
		"Peers: none active.\n" +
		`Shared resources: home/browser-9222 (free), home/heavy (held by claude-home-snapper until 13:00 UTC), laptop/heavy (held by codex\u000alaptop). Claim one before you use it.` + "\n" +
		"Claims: none.\n" +
		contextTail
	if text != want {
		t.Fatalf("got:\n%s\nwant:\n%s", text, want)
	}
}

func TestSessionTextIsSilentWithoutSharedResources(t *testing.T) {
	if text := SessionText(hubclient.SessionResponse{Handle: "ex_1"}); strings.Contains(text, "resources") {
		t.Fatalf("%s", text)
	}
}

// The line names ten at most and counts the rest.
func TestSessionTextCountsTheSharedResourcesItLeavesOut(t *testing.T) {
	var many []hubclient.Resource
	for i := range 12 {
		many = append(many, hubclient.Resource{Name: fmt.Sprintf("home/r%02d", i)})
	}
	if text := SessionText(hubclient.SessionResponse{Handle: "ex_1", Resources: many[:10]}); !strings.Contains(text, ", home/r09 (free). Claim one") {
		t.Fatalf("ten: %s", text)
	}
	if text := SessionText(hubclient.SessionResponse{Handle: "ex_1", Resources: many}); !strings.Contains(text, ", home/r09 (free), and 2 more. Claim one") {
		t.Fatalf("twelve: %s", text)
	}
}

// Long names must not push out the peers, and a full list of peers must not push out the resources.
func TestSharedResourcesAndPeersLeaveEachOtherRoom(t *testing.T) {
	var held []hubclient.Resource
	for i := range 5 {
		held = append(held, hubclient.Resource{Name: fmt.Sprintf("home/%d%s", i, strings.Repeat("n", 58)), Holder: strings.Repeat("h", 60), ExpiresAt: "2026-12-28T13:00:00Z"})
	}
	var peers []hubclient.Peer
	for i := range 60 {
		peers = append(peers, hubclient.Peer{Name: fmt.Sprintf("claude-peer-%02d", i), Client: "claude", State: "active", Branch: "main"})
	}
	text := SessionText(hubclient.SessionResponse{Handle: "ex_1", Resources: held, Peers: peers})
	_, line, found := strings.Cut(text, "Shared resources: ")
	line, _, _ = strings.Cut(line, "\n")
	if !found || len(line) > resourcesLimit || !strings.HasSuffix(line, "), and 3 more. Claim one before you use it.") || strings.Count(line, "held by") != 2 {
		t.Fatalf("the resources: %q", line)
	}
	if len(text) > contextLimit || strings.Count(text, "- claude-peer-") < 10 || !strings.Contains(text, peersMore) || !strings.HasSuffix(text, contextTail) {
		t.Fatalf("the rest (%d bytes): %s", len(text), text)
	}

	// Not even one fits: no half line.
	text = SessionText(hubclient.SessionResponse{Handle: "ex_1", Resources: []hubclient.Resource{{Name: "home/heavy", Holder: strings.Repeat("h", resourcesLimit)}}})
	if strings.Contains(text, "Shared") || strings.Contains(text, "hhh") {
		t.Fatalf("a cut line: %s", text)
	}
}
