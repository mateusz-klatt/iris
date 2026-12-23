package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

type tokenConfig struct{ url string }

func (c tokenConfig) HubURL() string       { return c.url }
func (tokenConfig) Token() (string, error) { return "secret", nil }

func tokenClient(t *testing.T, handler http.HandlerFunc) *hubclient.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &hubclient.Client{Config: tokenConfig{server.URL}}
}

func TestTokenAddPrintsTheNewToken(t *testing.T) {
	var host string
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		host = body["host"]
		_, _ = w.Write([]byte(`{"token":"tok"}`))
	})
	var out bytes.Buffer
	if err := tokenCommand(context.Background(), client, []string{"add", "laptop"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "tok\n" || host != "laptop" {
		t.Fatalf("%q %q", out.String(), host)
	}
}

func TestTokenListShowsEachState(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tokens":[{"name":"a"},{"name":"b","revoked_ms":5}]}`))
	})
	var out bytes.Buffer
	if err := tokenCommand(context.Background(), client, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "a\tactive\nb\trevoked\n" {
		t.Fatalf("%q", out.String())
	}
}

func TestTokenListShowsHostInventoryWithoutTerminalControls(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"host_token_mode":"compatibility","legacy_owner_last_machine_use_ms":1001,"tokens":[
			{"name":"bound","host_id":"Desk-Ż\t\n\u001b[2J\u202e","last_used_ms":2001},
			{"name":"legacy","revoked_ms":4000,"host_id":null,"last_used_ms":null,"last_machine_use_ms":3001}
		]}`)
	})
	var out bytes.Buffer
	if err := tokenCommand(t.Context(), client, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	want := "host_token_mode\t\"compatibility\"\nlegacy_owner_last_machine_use\t1970-01-01T00:00:01.001Z\n" +
		"bound\tactive\thost_id=\"Desk-\\u017b\\t\\n\\x1b[2J\\u202e\"\tlast_used=1970-01-01T00:00:02.001Z\n" +
		"legacy\trevoked\thost_id=unbound\tlast_used=never\tlast_machine_use=1970-01-01T00:00:03.001Z\n"
	if out.String() != want {
		t.Fatalf("inventory = %q, want %q", out.String(), want)
	}
}

// Any person with a console account can choose a label, and it ends up in the owner's terminal.
func TestTokenListShowsWhoseComputerATokenIsFor(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"host_token_mode":"compatibility","tokens":[
			{"name":"ht_0123456789abcdef","host_id":"h_0123456789abcdef","owner_account_id":"ca_1","label":"Zażółć\u009b2J\u202e"},
			{"name":"server","host_id":"server"}
		]}`)
	})
	var out bytes.Buffer
	if err := tokenCommand(t.Context(), client, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	want := "host_token_mode\t\"compatibility\"\nlegacy_owner_last_machine_use\tnever\n" +
		"ht_0123456789abcdef\tactive\thost_id=\"h_0123456789abcdef\"\tlast_used=never\towner=ca_1\tlabel=\"Za\\u017c\\u00f3\\u0142\\u0107\\u009b2J\\u202e\"\n" +
		"server\tactive\thost_id=\"server\"\tlast_used=never\n"
	if out.String() != want {
		t.Fatalf("inventory = %q, want %q", out.String(), want)
	}
}

func TestTokenListWithOldHubLastUseAndNoMode(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"tokens":[{"name":"legacy","last_used_ms":0}]}`)
	})
	var out bytes.Buffer
	if err := tokenCommand(t.Context(), client, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	if want := "legacy\tactive\tlast_used=1970-01-01T00:00:00Z\n"; out.String() != want {
		t.Fatalf("inventory = %q, want %q", out.String(), want)
	}
}

func TestTokenRevokeEscapesTheHost(t *testing.T) {
	var path string
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{}`))
	})
	var out bytes.Buffer
	if err := tokenCommand(context.Background(), client, []string{"revoke", "a/b"}, &out); err != nil {
		t.Fatal(err)
	}
	if path != "/v1/tokens/a%2Fb" || out.String() != "revoked a/b\n" {
		t.Fatalf("%q %q", path, out.String())
	}
}

func TestTokenCommandsReportTheHub(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"operators only"}}`))
	})
	for _, args := range [][]string{{"add", "x"}, {"list"}, {"revoke", "x"}} {
		var out bytes.Buffer
		if err := tokenCommand(context.Background(), client, args, &out); err == nil || out.Len() != 0 {
			t.Errorf("%v: %v %q", args, err, out.String())
		}
	}
}

func TestTokenUsage(t *testing.T) {
	for _, args := range [][]string{
		nil, {"add"}, {"list", "x"}, {"revoke"}, {"nope"},
		{"--owner-token-file"}, {"--owner-token-file=", "list"},
		{"add", "--host-id=", "label"}, {"add", "--host-id", "Desk-01", ""},
		{"add", "--host-id", string([]byte{0xff}), "label"},
		{"observe"}, {"observe", "--clear"}, {"observe", "--clear=false", "label"},
		{"observe", "--host-id=", "label"}, {"observe", "--clear", "--host-id", "Desk-01", "label"},
		{"observe", "--host-id", string([]byte{0xff}), "label"},
	} {
		if err := runToken(args); err == nil || err.Error() != tokenUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := run([]string{"token"}); err == nil || !strings.Contains(err.Error(), "iris token add") {
		t.Fatal(err)
	}
}

func TestBoundTokenCommandKeepsHubRoutingAndUsesOnlyTheOwnerFile(t *testing.T) {
	const ownerToken, clientToken, host, name = "owner-demo-secret", "client-demo-secret", "Desk-Ż01", "desk-rotation"
	type call struct {
		method, path, authorization string
		body                        map[string]string
	}
	calls := make(chan call, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		calls <- call{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), body}
		if r.Method == http.MethodPost {
			_ = json.NewEncoder(w).Encode(map[string]string{"name": name, "host_id": host, "token": "issued-demo-secret"})
		} else {
			_, _ = w.Write([]byte(`{"tokens":[{"name":"old"}]}`))
		}
	}))
	defer server.Close()
	clientDir, ownerDir := t.TempDir(), t.TempDir()
	clientPath := filepath.Join(clientDir, "client.token")
	ownerPath := filepath.Join(ownerDir, "owner.token")
	for path, content := range map[string]string{
		clientPath:                              clientToken,
		ownerPath:                               ownerToken + "\n",
		filepath.Join(clientDir, "client.json"): `{"hub_url":"` + server.URL + `"}`,
		filepath.Join(ownerDir, "client.json"):  `{"hub_url":"https://unexpected.invalid"}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("IRIS_TOKEN_FILE", clientPath)
	t.Setenv("IRIS_HUB_URL", "")
	client := &hubclient.Client{Config: hubclient.NewConfig()}
	var out bytes.Buffer
	if err := tokenCommand(t.Context(), client, []string{"--owner-token-file", ownerPath, "add", "--host-id", host, name}, &out); err != nil {
		t.Fatal(err)
	}
	got := <-calls
	if got.method != http.MethodPost || got.path != "/v1/tokens/host" || got.authorization != "Bearer "+ownerToken ||
		got.body["name"] != name || got.body["host_id"] != host || len(got.body) != 2 || out.String() != "issued-demo-secret\n" {
		t.Fatalf("bound issuance used the wrong route, credential, inputs or output: %s %s", got.method, got.path)
	}
	out.Reset()
	if err := tokenCommand(t.Context(), client, []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	got = <-calls
	if got.method != http.MethodGet || got.path != "/v1/tokens" || got.authorization != "Bearer "+clientToken ||
		os.Getenv("IRIS_TOKEN_FILE") != clientPath || out.String() != "old\tactive\n" {
		t.Fatal("explicit owner selection changed subsequent legacy routing or credentials")
	}
}

func TestBoundTokenCommandDoesNotPrintAnUnconfirmedSecret(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"different label", `{"name":"other","host_id":"Desk-01","token":"private-value"}`, 200},
		{"different host case", `{"name":"desk","host_id":"desk-01","token":"private-value"}`, 200},
		{"legacy response", `{"name":"desk","token":"private-value"}`, 200},
		{"empty secret", `{"name":"desk","host_id":"Desk-01","token":""}`, 200},
		{"non-printable secret", `{"name":"desk","host_id":"Desk-01","token":"private\nvalue"}`, 200},
		{"malformed response", `{"private-value":`, 200},
		{"old hub", `{"error":{"code":"not_found","message":"private-value"}}`, 404},
		{"unrecognized error", `{"error":{"code":"private-value","message":"private-value"}}`, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := tokenClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			var out bytes.Buffer
			err := tokenCommand(t.Context(), client, []string{"add", "--host-id", "Desk-01", "desk"}, &out)
			if err == nil || strings.Contains(err.Error(), "private-value") || out.Len() != 0 {
				t.Fatal("unconfirmed issuance did not fail silently on stdout")
			}
		})
	}
}

func TestExplicitOwnerTokenFileDoesNotFallBackOrCreateFiles(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent", "owner.token")
	invalid := filepath.Join(dir, "invalid.token")
	if err := os.WriteFile(invalid, []byte("private\nvalue\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := tokenClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unavailable owner file must stop the HTTP request")
		w.WriteHeader(http.StatusBadRequest)
	})
	for _, path := range []string{missing, invalid, dir} {
		var out bytes.Buffer
		err := tokenCommand(t.Context(), client, []string{"--owner-token-file", path, "add", "--host-id", "Desk-01", "desk"}, &out)
		if !errors.Is(err, errOwnerTokenFile) || out.Len() != 0 {
			t.Fatal("bad owner file was not refused with a fixed error")
		}
	}
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("credential lookup created the parent directory")
	}
	read := readOwnerTokenFile
	t.Cleanup(func() { readOwnerTokenFile = read })
	readOwnerTokenFile = func(string) ([]byte, error) {
		return nil, &os.PathError{Op: "read", Path: invalid, Err: os.ErrPermission}
	}
	var out bytes.Buffer
	if err := tokenCommand(t.Context(), client, []string{"--owner-token-file", invalid, "list"}, &out); !errors.Is(err, errOwnerTokenFile) || out.Len() != 0 {
		t.Fatal("owner file read failure was not sanitized")
	}
}

func TestObserveTokenCommandSetsAndClearsTheObservationHost(t *testing.T) {
	type call struct {
		method, path, body string
	}
	calls := make(chan call, 2)
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		calls <- call{r.Method, r.URL.EscapedPath(), string(raw)}
		w.WriteHeader(http.StatusNoContent)
	})
	for _, tc := range []struct {
		args []string
		body string
	}{
		{[]string{"observe", "--host-id", "Desk-01", "legacy/name"}, `{"host_id":"Desk-01"}`},
		{[]string{"observe", "--clear", "legacy/name"}, `{"host_id":null}`},
	} {
		var out bytes.Buffer
		if err := tokenCommand(t.Context(), client, tc.args, &out); err != nil {
			t.Fatal(err)
		}
		if got := <-calls; got != (call{http.MethodPut, "/v1/tokens/legacy%2Fname/observation-host", tc.body}) ||
			out.String() != "observation host updated\n" {
			t.Fatal("observation update did not send the expected target and argument")
		}
	}
}

func TestObserveTokenCommandReportsRefusalWithoutClaimingAnUpdate(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{"code":"conflict","message":"private-value"}}`)
	})
	var out bytes.Buffer
	err := tokenCommand(t.Context(), client, []string{"observe", "--clear", "legacy"}, &out)
	if err == nil || !strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), "private-value") || out.Len() != 0 {
		t.Fatal("observation refusal lost its fixed cause or reported success")
	}
}

func TestServeRefusesANegativeLimit(t *testing.T) {
	err := run([]string{"serve", "--token-rate", "-1"})
	if err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Fatal(err)
	}
}
