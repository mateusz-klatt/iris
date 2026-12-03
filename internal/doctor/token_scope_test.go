package doctor

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

const legacyScopeMiss = `{"error":{"code":"not_found","message":"unknown API route","details":{}}}`

func scopeResponse(code int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func writeLegacyScopeMiss(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, legacyScopeMiss)
}

func writeBoundScope(w http.ResponseWriter) {
	_, _ = io.WriteString(w, `{"scope":"bound"}`)
}

func TestDoctorTokenScopeUsesOnlyAnExactIrisRouteMissForFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		want       TokenScope
		fallback   bool
		connected  bool
		mismatchMS int64
	}{
		{name: "bound", status: 200, body: `{"scope":"bound","last_mismatch_ms":1700000000000}`, want: TokenScopeBound, connected: true, mismatchMS: 1700000000000},
		{name: "legacy", status: 200, body: `{"scope":"legacy","last_mismatch_ms":1700000000000}`, want: TokenScopeLegacy, connected: true, mismatchMS: 1700000000000},
		{name: "refused", status: 401, body: `{"error":{"code":"unauthorized","message":"PRIVATE_SERVER_DETAIL","details":{"reason":"host_mismatch","host":"EXPECTED_PRIVATE_HOST"}}}`, want: TokenScopeRefused},
		{name: "generic refused", status: 401, want: TokenScopeRefused},
		{name: "old Iris hub", status: 404, body: legacyScopeMiss, want: TokenScopeUnverified, fallback: true, connected: true},
		{name: "proxy route miss", status: 404, body: "404 page not found", want: TokenScopeUnavailable},
		{name: "other Iris route", status: 404, body: `{"error":{"code":"not_found","message":"unknown repository"}}`, want: TokenScopeUnavailable},
		{name: "wrong error code", status: 404, body: `{"error":{"code":"bad_request","message":"unknown API route"}}`, want: TokenScopeUnavailable},
		{name: "wrong HTTP status", status: 403, body: legacyScopeMiss, want: TokenScopeUnavailable},
		{name: "contradictory route miss", status: 404, body: `{"scope":"bound","error":{"code":"not_found","message":"unknown API route"}}`, want: TokenScopeUnavailable},
		{name: "trailing JSON", status: 404, body: legacyScopeMiss + "{}", want: TokenScopeUnavailable},
		{name: "unrecognized scope", status: 200, body: `{"scope":"PRIVATE_SERVER_DETAIL"}`, want: TokenScopeUnavailable},
		{name: "contradictory scope", status: 200, body: `{"scope":"bound","error":{"code":"unauthorized","message":"PRIVATE_SERVER_DETAIL"}}`, want: TokenScopeUnavailable},
		{name: "oversized scope", status: 200, body: strings.Repeat(" ", 4096) + `{"scope":"bound"}`, want: TokenScopeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const host, secret = "Host+scope&local", "TEST_TOKEN"
			var paths []string
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/v1/status":
					if r.Header.Get("Authorization") != "" {
						t.Error("public status probe carried a bearer")
					}
					return scopeResponse(http.StatusOK, `{"database_bytes":123}`)
				case tokenScopePath:
					if r.Method != http.MethodGet || r.URL.Query().Get("host") != host || r.Header.Get("Authorization") != "Bearer "+secret {
						t.Error("scope probe did not use GET, the exact host and the configured bearer")
					}
					return scopeResponse(tc.status, tc.body)
				case "/v1/agents":
					return scopeResponse(http.StatusOK, `{"agents":[]}`)
				default:
					return nil, errors.New("unexpected request")
				}
			})}
			p := probeHub(t.Context(), "https://hub.example", secret, host, nil, hc)
			if !p.up || p.scope != tc.want || p.tokenOK != tc.connected || p.lastMismatchMS != tc.mismatchMS {
				t.Fatalf("scope probe: %+v", p)
			}
			wantPaths := []string{"/v1/status", tokenScopePath}
			if tc.fallback {
				wantPaths = append(wantPaths, "/v1/agents")
			}
			if !reflect.DeepEqual(paths, wantPaths) {
				t.Fatalf("routes %v, want %v", paths, wantPaths)
			}
			res := Result{HubUp: p.up, TokenOK: p.tokenOK, TokenScope: p.scope, TokenDetail: p.tokenDetail, Report: Report{Host: host}, lastHostMismatchMS: p.lastMismatchMS}
			text := res.Format()
			if !strings.Contains(text, "token scope: "+string(tc.want)) || strings.Contains(text, "PRIVATE_SERVER_DETAIL") || strings.Contains(text, "EXPECTED_PRIVATE_HOST") || strings.Contains(text, secret) {
				t.Fatalf("unexpected scope output: %s", text)
			}
			if tc.want == TokenScopeBound && !strings.Contains(text, "last denied host mismatch: 2023-11-14T22:13:20Z") {
				t.Fatalf("bound detail: %s", text)
			}
			if tc.want == TokenScopeLegacy && (!strings.Contains(text, "before enforcement") || !strings.Contains(text, "last observed host mismatch: 2023-11-14T22:13:20Z")) {
				t.Fatalf("legacy detail: %s", text)
			}
		})
	}
}

func TestDoctorScopeReadFailureDoesNotFallBack(t *testing.T) {
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/status":
			return scopeResponse(http.StatusOK, `{}`)
		case tokenScopePath:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(iotest.ErrReader(errors.New("body unavailable")))}, nil
		default:
			t.Errorf("unexpected fallback request for unreadable scope: %s", r.URL.Path)
			return nil, errors.New("unexpected request")
		}
	})}
	p := probeHub(t.Context(), "https://hub.example", "token", "Host", nil, hc)
	if p.scope != TokenScopeUnavailable || p.tokenOK || !p.unchecked || !p.up {
		t.Fatalf("unreadable scope: %+v", p)
	}
}

func TestDoctorUsesResolvedHostAndKeepsLocalChecksOnInvalidHostID(t *testing.T) {
	for _, tc := range []struct {
		name, hostConfig, wantHost string
		wantScope                  TokenScope
	}{
		{"configured", `,"host_id":"Stable+Host"`, "Stable+Host", TokenScopeBound},
		{"fallback", "", "Fallback", TokenScopeBound},
		{"invalid", `,"host_id":"SECRET_INVALID HOST"`, "", TokenScopeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := emptyLayout(t)
			tokenFile := filepath.Join(layout.Home, "client.token")
			layout.Getenv = func(key string) string {
				if key == "IRIS_TOKEN_FILE" {
					return tokenFile
				}
				return ""
			}
			if err := os.WriteFile(tokenFile, []byte("TEST_TOKEN\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			profile := `{"hub_url":"https://hub.example"` + tc.hostConfig + "}"
			if err := os.WriteFile(filepath.Join(layout.Home, "client.json"), []byte(profile), 0o600); err != nil {
				t.Fatal(err)
			}
			var scoped, uploaded bool
			hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if tc.wantHost == "" && r.URL.Path != "/v1/status" {
					t.Errorf("invalid local host made an authenticated request to %s", r.URL.Path)
				}
				switch r.URL.Path {
				case tokenScopePath:
					scoped = true
					if r.URL.Query().Get("host") != tc.wantHost {
						t.Error("scope checked a different host")
					}
					return scopeResponse(http.StatusOK, `{"scope":"bound"}`)
				case "/v1/hooks/seen":
					if r.URL.Query().Get("host") != tc.wantHost {
						t.Error("hooks-seen checked a different host")
					}
				case "/v1/ui/doctor":
					var report Report
					if err := json.NewDecoder(r.Body).Decode(&report); err != nil || report.Host != tc.wantHost {
						t.Error("upload reported a different host")
					}
					uploaded = true
				}
				return scopeResponse(http.StatusOK, `{}`)
			})}
			res, err := Run(t.Context(), Options{Layout: layout, Dir: layout.Home, Host: "Fallback", HTTP: hc})
			if err != nil {
				t.Fatal(err)
			}
			if !res.HubUp || len(res.Report.Clients) == 0 || res.Report.Host != tc.wantHost || res.TokenScope != tc.wantScope {
				t.Fatalf("scope and local report: %+v", res)
			}
			if tc.wantHost != "" && (!scoped || !uploaded || !res.TokenOK) {
				t.Fatal("doctor did not check and report the resolved host")
			}
			if tc.wantHost == "" && (scoped || uploaded || res.TokenOK || !strings.Contains(res.Format(), "set a valid host_id") || strings.Contains(res.Format(), "SECRET_INVALID")) {
				t.Fatal("invalid host was disclosed or accepted")
			}
			bundle := NewBundle(res, "v1.0.0", time.Now())
			if bundle.Hub.TokenScope != string(tc.wantScope) {
				t.Fatalf("bundle scope %q, want %q", bundle.Hub.TokenScope, tc.wantScope)
			}
		})
	}
}
