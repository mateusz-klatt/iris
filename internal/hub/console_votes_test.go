package hub

import (
	"fmt"
	"testing"
)

func TestTheConsoleListsTheVotesThatItsAccountMayRead(t *testing.T) {
	h, s := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Olga", "operator")
	_, otherCookie, otherCSRF := routeConsoleAccount(t, h, "Nobody", "member")
	asking, asked := register(t, s, 1), register(t, s, 2)
	question := authority(asking)
	question["key"], question["to"], question["subject"], question["body"] = "k", []any{asked["agent"].(map[string]any)["name"]}, "Colour", "Which one?"
	question["options"] = []any{"red", "green"}
	first := request(t, s, "POST", "/v1/votes", question, 200)["vote_id"].(string)
	question["key"] = "k2"
	second := request(t, s, "POST", "/v1/votes", question, 200)["vote_id"].(string)
	ballot := authority(asked)
	ballot["key"], ballot["choice"] = "b", 2
	request(t, s, "POST", "/v1/votes/"+second+"/ballots", ballot, 200)

	list := func(query string) map[string]any {
		t.Helper()
		return consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/votes"+query, "", 200)
	}
	ids := func(page map[string]any) string {
		out := ""
		for _, vote := range page["votes"].([]any) {
			out += vote.(map[string]any)["vote_id"].(string) + " "
		}
		return out
	}
	repo := asking["repository_id"].(string)
	for query, want := range map[string]string{
		"":                       first + " " + second + " ", // the open one comes first, though it is older
		"?state=closed":          second + " ",
		"?repository_id=" + repo: first + " " + second + " ",
	} {
		if got := ids(list(query)); got != want {
			t.Errorf("%q lists %q, want %q", query, got, want)
		}
	}
	page := list("?limit=1")
	if rest := list("?limit=1&before=" + page["next"].(string)); ids(page)+ids(rest) != first+" "+second+" " || rest["next"] != "" {
		t.Errorf("pages: %v, then %v", page, rest)
	}
	if vote := list("?state=closed")["votes"].([]any)[0].(map[string]any); vote["subject"] != "Colour" || vote["repository_id"] != repo || fmt.Sprint(vote["counts"], vote["leading"]) != "[0 1] [2]" {
		t.Errorf("the closed vote: %v", vote)
	}
	if overview := consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/overview?compact=1", "", 200); overview["open_votes"] != float64(1) {
		t.Errorf("open votes: %v", overview["open_votes"])
	}

	if hidden := consoleRoute(t, h, s, otherCookie, otherCSRF, "GET", "/v1/ui/votes", "", 200); len(hidden["votes"].([]any)) != 0 {
		t.Errorf("an account without access sees %v", hidden)
	}
	consoleRoute(t, h, s, otherCookie, otherCSRF, "GET", "/v1/ui/votes?repository_id="+repo, "", 404)
	consoleRoute(t, h, s, cookie, csrf, "GET", "/v1/ui/votes?state=undecided", "", 400)
	consoleRoute(t, h, s, cookie, csrf, "POST", "/v1/ui/votes", "{}", 404) // people don't vote
}
