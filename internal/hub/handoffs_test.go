package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// handoffHub is a hub that keeps handoffs. It has two sessions on the computer desk, and a token of that
// computer which nobody has used yet. The lease of one session has run out, and the hub hasn't recorded
// that so far.
type handoffHub struct {
	*Hub
	file          string
	logged        *bytes.Buffer
	desk, revoked string
	live, lost    map[string]any
}

func newHandoffHub(t *testing.T) *handoffHub {
	t.Helper()
	hub, _, file := consoleSetup(t)
	if err := hub.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.store.EnableNotes(t.Context(), store.NoteLimits{}); err != nil {
		t.Fatal(err)
	}
	h := &handoffHub{Hub: hub, file: file, logged: &bytes.Buffer{}}
	h.Log = log.New(h.logged, "", 0)
	h.desk, h.revoked = h.addToken(t, "desk-token", "desk"), h.addToken(t, "attic-token", "desk")
	if _, err := h.store.RevokeToken(t.Context(), "attic-token"); err != nil {
		t.Fatal(err)
	}
	h.live, h.lost = h.register(t, "desk", "kingfisher", 4242), h.register(t, "desk", "heron", 4343)
	consoleDB(t, file, "UPDATE Execution SET deadline_tick_ms=-1 WHERE id=?", h.lost["execution_id"])
	return h
}

func (h *handoffHub) addToken(t *testing.T, name, host string) string {
	t.Helper()
	token, err := h.store.AddHostToken(t.Context(), name, host)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (h *handoffHub) register(t *testing.T, host, session string, pid int64) map[string]any {
	t.Helper()
	out, err := h.store.Call(t.Context(), "sessions", store.Request{Client: "claude", Host: host, SessionID: session, Source: "hook", Cwd: "/src/tool", Worktree: "/src/tool",
		RemoteURL: "https://example.com/team/tool.git", RootCommit: "root", ClientPID: pid, ClientPIDStartMS: 77, SingleSession: true})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tokenRow is what the hub has on record about a token. The inventory first takes in the uses that the
// hub has counted and not written yet.
func (h *handoffHub) tokenRow(t *testing.T, name string) map[string]any {
	t.Helper()
	inventory, err := h.store.TokenInventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range inventory["tokens"].([]map[string]any) {
		if row["name"] == name {
			return row
		}
	}
	t.Fatalf("the hub has no token %s", name)
	return nil
}

// ask sends a request as an agent does. SQLite waits five seconds for a busy writer, so an answer that
// needed the writer would miss the deadline here.
func (h *handoffHub) ask(t *testing.T, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, method, connectorOrigin+target, strings.NewReader(body))
	if token != "" {
		r.Header = bearer(token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if ctx.Err() != nil {
		t.Errorf("%s %s got no answer in four seconds", method, target)
	}
	return w
}

// answer is what an agent acts on.
type answer struct {
	status       int
	code, reason string
}

func answerOf(t *testing.T, w *httptest.ResponseRecorder) (answer, string) {
	t.Helper()
	var body struct {
		Error struct {
			Code, Message string
			Details       struct{ Reason string }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %q", w.Body)
	}
	return answer{w.Code, body.Error.Code, body.Error.Details.Reason}, body.Error.Message
}

func jsonText(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// handoffBodies are the routes of ADR 057, each with a body that it takes. The word kingfisher stands
// for a task's name or a note.
var handoffBodies = map[string]string{
	hubclient.BindExistingPath:  `{"client":"claude","host":"desk","session_id":"kingfisher"}`,
	hubclient.ListHandoffsPath:  `{"execution_id":"kingfisher","generation":1}`,
	hubclient.ReadHandoffPath:   `{"execution_id":"kingfisher","generation":1,"task":"kingfisher"}`,
	hubclient.RecordHandoffPath: `{"execution_id":"kingfisher","generation":1,"task":"kingfisher","text":"kingfisher","stream":"kingfisher","creation_generation":"kingfisher"}`,
}

// The client's own request names a session in each of its ways, and the answer says which one it is and
// nothing else. The session's ID is for the client, which has files of it.
func TestTheLookupRouteFindsALiveSession(t *testing.T) {
	h := newHandoffHub(t)
	want := map[string]any{"execution_id": h.live["execution_id"], "generation": float64(1), "repository_id": h.live["repository_id"], "session_id": "kingfisher"}
	for name, by := range map[string]hubclient.ExistingRequest{
		"handle":              {Execution: h.live["execution_id"].(string)},
		"session":             {SessionID: "kingfisher"},
		"process":             {ClientPID: 4242, ClientPIDStartMS: 77},
		"session and process": {SessionID: "kingfisher", ClientPID: 4242, ClientPIDStartMS: 77},
	} {
		t.Run(name, func(t *testing.T) {
			by.Client, by.Host = "claude", "desk"
			w := h.ask(t, "POST", hubclient.BindExistingPath, h.desk, jsonText(t, by))
			if got := connectorJSON(t, w); w.Code != http.StatusOK || !reflect.DeepEqual(got, want) {
				t.Errorf("got %d %v, want %v", w.Code, got, want)
			}
		})
	}
}

// The store decides these, and its tests have the details. Here they get the statuses of bind.
func TestTheLookupRouteSaysWhyItFindsNoSession(t *testing.T) {
	h := newHandoffHub(t)
	legacy, err := h.store.AddToken(t.Context(), "legacy-token")
	if err != nil {
		t.Fatal(err)
	}
	den, account := h.addToken(t, "den-token", "den"), consoleAccount(t, h.Hub, "Member", "member")
	consoleDB(t, h.file, "UPDATE HostToken SET owner_account_id=?,label='Laptop' WHERE name='den-token'", account.ID)
	h.register(t, "den", "stork", 4444)
	h.register(t, "desk", "crane", 4545)
	h.register(t, "desk", "egret", 4545)
	person := h.register(t, "desk", "wren", 4646)["execution_id"]
	consoleDB(t, h.file, "UPDATE Execution SET client='human' WHERE id=?", person)
	handle := func(id any) hubclient.ExistingRequest {
		return hubclient.ExistingRequest{Client: "claude", Host: "desk", Execution: id.(string)}
	}
	for name, tc := range map[string]struct {
		token string
		by    hubclient.ExistingRequest
		want  answer
	}{
		"the owner's bearer":            {"test-secret", handle(h.live["execution_id"]), answer{401, "unauthorized", "host_binding_required"}},
		"the owner for a person":        {"test-secret", handle(person), answer{401, "unauthorized", "host_binding_required"}},
		"a token without a host":        {legacy, handle(h.live["execution_id"]), answer{401, "unauthorized", "host_binding_required"}},
		"a token of another host":       {den, handle(h.live["execution_id"]), answer{401, "unauthorized", "host_mismatch"}},
		"an unknown handle":             {h.desk, handle("ex_missing"), answer{401, "unauthorized", "execution_unavailable"}},
		"a lost session":                {h.desk, handle(h.lost["execution_id"]), answer{409, "lost", ""}},
		"a session of another client":   {h.desk, hubclient.ExistingRequest{Client: "codex", Host: "desk", SessionID: "kingfisher"}, answer{409, "unbound", ""}},
		"two sessions of a process":     {h.desk, hubclient.ExistingRequest{Client: "claude", Host: "desk", ClientPID: 4545, ClientPIDStartMS: 77}, answer{409, "ambiguous", ""}},
		"a member without write access": {den, hubclient.ExistingRequest{Client: "claude", Host: "den", SessionID: "stork"}, answer{403, "forbidden", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, message := answerOf(t, h.ask(t, "POST", hubclient.BindExistingPath, tc.token, jsonText(t, tc.by))); got != tc.want {
				t.Errorf("got %v %q, want %v", got, message, tc.want)
			}
		})
	}
}

// note sends a request for the live session and expects the store's answer. It returns what a success says.
func (h *handoffHub) note(t *testing.T, path string, r store.NoteRequest, want answer) map[string]any {
	t.Helper()
	r.ExecutionID, r.Generation = h.live["execution_id"].(string), 1
	w := h.ask(t, "POST", path, h.desk, jsonText(t, r))
	if got, message := answerOf(t, w); got != want {
		t.Fatalf("%s: %v %q, want %v", path, got, message, want)
	}
	if strings.Contains(w.Body.String(), "session_id") {
		t.Errorf("%s: only the lookup names a session's ID: %s", path, w.Body)
	}
	return connectorJSON(t, w)
}

// What one session records, another one of the repository lists and reads, each on its own route.
func TestAHandoffGoesThroughTheRoutes(t *testing.T) {
	h := newHandoffHub(t)
	ok := answer{status: http.StatusOK}
	list := h.note(t, hubclient.ListHandoffsPath, store.NoteRequest{}, ok)
	if found, _ := list["handoffs"].([]any); found == nil || len(found) != 0 || list["can_record"] != true {
		t.Fatal("the list of a repository without handoffs:", list)
	}
	stream, generation := list["stream"].(string), list["creation_generation"].(string)
	first := h.note(t, hubclient.RecordHandoffPath, store.NoteRequest{Stream: stream, CreationGeneration: generation, Task: "issue-42", Text: "Half done."}, ok)
	note := first["note_id"].(string)
	h.note(t, hubclient.RecordHandoffPath, store.NoteRequest{Stream: stream, NoteID: note, ExpectedHead: 1, Text: "Done."}, ok)
	h.note(t, hubclient.RecordHandoffPath, store.NoteRequest{Stream: stream, NoteID: note, ExpectedHead: 1, Text: "Done twice."}, answer{409, "conflict", ""})

	h.live = h.register(t, "desk", "stork", 4646)
	list = h.note(t, hubclient.ListHandoffsPath, store.NoteRequest{}, ok)
	if listed := jsonText(t, list["handoffs"]); !strings.Contains(listed, note) || !strings.Contains(listed, "issue-42") || strings.Contains(listed, "one.") {
		t.Errorf("the list doesn't name the handoff, or shows its text: %s", listed)
	}
	for _, by := range []store.NoteRequest{{Task: "issue-42"}, {NoteID: note}} {
		read := h.note(t, hubclient.ReadHandoffPath, by, ok)
		if text := read["untrusted_data"].(map[string]any)["text"]; text != "Done." || read["head_sequence"] != 2.0 {
			t.Errorf("read by %+v: %v", by, read)
		}
	}
	h.note(t, hubclient.ReadHandoffPath, store.NoteRequest{Task: "issue-43"}, answer{404, "not_found", ""})
}

// A session gets six attempts to record in a minute, whether they succeed or not. The seventh is told when
// it may try again, in the header that an HTTP client knows and in the details that an agent sees.
func TestTheSeventhRecordingInAMinuteIsToldWhenToTryAgain(t *testing.T) {
	h := newHandoffHub(t)
	list := h.note(t, hubclient.ListHandoffsPath, store.NoteRequest{}, answer{status: http.StatusOK})
	record := store.NoteRequest{ExecutionID: h.live["execution_id"].(string), Generation: 1, Stream: list["stream"].(string),
		CreationGeneration: list["creation_generation"].(string), Task: "issue-42", Text: "Half done."}
	for attempt := 1; attempt <= 7; attempt++ {
		w := h.ask(t, "POST", hubclient.RecordHandoffPath, h.desk, jsonText(t, record))
		want := answer{status: http.StatusOK}
		if attempt > 1 {
			want = answer{409, "conflict", ""} // the first one has used up the generation
		}
		if attempt == 7 {
			want = answer{429, "rate_limited", ""}
		}
		if got, message := answerOf(t, w); got != want {
			t.Fatalf("attempt %d: %v %q, want %v", attempt, got, message, want)
		}
		after := w.Header().Get("Retry-After")
		if attempt < 7 {
			if after != "" {
				t.Errorf("attempt %d has Retry-After %q", attempt, after)
			}
			continue
		}
		seconds, err := strconv.Atoi(after)
		details := connectorJSON(t, w)["error"].(map[string]any)["details"].(map[string]any)
		if err != nil || seconds < 1 || seconds > 60 || details["retry_after_s"] != float64(seconds) {
			t.Errorf("Retry-After %q, details %v", after, details)
		}
	}
	// Reading goes on, and another session has its own six attempts.
	read := h.note(t, hubclient.ReadHandoffPath, store.NoteRequest{Task: "issue-42"}, answer{status: http.StatusOK})
	h.live = h.register(t, "desk", "stork", 4646)
	h.note(t, hubclient.RecordHandoffPath, store.NoteRequest{Stream: record.Stream, NoteID: read["note_id"].(string), ExpectedHead: 1, Text: "Done."}, answer{status: http.StatusOK})
}

// A hub keeps no handoffs unless its operator turns them on. It says so on each route, and the lookup of a
// session works as before.
func TestAHubWithoutHandoffsSaysSoOnEachRoute(t *testing.T) {
	hub, _, file := consoleSetup(t)
	h := &handoffHub{Hub: hub, file: file, logged: &bytes.Buffer{}}
	h.Log = log.New(h.logged, "", 0)
	if err := h.SetPublicURL(connectorOrigin); err != nil {
		t.Fatal(err)
	}
	h.desk, h.live = h.addToken(t, "desk-token", "desk"), h.register(t, "desk", "kingfisher", 4242)
	for path, body := range handoffBodies {
		want := answer{403, "notes_off", ""}
		if path == hubclient.BindExistingPath {
			want = answer{status: http.StatusOK}
		}
		if got, message := answerOf(t, h.ask(t, "POST", path, h.desk, body)); got != want {
			t.Errorf("%s: %v %q, want %v", path, got, message, want)
		}
	}
}

// A proxy may log an address. So these routes have no form that puts a task's name there.
func TestTheHandoffRoutesTakeOnlyAPost(t *testing.T) {
	h := newHandoffHub(t)
	for path, body := range handoffBodies {
		for _, method := range []string{"GET", "HEAD", "PUT", "PATCH", "DELETE", "OPTIONS"} {
			if got, message := answerOf(t, h.ask(t, method, path, h.desk, body)); got != (answer{404, "not_found", ""}) {
				t.Errorf("%s %s: %v %q", method, path, got, message)
			}
		}
	}
}

// A refusal repeats nothing of the request, because it can end up in a log. The fields that only bind
// has are refused too: a caller that sent one would expect something that the lookup doesn't do.
func TestTheHandoffRoutesTakeOneObjectWithTheirOwnFields(t *testing.T) {
	h := newHandoffHub(t)
	with := func(field string) func(string) string {
		return func(body string) string { return strings.TrimSuffix(body, "}") + "," + field + "}" }
	}
	instead := func(value string) func(string) string {
		return func(body string) string { return strings.Replace(body, `"kingfisher"`, value, 1) }
	}
	faults := map[string]func(string) string{
		"an unknown field":      with(`"kingfisher":"kingfisher"`),
		"a second object":       func(body string) string { return body + body },
		"trailing text":         func(body string) string { return body + " kingfisher" },
		"an array":              func(body string) string { return "[" + body + "]" },
		"an empty body":         func(string) string { return "" },
		"malformed UTF-8":       instead("\"kingfisher\xff\""),
		"an unpaired surrogate": instead(`"kingfisher\ud800"`),
		"a wrong type":          instead(`{"kingfisher":1}`),
	}
	ofBind := map[string]func(string) string{
		"succession_proof": with(`"succession_proof":true`),
		"wake_successor":   with(`"wake_successor":{"generation":2}`),
		"exclude":          with(`"exclude":"kingfisher"`),
		"cwd":              with(`"cwd":"/src/kingfisher"`),
	}
	for path, body := range handoffBodies {
		if got, message := answerOf(t, h.ask(t, "POST", path, h.desk, body)); got.status == 400 {
			t.Fatalf("%s refuses a body without a fault: %v %q", path, got, message)
		}
	}
	refused := func(path string, faults map[string]func(string) string) {
		for name, add := range faults {
			t.Run(path+" "+name, func(t *testing.T) {
				h.logged.Reset()
				w := h.ask(t, "POST", path, h.desk, add(handoffBodies[path]))
				if got, message := answerOf(t, w); got != (answer{400, "bad_request", ""}) {
					t.Errorf("got %v %q", got, message)
				}
				if strings.Contains(fmt.Sprint(w.Header(), w.Body, h.logged), "kingfisher") {
					t.Errorf("the request is repeated in %v %s or in the log %s", w.Header(), w.Body, h.logged)
				}
			})
		}
	}
	for path := range handoffBodies {
		refused(path, faults)
	}
	refused(hubclient.BindExistingPath, ofBind)
}

// The console and these routes share the decoder, and each has its own refusal.
func TestTheConsoleKeepsItsRefusalOfAMalformedBody(t *testing.T) {
	h := newHandoffHub(t)
	for body, want := range map[string]string{
		`{"username":"Person","colour":"blue"}`: "invalid console request",
		`{"username":"Person\ud800"}`:           "invalid console request",
		`{"username":"Person"} {}`:              "one JSON object is required",
	} {
		got, message := answerOf(t, h.ask(t, "POST", "/v1/admin/console/accounts", "test-secret", body))
		if got != (answer{400, "bad_request", ""}) || message != want {
			t.Errorf("%s: %v %q, want %q", body, got, message, want)
		}
	}
}

// Who may not ask learns nothing about the form. And a read doesn't say which kind of token it has
// refused, because finding that out takes the writer.
func TestTheHandoffRoutesCheckTheTokenBeforeTheBody(t *testing.T) {
	h := newHandoffHub(t)
	for path := range handoffBodies {
		t.Run(path, func(t *testing.T) {
			h.logged.Reset()
			answers := map[string]bool{}
			for _, token := range []string{"", "never-issued", h.revoked} {
				for _, body := range []string{"", "kingfisher", `["kingfisher"]`, `{"kingfisher":1}`, "{\"task\":\"kingfisher\xff\"}"} {
					w := h.ask(t, "POST", path, token, body)
					if got, message := answerOf(t, w); got != (answer{401, "unauthorized", ""}) {
						t.Errorf("%q: %v %q", body, got, message)
					}
					answers[w.Body.String()] = true
				}
			}
			said := fmt.Sprint(answers)
			if path != hubclient.RecordHandoffPath {
				if len(answers) != 1 {
					t.Errorf("a read tells refused tokens apart: %v", answers)
				}
				said += h.logged.String()
			}
			if strings.Contains(said, "attic-token") || strings.Contains(said, "kingfisher") {
				t.Errorf("a refusal names the token or repeats the body: %s", said)
			}
		})
	}
}

// Another call can hold the writer for a long time, and a read goes on meanwhile, also one that is
// refused. So it doesn't count its token's use, doesn't look up which token was refused, and records
// neither a host mismatch nor the loss of a session. What a read would write if the writer were free
// counts as well, so each request comes twice.
func TestReadingHandoffsNeitherWaitsForTheWriterNorWrites(t *testing.T) {
	h := newHandoffHub(t)
	type request struct {
		method, target, token, body string
		want                        answer
	}
	lookup := func(host string, session map[string]any) string {
		return jsonText(t, hubclient.ExistingRequest{Client: "claude", Host: host, Execution: session["execution_id"].(string)})
	}
	refused := answer{401, "unauthorized", ""}
	requests := []request{
		{"POST", hubclient.BindExistingPath, h.desk, lookup("desk", h.live), answer{status: 200}},
		{"POST", hubclient.BindExistingPath, h.desk, lookup("desk", h.lost), answer{409, "lost", ""}},
		{"POST", hubclient.BindExistingPath, h.desk, lookup("laptop", h.live), answer{401, "unauthorized", "host_mismatch"}},
		{"GET", tokenScopePath + "?host=desk", h.desk, "", answer{status: 200}},
		{"GET", tokenScopePath + "?host=laptop", h.desk, "", answer{401, "unauthorized", "host_mismatch"}},
	}
	for _, session := range []map[string]any{h.live, h.lost} {
		by := store.NoteRequest{ExecutionID: session["execution_id"].(string), Generation: 1}
		list, read := answer{status: 200}, answer{404, "not_found", ""}
		if session["execution_id"] == h.lost["execution_id"] {
			list, read = answer{409, "lost", ""}, answer{409, "lost", ""}
		}
		requests = append(requests, request{"POST", hubclient.ListHandoffsPath, h.desk, jsonText(t, by), list})
		by.Task = "kingfisher"
		requests = append(requests, request{"POST", hubclient.ReadHandoffPath, h.desk, jsonText(t, by), read})
	}
	for _, token := range []string{h.revoked, "never-issued"} {
		requests = append(requests, request{"GET", tokenScopePath + "?host=desk", token, "", refused})
		for _, path := range []string{hubclient.BindExistingPath, hubclient.ListHandoffsPath, hubclient.ReadHandoffPath} {
			requests = append(requests, request{"POST", path, token, handoffBodies[path], refused})
		}
	}
	askAll := func(t *testing.T) {
		for _, r := range requests {
			got, message := answerOf(t, h.ask(t, r.method, r.target, r.token, r.body))
			if got != r.want {
				t.Errorf("%s %s with %s: %v %q, want %v", r.method, r.target, r.body, got, message, r.want)
			}
		}
	}
	busy, err := sql.Open("sqlite", h.file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = busy.Close() })
	busy.SetMaxOpenConns(1)
	// commits changes with each commit of the hub. It counts for the connection that asks.
	commits := func() (n int) {
		if err := busy.QueryRow("PRAGMA data_version").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	token, before := h.tokenRow(t, "desk-token"), commits()
	if _, err := busy.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	t.Run("while another connection holds the writer", askAll)
	if _, err := busy.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	t.Run("with a free writer", askAll)
	if after := commits(); after != before {
		t.Errorf("the hub has committed something: %d, then %d", before, after)
	}
	if after := h.tokenRow(t, "desk-token"); after["last_used_ms"] != nil || after["denied_mismatch_ms"] != nil || !reflect.DeepEqual(after, token) {
		t.Errorf("the token's record was %v and is %v", token, after)
	}
	if n := consoleCount(t, h.file, "SELECT COUNT(*) FROM Execution WHERE state='active' AND id=?", h.lost["execution_id"]); n != 1 {
		t.Error("a read has recorded the loss of a session")
	}
	if text := h.logged.String(); strings.Contains(text, "attic-token") || !strings.Contains(text, "authentication failed") {
		t.Errorf("the log names the revoked token, or says nothing of the refusals: %s", text)
	}
}

// Recording writes anyway. So it counts its token and tells refused ones apart as every other route of
// an agent does, here bind.
func TestRecordingAHandoffIsAnOrdinaryMachineCall(t *testing.T) {
	refusals := map[string][]string{}
	for path, body := range map[string]string{
		"/v1/bind":                  handoffBodies[hubclient.BindExistingPath],
		hubclient.RecordHandoffPath: handoffBodies[hubclient.RecordHandoffPath],
	} {
		h := newHandoffHub(t)
		if row := h.tokenRow(t, "desk-token"); row["requests"] != int64(0) || row["last_used_ms"] != nil {
			t.Fatalf("the token was used before: %v", row)
		}
		h.ask(t, "POST", path, h.desk, body)
		if row := h.tokenRow(t, "desk-token"); row["requests"] != int64(1) || row["last_used_ms"] == nil {
			t.Errorf("%s: the use of the token isn't counted: %v", path, row)
		}
		for _, token := range []string{"", "never-issued", h.revoked} {
			h.logged.Reset()
			w := h.ask(t, "POST", path, token, body)
			refusals[path] = append(refusals[path], fmt.Sprint(w.Code, " ", w.Body, h.logged))
		}
	}
	got, want := refusals[hubclient.RecordHandoffPath], refusals["/v1/bind"]
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recording refuses tokens with\n%s\nand bind with\n%s", got, want)
	}
	if !strings.Contains(got[2], `revoked token \"attic-token\"`) {
		t.Errorf("the log doesn't say which revoked token is still in use: %s", got[2])
	}
}

// Reading the scope of a token writes nothing. Any other method there is an ordinary call to a route
// that doesn't exist.
func TestOnlyReadingATokensScopeIsNotCounted(t *testing.T) {
	h := newHandoffHub(t)
	for method, uses := range map[string]int64{"GET": 0, "HEAD": 0, "POST": 1, "PUT": 1, "DELETE": 1} {
		t.Run(method, func(t *testing.T) {
			token := h.addToken(t, "desk-"+method, "desk")
			h.ask(t, method, tokenScopePath+"?host=desk", token, "")
			if row := h.tokenRow(t, "desk-"+method); row["requests"] != uses {
				t.Errorf("%v uses are counted, want %d", row["requests"], uses)
			}
			h.logged.Reset()
			h.ask(t, method, tokenScopePath+"?host=desk", h.revoked, "")
			if named := strings.Contains(h.logged.String(), "attic-token"); named != (uses == 1) {
				t.Errorf("the log of a revoked token: %s", h.logged)
			}
		})
	}
}
