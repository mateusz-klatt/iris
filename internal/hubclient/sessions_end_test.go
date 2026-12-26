package hubclient

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fixedClientConfig struct{ url string }

func (c fixedClientConfig) HubURL() string         { return c.url }
func (c fixedClientConfig) Token() (string, error) { return "tok", nil }

func TestEndSessionAndSupersedeProcessWire(t *testing.T) {
	t.Run("SupersedeProcess omits when false and encodes when true", func(t *testing.T) {
		plain, err := json.Marshal(SessionRequest{Client: "kimi", SessionID: "s", Host: "h", CWD: "/w", Source: "hook"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plain), "supersede_process") {
			t.Fatalf("false SupersedeProcess was not omitted: %s", plain)
		}
		withFlag, err := json.Marshal(SessionRequest{Client: "kimi", SessionID: "s", Host: "h", CWD: "/w", Source: "hook", SupersedeProcess: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(withFlag), `"supersede_process":true`) {
			t.Fatalf("true SupersedeProcess missing: %s", withFlag)
		}
	})

	t.Run("EndSession handles ended:true, ended:false, malformed replies and OlderHub", func(t *testing.T) {
		var mode string
		var gotPath, gotBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.Method + " " + r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			gotBody = string(raw)
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "ended":
				_, _ = w.Write([]byte(`{"ended":true,"execution_id":"ex_123","generation":2}`))
			case "noop":
				_, _ = w.Write([]byte(`{"ended":false}`))
			case "missing_exec":
				_, _ = w.Write([]byte(`{"ended":true,"generation":1}`))
			case "missing_gen":
				_, _ = w.Write([]byte(`{"ended":true,"execution_id":"ex_123"}`))
			case "older_hub":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"unknown API route"}}`))
			}
		}))
		defer srv.Close()

		c := &Client{Config: fixedClientConfig{url: srv.URL}, HTTP: srv.Client()}

		mode = "ended"
		res, err := c.EndSession(t.Context(), SessionEndRequest{Client: "kimi", Host: "host", SessionID: "s1", Generation: 2})
		if err != nil || !res.Ended || res.ExecutionID != "ex_123" || res.Generation != 2 {
			t.Fatalf("ended: %+v, %v", res, err)
		}
		if gotPath != "POST /v1/sessions/end" || strings.TrimSpace(gotBody) != `{"client":"kimi","host":"host","session_id":"s1","generation":2}` {
			t.Fatalf("wire mismatch: %s %s", gotPath, gotBody)
		}

		mode = "noop"
		res, err = c.EndSession(t.Context(), SessionEndRequest{Client: "kimi", Host: "host", SessionID: "s1", Generation: 0})
		if err != nil || res.Ended || res.ExecutionID != "" || res.Generation != 0 {
			t.Fatalf("noop: %+v, %v", res, err)
		}

		for _, bad := range []string{"missing_exec", "missing_gen"} {
			mode = bad
			if _, err := c.EndSession(t.Context(), SessionEndRequest{Client: "kimi", Host: "host", SessionID: "s1"}); !errors.Is(err, ErrNoExecution) {
				t.Fatalf("%s: expected ErrNoExecution, got %v", bad, err)
			}
		}

		mode = "older_hub"
		_, err = c.EndSession(t.Context(), SessionEndRequest{Client: "kimi", Host: "host", SessionID: "s1", Generation: 1})
		if !OlderHub(err) {
			t.Fatalf("expected OlderHub, got %v", err)
		}
	})
}
