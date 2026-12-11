package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type statusConfig struct {
	url, token string
	err        error
}

func (c statusConfig) HubURL() string         { return c.url }
func (c statusConfig) Token() (string, error) { return c.token, c.err }

// A hub answers the right token with its document and any other with only that it is up.
func TestStatusReturnsTheHubsDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" && r.Header.Get("Authorization") == "Bearer right" {
			_, _ = w.Write([]byte(`{"stream":"s1","counts":{"Agent":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "right"})
	if got.Hub != srv.URL || got.Error != nil || got.Status["stream"] != "s1" {
		t.Fatalf("%+v", got)
	}
	got = Status(context.Background(), statusConfig{url: srv.URL, token: "wrong"})
	if got.Status != nil || got.Error == nil || got.Error.Code != "token_rejected" {
		t.Fatalf("%+v", got)
	}
}

// Each way of having no document says which it is, with a stable code.
func TestStatusNamesEachFailure(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("Authorization"), "envelope") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"database is locked"}}`))
			return
		}
		_, _ = w.Write([]byte(`not json`))
	}))
	defer broken.Close()
	cases := []struct {
		name       string
		cfg        statusConfig
		code, says string
	}{
		{"no token", statusConfig{url: broken.URL}, "no_token", "no token is configured"},
		{"unreadable config", statusConfig{url: broken.URL, err: errors.New("read client.json: bad")}, "config", "client.json"},
		{"no hub URL", statusConfig{token: "t"}, "config", "no hub URL"},
		{"cleartext remote hub", statusConfig{url: "http://hub.example", token: "t"}, "config", "refusing cleartext"},
		{"credentials and no token", statusConfig{url: "https://user:s3cret@hub.example/"}, "config", "must not contain credentials"},
		{"hub error", statusConfig{url: broken.URL, token: "envelope"}, "hub_error", "database is locked"},
		{"not JSON", statusConfig{url: broken.URL, token: "t"}, "hub_error", "invalid character"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Status(context.Background(), tc.cfg)
			if got.Status != nil || got.Error == nil || got.Error.Code != tc.code || !strings.Contains(got.Error.Message, tc.says) {
				t.Fatalf("%+v %+v", got, got.Error)
			}
		})
	}
}

// Credentials written into the hub URL are refused before a request. They appear neither in the
// report's hub nor in the error, which names the problem and the host.
func TestStatusNeverShowsCredentialsInTheHubURL(t *testing.T) {
	const secretURL = "https://user:s3cret@hub.example/"
	var requested []string
	got := Status(context.Background(), statusConfig{url: secretURL, token: "t"})
	if got.Hub != "https://hub.example/" || got.Error == nil || got.Error.Code != "config" {
		t.Fatalf("hub %q code %v", got.Hub, got.Error)
	}
	if strings.Contains(got.Error.Message, "s3cret") || strings.Contains(got.Error.Message, "user:") || !strings.Contains(got.Error.Message, "hub.example") {
		t.Fatalf("message leaked or omitted the host")
	}
	const broken = "https://us%zzer:p@ss w0rd@hub.example/"
	hidden := Status(context.Background(), statusConfig{url: broken, token: "t"})
	if hidden.Hub != unparsedHubURL || hidden.Error == nil || hidden.Error.Code != "config" || hidden.Error.Message != "hub url is not valid" || secretFragment(hidden.Hub) || secretFragment(hidden.Error.Message) {
		t.Fatalf("unparseable hub leaked: %+v", hidden)
	}
	tokenless := Status(context.Background(), statusConfig{url: "https://user:s3cret@hub.example/"})
	if tokenless.Error == nil || tokenless.Error.Code != "config" || secretFragment(tokenless.Error.Message) || secretFragment(tokenless.Hub) {
		t.Fatalf("tokenless credential url was not a config failure: %+v", tokenless)
	}
	err := (&Client{Config: statusConfig{url: secretURL, token: "t"}, HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		requested = append(requested, r.URL.String())
		return nil, errors.New("sent")
	})}}).Do(context.Background(), http.MethodGet, "/v1/status", nil, nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "user:") || len(requested) != 0 {
		t.Fatalf("request %v error leaked", requested)
	}
}

// A hub error body is a diagnostic. Userinfo in it is removed before either
// status rendering. A dial error is a transport failure shown as fixed text,
// whatever its own text says.
func TestStatusStripsUserinfoFromDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"see (https://u:s3cret@x/)."}}`))
	}))
	defer srv.Close()
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "t"})
	if got.Error == nil || got.Error.Code != "hub_error" || secretFragment(got.Error.Message) || !strings.Contains(got.Error.Message, "see (https://x/).") {
		t.Fatalf("%+v", got.Error)
	}
	opaque := Sanitize("see https:u:s3cret@host")
	if secretFragment(opaque) || !strings.Contains(opaque, unparsedHubURL) {
		t.Fatal(opaque)
	}
	const cause = "dial tcp: user@gateway via https://hub.example: i/o timeout"
	dialed := statusReport(context.Background(), statusConfig{url: "http://127.0.0.1:9", token: "t"}, &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New(cause)
	})})
	if dialed.Error == nil || dialed.Error.Code != "unreachable" || dialed.Error.Message != "hub unreachable, or its answer was not valid HTTP" {
		t.Fatalf("%+v", dialed.Error)
	}
	// A URL behind a field prefix, or with an apostrophe in its userinfo, which Go accepts,
	// loses its userinfo as well. Text without a URL authority is kept as it is.
	for in, want := range map[string]string{
		"upstream=https://user:s3cret@proxy.example/x refused": "upstream=https://proxy.example/x refused",
		"see 'https://us'er:s3cret@hub.example:8443/'":         "see 'https://hub.example:8443/'",
		`proxy="http://user:p@ss@hub.example"`:                 `proxy="http://hub.example"`,
		"at https://hub.example/a@b and mail me@example.com":   "at https://hub.example/a@b and mail me@example.com",
		"ends with ://user:s3cret@host":                        "ends with ://host",
		"relative //user:s3cret@hub.example/path":              "relative //hub.example/path",
		"https:u:s3cret=x@hub.example":                         unparsedHubURL,
		"a=b=https:u:s3cret@hub.example":                       "a=b=" + unparsedHubURL,
		"outer=upstream=https:u:s3cret@hub.example=1":          "outer=upstream=" + unparsedHubURL,
		"https://hub.example:8443/a@b":                         "https://hub.example:8443/a@b",
		"see user@host:22":                                     "see user@host:22",
		"plain token with a colon: at@home":                    "plain token with a colon: at@home",
		"a=https:u:s3cret@hub.example=b":                       "a=" + unparsedHubURL,
		"upstream=https:user:s3cret@hub.example":               "upstream=" + unparsedHubURL,
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
	if Sanitize(".") != "." {
		t.Fatal(Sanitize("."))
	}
}

// Decoration around a URL is split off by offsets. A token of a million opening
// brackets and as many closing ones is a few megabytes, which a quadratic split
// would copy about a million times; the linear one finishes well inside a second
// even under the race detector.
func TestTrimURLDecorIsLinear(t *testing.T) {
	const n = 1 << 20
	token := strings.Repeat("(", n) + "https://u:s3cret@x/" + strings.Repeat(")", n)
	start := time.Now()
	prefix, core, suffix := trimURLDecor(token)
	if len(prefix) != n || core != "https://u:s3cret@x/" || len(suffix) != n {
		t.Fatalf("split %d, %q, %d", len(prefix), core, len(suffix))
	}
	got := Sanitize("see " + token)
	if secretFragment(got) || got != "see "+strings.Repeat("(", n)+"https://x/"+strings.Repeat(")", n) {
		t.Fatal("the decorated URL kept its userinfo or lost its decoration")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("trimming took %v", elapsed)
	}
	if p, c, s := trimURLDecor("(["); p != "([" || c != "" || s != "" {
		t.Fatalf("%q %q %q", p, c, s)
	}
}

// A hub that does not answer in time is unreachable, not a hang.
func TestStatusGivesUpOnASilentHub(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	old := StatusTimeout
	StatusTimeout = 50 * time.Millisecond
	t.Cleanup(func() { StatusTimeout = old })
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "t"})
	if got.Error == nil || got.Error.Code != "unreachable" || got.Error.Message != "hub request timed out" {
		t.Fatalf("%+v", got.Error)
	}
}

// A status document is redacted value by value, map keys and lists included, before it is
// printed as text or JSON. Other values keep their type.
func TestStatusRedactsTheHubsDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"stream":"s","proxy":"via https://user:s3cret@proxy.example/","peers":["https://user:s3cret@a.example/",2],"https://user:s3cret@k.example/":true}`))
	}))
	t.Cleanup(srv.Close)
	got := Status(context.Background(), statusConfig{url: srv.URL, token: "t"})
	raw, _ := json.Marshal(got)
	if got.Error != nil || secretFragment(string(raw)) || got.Status["proxy"] != "via https://proxy.example/" ||
		got.Status["peers"].([]any)[0] != "https://a.example/" || got.Status["peers"].([]any)[1] != float64(2) || got.Status["https://k.example/"] != true {
		t.Fatal(string(raw))
	}
}

// Raw JSON, as a hub's error details arrive, is decoded before it is redacted, so an "&" that
// JSON escapes cannot hide userinfo, and numbers stay exact. Keys that redact alike are both
// kept, and text that is not JSON becomes a redacted string.
func TestRedactDecodesRawJSONAndKeepsEveryKey(t *testing.T) {
	got := Redact(json.RawMessage(`{"via":"https://us\u0026er:s3cret@h.example/","n":9007199254740993,"//u:s3cret@k":1,"//k":2}`))
	raw, _ := json.Marshal(got)
	if string(raw) != `{"//k":2,"//k (redacted 1)":1,"n":9007199254740993,"via":"https://h.example/"}` {
		t.Fatal(string(raw))
	}
	// Many keys that redact alike are numbered in one pass each, not by growing suffixes.
	many := map[string]any{"//k": 0}
	for i := range 2000 {
		many["//u"+strconv.Itoa(i)+":s3cret@k"] = i
	}
	numbered := Redact(many).(map[string]any)
	if len(numbered) != len(many) || numbered["//k (redacted 2000)"] == nil {
		t.Fatalf("%d keys", len(numbered))
	}
	// Nothing to redact keeps the value itself, so the bytes of details as Go encodes them do
	// not change; absent details stay null.
	clean := json.RawMessage(`{"a":1,"b":"\u003cé\u003e","n":9007199254740993}`)
	if got, ok := Redact(clean).(json.RawMessage); !ok || string(got) != string(clean) {
		t.Fatalf("%#v", Redact(clean))
	}
	if raw, _ := json.Marshal(map[string]any{"details": Redact(json.RawMessage(nil))}); string(raw) != `{"details":null}` {
		t.Fatal(string(raw))
	}
	list := []any{"plain", 1.0}
	if got := Redact(list).([]any); &got[0] != &list[0] {
		t.Fatal("an unchanged list was copied")
	}
	if got := Redact(json.RawMessage(`not json`)); got != "not json" {
		t.Fatalf("%#v", got)
	}
	// A duplicate key, whose earlier value decoding drops, is never passed through as raw
	// bytes, even when the earlier value hides its userinfo behind an escape.
	for _, dup := range []string{`{"via":"https://u:s3cret@h/","via":"ok"}`, `{"via":"https://u\u0026:s3cret@h/","via":"ok"}`, `{"via":"ok"} trailing`} {
		got, _ := json.Marshal(Redact(json.RawMessage(dup)))
		if secretFragment(string(got)) || string(got) != `{"via":"ok"}` {
			t.Fatalf("%s gave %s", dup, got)
		}
	}
	if got := Redact(json.RawMessage(`{"via":"https://u:s3cret@h/"`)); got != `{"via":"https://h/"` {
		t.Fatalf("%#v", got)
	}
}
