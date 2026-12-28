package hook

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestSessionTextListsActivePeersAndCountsTheRest(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{
		Handle: "ex_1",
		Agent:  hubclient.Agent{Name: "claude-self"},
		Unread: 2,
		Attention: hubclient.Attention{
			Available: 3,
		},
		Peers: []hubclient.Peer{
			{Name: "claude-self", Client: "claude", State: "active", Branch: "mine"},
			{Name: "m-peer", Client: "claude", State: "active", Branch: "feature"},
			{Name: "antigravity-old", Client: "antigravity", State: "lost", Branch: "gone"},
			{Name: "a-peer", Client: "codex", State: "active"},
			{Name: "codex-done", Client: "codex", State: "ended", Branch: "rel"},
			{Name: "kimi-off", Client: "kimi", State: "offline"},
			{Name: "cursor-blank", Client: "cursor", State: ""},
		},
		Claims: []hubclient.Claim{{Path: "src/a.go", Holder: "codex-host", Origin: "auto"}},
	})
	want := "Iris handle: ex_1 (claude-self).\n" +
		"Unread messages: 2.\n" +
		"Claims you were refused that are free now: 3. Use the claims tool.\n" +
		"Peers:\n" +
		"- m-peer (claude, active, branch feature)\n" +
		"- a-peer (codex, active, branch -)\n" +
		"Inactive agents not shown: 4. Use the peers tool.\n" +
		"Claims:\n" +
		"- src/a.go held by codex-host (auto). The claim has no fixed expiry and may end if the holder stops renewing.\n" +
		contextTail
	if text != want {
		t.Fatalf("got:\n%s\nwant:\n%s", text, want)
	}
}

func TestSessionTextSaysWhenNoPeerIsActive(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{
		Handle: "ex_1",
		Agent:  hubclient.Agent{Name: "claude-self"},
		Peers: []hubclient.Peer{
			{Name: "claude-self", Client: "claude", State: "active", Branch: "mine"},
			{Name: "antigravity-1", Client: "antigravity", State: "lost"},
			{Name: "antigravity-2", Client: "antigravity", State: "ended"},
		},
	})
	want := "Iris handle: ex_1 (claude-self).\n" +
		"Unread messages: 0.\n" +
		"Peers: none active.\n" +
		"Inactive agents not shown: 2. Use the peers tool.\n" +
		"Claims: none.\n" +
		contextTail
	if text != want {
		t.Fatalf("got:\n%s\nwant:\n%s", text, want)
	}
}

func TestSessionTextSaysNoneActiveWhenTheRepositoryIsEmpty(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{Handle: "ex_1"})
	if !strings.Contains(text, "Peers: none active.\n") || strings.Contains(text, "Inactive agents") || strings.Contains(text, "Peers: none.\n") {
		t.Fatalf("%s", text)
	}
}

func TestSessionTextKeepsAnActivePeerWhenTheSessionHasNoName(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{
		Handle: "ex_1",
		Peers: []hubclient.Peer{
			{Name: "", Client: "claude", State: "active"},
			{Name: "idle-lost", Client: "codex", State: "lost"},
		},
	})
	if !strings.Contains(text, "-  (claude, active, branch -)\n") || strings.Contains(text, "idle-lost") {
		t.Fatalf("%s", text)
	}
	if !strings.Contains(text, "Inactive agents not shown: 1. Use the peers tool.\n") {
		t.Fatalf("%s", text)
	}
}

func TestSessionTextTruncatesActivePeersInsideTheContextBudget(t *testing.T) {
	s := hubclient.SessionResponse{
		Handle: "ex_1",
		Agent:  hubclient.Agent{Name: "claude-self"},
		Unread: 4,
	}
	s.Peers = append(s.Peers, hubclient.Peer{Name: "claude-self", Client: "claude", State: "active", Branch: "mine"})
	for i := 0; i < 57; i++ {
		s.Peers = append(s.Peers, hubclient.Peer{
			Name: fmt.Sprintf("idle-%02d", i), Client: "antigravity", State: "lost", Branch: "old",
		})
	}
	var active []hubclient.Peer
	for i := 0; i < 40; i++ {
		p := hubclient.Peer{
			Name: fmt.Sprintf("live-%02d-%s", i, strings.Repeat("n", 50)), Client: "claude", State: "active", Branch: "feature",
		}
		active = append(active, p)
		s.Peers = append(s.Peers, p)
	}
	for i := 1; i < len(s.Peers); i++ {
		if s.Peers[i-1].Name > s.Peers[i].Name {
			t.Fatalf("peer %q sorts after %q; the hub orders by name", s.Peers[i-1].Name, s.Peers[i].Name)
		}
	}
	// Lost names sort before the active ones. With this session's own row they
	// fill the budget the old list gave every peer, which is what hid active seats.
	head := "Iris handle: ex_1 (claude-self).\n" + "Unread messages: 4.\n"
	oldBudget := contextLimit - len(head) - len(contextTail)
	used := len(peersHeader)
	reached := false
	for _, p := range s.Peers {
		line := peerLines([]hubclient.Peer{p})[0]
		if used+len(line) > oldBudget {
			break
		}
		used += len(line)
		if p.State == "active" && p.Name != s.Agent.Name {
			reached = true
		}
	}
	if reached || used+len(peerLines(active[:1])[0]) <= oldBudget {
		t.Fatalf("old budget %d used %d still reaches an active peer", oldBudget, used)
	}
	text := SessionText(s)
	if len(text) > contextLimit || !strings.HasSuffix(text, contextTail) {
		t.Fatalf("len %d suffix %v", len(text), strings.HasSuffix(text, contextTail))
	}
	if !strings.Contains(text, "Iris handle: ex_1 (claude-self).") || !strings.Contains(text, "Unread messages: 4.\n") {
		t.Fatalf("%s", text)
	}
	if strings.Contains(text, "- claude-self (") || strings.Contains(text, "idle-00") || strings.Contains(text, "Peers: none") {
		t.Fatalf("filtered peers leaked:\n%s", text)
	}
	const more = "Peers: more not shown.\n"
	const count = "Inactive agents not shown: 57. Use the peers tool.\n"
	if strings.Count(text, more) != 1 || strings.Count(text, count) != 1 {
		t.Fatalf("truncation lines:\n%s", text)
	}
	if strings.Index(text, more) > strings.Index(text, count) || strings.Index(text, count) > strings.Index(text, contextTail) {
		t.Fatalf("order:\n%s", text)
	}
	shown := shownPeerLines(text)
	want := peerLines(active)
	if len(shown) == 0 || len(shown) >= len(want) || !strings.Contains(text, want[0]) {
		t.Fatalf("active peer missing after lost peers filled the old budget: shown %d of %d\n%s", len(shown), len(want), text)
	}
	for i, line := range shown {
		if line+"\n" != want[i] {
			t.Fatalf("peer %d %q want %q", i, line, want[i])
		}
	}
	if strings.Contains(text, "live-39-") {
		t.Fatalf("a peer past the budget was listed:\n%s", text)
	}
}

func TestSessionTextFitsEveryActivePeerWithoutAnInactiveCount(t *testing.T) {
	text := SessionText(hubclient.SessionResponse{
		Handle: "ex_1",
		Agent:  hubclient.Agent{Name: "claude-self"},
		Peers: []hubclient.Peer{
			{Name: "claude-self", Client: "claude", State: "active"},
			{Name: "b-peer", Client: "codex", State: "active", Branch: "main"},
			{Name: "a-peer", Client: "claude", State: "active", Branch: "other"},
		},
	})
	want := "Peers:\n" +
		"- b-peer (codex, active, branch main)\n" +
		"- a-peer (claude, active, branch other)\n"
	if !strings.Contains(text, want) || strings.Contains(text, "Inactive agents") || strings.Contains(text, "more not shown") || strings.Contains(text, "- claude-self (") {
		t.Fatalf("%s", text)
	}
}

func TestWritePeersKeepsTheCountAndTheTruncationLineInsideTheBudget(t *testing.T) {
	s := hubclient.SessionResponse{Agent: hubclient.Agent{Name: "self"}}
	s.Peers = []hubclient.Peer{
		{Name: "self", Client: "claude", State: "active"},
		{Name: "one", Client: "claude", State: "active", Branch: "a"},
		{Name: "two", Client: "claude", State: "active", Branch: "b"},
		{Name: "gone", Client: "antigravity", State: "lost"},
		{Name: "done", Client: "codex", State: "ended"},
	}
	active, inactive := activePeers(s)
	if inactive != 2 || len(active) != 2 || active[0].Name != "one" || active[1].Name != "two" {
		t.Fatalf("active %v inactive %d", active, inactive)
	}
	lines := peerLines(active)
	notice := "Inactive agents not shown: 2. Use the peers tool.\n"
	// Header, the first peer, the truncation line and the count. The second peer does not fit.
	budget := len(peersHeader) + len(lines[0]) + len(peersMore) + len(notice)
	got, left := renderPeers(s, budget)
	want := peersHeader + lines[0] + peersMore + notice
	if got != want || left != 0 || len(got) > budget {
		t.Fatalf("left %d got %q", left, got)
	}
	// 23 bytes left after the count: no row fits, so the truncation line stands alone.
	alone := len(peersMore) + len(notice)
	got, left = renderPeers(s, alone)
	want = peersMore + notice
	if got != want || left != 0 {
		t.Fatalf("left %d got %q", left, got)
	}
	// 29 bytes left after the count: one byte short of the header plus the line.
	window := len(peersHeader) + len(peersMore) - 1 + len(notice)
	got, left = renderPeers(s, window)
	want = peersMore + notice
	if got != want || left != len(peersHeader)-1 {
		t.Fatalf("left %d got %q", left, got)
	}
	// The first peer fits beside the header, but not after the truncation line is
	// reserved. The line stands alone: an empty header would spend the bytes left.
	giveWay := len(peersHeader) + len(lines[0]) + len(notice)
	got, left = renderPeers(s, giveWay)
	want = peersMore + notice
	if got != want || left != len(peersHeader)+len(lines[0])-len(peersMore) || strings.Contains(got, lines[0]) || strings.Contains(got, "Peers:\n") {
		t.Fatalf("left %d got %q", left, got)
	}
	// Nothing is written when the header itself does not fit. The count still is, when it fits.
	headerShort := len(notice) + len(peersHeader) - 1
	got, left = renderPeers(s, headerShort)
	if got != notice || left != headerShort-len(notice) {
		t.Fatalf("left %d got %q", left, got)
	}
}

func TestWritePeersOmitsACountItCannotStateWhole(t *testing.T) {
	s := hubclient.SessionResponse{Agent: hubclient.Agent{Name: "self"}}
	s.Peers = []hubclient.Peer{
		{Name: "one", Client: "claude", State: "active", Branch: "a"},
		{Name: "gone", Client: "antigravity", State: "lost"},
	}
	notice := "Inactive agents not shown: 1. Use the peers tool.\n"
	line := peerLines([]hubclient.Peer{s.Peers[0]})[0]
	// One byte short of the count: the number is not cut, and the peer still fits.
	budget := len(notice) - 1
	if len(peersHeader)+len(line) > budget {
		t.Fatalf("fixture peer does not fit in %d", budget)
	}
	got, left := renderPeers(s, budget)
	if strings.Contains(got, "Inactive") || strings.Contains(got, "not shown:") || !strings.Contains(got, line) {
		t.Fatalf("left %d got %q", left, got)
	}
	if len(got)+left != budget || left < 0 {
		t.Fatalf("account left %d wrote %d budget %d", left, len(got), budget)
	}
}

func TestWritePeersGivesNoneActivePriorityOverTheInactiveCount(t *testing.T) {
	onlyIdle := hubclient.SessionResponse{Peers: []hubclient.Peer{{Name: "gone", State: "lost"}}}
	notice := "Inactive agents not shown: 1. Use the peers tool.\n"
	if len(peersNoneActive) != 20 || len(notice) <= len(peersNoneActive) {
		t.Fatalf("empty %d count %d", len(peersNoneActive), len(notice))
	}
	// One byte short of "Peers: none active.": nothing, and the count is not cut.
	got, left := renderPeers(onlyIdle, len(peersNoneActive)-1)
	if got != "" || left != len(peersNoneActive)-1 || strings.Contains(got, "Inactive") {
		t.Fatalf("left %d got %q", left, got)
	}
	// The empty-state line fits exactly. The count does not.
	got, left = renderPeers(onlyIdle, len(peersNoneActive))
	if got != peersNoneActive || left != 0 {
		t.Fatalf("left %d got %q", left, got)
	}
	// The count fits alone. Reserving it used to suppress the empty-state line.
	got, left = renderPeers(onlyIdle, len(notice))
	if got != peersNoneActive || strings.Contains(got, "Inactive") || left != len(notice)-len(peersNoneActive) {
		t.Fatalf("left %d got %q", left, got)
	}
	// One byte short of the count, with the empty state already preferred: same line, no cut number.
	got, left = renderPeers(onlyIdle, len(notice)-1)
	if got != peersNoneActive || strings.Contains(got, "Inactive") || left != len(notice)-1-len(peersNoneActive) {
		t.Fatalf("left %d got %q", left, got)
	}
	// One byte short of both lines: the empty state stays, and the count is omitted whole.
	bothShort := len(peersNoneActive) + len(notice) - 1
	got, left = renderPeers(onlyIdle, bothShort)
	if got != peersNoneActive || strings.Contains(got, "Inactive") || left != len(notice)-1 {
		t.Fatalf("left %d got %q", left, got)
	}
	got, left = renderPeers(onlyIdle, len(peersNoneActive)+len(notice))
	if got != peersNoneActive+notice || left != 0 {
		t.Fatalf("left %d got %q", left, got)
	}
	// No inactive agents, and no room for "none active".
	got, left = renderPeers(hubclient.SessionResponse{}, len(peersNoneActive)-1)
	if got != "" || left != len(peersNoneActive)-1 {
		t.Fatalf("left %d got %q", left, got)
	}
}

func TestWritePeersUsesTheTruncationLineWhenNoPeerRowFits(t *testing.T) {
	s := hubclient.SessionResponse{Peers: []hubclient.Peer{
		{Name: "one", Client: "c", State: "active"},
		{Name: "two", Client: "c", State: "active"},
	}}
	lines := peerLines(s.Peers)
	// The truncation line is 23 bytes and the header is 7, so 23–29 is where the
	// line fits and "Peers:" plus that line does not.
	if len(peersHeader) != 7 || len(peersMore) != 23 {
		t.Fatalf("header %d truncation %d", len(peersHeader), len(peersMore))
	}
	shortest := peerLines([]hubclient.Peer{{State: "active"}})[0]
	if len(shortest) < len(peersMore) || len(lines[0]) < len(peersMore) || len(lines[1]) < len(peersMore) {
		t.Fatalf("shortest %d rows %d %d truncation %d", len(shortest), len(lines[0]), len(lines[1]), len(peersMore))
	}
	// Nothing fits: not the header, and not the truncation line.
	got, left := renderPeers(s, 0)
	if got != "" || left != 0 {
		t.Fatalf("left %d got %q", left, got)
	}
	got, left = renderPeers(s, len(peersHeader)-1)
	if got != "" || left != len(peersHeader)-1 {
		t.Fatalf("left %d got %q", left, got)
	}
	// The header fits. The truncation line does not, and neither does a row.
	got, left = renderPeers(s, len(peersHeader))
	if got != peersHeader || left != 0 {
		t.Fatalf("left %d got %q", left, got)
	}
	got, left = renderPeers(s, len(peersMore)-1)
	if got != peersHeader || left != len(peersMore)-1-len(peersHeader) || strings.Contains(got, "more not shown") {
		t.Fatalf("left %d got %q", left, got)
	}
	// 23 bytes: the truncation line fits exactly, and stands alone.
	got, left = renderPeers(s, len(peersMore))
	if got != peersMore || left != 0 || strings.Contains(got, "one") {
		t.Fatalf("left %d got %q", left, got)
	}
	// 29 bytes: one byte short of the header plus the truncation line.
	budget := len(peersHeader) + len(peersMore) - 1
	got, left = renderPeers(s, budget)
	if got != peersMore || left != budget-len(peersMore) || strings.Contains(got, lines[0]) {
		t.Fatalf("left %d got %q", left, got)
	}
	// Header and truncation line both fit. No peer row does, so the line stays alone.
	budget = len(peersHeader) + len(peersMore)
	if len(peersHeader)+len(lines[0]) <= budget {
		t.Fatalf("fixture row fits in %d", budget)
	}
	got, left = renderPeers(s, budget)
	if got != peersMore || left != len(peersHeader) {
		t.Fatalf("left %d got %q", left, got)
	}
	// One byte short of a row beside the header.
	budget = len(peersHeader) + len(lines[0]) - 1
	got, left = renderPeers(s, budget)
	if got != peersMore || left != budget-len(peersMore) || strings.Contains(got, "one") {
		t.Fatalf("left %d got %q", left, got)
	}
	// The row fits beside the header, but not after the truncation line is reserved, so the line stands alone.
	budget = len(peersHeader) + len(lines[0])
	got, left = renderPeers(s, budget)
	if got != peersMore || left != budget-len(peersMore) || strings.Contains(got, "Peers:\n") || strings.Contains(got, "one") {
		t.Fatalf("left %d got %q", left, got)
	}
	// The row and the truncation line fit. The next row does not.
	budget = len(peersHeader) + len(lines[0]) + len(peersMore)
	got, left = renderPeers(s, budget)
	if got != peersHeader+lines[0]+peersMore || left != 0 || strings.Contains(got, lines[1]) {
		t.Fatalf("left %d got %q", left, got)
	}
}

func TestWritePeersDropsTheHeaderWhenFortyBytesHoldAThirtyThreeByteRow(t *testing.T) {
	// 40 bytes left and a 33-byte first row: the row fits beside "Peers:" and
	// not beside that header plus the truncation line. The line stands alone
	// and leaves 17 bytes. An empty header would leave 10.
	row := hubclient.Peer{Name: "peerx", Client: "cx", State: "active", Branch: "brx"}
	s := hubclient.SessionResponse{Peers: []hubclient.Peer{
		row,
		{Name: "two", Client: "c", State: "active"},
	}}
	line := peerLines([]hubclient.Peer{row})[0]
	if len(line) != 33 || len(peersHeader)+len(line) != 40 || len(peersMore) != 23 {
		t.Fatalf("row %d header+row %d truncation %d", len(line), len(peersHeader)+len(line), len(peersMore))
	}
	if len(line) <= 40-len(peersHeader)-len(peersMore) {
		t.Fatalf("row still fits after the truncation line is reserved")
	}
	got, left := renderPeers(s, 40)
	if got != peersMore || left != 17 || strings.Contains(got, "Peers:\n") || strings.Contains(got, line) {
		t.Fatalf("left %d got %q", left, got)
	}
}

func TestWritePeersNeverExceedsTheBudget(t *testing.T) {
	s := hubclient.SessionResponse{Agent: hubclient.Agent{Name: "self"}}
	s.Peers = append(s.Peers, hubclient.Peer{Name: "self", Client: "claude", State: "active", Branch: "mine"})
	s.Peers = append(s.Peers, hubclient.Peer{Name: "m-peer", Client: "claude", State: "active", Branch: "feature"})
	s.Peers = append(s.Peers, hubclient.Peer{Name: "a-peer", Client: "codex", State: "active"})
	s.Peers = append(s.Peers, hubclient.Peer{Name: strings.Repeat("z", 80), Client: "claude", State: "active", Branch: "long"})
	for _, state := range []string{"lost", "ended", "offline", "Active", ""} {
		s.Peers = append(s.Peers, hubclient.Peer{Name: "idle-" + state, Client: "x", State: state})
	}
	active, inactive := activePeers(s)
	if inactive != 5 || len(active) != 3 || active[0].Name != "m-peer" || active[1].Name != "a-peer" {
		t.Fatalf("active %#v inactive %d", active, inactive)
	}
	notice := "Inactive agents not shown: 5. Use the peers tool.\n"
	wantLines := peerLines(active)
	for budget := 0; budget <= 800; budget++ {
		got, left := renderPeers(s, budget)
		if len(got)+left != budget || left < 0 || len(got) > budget {
			t.Fatalf("budget %d left %d wrote %d", budget, left, len(got))
		}
		if budget >= len(notice) {
			if !strings.Contains(got, notice) {
				t.Fatalf("budget %d dropped the count: %q", budget, got)
			}
		} else if strings.Contains(got, "Inactive") {
			t.Fatalf("budget %d cut the count: %q", budget, got)
		}
		for _, p := range s.Peers {
			if p.State == "active" && p.Name != "self" {
				continue
			}
			if p.Name != "" && strings.Contains(got, p.Name) {
				t.Fatalf("budget %d listed %s: %q", budget, p.Name, got)
			}
		}
		shown := shownPeerLines(got)
		for i, line := range shown {
			if line+"\n" != wantLines[i] {
				t.Fatalf("budget %d peer %d %q", budget, i, line)
			}
		}
		if strings.Contains(got, "more not shown") && !strings.Contains(got, peersMore) {
			t.Fatalf("budget %d cut the truncation line: %q", budget, got)
		}
	}
	got, _ := renderPeers(s, 800)
	for _, line := range wantLines {
		if !strings.Contains(got, line) {
			t.Fatalf("a fitting peer was omitted: %q\n%s", line, got)
		}
	}
	if strings.Contains(got, "more not shown") {
		t.Fatalf("everything fit and was still truncated:\n%s", got)
	}
}

func renderPeers(s hubclient.SessionResponse, budget int) (string, int) {
	var b strings.Builder
	left := budget
	writePeers(&b, &left, s)
	return b.String(), left
}

func shownPeerLines(text string) []string {
	i := strings.Index(text, peersHeader)
	if i < 0 {
		return nil
	}
	var lines []string
	for _, line := range strings.Split(text[i+len(peersHeader):], "\n") {
		if !strings.HasPrefix(line, "- ") {
			break
		}
		lines = append(lines, line)
	}
	return lines
}
