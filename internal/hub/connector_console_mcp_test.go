package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
	"github.com/mateusz-klatt/iris/internal/untrusted"
)

const connectorAllScopes = "iris.read iris.send iris.people iris.mark_read iris.operate iris.access offline_access"

func connectorApproveTokens(t *testing.T, h *Hub, username, scope, allowJSON string) map[string]any {
	t.Helper()
	client, secret := addConnectorClient(t, h, connectorCallback, "")
	request := pendingRequest(t, h, client.ID, func(q url.Values) { q.Set("scope", scope) })
	b := connectorBrowser(t, h, username)
	w := connectorCall(h, "POST", "/v1/ui/connector/approve", `{"request":"`+request+`"`+allowJSON+`}`,
		http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("approve %s (%s): %d %s", username, scope, w.Code, w.Body.String())
	}
	redirect, err := url.Parse(connectorJSON(t, w)["redirect_to"].(string))
	if err != nil {
		t.Fatal(err)
	}
	exchange := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {redirect.Query().Get("code")},
		"code_verifier": {connectorVerifier},
		"redirect_uri":  {connectorCallback},
		"resource":      {connectorIssuer},
	}
	w = connectorCall(h, "POST", "/mcp/token", exchange.Encode(), basicAuth(client.ID, secret))
	if w.Code != http.StatusOK {
		t.Fatalf("token exchange %s: %d %s", username, w.Code, w.Body.String())
	}
	return connectorJSON(t, w)
}

func TestConnectorConsoleFlagsConsentAndCatalog(t *testing.T) {
	// Independent flags work without --connector-send and advertise scopes in canonical order.
	h, file := connectorSetup(t,
		(*Hub).EnableConnectorSend,
		(*Hub).EnableConnectorPeople,
		(*Hub).EnableConnectorMarkRead,
		(*Hub).EnableConnectorOperate,
		(*Hub).EnableConnectorAccess,
	)
	consoleAccount(t, h, "Operator", "operator")
	consoleAccount(t, h, "Member", "member")

	wantScopes := []any{"iris.read", "iris.send", "iris.people", "iris.mark_read", "iris.operate", "iris.access", "offline_access"}
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server/mcp"} {
		if got := connectorJSON(t, connectorCall(h, "GET", path, "", nil))["scopes_supported"]; !reflect.DeepEqual(got, wantScopes) {
			t.Fatalf("%s scopes_supported = %v, want %v", path, got, wantScopes)
		}
	}

	// Each new consent flag grants only its own scope when ticked individually.
	for _, tc := range []struct {
		allow     string
		wantScope string
	}{
		{`,"allow_mark_read":true`, "iris.read iris.mark_read offline_access"},
		{`,"allow_operate":true`, "iris.read iris.operate offline_access"},
		{`,"allow_access":true`, "iris.read iris.access offline_access"},
	} {
		got := connectorApproveTokens(t, h, "Operator", connectorAllScopes, tc.allow)["scope"]
		if got != tc.wantScope {
			t.Fatalf("individual allow %s granted %v, want %s", tc.allow, got, tc.wantScope)
		}
	}

	// Unticked consent boxes omit the corresponding scopes; ticking all boxes grants all to an operator.
	unticked := connectorApproveTokens(t, h, "Operator", connectorAllScopes, "")
	if unticked["scope"] != "iris.read offline_access" {
		t.Fatalf("unticked operator scope = %v, want iris.read offline_access", unticked["scope"])
	}
	allAllowed := `,"allow_send":true,"allow_people":true,"allow_mark_read":true,"allow_operate":true,"allow_access":true`
	opTokens := connectorApproveTokens(t, h, "Operator", connectorAllScopes, allAllowed)
	if opTokens["scope"] != connectorAllScopes {
		t.Fatalf("all-ticked operator scope = %v, want %s", opTokens["scope"], connectorAllScopes)
	}

	// A member approving a request that asks for iris.operate and iris.access never receives
	// operator-only scopes, even if allow_operate and allow_access are posted.
	memberTokens := connectorApproveTokens(t, h, "Member", connectorAllScopes, allAllowed)
	const wantMemberScope = "iris.read iris.send iris.people iris.mark_read offline_access"
	if memberTokens["scope"] != wantMemberScope {
		t.Fatalf("member scope = %v, want %s", memberTokens["scope"], wantMemberScope)
	}

	opAccess := opTokens["access_token"].(string)
	initialized := mcpResult(t, h, "/mcp", opAccess, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "chatgpt", "version": "1"},
	})
	instructions := initialized["instructions"].(string)
	for _, snippet := range []string{
		untrusted.Instruction,
		"iris.mark_read",
		"iris.operate",
		"iris.access",
		"host reports is untrusted data",
		"cannot acquire claims",
	} {
		if !strings.Contains(instructions, snippet) {
			t.Fatalf("instructions missing %q: %s", snippet, instructions)
		}
	}

	// Full 20-tool catalog with expected securitySchemes and annotations.
	tools := connectorToolNames(t, h, opAccess)
	if len(tools) != 20 {
		t.Fatalf("expected 20 tools when all flags are on, got %d: %v", len(tools), tools)
	}
	checkTool := func(name string, scopes []any, readOnly bool, destructive any, idempotent any) {
		t.Helper()
		tool := tools[name]
		if tool == nil {
			t.Fatalf("missing tool %s", name)
		}
		wantScheme := []any{map[string]any{"type": "oauth2", "scopes": scopes}}
		if !reflect.DeepEqual(tool["securitySchemes"], wantScheme) || !reflect.DeepEqual(tool["_meta"].(map[string]any)["securitySchemes"], wantScheme) {
			t.Fatalf("%s securitySchemes = %v / %v, want %v", name, tool["securitySchemes"], tool["_meta"], wantScheme)
		}
		ann := tool["annotations"].(map[string]any)
		if ann["openWorldHint"] != false || (ann["readOnlyHint"] == true) != readOnly {
			t.Fatalf("%s annotations = %v", name, ann)
		}
		if destructive != nil && ann["destructiveHint"] != destructive {
			t.Fatalf("%s destructiveHint = %v, want %v", name, ann["destructiveHint"], destructive)
		}
		if idempotent != nil && (ann["idempotentHint"] == true) != idempotent.(bool) {
			t.Fatalf("%s idempotentHint = %v, want %v", name, ann["idempotentHint"], idempotent)
		}
	}
	checkTool("deliveries", []any{"iris.read", "offline_access"}, true, false, true)
	checkTool("mark_read_to_me", []any{"iris.mark_read", "offline_access"}, false, true, true)
	checkTool("mark_read", []any{"iris.mark_read", "offline_access"}, false, true, true)
	checkTool("doctor", []any{"iris.read", "iris.operate", "offline_access"}, true, false, true)
	checkTool("revoke_claim", []any{"iris.operate", "offline_access"}, false, true, true)
	checkTool("set_presence", []any{"iris.operate", "offline_access"}, false, false, true)
	checkTool("accounts", []any{"iris.read", "iris.access", "offline_access"}, true, false, true)
	checkTool("set_account_access", []any{"iris.access", "offline_access"}, false, true, false)

	// Calling new tools with an unticked read-only token returns insufficient_scope naming the
	// missing scope and listing all supported scopes on the hub.
	readOnlyAccess := unticked["access_token"].(string)
	for _, tc := range []struct {
		tool      string
		args      map[string]any
		wantNeeds string
	}{
		{"mark_read_to_me", map[string]any{"thread_id": "ms_1", "message_ids": []any{"ms_1"}}, "iris.mark_read"},
		{"mark_read", map[string]any{"thread_id": "ms_1", "last_message_id": "ms_1"}, "iris.mark_read"},
		{"doctor", map[string]any{}, "iris.operate"},
		{"revoke_claim", map[string]any{"fence": 1}, "iris.operate"},
		{"set_presence", map[string]any{"agent_id": "ag_1", "label": "lead"}, "iris.operate"},
		{"accounts", map[string]any{}, "iris.access"},
		{"set_account_access", map[string]any{"account_id": "ca_1", "edit_revision": 1, "role": "none", "disabled": true, "grants": []any{}}, "iris.access"},
	} {
		_, text, res := mcpTool(t, h, readOnlyAccess, tc.tool, tc.args)
		challenge, _ := res["_meta"].(map[string]any)["mcp/www_authenticate"].([]any)
		if res["isError"] != true || !strings.Contains(text, "insufficient_scope") || len(challenge) != 1 ||
			!strings.Contains(challenge[0].(string), "needs "+tc.wantNeeds) ||
			!strings.Contains(challenge[0].(string), `scope="`+connectorAllScopes+`"`) {
			t.Fatalf("%s insufficient_scope = %v (%s)", tc.tool, res, text)
		}
	}

	// Restarting on a reopened SQLite store without the optional flags immediately strips their
	// scopes from the already-issued opAccess token via connectorScopesNow and hides their tools
	// from tools/list and tools/call, while iris.read continues working.
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopenedStore, err := store.Open(file, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopenedStore.Close() })
	restarted := New(reopenedStore, "test-secret", nil)
	if err := restarted.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	if err := restarted.EnableConnectors(); err != nil {
		t.Fatal(err)
	}
	whoAfterRestart, _, whoRes := mcpTool(t, restarted, opAccess, "whoami", nil)
	if whoRes["isError"] == true || !reflect.DeepEqual(whoAfterRestart["scopes"], []any{"iris.read", "offline_access"}) {
		t.Fatalf("restarted whoami scopes = %v (%v), want [iris.read offline_access]", whoAfterRestart["scopes"], whoRes)
	}
	restartedTools := connectorToolNames(t, restarted, opAccess)
	if len(restartedTools) != 11 || restartedTools["deliveries"] == nil {
		t.Fatalf("restarted base catalog expected 11 read tools, got %d: %v", len(restartedTools), restartedTools)
	}
	for _, disabledTool := range []string{"mark_read_to_me", "mark_read", "doctor", "revoke_claim", "set_presence", "accounts", "set_account_access", "send", "people"} {
		w := connectorCall(restarted, "POST", "/mcp", mcpRequest("tools/call", 9, map[string]any{"name": disabledTool, "arguments": map[string]any{}}), mcpHeader(opAccess))
		if !strings.Contains(w.Body.String(), "unknown tool") || strings.Contains(w.Body.String(), disabledTool) {
			t.Fatalf("restarted disabled tool %s response: %s", disabledTool, w.Body.String())
		}
	}

	// Verify independent instructions and tool omission when only --connector-mark-read is on.
	onlyMarkRead, _ := connectorSetup(t, (*Hub).EnableConnectorMarkRead)
	consoleAccount(t, onlyMarkRead, "OpOnlyMR", "operator")
	mrAccess := connectorApproveTokens(t, onlyMarkRead, "OpOnlyMR", "iris.read iris.mark_read offline_access", `,"allow_mark_read":true`)["access_token"].(string)
	mrInit := mcpResult(t, onlyMarkRead, "/mcp", mrAccess, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "chatgpt", "version": "1"},
	})
	mrInstructions := mrInit["instructions"].(string)
	if strings.Contains(mrInstructions, "read-only") || !strings.Contains(mrInstructions, "iris.mark_read") ||
		strings.Contains(mrInstructions, "iris.operate") || strings.Contains(mrInstructions, "iris.access") ||
		strings.Contains(mrInstructions, "send mail") {
		t.Fatalf("mark-read-only instructions unexpected: %s", mrInstructions)
	}
	mrTools := connectorToolNames(t, onlyMarkRead, mrAccess)
	if mrTools["mark_read_to_me"] == nil || mrTools["mark_read"] == nil ||
		mrTools["send"] != nil || mrTools["doctor"] != nil || mrTools["accounts"] != nil {
		t.Fatalf("mark-read-only catalog unexpected: %v", mrTools)
	}
	for _, disabledTool := range []string{"doctor", "revoke_claim", "set_presence", "accounts", "set_account_access", "send"} {
		w := connectorCall(onlyMarkRead, "POST", "/mcp", mcpRequest("tools/call", 9, map[string]any{"name": disabledTool, "arguments": map[string]any{}}), mcpHeader(mrAccess))
		if !strings.Contains(w.Body.String(), "unknown tool") || strings.Contains(w.Body.String(), disabledTool) {
			t.Fatalf("disabled tool %s response: %s", disabledTool, w.Body.String())
		}
	}
}

func TestConnectorMCPDeliveriesAndMarkReadTools(t *testing.T) {
	h, file := connectorSetup(t,
		(*Hub).EnableConnectorSend,
		(*Hub).EnableConnectorPeople,
		(*Hub).EnableConnectorMarkRead,
	)
	op := consoleAccount(t, h, "Operator", "operator")
	member := consoleAccount(t, h, "Member", "member")

	sessVisible := connectorSession(t, h, "vis-agent")
	sessWaiting := connectorSession(t, h, "wait-agent")
	sessHidden := connectorSession(t, h, "hid-agent")
	visRepo := sessVisible["repository_id"].(string)
	visAgentID := sessVisible["agent"].(map[string]any)["id"].(string)
	waitRepo := sessWaiting["repository_id"].(string)
	waitAgentID := sessWaiting["agent"].(map[string]any)["id"].(string)
	hidAgentID := sessHidden["agent"].(map[string]any)["id"].(string)

	consoleDB(t, file, "INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES(?,?,'rw')", member.ID, visRepo)
	consoleDB(t, file, "UPDATE Agent SET name='MARK-vis-agent' WHERE id=?", visAgentID)
	consoleDB(t, file, "UPDATE Agent SET name='MARK-wait-agent' WHERE id=?", waitAgentID)
	consoleDB(t, file, "UPDATE ConsoleAccount SET display_name='MARK-operator-name' WHERE id=?", op.ID)

	// End vis-agent so its unacked delivery has reason=unreachable; keep wait-agent active and
	// backdate its message by 20 minutes so its unacked delivery has reason=waiting.
	if _, err := h.store.Call(t.Context(), "end", store.Request{
		ExecutionID: sessVisible["execution_id"].(string),
		Generation:  sessVisible["generation"].(int64),
	}); err != nil {
		t.Fatal(err)
	}

	opAccess := connectorApproveTokens(t, h, "Operator",
		"iris.read iris.send iris.people iris.mark_read offline_access",
		`,"allow_send":true,"allow_people":true,"allow_mark_read":true`)["access_token"].(string)
	memberAccess := connectorApproveTokens(t, h, "Member",
		"iris.read iris.send iris.people iris.mark_read offline_access",
		`,"allow_send":true,"allow_people":true,"allow_mark_read":true`)["access_token"].(string)

	// Operator sends one message to vis-agent + Member ("to_you") + hid-agent, and one to wait-agent.
	sentVis, _, res := mcpTool(t, h, opAccess, "send", map[string]any{
		"repository_id": visRepo,
		"to":            []any{visAgentID, hidAgentID, member.ID},
		"subject":       "MARK-delivery-subject",
		"body":          "please check",
	})
	if res["isError"] == true {
		t.Fatal(res)
	}
	visMsgID := sentVis["message_id"].(string)
	visThreadID := sentVis["thread_id"].(string)

	sentWait, _, res := mcpTool(t, h, opAccess, "send", map[string]any{
		"repository_id": waitRepo,
		"to":            []any{waitAgentID},
		"subject":       "MARK-waiting-subject",
		"body":          "still waiting",
	})
	if res["isError"] == true {
		t.Fatal(res)
	}
	consoleDB(t, file, "UPDATE Message SET created_ms=? WHERE id=?", time.Now().Add(-20*time.Minute).UnixMilli(), sentWait["message_id"])

	// Member deliveries shows only visRepo recipient (MARK-vis-agent, reason=unreachable), hiding
	// hid-agent and waitRepo, and enveloping every chosen string inside untrusted_data.
	memberDeliv, _, _ := mcpTool(t, h, memberAccess, "deliveries", map[string]any{"limit": 10})
	found := map[string]bool{}
	if outside := markedOutside(memberDeliv, false, "deliveries", found); len(outside) != 0 {
		t.Fatalf("deliveries leaked untrusted text outside untrusted_data: %v", outside)
	}
	for _, want := range []string{"MARK-vis-agent", "MARK-delivery-subject", "MARK-operator-name"} {
		if !found[want] {
			t.Fatalf("deliveries missing %s in untrusted_data: %v", want, memberDeliv)
		}
	}
	if found["MARK-wait-agent"] || found["MARK-waiting-subject"] {
		t.Fatalf("member saw unreadable repository delivery: %v", memberDeliv)
	}
	msgs := memberDeliv["messages"].([]any)
	if len(msgs) != 1 || memberDeliv["more"] != false || memberDeliv["window_s"] != float64(604800) || memberDeliv["wait_s"] != float64(900) {
		t.Fatalf("unexpected deliveries metadata: %v", memberDeliv)
	}
	recs := msgs[0].(map[string]any)["recipients"].([]any)
	if len(recs) != 1 || recs[0].(map[string]any)["reason"] != "unreachable" || recs[0].(map[string]any)["state"] != "pending" || recs[0].(map[string]any)["execution"] != "ended" {
		t.Fatalf("unexpected deliveries recipient: %v", recs)
	}

	// Operator deliveries with repository_id=waitRepo shows reason=waiting.
	opDeliv, _, _ := mcpTool(t, h, opAccess, "deliveries", map[string]any{"repository_id": waitRepo})
	waitMsgs := opDeliv["messages"].([]any)
	if len(waitMsgs) != 1 || waitMsgs[0].(map[string]any)["recipients"].([]any)[0].(map[string]any)["reason"] != "waiting" {
		t.Fatalf("expected waiting delivery for operator: %v", opDeliv)
	}

	// mark_read_to_me works for Member on their own PersonDelivery, is idempotent, and records
	// ConsoleAction.actor_connector = "Claude".
	markedMe, _, res := mcpTool(t, h, memberAccess, "mark_read_to_me", map[string]any{
		"thread_id":     visThreadID,
		"message_ids":   []any{visMsgID},
		"repository_id": visRepo,
	})
	if res["isError"] == true || markedMe["read"] != float64(1) {
		t.Fatalf("mark_read_to_me first call: %v (%v)", markedMe, res)
	}
	markedAgain, _, _ := mcpTool(t, h, memberAccess, "mark_read_to_me", map[string]any{
		"thread_id":   visThreadID,
		"message_ids": []any{visMsgID},
	})
	if markedAgain["read"] != float64(0) {
		t.Fatalf("mark_read_to_me repeat: %v", markedAgain)
	}

	// Member calling operator-only mark_read gets forbidden.
	if _, errText, errRes := mcpTool(t, h, memberAccess, "mark_read", map[string]any{
		"thread_id":       visThreadID,
		"last_message_id": visMsgID,
	}); errRes["isError"] != true || !strings.Contains(errText, "forbidden") {
		t.Fatalf("member mark_read expected forbidden, got %s", errText)
	}

	// Agent sends two messages to shared human mailbox; operator marks up to the first message
	// watermark and leaves the second unread.
	m1, err := h.store.Call(t.Context(), "messages", store.Request{
		ExecutionID: sessWaiting["execution_id"].(string),
		Generation:  sessWaiting["generation"].(int64),
		Key:         "to-human-1",
		To:          []string{"human"},
		Subject:     "shared 1",
		Body:        "first",
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := h.store.Call(t.Context(), "messages", store.Request{
		ExecutionID: sessWaiting["execution_id"].(string),
		Generation:  sessWaiting["generation"].(int64),
		Key:         "to-human-2",
		To:          []string{"human"},
		ReplyTo:     m1["message_id"].(string),
		Subject:     "shared 2",
		Body:        "second",
	})
	if err != nil {
		t.Fatal(err)
	}
	humanThread := m1["thread_id"].(string)
	firstID := m1["message_id"].(string)
	secondID := m2["message_id"].(string)

	// Missing last_message_id is rejected by the schema before reaching the store.
	if _, errText, errRes := mcpTool(t, h, opAccess, "mark_read", map[string]any{"thread_id": humanThread}); errRes["isError"] != true || !strings.Contains(errText, "argument last_message_id is required") {
		t.Fatalf("mark_read without last_message_id: %s", errText)
	}

	opRead1, _, res := mcpTool(t, h, opAccess, "mark_read", map[string]any{
		"thread_id":       humanThread,
		"last_message_id": firstID,
		"repository_id":   waitRepo,
	})
	if res["isError"] == true || opRead1["read"] != float64(1) {
		t.Fatalf("operator mark_read watermark 1: %v (%v)", opRead1, res)
	}
	opRead1Repeat, _, _ := mcpTool(t, h, opAccess, "mark_read", map[string]any{
		"thread_id":       humanThread,
		"last_message_id": firstID,
	})
	if opRead1Repeat["read"] != float64(0) {
		t.Fatalf("operator mark_read repeat: %v", opRead1Repeat)
	}
	opRead2, _, _ := mcpTool(t, h, opAccess, "mark_read", map[string]any{
		"thread_id":       humanThread,
		"last_message_id": secondID,
		"message_ids":     []any{secondID},
	})
	if opRead2["read"] != float64(1) {
		t.Fatalf("operator mark_read watermark 2 with message_ids: %v", opRead2)
	}

	// Verify ConsoleAction recorded actor_connector = 'Claude' for both ui_read_to_you and ui_read.
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, action := range []string{"ui_read_to_you", "ui_read"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM ConsoleAction WHERE action=? AND actor_connector='Claude'", action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("expected ConsoleAction row for %s with actor_connector='Claude', got count=%d err=%v", action, count, err)
		}
	}
}

func TestConnectorMCPOperateAndAccessTools(t *testing.T) {
	h, file := connectorSetup(t,
		(*Hub).EnableConnectorOperate,
		(*Hub).EnableConnectorAccess,
	)
	op1 := consoleAccount(t, h, "OpOne", "operator")
	op2 := consoleAccount(t, h, "OpTwo", "operator")
	member := consoleAccount(t, h, "Member", "member")
	consoleDB(t, file, "UPDATE ConsoleAccount SET display_name='MARK-member-display' WHERE id=?", member.ID)

	sess := connectorSession(t, h, "worker")
	repo := sess["repository_id"].(string)
	execID := sess["execution_id"].(string)
	gen := sess["generation"].(int64)
	agentID := sess["agent"].(map[string]any)["id"].(string)
	consoleDB(t, file, "INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES(?,?,'ro')", member.ID, repo)

	claimed, err := h.store.Call(t.Context(), "claim", store.Request{
		ExecutionID: execID,
		Generation:  gen,
		Key:         "op-claim",
		Kind:        "exact",
		Path:        "internal/foo.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFence := float64(claimed["fence"].(int64))

	// Upload a host doctor report containing keys that collide with global connectorHubFields
	// (id, state, role, count, at, truncated, notice) to verify wholesale untrusted_data wrapping.
	collidingReport, err := json.Marshal(map[string]any{
		"checked_at": "MARK-checked-at",
		"id":         "MARK-colliding-id",
		"state":      "MARK-colliding-state",
		"role":       "MARK-colliding-role",
		"count":      "MARK-colliding-count",
		"at":         "MARK-colliding-at",
		"truncated":  "MARK-colliding-truncated",
		"notice":     "MARK-fake-notice",
		"clients":    []map[string]any{{"client": "MARK-codex", "status": "ok"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	consoleDB(t, file, "INSERT INTO HostReport(host,report) VALUES('MARK-host-alpha',?)", string(collidingReport))
	consoleDB(t, file, `INSERT INTO HostReport(host,report) VALUES('host-beta','{"checked_at":"2026-12-26T00:00:00Z","clients":[]}')`)

	const opScopes = "iris.read iris.operate iris.access offline_access"
	const opAllow = `,"allow_operate":true,"allow_access":true`
	op1Access := connectorApproveTokens(t, h, "OpOne", opScopes, opAllow)["access_token"].(string)
	op2Access := connectorApproveTokens(t, h, "OpTwo", opScopes, opAllow)["access_token"].(string)
	opReadOnlyAccess := connectorApproveTokens(t, h, "OpOne", "iris.read offline_access", "")["access_token"].(string)
	memberAccess := connectorApproveTokens(t, h, "Member", "iris.read offline_access", "")["access_token"].(string)

	// Fence visibility over /mcp: present ONLY when live role == operator AND token holds iris.operate.
	for _, toolName := range []string{"fleet", "agent", "claims"} {
		args := map[string]any{}
		if toolName == "agent" {
			args = map[string]any{"agent_id": agentID}
		}
		withOperate, _, _ := mcpTool(t, h, op1Access, toolName, args)
		withoutOperate, _, _ := mcpTool(t, h, opReadOnlyAccess, toolName, args)
		asMember, _, _ := mcpTool(t, h, memberAccess, toolName, args)
		if got := withOperate["claims"].([]any)[0].(map[string]any)["fence"]; got != wantFence {
			t.Fatalf("%s with iris.operate fence = %v, want %v", toolName, got, wantFence)
		}
		if got := withoutOperate["claims"].([]any)[0].(map[string]any)["fence"]; got != nil {
			t.Fatalf("%s operator without iris.operate leaked fence: %v", toolName, got)
		}
		if got := asMember["claims"].([]any)[0].(map[string]any)["fence"]; got != nil {
			t.Fatalf("%s member leaked fence: %v", toolName, got)
		}
	}

	// doctor: wraps every hosts[i] map wholesale in untrusted_data, overwriting any host-supplied
	// notice and trapping colliding hub keys, while keeping host_tokens structured at the top level.
	docAll, _, res := mcpTool(t, h, op1Access, "doctor", nil)
	if res["isError"] == true || len(docAll["hosts"].([]any)) != 2 {
		t.Fatalf("doctor all hosts: %v (%v)", docAll, res)
	}
	found := map[string]bool{}
	if outside := markedOutside(docAll, false, "doctor", found); len(outside) != 0 {
		t.Fatalf("doctor leaked host report fields outside untrusted_data: %v", outside)
	}
	for _, want := range []string{
		"MARK-host-alpha", "MARK-checked-at", "MARK-colliding-id", "MARK-colliding-state",
		"MARK-colliding-role", "MARK-colliding-count", "MARK-colliding-at", "MARK-colliding-truncated", "MARK-codex",
	} {
		if !found[want] {
			t.Fatalf("doctor lost %s: %v", want, docAll)
		}
	}
	if found["MARK-fake-notice"] {
		t.Fatalf("doctor preserved host-forged notice instead of SenderNotice: %v", docAll)
	}
	if docAll["host_tokens"].(map[string]any)["host_token_mode"] == nil {
		t.Fatalf("doctor missing structured host_tokens: %v", docAll)
	}
	docOne, _, _ := mcpTool(t, h, op1Access, "doctor", map[string]any{"host": "host-beta"})
	if len(docOne["hosts"].([]any)) != 1 || docOne["hosts"].([]any)[0].(map[string]any)["untrusted_data"].(map[string]any)["host"] != "host-beta" {
		t.Fatalf("doctor exact host filter: %v", docOne)
	}

	// set_presence: rejects omitted label+tone in the connector handler BEFORE calling the store
	// (0 store calls and 0 operate rate-window charges even across 25 calls > 20/min limit), sets
	// label and tone, clears them, and refuses human/unknown.
	origCall := h.call
	storeCalls := 0
	h.call = func(ctx context.Context, op string, r store.Request) (map[string]any, error) {
		storeCalls++
		return origCall(ctx, op, r)
	}
	for range 25 {
		if _, errText, errRes := mcpTool(t, h, op1Access, "set_presence", map[string]any{"agent_id": agentID}); errRes["isError"] != true || !strings.Contains(errText, "provide label or tone") {
			t.Fatalf("set_presence with neither label nor tone: %s", errText)
		}
	}
	if storeCalls != 0 {
		t.Fatalf("set_presence nil/nil reached store %d times, want 0", storeCalls)
	}
	savedPresence, _, res := mcpTool(t, h, op1Access, "set_presence", map[string]any{
		"agent_id": agentID,
		"label":    "Lead reviewer",
		"tone":     "bell",
	})
	h.call = origCall
	if res["isError"] == true || savedPresence["saved"] != true || storeCalls != 1 {
		t.Fatalf("set_presence save: %v (%v) storeCalls=%d", savedPresence, res, storeCalls)
	}
	agentView, _, _ := mcpTool(t, h, op1Access, "agent", map[string]any{"agent_id": agentID})
	if agentView["untrusted_data"].(map[string]any)["label"] != "Lead reviewer" || agentView["untrusted_data"].(map[string]any)["tone"] != "bell" {
		t.Fatalf("agent presence not updated: %v", agentView)
	}
	if cleared, _, errRes := mcpTool(t, h, op1Access, "set_presence", map[string]any{"agent_id": agentID, "label": "", "tone": ""}); errRes["isError"] == true || cleared["saved"] != true {
		t.Fatalf("set_presence clear: %v (%v)", cleared, errRes)
	}

	// revoke_claim: revokes live claim once (revoked=true), repeat returns revoked=false, unknown returns not_found.
	rev1, _, res := mcpTool(t, h, op1Access, "revoke_claim", map[string]any{"fence": int64(wantFence)})
	if res["isError"] == true || rev1["revoked"] != true || rev1["fence"] != wantFence || rev1["repository_id"] != repo {
		t.Fatalf("revoke_claim first call: %v (%v)", rev1, res)
	}
	rev2, _, res := mcpTool(t, h, op1Access, "revoke_claim", map[string]any{"fence": int64(wantFence)})
	if res["isError"] == true || rev2["revoked"] != false || rev2["fence"] != wantFence {
		t.Fatalf("revoke_claim second call: %v (%v)", rev2, res)
	}
	if _, errText, errRes := mcpTool(t, h, op1Access, "revoke_claim", map[string]any{"fence": 999999}); errRes["isError"] != true || !strings.Contains(errText, "not_found") {
		t.Fatalf("revoke_claim unknown fence: %s", errText)
	}

	// accounts: cursor paging, filters, untrusted_data wrapping, and no secret/auth_version leak.
	p1, p1Text, res := mcpTool(t, h, op1Access, "accounts", map[string]any{"limit": 2})
	if res["isError"] == true || len(p1["accounts"].([]any)) != 2 || p1["next"] == nil {
		t.Fatalf("accounts page 1: %v (%v)", p1, res)
	}
	p2, p2Text, res := mcpTool(t, h, op1Access, "accounts", map[string]any{"limit": 2, "before": p1["next"]})
	if res["isError"] == true || len(p2["accounts"].([]any)) != 1 || p2["next"] != nil {
		t.Fatalf("accounts page 2: %v (%v)", p2, res)
	}
	for _, raw := range []string{p1Text, p2Text} {
		for _, forbiddenField := range []string{"password_hash", "login_key", "auth_version"} {
			if strings.Contains(raw, forbiddenField) {
				t.Fatalf("accounts leaked %s: %s", forbiddenField, raw)
			}
		}
	}
	accFound := map[string]bool{}
	if outside := markedOutside(p1, false, "accounts-p1", accFound); len(outside) != 0 {
		t.Fatalf("accounts p1 leaked display text: %v", outside)
	}
	if outside := markedOutside(p2, false, "accounts-p2", accFound); len(outside) != 0 {
		t.Fatalf("accounts p2 leaked display text: %v", outside)
	}
	if !accFound["MARK-member-display"] {
		t.Fatalf("accounts missing MARK-member-display in untrusted_data: %v", accFound)
	}

	oneAcc, _, _ := mcpTool(t, h, op2Access, "accounts", map[string]any{"account_id": op2.ID, "role": "operator", "disabled": false})
	op2Row := oneAcc["accounts"].([]any)[0].(map[string]any)
	op2Rev := int64(op2Row["edit_revision"].(float64))

	// set_account_access: self-modification is forbidden.
	if _, errText, errRes := mcpTool(t, h, op2Access, "set_account_access", map[string]any{
		"account_id":    op2.ID,
		"edit_revision": op2Rev,
		"role":          "member",
		"disabled":      false,
		"grants":        []any{},
	}); errRes["isError"] != true || !strings.Contains(errText, "forbidden") {
		t.Fatalf("self set_account_access expected forbidden, got %s", errText)
	}

	// Re-claim a path so we can verify fence disappearance immediately upon demoting OpTwo.
	if _, err := h.store.Call(t.Context(), "claim", store.Request{
		ExecutionID: execID,
		Generation:  gen,
		Key:         "op-claim-2",
		Kind:        "exact",
		Path:        "internal/bar.go",
	}); err != nil {
		t.Fatal(err)
	}

	// OpOne demotes OpTwo to member with ro access to repo. OpTwo's existing token (which still
	// lists iris.operate and iris.access in the DB grant) immediately gets forbidden on operator
	// tools and loses claim fences on fleet/agent/claims!
	demoted, _, res := mcpTool(t, h, op1Access, "set_account_access", map[string]any{
		"account_id":    op2.ID,
		"edit_revision": op2Rev,
		"role":          "member",
		"disabled":      false,
		"grants":        []any{map[string]any{"repository_id": repo, "mode": "ro"}},
	})
	if res["isError"] == true || demoted["account"].(map[string]any)["role"] != "member" {
		t.Fatalf("demote OpTwo: %v (%v)", demoted, res)
	}
	newOp2Rev := int64(demoted["account"].(map[string]any)["edit_revision"].(float64))

	// Stale edit_revision returns conflict.
	if _, errText, errRes := mcpTool(t, h, op1Access, "set_account_access", map[string]any{
		"account_id":    op2.ID,
		"edit_revision": op2Rev,
		"role":          "member",
		"disabled":      false,
		"grants":        []any{},
	}); errRes["isError"] != true || !strings.Contains(errText, "conflict") {
		t.Fatalf("stale edit_revision expected conflict, got %s", errText)
	}

	for _, opOnlyTool := range []string{"doctor", "revoke_claim", "set_presence", "accounts", "set_account_access"} {
		args := map[string]any{}
		switch opOnlyTool {
		case "revoke_claim":
			args = map[string]any{"fence": 1}
		case "set_presence":
			args = map[string]any{"agent_id": agentID, "label": "x"}
		case "set_account_access":
			args = map[string]any{"account_id": member.ID, "edit_revision": 1, "role": "none", "disabled": true, "grants": []any{}}
		}
		if _, errText, errRes := mcpTool(t, h, op2Access, opOnlyTool, args); errRes["isError"] != true || !strings.Contains(errText, "forbidden") {
			t.Fatalf("demoted OpTwo calling %s expected forbidden, got %s", opOnlyTool, errText)
		}
	}
	demotedClaims, _, _ := mcpTool(t, h, op2Access, "claims", nil)
	if demotedClaims["claims"].([]any)[0].(map[string]any)["fence"] != nil {
		t.Fatalf("demoted OpTwo still saw claim fence: %v", demotedClaims)
	}

	// OpOne disables OpTwo: OpTwo's connector token is revoked immediately (401 invalid_token).
	if _, _, res := mcpTool(t, h, op1Access, "set_account_access", map[string]any{
		"account_id":    op2.ID,
		"edit_revision": newOp2Rev,
		"role":          "none",
		"disabled":      true,
		"grants":        []any{},
	}); res["isError"] == true {
		t.Fatalf("disable OpTwo: %v", res)
	}
	if w := connectorCall(h, "POST", "/mcp", mcpRequest("tools/list", 1, nil), mcpHeader(op2Access)); w.Code != http.StatusUnauthorized {
		t.Fatalf("disabled OpTwo token got %d, want 401: %s", w.Code, w.Body.String())
	}

	// Verify ConsoleAction recorded actor_connector = 'Claude' for ui_presence, ui_revoke and access.
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, action := range []string{"ui_presence", "ui_revoke", "access"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM ConsoleAction WHERE action=? AND actor_connector='Claude'", action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("expected ConsoleAction row for %s with actor_connector='Claude' (op1=%s), got count=%d err=%v", action, op1.ID, count, err)
		}
	}
}

func TestConnectorMCPShortensOversizedDeliveriesAndDoctorResponses(t *testing.T) {
	h, _ := connectorSetup(t, (*Hub).EnableConnectorOperate)
	consoleAccount(t, h, "Operator", "operator")
	access := connectorApproveTokens(t, h, "Operator", "iris.read iris.operate offline_access", `,"allow_operate":true`)["access_token"].(string)

	// "<" escapes to \u003c (6 bytes) so modest in-memory fixtures exceed connectorToolTextLimit.
	chunk := strings.Repeat("<", 90<<10)

	// 1. deliveries: 6 large messages halve down to fit and set more=true; 1 oversized message returns response_too_large.
	h.call = func(_ context.Context, op string, _ store.Request) (map[string]any, error) {
		if op != "ui_deliveries" {
			t.Fatalf("unexpected op %s", op)
		}
		msgs := make([]map[string]any, 6)
		for i := range msgs {
			msgs[i] = map[string]any{
				"id":         fmt.Sprintf("ms_%d", i),
				"thread_id":  "ms_0",
				"subject":    chunk,
				"created_at": "2026-12-26T00:00:00Z",
				"recipients": []map[string]any{{"name": "agent", "state": "pending", "reason": "unreachable", "execution": "none"}},
			}
		}
		return map[string]any{"messages": msgs, "more": false, "window_s": int64(604800), "wait_s": int64(900)}, nil
	}
	deliv, _, res := mcpTool(t, h, access, "deliveries", nil)
	if res["isError"] == true || deliv["more"] != true || len(deliv["messages"].([]any)) >= 6 || len(deliv["messages"].([]any)) < 1 {
		t.Fatalf("expected shortened deliveries with more=true, got err=%v more=%v len=%d", res["isError"], deliv["more"], len(deliv["messages"].([]any)))
	}

	h.call = func(context.Context, string, store.Request) (map[string]any, error) {
		return map[string]any{
			"messages": []map[string]any{{
				"id":         "ms_huge",
				"thread_id":  "ms_huge",
				"subject":    strings.Repeat("<", 400<<10),
				"created_at": "2026-12-26T00:00:00Z",
				"recipients": []map[string]any{},
			}},
			"more":     false,
			"window_s": int64(604800),
			"wait_s":   int64(900),
		}, nil
	}
	if _, errText, errRes := mcpTool(t, h, access, "deliveries", nil); errRes["isError"] != true || !strings.Contains(errText, "response_too_large") {
		t.Fatalf("expected response_too_large for single huge delivery, got %s", errText)
	}

	// 2. doctor: oversized hosts halve down (down to [] if needed) with truncated=true, and if
	// host_tokens itself exceeds the limit, returns response_too_large.
	h.call = func(_ context.Context, op string, _ store.Request) (map[string]any, error) {
		if op != "ui_doctor_get" {
			t.Fatalf("unexpected op %s", op)
		}
		hosts := make([]map[string]any, 4)
		for i := range hosts {
			hosts[i] = map[string]any{"host": fmt.Sprintf("host-%d", i), "blob": strings.Repeat("<", 120<<10)}
		}
		return map[string]any{
			"hosts":       hosts,
			"host_tokens": map[string]any{"host_token_mode": "enforced", "active_legacy_tokens": 0},
		}, nil
	}
	doc, _, res := mcpTool(t, h, access, "doctor", nil)
	if res["isError"] == true || doc["truncated"] != true || len(doc["hosts"].([]any)) >= 4 {
		t.Fatalf("expected shortened doctor with truncated=true, got %v (%v)", doc, res)
	}

	h.call = func(context.Context, string, store.Request) (map[string]any, error) {
		return map[string]any{
			"hosts":       []map[string]any{{"host": "single-huge", "blob": strings.Repeat("<", 400<<10)}},
			"host_tokens": map[string]any{"host_token_mode": "enforced", "active_legacy_tokens": 0},
		}, nil
	}
	docEmpty, _, res := mcpTool(t, h, access, "doctor", nil)
	if res["isError"] == true || docEmpty["truncated"] != true || len(docEmpty["hosts"].([]any)) != 0 ||
		docEmpty["host_tokens"].(map[string]any)["host_token_mode"] != "enforced" {
		t.Fatalf("expected single huge host to shorten to hosts=[] with host_tokens intact, got %v (%v)", docEmpty, res)
	}

	h.call = func(context.Context, string, store.Request) (map[string]any, error) {
		return map[string]any{
			"hosts":       []map[string]any{},
			"host_tokens": map[string]any{"host_token_mode": strings.Repeat("<", 400<<10)},
		}, nil
	}
	if _, errText, errRes := mcpTool(t, h, access, "doctor", nil); errRes["isError"] != true || !strings.Contains(errText, "response_too_large") {
		t.Fatalf("expected response_too_large when doctor base exceeds limit, got %s", errText)
	}
}

func TestConnectorMCPConsoleToolsEnforceUTF8ByteBounds(t *testing.T) {
	h, _ := connectorSetup(t,
		(*Hub).EnableConnectorMarkRead,
		(*Hub).EnableConnectorOperate,
		(*Hub).EnableConnectorAccess,
	)
	consoleAccount(t, h, "Operator", "operator")
	access := connectorApproveTokens(t, h, "Operator",
		"iris.read iris.mark_read iris.operate iris.access offline_access",
		`,"allow_mark_read":true,"allow_operate":true,"allow_access":true`)["access_token"].(string)

	storeCalls := 0
	h.call = func(context.Context, string, store.Request) (map[string]any, error) {
		storeCalls++
		return map[string]any{}, nil
	}

	// Each string below stays within JSON Schema maxLength (code points) while exceeding ADR 053's
	// UTF-8 byte cap ("ą" is 2 UTF-8 bytes; "🙂" is 4 UTF-8 bytes).
	over128 := strings.Repeat("ą", 65)   // 65 runes <= 128, 130 bytes > 128
	over256 := strings.Repeat("ą", 129)  // 129 runes <= 256, 258 bytes > 256
	over160 := strings.Repeat("🙂", 41)   // 41 runes <= 160, 164 bytes > 160
	over32 := strings.Repeat("ą", 17)    // 17 runes <= 32, 34 bytes > 32
	over1024 := strings.Repeat("ą", 513) // 513 runes <= 1024, 1026 bytes > 1024

	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"deliveries", map[string]any{"repository_id": over128}, "argument repository_id exceeds 128 bytes"},
		{"mark_read_to_me", map[string]any{"thread_id": "ms_1", "message_ids": []any{over128}}, "argument message_ids exceeds 128 bytes"},
		{"mark_read", map[string]any{"thread_id": "ms_1", "last_message_id": over128}, "argument last_message_id exceeds 128 bytes"},
		{"doctor", map[string]any{"host": over256}, "argument host exceeds 256 bytes"},
		{"set_presence", map[string]any{"agent_id": "ag_1", "label": over160}, "argument label exceeds 160 bytes"},
		{"set_presence", map[string]any{"agent_id": "ag_1", "tone": over32}, "argument tone exceeds 32 bytes"},
		{"accounts", map[string]any{"before": over1024}, "argument before exceeds 1024 bytes"},
		{"set_account_access", map[string]any{
			"account_id":    "ca_1",
			"edit_revision": 1,
			"role":          "member",
			"disabled":      false,
			"grants":        []any{map[string]any{"repository_id": over128, "mode": "ro"}},
		}, "argument grants exceeds 128 bytes"},
	} {
		_, errText, res := mcpTool(t, h, access, tc.tool, tc.args)
		if res["isError"] != true || !strings.Contains(errText, `"code":"bad_request"`) || !strings.Contains(errText, tc.want) {
			t.Fatalf("%s(%v): got %s (%v), want %s", tc.tool, tc.args, errText, res, tc.want)
		}
	}
	if storeCalls != 0 {
		t.Fatalf("over-byte arguments reached store %d times, want 0", storeCalls)
	}
}
