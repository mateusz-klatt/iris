package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// A trusted issuance fixture isolates routing and authorization from the password
// tests. Only the digest reaches SQLite; browser requests still use the raw cookie.
func routeConsoleAccount(t *testing.T, h *Hub, username, role string) (store.ConsoleAccount, *http.Cookie, string) {
	t.Helper()
	a, err := h.store.CreateConsoleAccount(context.Background(), store.ConsoleAccountInput{Username: username, PasswordHash: dummyConsoleHash, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	token := secret()
	if _, err = h.store.IssueConsoleSession(context.Background(), a, h.console.mac("session", token)); err != nil {
		t.Fatal(err)
	}
	return a, &http.Cookie{Name: consoleCookieName, Value: token}, h.console.csrf("session-csrf", token)
}

func consoleRoute(t *testing.T, h *Hub, server *httptest.Server, cookie *http.Cookie, csrf, method, path, body string, status int) map[string]any {
	t.Helper()
	r := httptest.NewRequest(method, server.URL+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Origin", server.URL)
	r.Header.Set("X-Iris-CSRF", csrf)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("console route %s %s: status %d, wanted %d", method, path, w.Code, status)
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal("console route did not return JSON", err)
	}
	return out
}

func TestConsoleProfileAndAccessRoutesRespectCurrentAccountAndRevisions(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	operator, ownerCookie, ownerCSRF := routeConsoleAccount(t, h, "Operator", "operator")
	member, memberCookie, memberCSRF := routeConsoleAccount(t, h, "Member", "member")
	profile := `{"edit_revision":1,"display_name":"New display","ui_locale":"pl","correspondence_locale":"de"}`
	out := consoleRoute(t, h, server, memberCookie, memberCSRF, "PATCH", "/v1/ui/profile", profile, 200)
	account := out["account"].(map[string]any)
	if account["id"] != member.ID || account["display_name"] != "New display" || account["ui_locale"] != "pl" || account["edit_revision"] != float64(2) {
		t.Fatal("profile update lost self attribution or revision")
	}
	consoleRoute(t, h, server, memberCookie, memberCSRF, "PATCH", "/v1/ui/profile", profile, 409)
	consoleRoute(t, h, server, memberCookie, memberCSRF, "PATCH", "/v1/ui/profile", `{"edit_revision":2,"ui_locale":"unsupported"}`, 400)
	consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/session", "", 200)
	consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/accounts", "", 403)
	accounts := consoleRoute(t, h, server, ownerCookie, ownerCSRF, "GET", "/v1/ui/accounts", "", 200)["accounts"].([]any)
	if len(accounts) != 2 {
		t.Fatal("operator account list missing records")
	}
	for _, item := range accounts {
		entry := item.(map[string]any)
		if entry["password_hash"] != nil || entry["login_key"] != nil {
			t.Fatal("account list exposed credential material")
		}
	}
	path := "/v1/ui/accounts/" + member.ID + "/access"
	access := `{"edit_revision":2,"role":"member","disabled":false,"grants":[]}`
	consoleRoute(t, h, server, memberCookie, memberCSRF, "PUT", path, access, 403)
	out = consoleRoute(t, h, server, ownerCookie, ownerCSRF, "PUT", path, access, 200)
	if out["account"].(map[string]any)["auth_version"] != float64(member.AuthVersion+1) {
		t.Fatal("access route did not revoke sessions")
	}
	consoleRoute(t, h, server, memberCookie, memberCSRF, "GET", "/v1/ui/session", "", 401)
	consoleRoute(t, h, server, ownerCookie, ownerCSRF, "PUT", path, access, 409)
	consoleRoute(t, h, server, ownerCookie, ownerCSRF, "PUT", "/v1/ui/accounts/"+operator.ID+"/access", `{"edit_revision":1,"role":"none","grants":[]}`, 409)
}

func TestConsoleObjectRoutingUsesPathIDsAndReturnsOperationResults(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	session := register(t, server, 1)
	agent := session["agent"].(map[string]any)
	body := `{"key":"route-retry","to":["` + agent["id"].(string) + `"],"subject":"route subject","body":"route body"}`
	sent := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/messages", body, 200)
	message := sent["message_id"].(string)
	thread := sent["thread_id"].(string)
	for _, path := range []string{"/v1/ui/overview", "/v1/ui/deliveries", "/v1/ui/threads?q=route&agent=" + agent["id"].(string), "/v1/ui/threads/" + thread, "/v1/ui/messages/" + message + "/status", "/v1/ui/doctor"} {
		consoleRoute(t, h, server, cookie, csrf, "GET", path, "", 200)
	}
	if replay := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/messages", body, 200); replay["message_id"] != message {
		t.Fatal("HTTP retry lost its accepted message")
	}
	refused := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read", `{"key":"forged-body-id"}`, 400)
	refusal := refused["error"].(map[string]any)
	if refusal["code"] != "bad_request" || !strings.Contains(refusal["message"].(string), "reload the console") {
		t.Fatal("missing watermark", refused)
	}
	read := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read", `{"key":"forged-body-id","last_message_id":"`+message+`"}`, 200)
	if read["read"] != float64(0) {
		t.Fatal("opening sent mail acknowledged unrelated deliveries")
	}
	// The path is the watermark. A body without last_message_id must not become a whole-thread read.
	// v0.1.13's read is exactly three segments ending in "read"; this fourth segment is unknown there.
	marked := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read/"+message, `{"key":"forged-body-id"}`, 200)
	if marked["read"] != float64(0) {
		t.Fatal("path watermark acknowledged unrelated deliveries", marked)
	}
	watermark := strings.Split(strings.TrimPrefix("/v1/ui/threads/"+thread+"/read/"+message, "/v1/ui/"), "/")
	if len(watermark) == 3 && watermark[0] == "threads" && watermark[2] == "read" {
		t.Fatal("watermark path is the v0.1.13 read route")
	}
	missing := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read/ms_missing", `{}`, 404)
	if missing["error"].(map[string]any)["code"] != "not_found" {
		t.Fatal("unknown path watermark", missing)
	}
	// An empty path segment is not the watermark route, so a body watermark never stands in for it.
	empty := consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/threads/"+thread+"/read/", `{"last_message_id":"`+message+`"}`, 404)
	if empty["error"].(map[string]any)["code"] != "not_found" {
		t.Fatal("empty path watermark was accepted", empty)
	}
	claimBody := authority(session)
	claimBody["key"], claimBody["path"], claimBody["kind"] = "route-claim", "file.go", "exact"
	claim := request(t, server, "POST", "/v1/claims", claimBody, 200)
	fence := strconv.FormatInt(int64(claim["fence"].(float64)), 10)
	consoleRoute(t, h, server, cookie, csrf, "POST", "/v1/ui/claims/"+fence+"/revoke", `{}`, 200)
	consoleRoute(t, h, server, cookie, csrf, "GET", "/v1/ui/messages/unknown/status", "", 404)
}

// Two repositories are merged while the console shows a thread. The read names the message that
// was on the screen, and the one the merge added stays unread. A console opened before the hub
// took names sends only the watermark, which marks everything up to it, as before.
func TestConsoleReadMarksOnlyTheMessagesItNames(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	into := register(t, server, 1)["repository_id"].(string)
	source := request(t, server, "POST", "/v1/sessions", map[string]any{"client": "codex", "session_id": "source", "host": "host", "cwd": "/source", "worktree": "/source", "remote_url": "https://example.com/source.git", "root_commit": "source", "source": "hook"}, 200)
	send := func(key, replyTo, to string) string {
		message := authority(source)
		message["key"], message["reply_to"], message["to"], message["subject"], message["body"] = key, replyTo, []string{to}, key, key
		return request(t, server, "POST", "/v1/messages", message, 200)["message_id"].(string)
	}
	thread := send("to the source's operator", "", "human")
	shown := send("to the destination's operator", thread, "human:"+into)
	detail := consoleRoute(t, h, server, cookie, csrf, "GET", "/v1/ui/threads/"+thread+"?repository_id="+into, "", 200)
	if messages := detail["messages"].([]any); len(messages) != 1 || messages[0].(map[string]any)["id"] != shown || detail["high_water_message_id"] != shown {
		t.Fatalf("the destination shows %v, want only %s", detail, shown)
	}
	request(t, server, "POST", "/v1/admin/merge", map[string]any{"from_repository_id": source["repository_id"], "into_repository_id": into}, 200)

	path := "/v1/ui/threads/" + thread + "/read/" + shown
	for _, step := range []struct {
		name, body string
		status     int
		read       any
	}{
		{"the message shown", `{"repository_id":"` + into + `","message_ids":["` + shown + `"]}`, 200, 1.0},
		{"the same again", `{"repository_id":"` + into + `","message_ids":["` + shown + `"]}`, 200, 0.0},
		{"a list that names nothing", `{"repository_id":"` + into + `","message_ids":[]}`, 400, nil},
		{"an older console", `{"repository_id":"` + into + `","last_message_id":"` + shown + `"}`, 200, 1.0},
	} {
		if out := consoleRoute(t, h, server, cookie, csrf, "POST", path, step.body, step.status); out["read"] != step.read {
			t.Fatalf("%s: %v, want %v marked", step.name, out, step.read)
		}
	}
}

func TestConsoleRouteInputFailuresCannotFallThroughToLegacyAuthority(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{"PATCH", "/v1/ui/profile", `{`, 400},
		{"PATCH", "/v1/ui/profile", `{} {}`, 400},
		{"PATCH", "/v1/ui/profile", `{"role":"operator"}`, 400},
		{"PUT", "/v1/ui/accounts/unknown/access", `{`, 400},
		{"PUT", "/v1/ui/accounts/unknown/access", `{"role":"member","grants":[{"repository_id":"missing","mode":"ro"}]}`, 404},
		{"POST", "/v1/ui/claims/not-a-fence/revoke", `{}`, 400},
		{"POST", "/v1/ui/messages", `{`, 400},
		{"GET", "/v1/ui/threads?limit=bad", "", 400},
		{"GET", "/v1/ui/threads?q=route&sort=oldest", "", 400},
		{"GET", "/v1/ui/unknown", "", 404},
		{"GET", "/v1/ui/accounts/account/unknown", "", 404},
		{"POST", "/v1/ui/links", `{}`, 404},
	} {
		consoleRoute(t, h, server, cookie, csrf, test.method, test.path, test.body, test.status)
	}
}

func TestConsoleMessageSearchReturnsReadOnlyMessagePages(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	session := register(t, server, 1)
	envelope := authority(session)
	envelope["to"] = []string{"human"}
	envelope["key"], envelope["subject"], envelope["body"] = "search-root", "Review", "The release decision is recorded."
	root := request(t, server, "POST", "/v1/messages", envelope, 200)["message_id"]
	envelope["key"], envelope["reply_to"], envelope["body"] = "search-reply", root, "The release decision is final."
	reply := request(t, server, "POST", "/v1/messages", envelope, 200)["message_id"]

	params := url.Values{
		"repository_id": {session["repository_id"].(string)},
		"agent":         {"human"},
		"q":             {"release decision"},
		"limit":         {"1"},
	}
	const path = "/v1/ui/message-search"
	request(t, server, http.MethodGet, path+"?"+params.Encode(), nil, 403)
	first := consoleRoute(t, h, server, cookie, csrf, http.MethodGet, path+"?"+params.Encode(), "", 200)
	params.Set("before", first["next"].(string))
	second := consoleRoute(t, h, server, cookie, csrf, http.MethodGet, path+"?"+params.Encode(), "", 200)
	if len(first["results"].([]any)) != 1 || len(second["results"].([]any)) != 1 || second["next"] != nil {
		t.Fatal("message results did not page independently of their shared thread", first, second)
	}
	ids := map[any]bool{}
	for _, page := range []map[string]any{first, second} {
		result := page["results"].([]any)[0].(map[string]any)
		if result["thread_id"] != root || !strings.Contains(result["snippet"].(string), "release decision") {
			t.Fatal("message hit lost its target or snippet", result)
		}
		ids[result["message_id"]] = true
	}
	if !ids[root] || !ids[reply] {
		t.Fatal("the two pages should contain different messages", ids)
	}
	overview := consoleRoute(t, h, server, cookie, csrf, http.MethodGet, "/v1/ui/overview", "", 200)
	if overview["human_unread"] != float64(2) {
		t.Fatal("reading search results changed unread mail", overview["human_unread"])
	}
}

func TestConsoleThreadsSearchReturnsMatchExcerptAndRelevanceOrder(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	_, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	session := register(t, server, 1)
	envelope := authority(session)
	envelope["to"] = []string{"human"}
	envelope["key"], envelope["subject"], envelope["body"] = "th-1", "release decision", "release decision release decision"
	t1 := request(t, server, "POST", "/v1/messages", envelope, 200)["thread_id"]
	envelope["key"], envelope["subject"], envelope["body"] = "th-2", "Status", "unrelated text with release decision once"
	t2 := request(t, server, "POST", "/v1/messages", envelope, 200)["thread_id"]

	params := url.Values{
		"repository_id": {session["repository_id"].(string)},
		"agent":         {"human"},
		"q":             {"release decision"},
		"sort":          {"relevance"},
		"limit":         {"1"},
	}
	first := consoleRoute(t, h, server, cookie, csrf, http.MethodGet, "/v1/ui/threads?"+params.Encode(), "", 200)
	threads1 := first["threads"].([]any)
	if len(threads1) != 1 || threads1[0].(map[string]any)["id"] != t1 {
		t.Fatalf("expected strong match thread %v first, got %v", t1, first)
	}
	match := threads1[0].(map[string]any)["match"].(map[string]any)
	if match["message_id"] != t1 || !strings.Contains(match["snippet"].(string), "release decision") {
		t.Fatalf("unexpected match excerpt on thread: %v", match)
	}
	params.Set("before", first["next"].(string))
	second := consoleRoute(t, h, server, cookie, csrf, http.MethodGet, "/v1/ui/threads?"+params.Encode(), "", 200)
	threads2 := second["threads"].([]any)
	if len(threads2) != 1 || threads2[0].(map[string]any)["id"] != t2 || second["next"] != nil {
		t.Fatalf("expected second relevance page with %v, got %v", t2, second)
	}
}

func TestConsoleWatchHandshakeFailureReleasesAccountSlot(t *testing.T) {
	h, server := setup(t)
	h.console = newConsoleAuth(make([]byte, 32))
	a, cookie, csrf := routeConsoleAccount(t, h, "Operator", "operator")
	r := httptest.NewRequest("GET", server.URL+"/v1/ui/watch", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Origin", server.URL)
	r.Header.Set("X-Iris-CSRF", csrf)
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUpgradeRequired || len(h.socketCounts) != 0 {
		t.Fatal("failed console handshake retained a slot", w.Code)
	}
	h.Limits.WebSockets = 1
	h.socketCounts["console:"+a.ID] = 1
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || h.socketCounts["console:"+a.ID] != 1 {
		t.Fatal("account stream quota failed to refuse before upgrade", w.Code)
	}
}
