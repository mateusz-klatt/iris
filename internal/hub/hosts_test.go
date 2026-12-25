package hub

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/store"
)

const (
	ownHostsPath   = "/v1/ui/hosts"
	addHostPath    = "/v1/ui/hosts/enroll"
	removeHostPath = "/v1/ui/hosts/revoke"
)

// computerHub is a hub behind its public URL that lets people add their own computers.
func computerHub(t *testing.T) (*Hub, string) {
	t.Helper()
	h, _, file := consoleSetup(t)
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	h.EnableHostSelfRegister()
	return h, file
}

// addHostBody is what the console's form sends for a computer.
func addHostBody(password string) string {
	return `{"label":"Kitchen laptop","current_password":"` + password + `"}`
}

// sendCode is what iris setup --enroll sends.
func sendCode(h *Hub, code string) *httptest.ResponseRecorder {
	return connectorCall(h, "POST", enrollPath, `{"code":"`+code+`"}`, nil)
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

// ownHosts is the signed-in person's list: their computers and the codes that still work.
func (b consoleBrowser) ownHosts(t *testing.T, h *Hub) (hosts, enrollments []any) {
	t.Helper()
	w := connectorCall(h, "GET", ownHostsPath, "", nil, b.cookie)
	if w.Code != 200 {
		t.Fatal("the person's list is refused", w.Code, w.Body.String())
	}
	out := connectorJSON(t, w)
	hosts, known := out["hosts"].([]any)
	enrollments, open := out["enrollments"].([]any)
	if !known || !open || len(out) != 2 {
		t.Fatalf("the list is not two arrays: %s", w.Body.String())
	}
	return hosts, enrollments
}

// addComputer adds a computer of the signed-in person's and returns its list row and its token.
func (b consoleBrowser) addComputer(t *testing.T, h *Hub) (map[string]any, string) {
	t.Helper()
	w := b.post(h, addHostPath, addHostBody(consoleTestPassword))
	if w.Code != 200 {
		t.Fatal("the console makes no code", w.Code, w.Body.String())
	}
	created := connectorJSON(t, w)
	if w = sendCode(h, created["code"].(string)); w.Code != 200 {
		t.Fatal("the hub refuses the code", w.Code, w.Body.String())
	}
	answer := connectorJSON(t, w)
	hosts, _ := b.ownHosts(t, h)
	for _, host := range hosts {
		if row := host.(map[string]any); row["host_id"] == answer["host_id"] && row["host_id"] == created["host_id"] {
			return row, answer["token"].(string)
		}
	}
	t.Fatalf("the new computer %v is not in the list %v", answer["host_id"], hosts)
	return nil, ""
}

// A person makes a code in the console, the computer turns it into a token, and the person removes
// the computer. The code and the token are each in one answer and nowhere else.
func TestAPersonAddsAComputerWithACode(t *testing.T) {
	h, file := computerHub(t)
	var logged bytes.Buffer
	h.Log, h.AccessLog = log.New(&logged, "", 0), true
	consoleAccount(t, h, "Person", "member")
	b := connectorBrowser(t, h, "Person")

	session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie))
	if session["host_self_register"] != true || session["hub_url"] != connectorOrigin {
		t.Fatalf("the session offers %v at %v", session["host_self_register"], session["hub_url"])
	}
	if hosts, pending := b.ownHosts(t, h); len(hosts)+len(pending) != 0 {
		t.Fatalf("a new account already has %v and %v", hosts, pending)
	}

	w := b.post(h, addHostPath, addHostBody(consoleTestPassword))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("no code", w.Code, w.Header(), w.Body.String())
	}
	created := connectorJSON(t, w)
	code, id, host, madeMS := created["code"].(string), created["enrollment_id"], created["host_id"].(string), created["created_ms"].(float64)
	pending := map[string]any{"enrollment_id": id, "host_id": host, "label": "Kitchen laptop", "created_ms": madeMS,
		"expires_ms": madeMS + float64(store.HostEnrollmentLifetime.Milliseconds())}
	want := map[string]any{"code": code, "hub_url": connectorOrigin}
	for key, value := range pending {
		want[key] = value
	}
	if !reflect.DeepEqual(created, want) || len(code) < 40 {
		t.Fatalf("the console gets %v with a code of %d bytes, want %v", created, len(code), want)
	}
	if hosts, waiting := b.ownHosts(t, h); len(hosts) != 0 || !reflect.DeepEqual(waiting, []any{pending}) {
		t.Fatalf("before the code is used the person lists %v and %v", hosts, waiting)
	}

	w = sendCode(h, code)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("no token", w.Code, w.Header(), w.Body.String())
	}
	answer := connectorJSON(t, w)
	token := answer["token"].(string)
	if len(answer) != 2 || answer["host_id"] != host || len(token) < 40 {
		t.Fatalf("the computer gets %d fields for %v, want its token and host ID %s", len(answer), answer["host_id"], host)
	}
	again := sendCode(h, code)
	refusal := connectorJSON(t, again)["error"].(map[string]any)
	if again.Code != 401 || refusal["code"] != "unauthorized" || !reflect.DeepEqual(refusal["details"], map[string]any{"reason": "enrollment_code"}) {
		t.Fatal("a used code", again.Code, again.Body.String())
	}

	for name, status := range map[string]int{host: 200, "another-computer": 401} {
		if w = connectorCall(h, "GET", tokenScopePath+"?host="+name, "", bearer(token)); w.Code != status {
			t.Fatalf("the token as %s: %d %s, want %d", name, w.Code, w.Body.String(), status)
		}
	}
	list := connectorCall(h, "GET", ownHostsPath, "", nil, b.cookie)
	hosts, waiting := b.ownHosts(t, h)
	if len(hosts) != 1 || len(waiting) != 0 {
		t.Fatalf("afterwards the person lists %v and %v", hosts, waiting)
	}
	row := hosts[0].(map[string]any)
	name := row["name"].(string)
	if row["label"] != "Kitchen laptop" || row["host_id"] != host || len(row) != 6 {
		t.Fatalf("the computer is listed as %v", row)
	}

	w = b.post(h, removeHostPath, `{"name":"`+name+`"}`)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatal("removal", w.Code, w.Body.String())
	}
	if hosts, _ = b.ownHosts(t, h); len(hosts) != 0 {
		t.Fatalf("the removed computer is still listed: %v", hosts)
	}
	if w = connectorCall(h, "GET", "/v1/agents", "", bearer(token)); w.Code != 401 {
		t.Fatal("the removed computer still connects", w.Code)
	}

	for _, action := range []string{"host_enroll_create", "host_enroll_complete", "host_revoke"} {
		if n := consoleCount(t, file, "SELECT COUNT(*) FROM ConsoleAction WHERE action=? AND actor_account_id=target_account_id", action); n != 1 {
			t.Errorf("%d actions %s are audited", n, action)
		}
	}
	for where, text := range map[string]string{"the list": list.Body.String(), "the log": logged.String()} {
		for what, secret := range map[string]string{"the code": code, "the token": token, "the password": consoleTestPassword} {
			if text == "" || strings.Contains(text, secret) {
				t.Errorf("%s is empty or contains %s", where, what)
			}
		}
	}
}

// Removing a computer ends what it has open at once: a stream with its token, a stream with a wake
// ticket, and a ticket that it hasn't used. What the person's other computer has open goes on. This hub
// has no public URL, so the console names no address.
func TestRemovingAComputerClosesItsStreams(t *testing.T) {
	h, server, _ := consoleSetup(t)
	h.EnableHostSelfRegister()
	consoleAccount(t, h, "Person", "operator")
	b := consoleSignIn(t, h, server.URL, "Person")
	if session := consoleJSON(t, consoleDo(t, h, server.URL, "GET", "/v1/ui/session", nil, b, 200)); session["hub_url"] != nil {
		t.Fatalf("the hub names %v without --public-url", session["hub_url"])
	}
	call := func(path string, header http.Header, body string, status int) map[string]any {
		t.Helper()
		r, err := http.NewRequest("POST", server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header = header
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		w := httptest.NewRecorder()
		if _, err = w.Body.ReadFrom(res.Body); err != nil || res.StatusCode != status {
			t.Fatalf("%s answers %d %s: %v", path, res.StatusCode, w.Body.String(), err)
		}
		return consoleJSON(t, w)
	}
	type computer struct{ host, token, execution string }
	add := func() computer {
		t.Helper()
		created := consoleJSON(t, consoleDo(t, h, server.URL, "POST", addHostPath, map[string]any{"label": "Desk", "current_password": consoleTestPassword}, b, 200))
		if _, named := created["hub_url"]; named {
			t.Fatalf("the hub names %v without --public-url", created["hub_url"])
		}
		c := computer{host: created["host_id"].(string)}
		c.token = call(enrollPath, http.Header{}, `{"code":"`+created["code"].(string)+`"}`, 200)["token"].(string)
		c.execution = call("/v1/sessions", bearer(c.token), `{"client":"codex","session_id":"s","host":"`+c.host+`","cwd":"/work","worktree":"/work","common_dir":"/work/.git"}`, 200)["execution_id"].(string)
		return c
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func(endpoint string, protocols []string, header http.Header) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: header, Subprotocols: protocols})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
	ticket := func(c computer) (string, []string) {
		t.Helper()
		out := call("/v1/wake-tickets", bearer(c.token), `{"execution_id":"`+c.execution+`","generation":1}`, 200)
		protocols := out["protocols"].([]any)
		return out["url"].(string), []string{protocols[0].(string), protocols[1].(string)}
	}
	// ends reads a stream until it ends or the time is up.
	ends := func(ctx context.Context, conn *websocket.Conn) (err error) {
		for err == nil {
			_, _, err = conn.Read(ctx)
		}
		return err
	}
	removed, other := add(), add()
	streams := []*websocket.Conn{open(watchURL(server, removed.execution, 0), []string{"iris.v1"}, bearer(removed.token))}
	endpoint, protocols := ticket(removed)
	streams = append(streams, open(endpoint, protocols, nil))
	endpoint, protocols = ticket(removed)
	otherStream := open(watchURL(server, other.execution, 0), []string{"iris.v1"}, bearer(other.token))
	otherEndpoint, otherProtocols := ticket(other)

	for _, host := range consoleJSON(t, consoleDo(t, h, server.URL, "GET", ownHostsPath, nil, b, 200))["hosts"].([]any) {
		if row := host.(map[string]any); row["host_id"] == removed.host {
			consoleDo(t, h, server.URL, "POST", removeHostPath, map[string]any{"name": row["name"]}, b, 200)
		}
	}
	for i, conn := range streams {
		if err := ends(ctx, conn); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Errorf("stream %d ends with %v", i, err)
		}
	}
	if conn, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{Subprotocols: protocols}); err == nil {
		_ = conn.CloseNow()
		t.Error("a ticket of the removed computer opens a stream")
	}
	open(otherEndpoint, otherProtocols, nil)
	brief, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if err := ends(brief, otherStream); websocket.CloseStatus(err) != -1 {
		t.Errorf("the stream of the other computer ends with %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, held := range h.tickets {
		if held.principal.digest == tokenDigest(removed.token) {
			t.Error("the hub keeps a ticket of the removed computer")
		}
	}
}

// Without the switch nobody makes or uses a code. What a person has added they still see and remove.
func TestAddingAComputerNeedsItsSwitch(t *testing.T) {
	h, _ := computerHub(t)
	consoleAccount(t, h, "Person", "member")
	b := connectorBrowser(t, h, "Person")
	row, token := b.addComputer(t, h)
	made := connectorJSON(t, b.post(h, addHostPath, addHostBody(consoleTestPassword)))
	h.hostSelfRegister = false // as after a restart without it
	verifies := 0
	h.console.verify = func(string, string) (bool, error) { verifies++; return true, nil }

	if session := connectorJSON(t, connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie)); session["host_self_register"] != false {
		t.Fatalf("the session offers %v", session["host_self_register"])
	}
	if w := b.post(h, addHostPath, addHostBody(consoleTestPassword)); w.Code != 404 || verifies != 0 {
		t.Fatal("the console makes a code", w.Code, w.Body.String(), verifies)
	}
	// The computer hears what a hub of an earlier release answers to any path that it doesn't know.
	code := `{"code":"` + made["code"].(string) + `"}`
	for name, header := range map[string]http.Header{"without a token": nil, "with a token": bearer(token)} {
		got, unknown := connectorCall(h, "POST", enrollPath, code, header), connectorCall(h, "POST", "/v1/no-such-route", code, header)
		if got.Code != unknown.Code || got.Body.String() != unknown.Body.String() || got.Code < 400 {
			t.Errorf("a code %s: %d %s, an unknown path: %d %s", name, got.Code, got.Body.String(), unknown.Code, unknown.Body.String())
		}
	}
	if hosts, pending := b.ownHosts(t, h); len(hosts) != 1 || len(pending) != 1 {
		t.Fatalf("the person lists %v and %v", hosts, pending)
	}
	for _, body := range []string{`{"name":"` + row["name"].(string) + `"}`, `{"enrollment_id":"` + made["enrollment_id"].(string) + `"}`} {
		if w := b.post(h, removeHostPath, body); w.Code != 200 {
			t.Fatal("removal", body, w.Code, w.Body.String())
		}
		if w := b.post(h, removeHostPath, body); w.Code != 404 {
			t.Fatal("a second removal", body, w.Code, w.Body.String())
		}
	}
	if hosts, pending := b.ownHosts(t, h); len(hosts)+len(pending) != 0 {
		t.Fatalf("after the removals the person lists %v and %v", hosts, pending)
	}
}

// Every refusal leaves the person signed in, except where the session itself has ended, and makes
// no code.
func TestAddingAComputerAsksForTheCurrentPassword(t *testing.T) {
	password := addHostBody(consoleTestPassword)
	for _, tc := range []struct {
		name, body    string
		prepare       func(t *testing.T, h *Hub, file string, account store.ConsoleAccount)
		status        int
		code          string
		details       map[string]any
		verifies      int
		attempts      int
		signedOut     bool
		retryAfter    string
		mustRetry     bool
		alreadyStored int
	}{
		{name: "wrong password", body: addHostBody("wrong"), status: 401, code: "unauthorized", verifies: 1, attempts: 1},
		{name: "no password", body: addHostBody(""), status: 401, code: "unauthorized", verifies: 1, attempts: 1},
		{name: "an unknown field", body: strings.Replace(password, `{"label"`, `{"host_id":"h_mine","label"`, 1), status: 400, code: "bad_request"},
		// A mistake in the form costs no attempt, even with a wrong password.
		{name: "label", body: strings.Replace(addHostBody("wrong"), "Kitchen laptop", " ", 1), status: 400, code: "bad_request", details: map[string]any{"field": "label"}},
		{name: "busy", body: password, status: 429, code: "rate_limited", verifies: 1, attempts: 1, retryAfter: "1", mustRetry: true,
			prepare: func(_ *testing.T, h *Hub, _ string, _ store.ConsoleAccount) {
				verify := h.console.verify
				h.console.verify = func(password, record string) (bool, error) {
					_, _ = verify(password, record)
					return false, consoleauth.ErrBusy
				}
			}},
		{name: "too many attempts", body: password, status: 429, code: "rate_limited", mustRetry: true,
			prepare: func(t *testing.T, h *Hub, _ string, account store.ConsoleAccount) {
				// Signing in was the first attempt.
				for range 4 {
					if !h.console.passwordRate(httptest.NewRecorder(), h.now(), account.Username) {
						t.Fatal("the limit is lower than this test expects")
					}
				}
			}},
		{name: "a change in between ends the session", body: password, status: 401, code: "unauthorized", verifies: 1, attempts: 1, signedOut: true,
			prepare: func(t *testing.T, h *Hub, file string, account store.ConsoleAccount) {
				verify := h.console.verify
				h.console.verify = func(password, record string) (bool, error) {
					good, err := verify(password, record)
					consoleDB(t, file, "UPDATE ConsoleAccount SET auth_version=auth_version+1 WHERE id=?", account.ID)
					return good, err
				}
			}},
		{name: "the session has ended", body: password, status: 401, code: "unauthorized", signedOut: true,
			prepare: func(t *testing.T, _ *Hub, file string, _ store.ConsoleAccount) {
				consoleDB(t, file, "DELETE FROM ConsoleSession")
			}},
		{name: "ten computers", body: password, status: 409, code: "conflict", details: map[string]any{"limit": "host_token_limit"}, verifies: 1, attempts: 1,
			alreadyStored: store.MaxOwnHostTokens,
			prepare: func(t *testing.T, _ *Hub, file string, account store.ConsoleAccount) {
				for i := range store.MaxOwnHostTokens {
					n := strconv.Itoa(i)
					consoleDB(t, file, `INSERT INTO HostEnrollment(id,digest,owner_account_id,host_id,token_name,label,created_ms,expires_ms)
 VALUES(?,randomblob(32),?,?,?,'Earlier',1,9000000000000)`, "he_"+n, account.ID, "h_"+n, "ht_"+n)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, file := computerHub(t)
			account := consoleAccount(t, h, "Person", "member")
			b := connectorBrowser(t, h, "Person")
			verifies, verify := 0, h.console.verify
			h.console.verify = func(password, record string) (bool, error) { verifies++; return verify(password, record) }
			if tc.prepare != nil {
				tc.prepare(t, h, file, account)
			}
			before := h.console.aggregate.count
			w := b.post(h, addHostPath, tc.body)
			refusal := connectorJSON(t, w)["error"].(map[string]any)
			details := tc.details
			if details == nil {
				details = map[string]any{}
			}
			if w.Code != tc.status || refusal["code"] != tc.code || !reflect.DeepEqual(refusal["details"], details) {
				t.Fatalf("answered %d %v, want %d %s %v", w.Code, refusal, tc.status, tc.code, details)
			}
			if verifies != tc.verifies || h.console.aggregate.count-before != tc.attempts {
				t.Fatalf("%d password checks and %d attempts, want %d and %d", verifies, h.console.aggregate.count-before, tc.verifies, tc.attempts)
			}
			if retry := w.Header().Get("Retry-After"); (retry != "") != tc.mustRetry || (tc.retryAfter != "" && retry != tc.retryAfter) {
				t.Fatalf("Retry-After %q", retry)
			}
			if stored := consoleCount(t, file, "SELECT COUNT(*) FROM HostEnrollment"); stored != tc.alreadyStored {
				t.Fatalf("%d codes are stored, want %d", stored, tc.alreadyStored)
			}
			if code := connectorCall(h, "GET", "/v1/ui/session", "", nil, b.cookie).Code; (code == 401) != tc.signedOut {
				t.Fatalf("the session answers %d afterwards", code)
			}
		})
	}
}

// The console's routes take a session, its CSRF token and this origin, and never a machine's bearer.
// A computer or code of anyone else is as unknown as an invented one.
func TestOwnComputerRoutesKeepTheConsoleBoundaries(t *testing.T) {
	h, file := computerHub(t)
	consoleAccount(t, h, "Person", "member")
	consoleAccount(t, h, "Other", "operator")
	b, other := connectorBrowser(t, h, "Person"), connectorBrowser(t, h, "Other")
	row, token := b.addComputer(t, h)
	name := row["name"].(string)
	made := connectorJSON(t, b.post(h, addHostPath, addHostBody(consoleTestPassword)))["enrollment_id"].(string)
	if _, err := h.store.AddHostToken(t.Context(), "from-the-owner", "server"); err != nil {
		t.Fatal(err)
	}
	valid := http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}
	with := func(name string, values ...string) http.Header {
		header := valid.Clone()
		header[name] = values
		return header
	}
	for _, route := range []struct{ method, path, body string }{
		{"GET", ownHostsPath, ""},
		{"POST", addHostPath, addHostBody(consoleTestPassword)},
		{"POST", removeHostPath, `{"name":"` + name + `"}`},
	} {
		for what, try := range map[string]struct {
			header http.Header
			cookie *http.Cookie
			status int
		}{
			"no session":              {valid, nil, 401},
			"its own token":           {with("Authorization", "Bearer "+token), nil, 403},
			"the owner's token":       {with("Authorization", "Bearer test-secret"), nil, 403},
			"a bearer with a session": {with("Authorization", "Bearer "+token), b.cookie, 403},
			"another session's token": {with("X-Iris-Csrf", other.csrf), b.cookie, map[string]int{"GET": 401, "POST": 403}[route.method]},
		} {
			if w := connectorCall(h, route.method, route.path, route.body, try.header, try.cookie); w.Code != try.status {
				t.Errorf("%s %s with %s: %d %s, want %d", route.method, route.path, what, w.Code, w.Body.String(), try.status)
			}
		}
		if route.method == "GET" {
			continue
		}
		for what, try := range map[string]struct {
			header http.Header
			status int
		}{
			"no token": {with("X-Iris-Csrf"), 403}, "no origin": {with("Origin"), 403}, "another origin": {with("Origin", "https://assistant.example"), 401},
		} {
			if w := connectorCall(h, route.method, route.path, route.body, try.header, b.cookie); w.Code != try.status {
				t.Errorf("%s %s with %s: %d %s, want %d", route.method, route.path, what, w.Code, w.Body.String(), try.status)
			}
		}
	}

	if hosts, pending := other.ownHosts(t, h); len(hosts)+len(pending) != 0 {
		t.Fatalf("another person lists %v and %v", hosts, pending)
	}
	for field, taken := range map[string][]string{"name": {name, "from-the-owner"}, "enrollment_id": {made}} {
		unknown := other.post(h, removeHostPath, `{"`+field+`":"invented"}`)
		for _, id := range taken {
			if w := other.post(h, removeHostPath, `{"`+field+`":"`+id+`"}`); w.Code != 404 || w.Body.String() != unknown.Body.String() {
				t.Errorf("removing %s of someone else: %d %s, an invented one: %s", id, w.Code, w.Body.String(), unknown.Body.String())
			}
		}
	}
	for _, body := range []string{`{}`, `{"name":"` + name + `","enrollment_id":"` + made + `"}`, `{"host_id":"` + row["host_id"].(string) + `"}`} {
		if w := b.post(h, removeHostPath, body); w.Code != 400 {
			t.Errorf("removing %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if hosts, pending := b.ownHosts(t, h); len(hosts) != 1 || len(pending) != 1 {
		t.Fatalf("after all refusals the person lists %v and %v", hosts, pending)
	}
	if w := connectorCall(h, "GET", tokenScopePath+"?host="+row["host_id"].(string), "", bearer(token)); w.Code != 200 {
		t.Fatal("a refused removal ended the token", w.Code)
	}
	consoleDB(t, file, "DELETE FROM ConsoleSession")
	if w := connectorCall(h, "GET", ownHostsPath, "", nil, b.cookie); w.Code != 401 {
		t.Errorf("an ended session lists: %d %s", w.Code, w.Body.String())
	}
}

// The route for a code takes nothing else: no console session, and it reads no bearer.
func TestTheCodeRouteTakesOnlyACode(t *testing.T) {
	h, file := computerHub(t)
	consoleAccount(t, h, "Person", "member")
	b := connectorBrowser(t, h, "Person")
	row, token := b.addComputer(t, h)
	code := connectorJSON(t, b.post(h, addHostPath, addHostBody(consoleTestPassword)))["code"].(string)
	body := `{"code":"` + code + `"}`
	for _, tc := range []struct {
		name, method, body string
		header             http.Header
		cookie             *http.Cookie
		status             int
		code               string
	}{
		{"a console session", "POST", body, http.Header{"Origin": {connectorOrigin}, "X-Iris-Csrf": {b.csrf}}, b.cookie, 403, "forbidden"},
		{"an ended session", "POST", body, nil, &http.Cookie{Name: consoleCookieName, Value: "ended"}, 403, "forbidden"},
		{"a page of another site", "POST", body, http.Header{"Origin": {"https://assistant.example"}}, nil, 401, "unauthorized"},
		{"another method", "GET", "", nil, nil, 401, "unauthorized"},
		{"no JSON", "POST", code, nil, nil, 400, "bad_request"},
		{"no code", "POST", `{}`, nil, nil, 401, "unauthorized"},
		{"an invented code", "POST", `{"code":"` + strings.Repeat("A", 43) + `"}`, nil, nil, 401, "unauthorized"},
	} {
		w := connectorCall(h, tc.method, enrollPath, tc.body, tc.header, tc.cookie)
		refusal := connectorJSON(t, w)["error"].(map[string]any)
		if w.Code != tc.status || refusal["code"] != tc.code || strings.Contains(w.Body.String(), code) {
			t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body.String(), tc.status, tc.code)
		}
	}
	requests := consoleCount(t, file, "SELECT requests FROM HostToken WHERE name=?", row["name"])
	if w := connectorCall(h, "POST", enrollPath, body, bearer(token)); w.Code != 200 {
		t.Fatal("the code no longer works", w.Code, w.Body.String())
	}
	if n := consoleCount(t, file, "SELECT requests FROM HostToken WHERE name=?", row["name"]); n != requests {
		t.Errorf("the route counted %d requests of a bearer that came with the code", n-requests)
	}
}

// Codes have a quota of their own: a flood of them stops neither other requests nor the reverse.
func TestCodesHaveTheirOwnQuota(t *testing.T) {
	h, _ := computerHub(t)
	h.Limits.AddressPerMinute = 2
	codes := func() *httptest.ResponseRecorder { return sendCode(h, "wrong") }
	others := func() *httptest.ResponseRecorder { return connectorCall(h, "GET", "/v1/ui/login", "", nil) }
	for name, try := range map[string]func() *httptest.ResponseRecorder{"codes": codes, "other requests": others} {
		for i := range 3 {
			w := try()
			if limited := w.Code == 429; limited != (i == 2) || limited != (w.Header().Get("Retry-After") != "") {
				t.Errorf("%s, request %d: %d, Retry-After %q", name, i+1, w.Code, w.Header().Get("Retry-After"))
			}
		}
	}
}

// Refused enrollment requests write at most one sampled log line per minute with a suppressed
// count, and never log the submitted code (#864, point 19).
func TestRefusedEnrollmentCodesAreLoggedAndSampled(t *testing.T) {
	h, _ := computerHub(t)
	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	now := time.Date(2026, 12, 25, 6, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	h.Limits.AddressPerMinute = 3

	const badGuess = "synthetic-wrong-enroll-code"
	if w := sendCode(h, badGuess); w.Code != http.StatusUnauthorized {
		t.Fatalf("first bad code status = %d, want 401", w.Code)
	}
	// Additional refusals within the same minute are counted, not logged line-by-line.
	if w := connectorCall(h, "POST", enrollPath, "{", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed enroll status = %d, want 400", w.Code)
	}
	if w := sendCode(h, badGuess); w.Code != http.StatusUnauthorized {
		t.Fatalf("second bad code status = %d, want 401", w.Code)
	}
	if w := sendCode(h, badGuess); w.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth enroll request status = %d, want 429", w.Code)
	}
	firstWindow := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(firstWindow) != 1 || !strings.Contains(firstWindow[0], `host enrollment refused: peer="127.0.0.1:1234" reason="enrollment_code"`) || strings.Contains(firstWindow[0], "suppressed=") {
		t.Fatalf("first window logs = %q", logs.String())
	}

	// Once the minute passes, the next refusal emits one line carrying the 3 suppressed refusals.
	now = now.Add(time.Minute)
	if w := connectorCall(h, "POST", enrollPath, `{"code":"`+badGuess+`"}`, nil, &http.Cookie{Name: consoleCookieName, Value: "x"}); w.Code != http.StatusForbidden {
		t.Fatalf("cookie refusal status = %d, want 403", w.Code)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], `host enrollment refused: peer="127.0.0.1:1234" reason="console_cookie" suppressed=3`) {
		t.Fatalf("sampled logs = %q", logs.String())
	}
	if strings.Contains(logs.String(), badGuess) {
		t.Fatalf("enrollment log leaked submitted code: %q", logs.String())
	}
}
