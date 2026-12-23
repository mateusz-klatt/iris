package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectorClientAddSendsEveryRedirectAndPrintsTheSecretOnce(t *testing.T) {
	var body map[string]any
	var path, auth string
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.Method+" "+r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"client":{"client_id":"cc_1","name":"Claude"},"client_secret":"s3cret"}`))
	})
	owner := filepath.Join(t.TempDir(), "owner-token")
	if err := os.WriteFile(owner, []byte("owner-file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"--owner-token-file", owner, "client", "add", "--name", "Claude", "--redirect-uri", "https://a.example/cb", "--redirect-uri", "https://b.example/cb", "--auth-method", "client_secret_post"}
	if err := connectorCommand(context.Background(), client, args, &out); err != nil {
		t.Fatal(err)
	}
	uris, _ := body["redirect_uris"].([]any)
	if path != "POST /v1/connector/clients" || auth != "Bearer owner-file-token" || body["name"] != "Claude" || body["auth_method"] != "client_secret_post" ||
		len(uris) != 2 || uris[0] != "https://a.example/cb" || uris[1] != "https://b.example/cb" {
		t.Fatalf("%s %s %v", path, auth, body)
	}
	if !strings.HasPrefix(out.String(), "client_id\tcc_1\nclient_secret\ts3cret\n") || strings.Count(out.String(), "s3cret") != 1 {
		t.Fatalf("%q", out.String())
	}
}

func TestConnectorClientAddDefaultsToBasicAuthAndChecksTheReply(t *testing.T) {
	var body map[string]any
	reply := `{"client":{"client_id":""},"client_secret":"s"}`
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(reply))
	})
	var out bytes.Buffer
	args := []string{"client", "add", "--name", "Claude", "--redirect-uri", "https://a.example/cb"}
	if err := connectorCommand(context.Background(), client, args, &out); err == nil || !strings.Contains(err.Error(), "did not confirm") {
		t.Fatal(err)
	}
	reply = `{"client":{"client_id":"cc_1"},"client_secret":"bad secret"}`
	if err := connectorCommand(context.Background(), client, args, &out); err == nil || out.Len() != 0 {
		t.Fatal("an unusable secret was printed", err, out.String())
	}
	if body["auth_method"] != "client_secret_basic" {
		t.Fatal(body)
	}
}

func TestConnectorClientListAndRemove(t *testing.T) {
	var path string
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"clients":[{"client_id":"cc_1","name":"Claude","auth_method":"client_secret_basic","redirect_uris":["https://a.example/cb","https://b.example/cb"],"grants":2},
 {"client_id":"cc_2","owner_account_id":"ca_1","name":"ChatGPT","auth_method":"client_secret_post","redirect_uris":["https://c.example/cb"],"grants":0}]}`))
	})
	var out bytes.Buffer
	if err := connectorCommand(context.Background(), client, []string{"client", "list"}, &out); err != nil {
		t.Fatal(err)
	}
	if path != "GET /v1/connector/clients" || out.String() != "cc_1\tClaude\tclient_secret_basic\tgrants=2\tshared\thttps://a.example/cb https://b.example/cb\n"+
		"cc_2\tChatGPT\tclient_secret_post\tgrants=0\towner=ca_1\thttps://c.example/cb\n" {
		t.Fatalf("%s %q", path, out.String())
	}
	out.Reset()
	if err := connectorCommand(context.Background(), client, []string{"client", "remove", "cc/1"}, &out); err != nil {
		t.Fatal(err)
	}
	if path != "DELETE /v1/connector/clients/cc%2F1" || out.String() != "removed cc/1 and revoked its grants\n" {
		t.Fatalf("%s %q", path, out.String())
	}
}

func TestConnectorCommandsReportTheHubAndTheirUsage(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"only the hub's own token may do this"}}`))
	})
	for _, args := range [][]string{
		{"client", "list"},
		{"client", "remove", "cc_1"},
		{"client", "add", "--name", "N", "--redirect-uri", "https://a.example/cb"},
	} {
		if err := connectorCommand(context.Background(), client, args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "own token") {
			t.Fatal(args, err)
		}
	}
	for _, args := range [][]string{
		nil,
		{"client"},
		{"clients", "list"},
		{"--bogus", "client", "list"},
		{"--owner-token-file=", "client", "list"},
		{"client", "list", "extra"},
		{"client", "remove"},
		{"client", "rename", "cc_1"},
		{"client", "add"},
		{"client", "add", "--name", "N"},
		{"client", "add", "--redirect-uri", "https://a.example/cb"},
		{"client", "add", "--name", "N", "--redirect-uri", "https://a.example/cb", "extra"},
		{"client", "add", "--bogus"},
	} {
		if err := connectorCommand(context.Background(), client, args, &bytes.Buffer{}); err == nil || err.Error() != connectorUsage {
			t.Fatal(args, err)
		}
	}
	if err := run([]string{"connector"}); err == nil || err.Error() != connectorUsage {
		t.Fatal(err)
	}
}
