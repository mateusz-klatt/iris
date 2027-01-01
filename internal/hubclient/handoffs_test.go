package hubclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The hub takes the evidence from the fields that are there, and it refuses one that this lookup doesn't
// have. So the body holds the client, the host and what the caller has set.
func TestBindExistingSendsOnlyTheEvidenceThatIsSet(t *testing.T) {
	var request, token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request, token = r.Method+" "+r.URL.RequestURI()+" "+string(body), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"execution_id":"ex_1","generation":4,"repository_id":"rp_1","session_id":"S"}`))
	}))
	defer srv.Close()
	c := &Client{Config: staticConfig{url: srv.URL, token: "tok"}}
	for _, tc := range []struct {
		name string
		by   ExistingRequest
		body string
	}{
		{"handle", ExistingRequest{Client: "codex", Host: "host", Execution: "ex_1"},
			`{"client":"codex","host":"host","execution":"ex_1"}`},
		{"session", ExistingRequest{Client: "codex", Host: "host", SessionID: "S"},
			`{"client":"codex","host":"host","session_id":"S"}`},
		{"client process", ExistingRequest{Client: "claude", Host: "host", ClientPID: 42, ClientPIDStartMS: 1800000000123},
			`{"client":"claude","host":"host","client_pid":42,"client_pid_start_ms":1800000000123}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := c.BindExisting(t.Context(), tc.by)
			if want := (Existing{ExecutionID: "ex_1", Generation: 4, RepositoryID: "rp_1", SessionID: "S"}); err != nil || found != want {
				t.Errorf("found %+v, %v", found, err)
			}
			if want := "POST /v1/bind/existing " + tc.body; request != want || token != "Bearer tok" {
				t.Errorf("sent %s with %q\nwant %s", request, token, want)
			}
		})
	}
}

// The caller decides by the code and the reason what to do next: bind in the ordinary way, have the token
// repaired, or live with an older hub. A refusal finds no session.
func TestBindExistingKeepsTheHubsRefusal(t *testing.T) {
	var status int
	var answer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := &Client{Config: staticConfig{url: srv.URL, token: "tok"}}
	for _, tc := range []struct {
		name, code, message, reason string
		status                      int
		older                       bool
	}{
		{name: "the session has ended", status: 409, code: "lost", message: "reattach the session"},
		{name: "no live session", status: 409, code: "unbound", message: "no positive binding"},
		{name: "a session that this host doesn't have", status: 401, code: "unauthorized", message: "Execution unavailable", reason: ExecutionUnavailableReason},
		{name: "a token of another host", status: 401, code: "unauthorized", message: "another host", reason: "host_mismatch"},
		{name: "a hub without this route", status: 404, code: "not_found", message: "unknown API route", older: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			answer = `{"error":{"code":"` + tc.code + `","message":"` + tc.message + `","details":{"reason":"` + tc.reason + `"}}}`
			found, err := c.BindExisting(t.Context(), ExistingRequest{Client: "codex", Host: "host", SessionID: "S"})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Message != tc.message || refusal.Reason() != tc.reason {
				t.Errorf("the refusal became %#v", err)
			}
			if found != (Existing{}) || OlderHub(err) != tc.older {
				t.Errorf("found %+v, older hub %v", found, OlderHub(err))
			}
		})
	}
}
