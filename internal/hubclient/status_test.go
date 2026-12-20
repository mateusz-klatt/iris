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
		"https://[fd00::1]:8443/a@b":                           "https://[fd00::1]:8443/a@b",
		"prefix/https:u:s3cret@host":                           "prefix/" + unparsedHubURL,
		"...https:u:s3cret@host":                               "..." + unparsedHubURL,
		"//hub.example,https:u:s3cret/a@b":                     "//hub.example," + unparsedHubURL,
		"8443https:u:s3cret@host":                              "8443" + unparsedHubURL,
		"upstream=https:user:s3'cret@host":                     "upstream=" + unparsedHubURL,
		"see 'https:user:s3cret@host'.":                        "see '" + unparsedHubURL + "'.",
		"https:user:s3//cret@host":                             unparsedHubURL,
		"https://us!er:s3cret@hub.example:8443/":               "https://hub.example:8443/",
		"//u:s3cret@hub.example/,https:u:s3//cret@host":        "//hub.example/," + unparsedHubURL,
		"//@":                                    "//",
		"https://hub.example:8443/a@b":           "https://hub.example:8443/a@b",
		"see user@host:22":                       "see user@host:22",
		"plain token with a colon: at@home":      "plain token with a colon: at@home",
		"a=https:u:s3cret@hub.example=b":         "a=" + unparsedHubURL,
		"upstream=https:user:s3cret@hub.example": "upstream=" + unparsedHubURL,
		// Passwords containing "/", "?", "#", a space or "|" before "@host" (#771).
		"https://user:s3c/ret@hub.example/path":                                                                    "https://hub.example/path",
		"https://user:s3c?ret@hub.example/path?q=1":                                                                "https://hub.example/path?q=1",
		"https://user:s3c#ret@hub.example/path#top":                                                                "https://hub.example/path#top",
		"https://user:s3c ret@hub.example/path":                                                                    "https://hub.example/path",
		"https://user:s3c|ret@hub.example/path":                                                                    "https://hub.example/path",
		"https://user:p@ss/ret@hub.example/path":                                                                   "https://hub.example/path",
		"https://user:p@ss?ret@hub.example/path":                                                                   "https://hub.example/path",
		"https://user:p@ss#ret@hub.example/path":                                                                   "https://hub.example/path",
		"https://user:p@ss|w0rd@hub.example/path":                                                                  "https://hub.example/path",
		"https://user:demo word:part@hub.example/path":                                                             "https://hub.example/path",
		"source:/tmp,https://user:demo@hub.example/path":                                                           "source:/tmp,https://hub.example/path",
		"see 'https://user:p@ss ret@hub.example/path'":                                                             "see 'https://hub.example/path'",
		"see 'https://user:s3c|p@ss ret@hub.example/path'":                                                         "see 'https://hub.example/path'",
		`see "https://user:p@ss ret@hub.example/path"`:                                                             `see "https://hub.example/path"`,
		"see <https://hub.example/a <https://user:p@ss ret@hub.example/path>":                                      "see <https://hub.example/a <https://hub.example/path>",
		"see 'https://unclosed:80/a and mail me@example.com":                                                       "see 'https://unclosed:80/a and mail me@example.com",
		"see 'https://unclosed:80/a\nmail me@example.com":                                                          "see 'https://unclosed:80/a\nmail me@example.com",
		`see "https://unclosed:80/a and mail me@example.com`:                                                       `see "https://unclosed:80/a and mail me@example.com`,
		"see <https://unclosed:80/a and mail me@example.com":                                                       "see <https://unclosed:80/a and mail me@example.com",
		"see 'https://bad:port'|status=200 and mail me@example.com":                                                "see 'https://bad:port'|status=200 and mail me@example.com",
		"https://hub.example:8443|contact=me@example.com":                                                          "https://hub.example:8443|contact=me@example.com",
		"https://:s3c/ret@hub.example/path":                                                                        "https://hub.example/path",
		"https://us!er:80/ret@hub.example/path":                                                                    "https://hub.example/path",
		"https://[u:s3c/ret@hub.example/path":                                                                      "https://hub.example/path",
		"https://[bad!]:80/ret@hub.example/path":                                                                   "https://hub.example/path",
		"https://user:s3cret@hub.example|status=200":                                                               "https://hub.example|status=200",
		"https://user:s3cret@hub.example|status=200 and mail me@x.test":                                            "https://hub.example|status=200 and mail me@x.test",
		"https://user:s3c//ret@hub.example/path":                                                                   "https://hub.example/path",
		"see 'https://user:p@ss//ret@hub.example/path'":                                                            "see 'https://hub.example/path'",
		"see 'https://u1:p1@h1 https://u2:p2@h2'":                                                                  "see 'https://h1 https://h2'",
		"see 'https://u1:p1@h1 https://u2:p@ss//ret@hub.example/path'":                                             "see 'https://h1 https://hub.example/path'",
		`see "https://u1:p@1//a@h1 https://u2:p@2 ret@h2"`:                                                         `see "https://h1 https://h2"`,
		"see <https://u1:p1@h1 //u2:p@ss//ret@hub.example/path>":                                                   "see <https://h1 //hub.example/path>",
		`see "https://u1:p1@h1 'https://bad:port' https://u2:p@2//b@h2"`:                                           `see "https://h1 'https://bad:port' https://h2"`,
		`see "https://user:p@ss//ret@hub.example/path <note>"`:                                                     `see "https://hub.example/path <note>"`,
		"see 'https://user:p@ss//ret@hub.example/path <note>'":                                                     "see 'https://hub.example/path <note>'",
		`see "https://u1:p1@h1 <https://u2:p@2//b@h2> https://u3:p@3//c@h3"`:                                       `see "https://h1 <https://h2> https://h3"`,
		`see "https://u1:p1@h1 <https://u2:p2@h2" and https://bad:port and <https://u3:p@3//c@h3>`:                 `see "https://h1 <https://h2" and https://bad:port and <https://h3>`,
		`see <https://user:p@hub.example/path and mail me@example.com "status > 0"`:                                `see <https://hub.example/path and mail me@example.com "status > 0"`,
		`see <https://user:p@hub.example/path and mail me@example.com 'status > 0'`:                                `see <https://hub.example/path and mail me@example.com 'status > 0'`,
		`see <https://user:p@hub.example/path and mail me@example.com <https://u2:p@ss ret@h2>`:                    `see <https://hub.example/path and mail me@example.com <https://h2>`,
		`see 'https://user:p@hub.example/path and mail me@example.com "note ' here"`:                               `see 'https://hub.example/path and mail me@example.com "note ' here"`,
		"see <https://user:p@hub.example/path and \"unclosed\nstatus > 0":                                          "see <https://hub.example/path and \"unclosed\nstatus > 0",
		`see <https://user:p@hub.example/path and "unclosed > 0`:                                                   `see <https://hub.example/path and "unclosed > 0`,
		"see <https://us'er:p@ss ret@hub.example/path>":                                                            "see <https://hub.example/path>",
		"see <https://user:p@ss 'ret and 'more@hub.example/path>":                                                  "see <https://hub.example/path>",
		"see <https://user:p@ss 'ret@hub.example/path> and 'done'":                                                 "see <https://hub.example/path> and 'done'",
		"see <https://user:p@ss 'ret@hub.example/path > and 'done'":                                                "see <https://hub.example/path > and 'done'",
		"see <https://user:p@ss 'ret@hub.example/path> and '.env'":                                                 "see <https://hub.example/path> and '.env'",
		"see <https://user:p@ss 'ret@hub.example/path> and '.env' and check users' access":                         "see <https://hub.example/path> and '.env' and check users' access",
		"see <https://user:p@ss 'ret@hub.example/path> and '.env local'":                                           "see <https://hub.example/path> and '.env local'",
		"see <https://user:p@ss 'ret@hub.example/path> and '. ./env'":                                              "see <https://hub.example/path> and '. ./env'",
		"see <https://user:p@ss 'ret@hub.example/path > and '. ./env'":                                             "see <https://hub.example/path > and '. ./env'",
		"see <https://user:p@ss 'ret@hub.example/path> '. ./env'":                                                  "see <https://hub.example/path> '. ./env'",
		"see <https://user:p@ss 'ret@hub.example/path> and '  ./env'":                                              "see <https://hub.example/path> and '  ./env'",
		`see <https://user:p@ss 'ret@hub.example/path> and '. "a ' b" env'`:                                        `see <https://hub.example/path> and '. "a ' b" env'`,
		"see <https://user:p@ss 'ret@hub.example/path> and '.env local' and check users' access":                   "see <https://hub.example/path> and '.env local' and check users' access",
		`see <https://user:p@ss 'ret@hub.example/path> and '.env local' and "a ' b"`:                               `see <https://hub.example/path> and '.env local' and "a ' b"`,
		"see <https://u1:p1@h1 'p2@h2> <https://u3:p@3 'p4@h4> and '.env'":                                         "see <https://h2> <https://h4> and '.env'",
		"see <https://user:p@ss 'ret@hub.example/path> and '.env'\nnext 'unclosed":                                 "see <https://hub.example/path> and '.env'\nnext 'unclosed",
		"see <https://user:p@ss 'ret@hub.example/path> and '.'":                                                    "see <https://hub.example/path> and '.'",
		"see <https://user:p@ss 'ret@hub.example/path> and ' '":                                                    "see <https://hub.example/path> and ' '",
		"see 'https://user:s3c ret@hub.example/ '. Next":                                                           "see 'https://hub.example/ '. Next",
		"see 'https://user:p@ss//ret@hub.example/path '|status=200":                                                "see 'https://hub.example/path '|status=200",
		"see <https://user:p@hub.example/path and mail me@example.com 'contact admin@example.org > '.":             "see <https://hub.example/path and mail me@example.com 'contact admin@example.org > '.",
		"see <https://user:p@hub.example/path and mail me@example.com 'contact admin@example.org > '. and 'later'": "see <https://hub.example/path and mail me@example.com 'contact admin@example.org > '. and 'later'",
		"see <https://user:p@hub.example/path and 'contact admin@example.org > ' and 'later'":                      "see <https://hub.example/path and 'contact admin@example.org > ' and 'later'",
		"see <https://user:p@hub.example/path and 'contact admin@example.org > '\nnext 'unclosed":                  "see <https://hub.example/path and 'contact admin@example.org > '\nnext 'unclosed",
		`see <https://user:p@hub.example/path and 'contact admin@example.org > ' "unclosed '`:                      `see <https://hub.example/path and 'contact admin@example.org > ' "unclosed '`,
		"see <https://user:p@hub.example/path and mail me@example.com 'contact admin@example.org > '. and users'":  "see <https://hub.example/path and mail me@example.com 'contact admin@example.org > '. and users'",
		"see <https://user:p@ss 'ret more@hub.example/path > and 'done'":                                           "see <https://hub.example/path > and 'done'",
		`see <https://user:p@ss 'ret@hub.example/path> and "note ' here"`:                                          `see <https://hub.example/path> and "note ' here"`,
		"see <https://u1:p1@h1 'https://h2/path> and 'done'":                                                       "see <https://h1 'https://h2/path> and 'done'",
		"see <https://user:p@hub.example/path and mail me@example.com 'contact admin@example.org>'":                "see <https://hub.example/path and mail me@example.com 'contact admin@example.org>'",
		"see <https://user:p@hub.example/path and mail me@example.com 'contact admin@example.org > 0'":             "see <https://hub.example/path and mail me@example.com 'contact admin@example.org > 0'",
		"see <https://user:p@hub.example/path and 'note' and mail me@example.com":                                  "see <https://hub.example/path and 'note' and mail me@example.com",
		"see 'https://u1:p1@h1/path\u00a0//u2:p2@h2'":                                                              "see 'https://h1/path\u00a0//h2'",
		"see 'https://u1:p1@h1/path\u00a0//u2:p@ss//ret@h2'":                                                       "see 'https://h1/path\u00a0//h2'",
		"https://u1:p1@h1/path\u00a0//u2:p2@h2":                                                                    "https://h1/path\u00a0//h2",
		"https://user:s3c/r@t@hub.example/path":                                                                    "https://hub.example/path",
		"https://user:s3c/ret@hub.example":                                                                         "https://hub.example",
		"https://user:s3c/ret@hub.example:8443/path":                                                               "https://hub.example:8443/path",
		"https://user:s3c/ret@hub.example:/path":                                                                   "https://hub.example:/path",
		"https://user:s3c/ret@[fd00::1]:8443/path":                                                                 "https://[fd00::1]:8443/path",
		"https://user:s3c/ret@[fd00::1]:0/path":                                                                    "https://[fd00::1]:0/path",
		"https://user:s3c/ret@[fd00::1]:/path":                                                                     "https://[fd00::1]:/path",
		"https://user:s3c/ret@bücher.example/path":                                                                 "https://bücher.example/path",
		"see 'https://user:s3c ret@hub.example'.":                                                                  "see 'https://hub.example'.",
		"see 'https://us'er:s3c ret@hub.example/'.":                                                                "see 'https://hub.example/'.",
		"see 'h1+-.://user:s3c ret@[fd00::1]'.":                                                                    "see 'h1+-.://[fd00::1]'.",
		"see '123://user:s3cret@hub.example'":                                                                      "see '123://hub.example'",
		"see (https://user:s3c ret@hub.example).":                                                                  "see (https://hub.example).",
		"see [https://user:s3c ret@hub.example]":                                                                   "see [https://hub.example]",
		"see https://user:s3c ret@hub.example/x and mail me@x.example":                                             "see https://hub.example/x and mail me@x.example",
		"//u:s3c/ret@hub.example/,https:u:s3cret@host":                                                             "//hub.example/," + unparsedHubURL,
		"//u:s3cret@hub.example:8443/,a+1.-b:u:s3//cret@host":                                                      "//hub.example:8443/," + unparsedHubURL,
		"//u:s3cret@hub.example:8443,//u2:s3cret@other":                                                            "//hub.example:8443,//other",
		"//u:s3cret@hub.example:8443//still-path":                                                                  "//hub.example:8443//still-path",
		"//u1:p1@h1//u2:pa ss@h2":                                                                                  "//h1//h2",
		"see https:user:s3//cret@host next":                                                                        "see " + unparsedHubURL + " next",
		"https:no-at//first//second":                                                                               "https:no-at//first//second",
		// Non-credential authorities and unclosed password prefixes keep their diagnostic text.
		"https://[fd00::1]/a@b":                                       "https://[fd00::1]/a@b",
		"https://[fd00::1]:0/a@b":                                     "https://[fd00::1]:0/a@b",
		"https://[fd00::1]:/a@b":                                      "https://[fd00::1]:/a@b",
		"https://bücher.example:8443/a@b":                             "https://bücher.example:8443/a@b",
		"https://hub.example:8443|status=200 and mail me@example.com": "https://hub.example:8443|status=200 and mail me@example.com",
		"proxy https://localhost:8443 and mail me@example.com":        "proxy https://localhost:8443 and mail me@example.com",
		`proxy="https://bad:port" and mail me@example.com`:            `proxy="https://bad:port" and mail me@example.com`,
		"see 'https://bad:port' and mail me@example.com":              "see 'https://bad:port' and mail me@example.com",
		"see 'https://bad:port'":                                      "see 'https://bad:port'",
		"see '//bad:port', mail me@example.com":                       "see '//bad:port', mail me@example.com",
		"//bad:port and https://user:s3c/ret@hub.example/":            "//bad:port and https://hub.example/",
		"//bad:port //user:s3c/ret@hub.example/":                      "//bad:port //hub.example/",
		"https://bad:port/path\u00a0//u2:p2@h2":                       "https://bad:port/path\u00a0//h2",
		"//bad:port\u00a0//user:s3c/ret@hub.example/":                 "//bad:port\u00a0//hub.example/",
		"https://bad:port/no-at":                                      "https://bad:port/no-at",
		"https://bad:port/not-host@[]":                                "https://bad:port/not-host@[]",
		"https://bad:port/not-host@[bad!]":                            "https://bad:port/not-host@[bad!]",
		"https://bad:port/not-host@host:bad":                          "https://bad:port/not-host@host:bad",
		"https://bad:port/not-host@/":                                 "https://bad:port/not-host@/",
		"https://bad:port/not-host@\xff/":                             "https://bad:port/not-host@\xff/",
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
	for _, tc := range []struct{ in, want string }{
		{strings.Repeat("//u:p?", 200_000), strings.Repeat("//u:p?", 200_000)},
		{strings.Repeat("//u:p?", 200_000) + "@[]", strings.Repeat("//u:p?", 200_000) + "@[]"},
		{strings.Repeat("//u:p/x@h", 100_000), strings.Repeat("//h", 100_000)},
		{"https://u:p/" + strings.Repeat("@", 100_000) + strings.Repeat("a", 100_000), "https://" + strings.Repeat("a", 100_000)},
		{strings.Repeat("<https://hub.example/path ", 100_000), strings.Repeat("<https://hub.example/path ", 100_000)},
		{strings.Repeat("'https://hub.example/path ", 100_000), strings.Repeat("'https://hub.example/path ", 100_000)},
		{strings.Repeat("<//a", 200_000) + ">", strings.Repeat("<//a", 200_000) + ">"},
		{strings.Repeat("'//a", 200_000) + "'", strings.Repeat("'//a", 200_000) + "'"},
		{"<https://u:p " + strings.Repeat("'a ", 100_000) + ">'", "<https://u:p " + strings.Repeat("'a ", 100_000) + ">'"},
		{strings.Repeat("//u:p@[]?", 100_000), strings.Repeat("//[]?", 100_000)},
	} {
		scanStart := time.Now()
		if out := Sanitize(tc.in); out != tc.want {
			t.Fatal("linear scan produced unexpected output")
		}
		if elapsed := time.Since(scanStart); elapsed > 5*time.Second {
			t.Fatalf("linear scan took %v", elapsed)
		}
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

// Keys of a decoded map that redact alike are both kept, and many of them are numbered in one
// pass each, not by growing suffixes.
func TestRedactKeepsKeysThatRedactAlike(t *testing.T) {
	many := map[string]any{"//k": 0}
	for i := range 2000 {
		many["//u"+strconv.Itoa(i)+":s3cret@k"] = i
	}
	numbered := Redact(many).(map[string]any)
	if len(numbered) != len(many) || numbered["//k"] != 0 || numbered["//k (redacted 2000)"] == nil {
		t.Fatalf("%d keys", len(numbered))
	}
}

// Raw JSON, as a hub's error details arrive, is redacted string by string in place: an escape
// cannot hide userinfo, a duplicate key cannot hide a value, and every other byte is kept.
func TestRedactChangesOnlyTheStringsOfRawJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"via":"https://us\u0026er:s3cret@h.example/","n":9007199254740993}`: `{"via":"https://h.example/","n":9007199254740993}`,
		`{"via":"https://u:s3cret@h/","via":"ok"}`:                            `{"via":"https://h/","via":"ok"}`,
		`{"//u:s3cret@k":["\"//u:s3cret@q\"",1]}`:                             `{"//k":["\"//q\"",1]}`,
		`{"b":"\u00e9\\","a":1.50,"a":null}`:                                  `{"b":"\u00e9\\","a":1.50,"a":null}`,
	} {
		if got, ok := Redact(json.RawMessage(in)).(json.RawMessage); !ok || string(got) != want {
			t.Errorf("%s gave %s, want %s", in, got, want)
		}
	}
	// The scanner accepts invalid UTF-8 and a lone surrogate, but strict clients reject both.
	for _, in := range []string{"{\"a\":\"x\xff\"}", `{"a":"x\ud800"}`} {
		if got, _ := json.Marshal(Redact(json.RawMessage(in))); string(got) != "{\"a\":\"x\ufffd\"}" {
			t.Errorf("%q gave %q", in, got)
		}
	}
	// What is not JSON still marshals: absent or empty details as null, other text as a string.
	for in, want := range map[string]string{
		"":                             `null`,
		"not json":                     `"not json"`,
		`["https://u:s3cret@h/"`:       `"[\"https://h/\""`,
		`{"via":"ok"} //u:s3cret@host`: `"{\"via\":\"ok\"} //host"`,
	} {
		if got, err := json.Marshal(Redact(json.RawMessage(in))); err != nil || string(got) != want {
			t.Errorf("%q gave %s, want %s: %v", in, got, want, err)
		}
	}
	if got, err := json.Marshal(Redact(json.RawMessage(nil))); err != nil || string(got) != "null" {
		t.Errorf("nil details gave %s: %v", got, err)
	}
}
