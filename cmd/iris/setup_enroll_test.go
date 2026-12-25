package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// enrollHub is a hub in this process with one member, who may work in no repository yet.
type enrollHub struct {
	address, db string
	store       *store.Store
	person      store.ConsoleAccount
}

func newEnrollHub(t *testing.T, selfRegister bool) *enrollHub {
	t.Helper()
	e := &enrollHub{db: filepath.Join(t.TempDir(), "hub.db")}
	var err error
	if e.store, err = store.Open(e.db, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.store.Close() })
	server := httptest.NewUnstartedServer(nil)
	h := hub.New(e.store, "owner-secret", []string{server.Listener.Addr().String()})
	if selfRegister {
		h.EnableHostSelfRegister()
	}
	server.Config.Handler, e.address = h, "http://"+server.Listener.Addr().String()
	server.Start()
	t.Cleanup(server.Close)
	hash, err := consoleauth.CreatePassword(servePassword)
	if err != nil {
		t.Fatal(err)
	}
	if e.person, err = e.store.CreateConsoleAccount(t.Context(), store.ConsoleAccountInput{Username: "Person", PasswordHash: hash, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	return e
}

// code makes a code for a computer of the member's, as the console does.
func (e *enrollHub) code(t *testing.T) (store.HostEnrollment, string) {
	t.Helper()
	digest := sha256.Sum256([]byte("a session"))
	account, err := e.store.IssueConsoleSession(t.Context(), e.person, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	enrollment, code, err := e.store.CreateHostEnrollment(t.Context(), store.Principal{Kind: store.ConsolePrincipal, SessionDigest: digest[:]}, account, "Kitchen laptop")
	if err != nil {
		t.Fatal(err)
	}
	return enrollment, code
}

// enrollSetup is a setup that must install no service. Its doctor reports a computer in order.
func enrollSetup(t *testing.T, out *bytes.Buffer, tokenFile, input string) setupEnv {
	env := localSetup(out, tokenFile)
	env.in = strings.NewReader(input)
	env.installService = func(serviceSettings) error {
		t.Error("setup installs a service for a hub that already runs")
		return nil
	}
	return env
}

// usedComputer leaves the files of a computer that works with another hub, and says whether they are
// still the same.
func usedComputer(t *testing.T, dir string) (tokenFile string, unchanged func() bool) {
	t.Helper()
	files := map[string]string{
		filepath.Join(dir, "hub.token"):   "old-secret\n",
		filepath.Join(dir, "client.json"): `{"hub_url":"https://old.example","host_id":"desk-7","mine":true}`,
	}
	for path, text := range files {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "hub.token"), func() bool {
		for path, text := range files {
			if raw, err := os.ReadFile(path); err != nil || string(raw) != text {
				return false
			}
		}
		return true
	}
}

func clientProfile(tokenFile string) hubclient.Resolved {
	return hubclient.EnvConfig{Getenv: func(string) string { return "" }, DefaultTokenFile: tokenFile}.Load()
}

// A new computer gets its settings and its token from one code, also over a loopback address, which can
// be the end of a tunnel.
func TestSetupAddsThisComputerWithACode(t *testing.T) {
	serviceSandbox(t)
	tokenFile := filepath.Join(configDir(t), "hub.token")
	live := newEnrollHub(t, true)
	address := live.address
	enrollment, code := live.code(t)
	var out bytes.Buffer
	env := enrollSetup(t, &out, tokenFile, "y\n  "+code+" \r\n")
	var checked doctor.Options
	env.runDoctor = func(_ context.Context, o doctor.Options) (doctor.Result, error) {
		checked = o
		return doctor.Result{HubUp: true, TokenOK: true}, nil
	}
	if status := setup([]string{"--hub", address, "--enroll"}, env); status != 0 {
		t.Fatalf("setup returned %d:\n%s", status, out.String())
	}
	profile, token := clientProfile(tokenFile), tokenIn(t, tokenFile)
	host, err := profile.EffectiveHost(nil)
	if err != nil || host != enrollment.HostID || profile.HubURL() != address {
		t.Fatalf("this computer is %q at %s (%v), want %s at %s", host, profile.HubURL(), err, enrollment.HostID, address)
	}
	if err = (&hubclient.Client{Config: profile}).Do(t.Context(), "GET", "/v1/token-scope?host="+host, nil, nil); err != nil {
		t.Fatal("the hub refuses the computer's token:", err)
	}
	if checked.HubURL != address || checked.TokenFile != tokenFile {
		t.Fatalf("doctor checks %+v", checked)
	}
	text := out.String()
	for _, want := range []string{"Service: none, because this hub already runs\n", "Its host ID is " + host + ".\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("setup does not say %q:\n%s", want, text)
		}
	}
	for _, wrong := range []string{code, token, "replaces", "Place the hub bearer token"} {
		if strings.Contains(text, wrong) {
			t.Errorf("setup prints %q for a new computer:\n%s", wrong, text)
		}
	}
}

// A computer that already works with a hub moves to the new one. The person hears first what the code
// replaces.
func TestSetupMovesAUsedComputerToTheHubOfItsCode(t *testing.T) {
	serviceSandbox(t)
	dir := configDir(t)
	tokenFile, _ := usedComputer(t, dir)
	live := newEnrollHub(t, true)
	enrollment, code := live.code(t)
	var out bytes.Buffer
	if status := setup([]string{"--yes", "--hub", live.address, "--enroll"}, enrollSetup(t, &out, tokenFile, code)); status != 0 {
		t.Fatalf("setup returned %d:\n%s", status, out.String())
	}
	raw, err := os.ReadFile(filepath.Join(dir, "client.json"))
	var saved map[string]any
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved["hub_url"] != live.address || saved["host_id"] != enrollment.HostID || saved["mine"] != true {
		t.Fatalf("client.json is %s (%v)", raw, err)
	}
	if tokenIn(t, tokenFile) == "old-secret" {
		t.Fatal("the old token is still there")
	}
	plan, result, asked := strings.Cut(out.String(), "Code from your Account page")
	for _, want := range []string{"It replaces the token that is there now. The new host ID replaces desk-7.\n", newHostIDStarts, oldHostIDEnds} {
		if !asked || !strings.Contains(plan, want) {
			t.Errorf("before the code setup does not say %q:\n%s", want, plan)
		}
	}
	if !strings.Contains(result, "This replaces host_id desk-7.\n") {
		t.Errorf("afterwards setup does not name the old ID:\n%s", result)
	}
}

// A running client keeps the hub's address and reads the token file each time. So the person has to stop
// it before a token of another hub comes into that file.
func TestSetupAsksToStopTheClientsOfAnotherHub(t *testing.T) {
	const stop = "Stop every running client before you go on, because this hub replaces https://old.example. "
	for _, tc := range []struct {
		name, hub string
		used      bool
		want      int
	}{
		{"another hub", "https://new.example", true, 1},
		{"the same hub", "https://old.example/", true, 0},
		{"no token yet", "https://new.example", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			tokenFile, _ := usedComputer(t, dir)
			if !tc.used {
				if err := os.Remove(tokenFile); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			status := setup([]string{"--hub", tc.hub, "--enroll"}, enrollSetup(t, &out, tokenFile, "n\n"))
			if got := strings.Count(out.String(), stop); status != 0 || got != tc.want {
				t.Errorf("setup returned %d and says it %d times, want %d:\n%s", status, got, tc.want, out.String())
			}
		})
	}
}

// A refused code changes nothing here. The message says what to do next and repeats neither the code
// nor anything that the hub wrote.
func TestARefusedCodeChangesNothing(t *testing.T) {
	const code = "the-code-of-this-test"
	refuse := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	envelope := func(name string) string {
		return `{"error":{"code":"` + name + `","message":"the hub repeats ` + code + `","details":{}}}`
	}
	realHub := func(selfRegister bool) func(t *testing.T) string {
		return func(t *testing.T) string { return newEnrollHub(t, selfRegister).address }
	}
	const noSwitch, noAnswer = "this hub adds no computers with a code at this address", "the hub gave no usable answer: "
	// The hub may have used the code. HUB stands for its address.
	const lost = "\nIf your Account page lists this computer, remove it there. Then run iris setup --hub HUB --enroll with a new code"
	const badAnswer = "the hub did not answer with a host ID and a token, so nothing changed here" + lost
	for _, tc := range []struct {
		name   string
		hub    func(t *testing.T) string
		answer http.HandlerFunc
		want   string
	}{
		{name: "a wrong code", hub: realHub(true), want: "the hub does not accept this code. A code works once and for five minutes: make a new one on your Account page.\nIf setup sent this code before and failed, that page can list a computer that nobody uses: remove it there"},
		{name: "a hub without the switch", hub: realHub(false), want: noSwitch},
		{name: "an unknown path", answer: refuse(404, envelope("not_found")), want: noSwitch},
		{name: "too many codes", answer: refuse(429, envelope("rate_limited")), want: "Run iris setup --hub HUB --enroll again in a minute, with the same code"},
		{name: "another refusal", answer: refuse(400, envelope("bad_request")), want: "the hub refused the request, so nothing changed"},
		{name: "a proxy without its hub", answer: refuse(502, code), want: noAnswer + "hub /v1/enroll: 502 Bad Gateway" + lost},
		{name: "a redirect", want: noAnswer, answer: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/"+code, http.StatusTemporaryRedirect)
		}},
		{name: "no JSON", answer: refuse(200, "<html>"), want: noAnswer},
		{name: "an empty answer", answer: refuse(200, "{}"), want: badAnswer},
		{name: "no token", answer: refuse(200, `{"host_id":"h_1"}`), want: badAnswer},
		{name: "a token of two lines", answer: refuse(200, `{"host_id":"h_1","token":"one\ntwo"}`), want: badAnswer},
		{name: "no valid host ID", answer: refuse(200, `{"host_id":"operator","token":"new-secret"}`), want: badAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			tokenFile, unchanged := usedComputer(t, configDir(t))
			if tc.hub == nil {
				tc.hub = func(t *testing.T) string {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						raw, _ := io.ReadAll(r.Body)
						if r.Method != "POST" || r.URL.Path != "/v1/enroll" || string(raw) != `{"code":"`+code+`"}` || len(r.Header.Values("Authorization")) != 0 {
							t.Errorf("the hub gets %s %s %s with %d tokens", r.Method, r.URL, raw, len(r.Header.Values("Authorization")))
						}
						tc.answer(w, r)
					}))
					t.Cleanup(server.Close)
					return server.URL
				}
			}
			var out bytes.Buffer
			hub := tc.hub(t)
			status := setup([]string{"--yes", "--hub", hub, "--enroll"}, enrollSetup(t, &out, tokenFile, code+"\n"))
			want := strings.ReplaceAll(tc.want, "HUB", hub)
			if text := out.String(); status != 1 || !strings.Contains(text, want) || strings.Contains(text, code) || strings.Contains(text, "repeats") {
				t.Errorf("setup returned %d, want 1 with %q:\n%s", status, want, text)
			}
			if !unchanged() {
				t.Error("the computer's files changed")
			}
		})
	}
}

// What can stop the saving stops setup while the code is still good.
func TestSetupKeepsACodeThatItCannotUse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		input   string
		prepare func(t *testing.T, dir string)
		status  int
		want    string
		asks    bool
	}{
		{name: "a host ID of the person's own", args: []string{"--host-id", "desk"}, input: "code\n", status: 2, want: "use --enroll without --host-id"},
		{name: "no code", input: "\n", status: 1, want: "no code, so nothing changed", asks: true},
		{name: "the end of the input", status: 1, want: "no code, so nothing changed", asks: true},
		{name: "a directory in the token's place", input: "code\n", status: 1, want: "token must be a regular file\nNothing changed. Run iris setup --hub HUB --enroll again when a file can be saved there",
			prepare: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, "hub.token"), 0o700); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "the owner's token of the hub on this computer", input: "code\n", status: 1, want: "Do not install the host token there",
			prepare: func(t *testing.T, dir string) {
				if err := saveServiceSettings(serviceSettings{Listen: "127.0.0.1:7878", TokenFile: filepath.Join(dir, "hub.token")}); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "unreadable service settings", input: "code\n", status: 1, want: "service: ",
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "service.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the code is sent") }))
			t.Cleanup(server.Close)
			var out bytes.Buffer
			args := append([]string{"--yes", "--hub", server.URL, "--enroll"}, tc.args...)
			status := setup(args, enrollSetup(t, &out, filepath.Join(dir, "hub.token"), tc.input))
			want := strings.ReplaceAll(tc.want, "HUB", server.URL)
			if text := out.String(); status != tc.status || !strings.Contains(text, want) || strings.Contains(text, "Code from your Account page") != tc.asks {
				t.Errorf("setup returned %d, want %d with %q:\n%s", status, tc.status, want, text)
			}
		})
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// Another setup can save while this one waits for the code. Then the code stays unused, except with --yes,
// which never compares.
func TestSetupSendsNoCodeAfterClientJSONChanged(t *testing.T) {
	for _, tc := range []struct {
		flags         []string
		answer        string
		sent, stopped bool
	}{{nil, "y\ncode\n", false, true}, {[]string{"--yes"}, "code\n", true, false}} {
		t.Run(strings.Join(tc.flags, ""), func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			tokenFile, _ := usedComputer(t, dir)
			var sent atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sent.Store(true)
				w.WriteHeader(http.StatusBadGateway)
			}))
			t.Cleanup(server.Close)
			var out bytes.Buffer
			env := enrollSetup(t, &out, tokenFile, "")
			env.in = readerFunc(func(p []byte) (int, error) {
				if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(`{"hub_url":"https://third.example"}`), 0o600); err != nil {
					t.Error(err)
				}
				return copy(p, tc.answer), nil
			})
			status := setup(append(tc.flags, "--hub", server.URL, "--enroll"), env)
			if stopped := strings.Contains(out.String(), "client.json changed while setup was waiting for confirmation. Run iris setup --hub "+server.URL+" --enroll again to"); status != 1 || sent.Load() != tc.sent || stopped != tc.stopped {
				t.Fatalf("setup returned %d, and the code is sent: %t\n%s", status, sent.Load(), out.String())
			}
		})
	}
}

// If the token can't be saved after all, the person hears that the computer must be removed. The address
// is saved before the token, so no client that starts from then on sends the new token to the old hub.
func TestSetupSaysThatTheTokenIsLost(t *testing.T) {
	for _, tc := range []struct {
		name          string
		breakFiles    func(dir string) error
		settingsSaved bool
	}{
		{"the token", func(dir string) error { return os.Mkdir(filepath.Join(dir, "hub.token"), 0o700) }, true},
		{"the settings", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "client.json"), []byte("{"), 0o600)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serviceSandbox(t)
			dir := configDir(t)
			tokenFile := filepath.Join(dir, "hub.token")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := tc.breakFiles(dir); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, `{"host_id":"h_1","token":"new-secret"}`)
			}))
			t.Cleanup(server.Close)
			var out bytes.Buffer
			status := setup([]string{"--yes", "--hub", server.URL, "--enroll"}, enrollSetup(t, &out, tokenFile, "code\n"))
			for _, want := range []string{"the hub added this computer, but its token could not be saved: ", "\nRemove the computer on your Account page, and run iris setup --hub " + server.URL + " --enroll with a new code"} {
				if text := out.String(); status != 1 || !strings.Contains(text, want) || strings.Contains(text, "new-secret") {
					t.Errorf("setup returned %d, want 1 with %q:\n%s", status, want, text)
				}
			}
			if info, err := os.Stat(tokenFile); err == nil && info.Mode().IsRegular() {
				t.Error("the token is saved")
			}
			if got := clientProfile(tokenFile).HubURL(); (got == server.URL) != tc.settingsSaved {
				t.Errorf("client.json names %s, and the new hub is %s", got, server.URL)
			}
		})
	}
}

func TestThePlanForACodeNamesTheHostIDOnlyIfItIsKnown(t *testing.T) {
	tokenFile := sharedToken(t, filepath.Join(t.TempDir(), "hub.token"))
	for current, want := range map[string]string{"desk": "The new host ID replaces desk.\n", "": "The new host ID replaces the one in use.\n"} {
		var out bytes.Buffer
		if printEnrollPlan(&out, tokenFile, current, "", ""); !strings.Contains(out.String(), want) {
			t.Errorf("for %q the plan is:\n%s", current, out.String())
		}
	}
}

// Two concurrent iris setup --enroll runs must never leave the host ID of one enrollment paired
// with the token of the other (#864, point 21).
func TestConcurrentEnrollmentsKeepMatchingHostIDAndToken(t *testing.T) {
	serviceSandbox(t)
	dir := configDir(t)
	tokenFile := filepath.Join(dir, "hub.token")
	cfgFile := filepath.Join(dir, "client.json")

	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ready <- struct{}{}
		<-release
		if strings.Contains(string(body), "code-1") {
			_, _ = io.WriteString(w, `{"host_id":"h_first","token":"secret-first"}`)
			return
		}
		_, _ = io.WriteString(w, `{"host_id":"h_second","token":"secret-second"}`)
	}))
	t.Cleanup(server.Close)

	errs := make(chan error, 2)
	for _, code := range []string{"code-1", "code-2"} {
		go func(c string) {
			var out bytes.Buffer
			errs <- enrollComputer(&out, c, cfgFile, hubclient.FileConfig{Hub: server.URL, TokenFile: tokenFile}, "")
		}(code)
	}
	<-ready
	<-ready
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("enrollComputer: %v", err)
		}
	}

	profile := clientProfile(tokenFile)
	host, err := profile.EffectiveHost(nil)
	if err != nil {
		t.Fatalf("EffectiveHost: %v", err)
	}
	tok := tokenIn(t, tokenFile)
	validFirst := host == "h_first" && tok == "secret-first"
	validSecond := host == "h_second" && tok == "secret-second"
	if !validFirst && !validSecond {
		t.Fatalf("mismatched enrollment pair: host_id=%q token=%q", host, tok)
	}
}
