package hub

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestConsoleAndAgentPresenceRoutes(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	session := register(t, server, 1)
	agentID := session["agent"].(map[string]any)["id"].(string)
	_, cookie, csrf := routeConsoleAccount(t, h, "Presence operator", "operator")
	_, memberCookie, memberCSRF := routeConsoleAccount(t, h, "Presence member", "member")
	consoleRoute(t, h, server, memberCookie, memberCSRF, "POST", "/v1/ui/agents/"+agentID+"/presence", `{"label":"Nope","tone":"bell"}`, 403)
	out := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/agents/"+agentID+"/presence", `{"label":"  Ada  ","tone":"bell"}`, 200)
	raw, _ := json.Marshal(out)
	if out["saved"] != true || strings.Contains(string(raw), "Ada") {
		t.Fatalf("console presence echoed the label: %s", raw)
	}
	overview := consoleRoute(t, h, server, cookie, csrf, "GET", "/v1/ui/overview", "", 200)
	var saw bool
	for _, item := range overview["agents"].([]any) {
		agent := item.(map[string]any)
		if agent["id"] == agentID {
			saw = agent["label"] == "Ada" && agent["tone"] == "bell"
		}
	}
	if !saw {
		t.Fatal(overview["agents"])
	}
	body := authority(session)
	body["label"] = "ZebraLabel557"
	body["tone"] = "click"
	saved := request(t, server, "POST", "/v1/agents/presence", body, 200)
	if saved["saved"] != true || len(saved) != 1 {
		t.Fatal(saved)
	}
	peers := request(t, server, "GET", "/v1/agents?execution_id="+url.QueryEscape(session["execution_id"].(string))+"&repository_id="+url.QueryEscape(session["repository_id"].(string)), nil, 200)
	encoded, _ := json.Marshal(peers)
	if strings.Contains(string(encoded), "ZebraLabel557") {
		t.Fatalf("peers carried the label: %s", encoded)
	}
	consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/agents/"+agentID+"/presence", `{"extra":true}`, 400)
}
