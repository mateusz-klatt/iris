package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// noteText stands for anything a person wrote: it must not reach a log or a refusal.
const noteText = "synthetic-private-note"

var noteRoutes = []string{
	"handoffs/list", "handoffs/read", "handoffs/history", "handoffs/record", "handoffs/correct", "handoffs/withdraw",
	"handoffs/delete/preview", "handoffs/delete", "handoffs/sharing", "handoffs/purge/preview", "handoffs/purge",
	"preferences/list", "preferences/read", "preferences/history", "preferences/record", "preferences/correct", "preferences/withdraw",
	"preferences/delete/preview", "preferences/delete", "preferences/purge/preview", "preferences/purge",
}

type noteCall struct {
	ctx       context.Context
	operation string
	request   store.NoteRequest
}

// noteConsole is a hub with one signed-in member. Its notes seam records each call and gives answer.
type noteConsole struct {
	hub     *Hub
	base    string
	browser consoleBrowser
	calls   []noteCall
	answer  func() (map[string]any, error)
}

func noteSetup(t *testing.T) *noteConsole {
	t.Helper()
	h, server, _ := consoleSetup(t)
	_, cookie, csrf := routeConsoleAccount(t, h, "Member", "member")
	c := &noteConsole{hub: h, base: server.URL, browser: consoleBrowser{cookie: cookie, csrf: csrf}}
	c.answer = func() (map[string]any, error) { return map[string]any{}, nil }
	h.console.notes = func(s *store.Store, ctx context.Context, operation string, r store.NoteRequest) (map[string]any, error) {
		if s != h.store {
			t.Error("the notes were asked of another store")
		}
		c.calls = append(c.calls, noteCall{ctx, operation, r})
		return c.answer()
	}
	return c
}

// do sends body as it is, because several tests need one that is not JSON. A status of 0 accepts
// any: the statuses of the note refusals belong to errorStatus and its tests.
func (c *noteConsole) do(t *testing.T, method, route, body string, b consoleBrowser, status int) *httptest.ResponseRecorder {
	t.Helper()
	return c.serve(t, c.request(method, route, body, b), status)
}

func (c *noteConsole) request(method, route, body string, b consoleBrowser) *http.Request {
	r := httptest.NewRequest(method, c.base+"/v1/ui/"+route, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Origin", c.base)
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	if b.csrf != "" {
		r.Header.Set("X-Iris-CSRF", b.csrf)
	}
	return r
}

func (c *noteConsole) serve(t *testing.T, r *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c.hub.ServeHTTP(w, r)
	if status != 0 && w.Code != status {
		t.Fatalf("%s %s: status %d, wanted %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
	}
	return w
}

func noteErrorCode(t *testing.T, w *httptest.ResponseRecorder) any {
	t.Helper()
	refusal, ok := consoleJSON(t, w)["error"].(map[string]any)
	if !ok {
		t.Fatalf("answer is not a refusal: %s", w.Body)
	}
	return refusal["code"]
}

func TestConsoleNoteRoutesPassOperationAndRequestToTheStore(t *testing.T) {
	const body = `{"execution_id":"ex_1","generation":2,"repository_id":"re_1","task":"issue-42","name":"editor","note_id":"nt_1",
		"before":"b_1","stream":"st_1","creation_generation":"cg_1","expected_head":7,"text":"line\none","source_commit":"abc",
		"valid_at":"2027-01-01T01:00:00Z","recorded_at":"2027-01-01T02:00:00Z","valid_from":"2027-01-01T03:00:00Z",
		"valid_until":"2027-01-01T04:00:00Z","sharing":"read"}`
	want := store.NoteRequest{ExecutionID: "ex_1", Generation: 2, RepositoryID: "re_1", Task: "issue-42", Name: "editor", NoteID: "nt_1",
		Before: "b_1", Stream: "st_1", CreationGeneration: "cg_1", ExpectedHead: 7, Text: "line\none", SourceCommit: "abc",
		ValidAt: "2027-01-01T01:00:00Z", RecordedAt: "2027-01-01T02:00:00Z", ValidFrom: "2027-01-01T03:00:00Z",
		ValidUntil: "2027-01-01T04:00:00Z", Sharing: "read"}
	c := noteSetup(t)
	for i, route := range noteRoutes {
		c.do(t, "POST", route, body, c.browser, 200)
		if len(c.calls) != i+1 {
			t.Fatalf("%s: %d store calls, wanted %d", route, len(c.calls), i+1)
		}
		if got := c.calls[i]; got.operation != route || got.request != want {
			t.Fatalf("%s reached the store as %q with %+v", route, got.operation, got.request)
		}
	}
}

// The store reads the account from the context alone. Ending the browser's session, while another
// one stays open, shows that the context names exactly that session.
func TestConsoleNotesAttachTheSignedInSession(t *testing.T) {
	c := noteSetup(t)
	routeConsoleAccount(t, c.hub, "Other", "operator")
	c.do(t, "POST", "preferences/list", `{}`, c.browser, 200)
	ctx := c.calls[0].ctx
	if _, err := c.hub.store.Call(ctx, "ui_overview", store.Request{}); err != nil {
		t.Fatal("the attached session is not usable", err)
	}
	if err := c.hub.store.DeleteConsoleSession(t.Context(), c.hub.console.mac("session", c.browser.cookie.Value)); err != nil {
		t.Fatal(err)
	}
	_, err := c.hub.store.Call(ctx, "ui_overview", store.Request{})
	var refusal *store.Error
	if !errors.As(err, &refusal) || refusal.Code != "unauthorized" {
		t.Fatalf("after the session ended the store answered %v", err)
	}
}

func TestConsoleNotesRouteOnlyTheirPostsAndNames(t *testing.T) {
	c := noteSetup(t)
	for _, route := range noteRoutes {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			if code := noteErrorCode(t, c.do(t, method, route, "", c.browser, 404)); code != "not_found" {
				t.Fatalf("%s %s: %v", method, route, code)
			}
		}
	}
	for _, route := range []string{"handoffs", "handoffs/", "handoffs/list/", "handoffs/unknown", "handoffs/read/nt_1",
		"handoffs/record/preview", "preferences/sharing", "preferences/unknown", "notes/list"} {
		if code := noteErrorCode(t, c.do(t, "POST", route, `{}`, c.browser, 404)); code != "not_found" {
			t.Fatalf("POST %s: %v", route, code)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("an unknown route reached the store: %q", c.calls[0].operation)
	}
}

// Each request also has a malformed body, so a check of the form that came first would answer 400.
func TestConsoleNotesCheckTheCredentialBeforeTheForm(t *testing.T) {
	c := noteSetup(t)
	_, endedCookie, endedCSRF := routeConsoleAccount(t, c.hub, "Ended", "operator")
	if err := c.hub.store.DeleteConsoleSession(t.Context(), c.hub.console.mac("session", endedCookie.Value)); err != nil {
		t.Fatal(err)
	}
	reads := map[string]bool{
		"handoffs/list": true, "handoffs/read": true, "handoffs/history": true, "handoffs/delete/preview": true, "handoffs/purge/preview": true,
		"preferences/list": true, "preferences/read": true, "preferences/history": true, "preferences/delete/preview": true, "preferences/purge/preview": true,
	}
	for _, route := range noteRoutes {
		// A read with the CSRF token of another session is answered as a GET is, so the page signs out.
		replacedStatus, replacedError := 403, map[string]any{"code": "forbidden", "message": "valid console CSRF token required", "details": map[string]any{}}
		if reads[route] {
			replacedStatus, replacedError = 401, consoleJSON(t, c.do(t, "GET", "session", "", consoleBrowser{c.browser.cookie, endedCSRF}, 401))["error"].(map[string]any)
			if replacedError["message"] != "console session changed" {
				t.Fatalf("a GET answers %v", replacedError)
			}
		}
		w := c.do(t, "POST", route, `{"text":`, consoleBrowser{c.browser.cookie, endedCSRF}, replacedStatus)
		if got := consoleJSON(t, w)["error"]; !reflect.DeepEqual(got, replacedError) {
			t.Fatalf("%s, CSRF token of another session: %v, wanted %v", route, got, replacedError)
		}
		for _, test := range []struct {
			name    string
			browser consoleBrowser
			status  int
			code    string
		}{
			{"no session", consoleBrowser{}, 401, "unauthorized"},
			{"no CSRF header", consoleBrowser{cookie: c.browser.cookie}, 403, "forbidden"},
			{"ended session", consoleBrowser{endedCookie, endedCSRF}, 401, "unauthorized"},
			{"signed in", c.browser, 400, "bad_request"},
		} {
			if code := noteErrorCode(t, c.do(t, "POST", route, `{"text":`, test.browser, test.status)); code != test.code {
				t.Fatalf("%s, %s: %v", route, test.name, code)
			}
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("a refused request reached the store: %q", c.calls[0].operation)
	}
}

func TestConsoleNotesTakeNothingFromTheAddress(t *testing.T) {
	c := noteSetup(t)
	const want = `{"error":{"code":"bad_request","message":"a note route takes no query string","details":{}}}`
	for _, route := range noteRoutes {
		// The body is malformed too, so the fixed message also shows which check came first.
		w := c.do(t, "POST", route+"?task="+noteText, `{"text":`, c.browser, 400)
		if got := strings.TrimSpace(w.Body.String()); got != want {
			t.Fatalf("%s: %s", route, got)
		}
		c.do(t, "POST", route+"?task="+noteText, `{}`, c.browser, 400)
		if code := noteErrorCode(t, c.do(t, "POST", route+"?task="+noteText, `{}`, consoleBrowser{}, 401)); code != "unauthorized" {
			t.Fatalf("%s: without a session: %v", route, code)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("a request with a query string reached the store: %q", c.calls[0].operation)
	}
}

func TestConsoleNotesRefuseMachinesAndOtherOrigins(t *testing.T) {
	c := noteSetup(t)
	hostToken, err := c.hub.store.AddHostToken(t.Context(), "computer", memberHost)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range noteRoutes {
		for name, token := range map[string]string{"owner": "test-secret", "host": hostToken, "unknown": "unknown"} {
			for _, browser := range []consoleBrowser{{}, c.browser} {
				r := c.request("POST", route, `{}`, browser)
				r.Header.Set("Authorization", "Bearer "+token)
				if code := noteErrorCode(t, c.serve(t, r, 403)); code != "forbidden" {
					t.Fatalf("%s, %s bearer, cookie %t: %v", route, name, browser.cookie != nil, code)
				}
			}
		}
		// The hub refuses a foreign origin for every route, and the console a missing one.
		for _, test := range []struct {
			origin string
			status int
			code   string
		}{{"", 403, "forbidden"}, {"https://attacker.invalid", 401, "unauthorized"}, {"null", 401, "unauthorized"}} {
			r := c.request("POST", route, `{}`, c.browser)
			r.Header.Del("Origin")
			if test.origin != "" {
				r.Header.Set("Origin", test.origin)
			}
			if code := noteErrorCode(t, c.serve(t, r, test.status)); code != test.code {
				t.Fatalf("%s, origin %q: %v", route, test.origin, code)
			}
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("a refused request reached the store: %q", c.calls[0].operation)
	}
}

func TestConsoleNotesRefuseABodyOverTheLimit(t *testing.T) {
	c := noteSetup(t)
	body := `{"text":"` + strings.Repeat("x", 64<<10) + `"}`
	for _, route := range noteRoutes {
		for _, length := range []int64{int64(len(body)), -1} { // declared, and found out while reading
			r := c.request("POST", route, body, c.browser)
			r.ContentLength = length
			w := c.serve(t, r, 413)
			if code := noteErrorCode(t, w); code != "too_large" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s, length %d: %v with %v", route, length, code, w.Header())
			}
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("an oversized request reached the store: %q", c.calls[0].operation)
	}
}

func TestConsoleNotesRefuseAnotherFormWithoutRepeatingIt(t *testing.T) {
	c := noteSetup(t)
	for name, body := range map[string]string{
		"unknown field":      `{"text":"` + noteText + `","` + noteText + `":1}`,
		"field of mail":      `{"body":"` + noteText + `"}`,
		"wrong type":         `{"text":"` + noteText + `","expected_head":"` + noteText + `"}`,
		"cut off":            `{"text":"` + noteText,
		"second object":      `{"text":"` + noteText + `"}{}`,
		"invalid UTF-8":      "{\"text\":\"" + noteText + "\xff\"}",
		"unpaired surrogate": `{"text":"` + noteText + `\ud800"}`,
		"empty":              "",
	} {
		w := c.do(t, "POST", "handoffs/record", body, c.browser, 400)
		if code := noteErrorCode(t, w); code != "bad_request" {
			t.Errorf("%s: %v", name, code)
		}
		if strings.Contains(w.Body.String(), noteText) {
			t.Errorf("%s: the refusal repeats the request: %s", name, w.Body)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("a malformed request reached the store: %+v", c.calls[0].request)
	}
}

func TestConsoleNoteRefusalsReachTheClientWithCodeAndDetails(t *testing.T) {
	c := noteSetup(t)
	for _, test := range []struct {
		code    string
		details any
		want    string
	}{
		{"notes_off", map[string]any{}, `{}`},
		{"scope_closed", map[string]any{"reason": "purge"}, `{"reason":"purge"}`},
		{"stale_generation", nil, `{}`},
		{"stale_stream", map[string]any{}, `{}`},
		{"conflict", map[string]any{"note_id": "nt_1", "head_sequence": int64(7)}, `{"head_sequence":7,"note_id":"nt_1"}`},
		{"history_expired", map[string]any{"earliest": "2027-01-01T00:00:00.000Z"}, `{"earliest":"2027-01-01T00:00:00.000Z"}`},
		{"too_large", map[string]any{"limit": "note_text_limit", "max": 4096}, `{"limit":"note_text_limit","max":4096}`},
		{"temporarily_unavailable", map[string]any{}, `{}`},
		{"rate_limited", map[string]any{"retry_after_s": int64(17)}, `{"retry_after_s":17}`},
	} {
		c.answer = func() (map[string]any, error) {
			return nil, &store.Error{Code: test.code, Message: "refused", Details: test.details}
		}
		w := c.do(t, "POST", "handoffs/record", `{}`, c.browser, 0)
		want := `{"error":{"code":"` + test.code + `","message":"refused","details":` + test.want + `}}`
		if got := strings.TrimSpace(w.Body.String()); got != want {
			t.Errorf("%s: %s, wanted %s", test.code, got, want)
		}
		if w.Code < 400 {
			t.Errorf("%s: a refusal was answered with status %d", test.code, w.Code)
		}
	}
}

func TestConsoleNotesAnswerTheStoresMapAndLogNoContent(t *testing.T) {
	c := noteSetup(t)
	var lines bytes.Buffer
	c.hub.Log = log.New(&lines, "", 0)
	c.hub.AccessLog = true
	const answer = `{"stream":"st_1","can_record":true,"note_id":"nt_1","head_sequence":7,"state":"fact",
		"version":{"sequence":7,"author":{"kind":"person","account_id":"ca_1"}},
		"untrusted_data":{"task":"issue-42","text":"` + noteText + ` <b>","author_name":"Member"}}`
	var want map[string]any
	if err := json.Unmarshal([]byte(answer), &want); err != nil {
		t.Fatal(err)
	}
	c.answer = func() (map[string]any, error) { return want, nil }
	w := c.do(t, "POST", "handoffs/read", `{"task":"`+noteText+`"}`, c.browser, 200)
	if got := consoleJSON(t, w); !reflect.DeepEqual(got, want) {
		t.Fatalf("answer %v, wanted %v", got, want)
	}
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers %v", w.Header())
	}
	// A failure that is not a refusal may quote what was written, so neither answer nor log shows it.
	c.answer = func() (map[string]any, error) { return nil, errors.New("storage failed on " + noteText) }
	w = c.do(t, "POST", "handoffs/record", `{"text":"`+noteText+`"}`, c.browser, 400)
	if strings.Contains(w.Body.String(), noteText) {
		t.Fatalf("the failure shows content: %s", w.Body)
	}
	w = c.do(t, "POST", "handoffs/record", `{"text":"`+noteText, c.browser, 400)
	if strings.Contains(w.Body.String(), noteText) {
		t.Fatalf("the refusal shows content: %s", w.Body)
	}
	// The hub writes no line at all for a request with a cookie, neither for an answer nor for a
	// failure: the access log is about bearers.
	if lines.Len() != 0 {
		t.Fatalf("the log has lines: %s", lines.String())
	}
	// A bearer on the same route is logged, so the log above was not empty for want of a logger.
	// Its line has the path, without the query string or the body.
	r := c.request("POST", "handoffs/record?task="+noteText, `{"text":"`+noteText+`"}`, c.browser)
	r.Header.Set("Authorization", "Bearer test-secret")
	c.serve(t, r, 403)
	if line := lines.String(); !strings.Contains(line, `path="/v1/ui/handoffs/record"`) || strings.Contains(line, noteText) {
		t.Fatalf("the log of a bearer is %q", line)
	}
}

// Without a replaced seam the hub asks its own store, where notes are off by default.
func TestConsoleNotesUseTheHubsStore(t *testing.T) {
	h, server, _ := consoleSetup(t)
	_, cookie, csrf := routeConsoleAccount(t, h, "Member", "member")
	c := &noteConsole{hub: h, base: server.URL}
	w := c.do(t, "POST", "preferences/list", `{}`, consoleBrowser{cookie, csrf}, 0)
	if code := noteErrorCode(t, w); code != "notes_off" {
		t.Fatalf("the store answered %v", code)
	}
}
