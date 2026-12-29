package hook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func decodedHubError(t *testing.T, body string) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &hubclient.Client{Config: hubURL(srv.URL)}
	return c.Do(context.Background(), http.MethodPost, "/v1/claims/touch", nil, nil)
}

// Every text failureText writes maps to a category of its own, so a reader that trusts only
// FailureCategory still tells the failures apart.
func TestFailureCategoryKnowsWhatFailureTextWrites(t *testing.T) {
	var syntax *json.SyntaxError
	if err := json.Unmarshal([]byte("{"), new(any)); !errors.As(err, &syntax) {
		t.Fatalf("no syntax error: %v", err)
	}
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal([]byte(`{"a":1}`), new(struct{ A string })); !errors.As(err, &mismatch) {
		t.Fatalf("no type error: %v", err)
	}
	cases := map[error]string{
		context.DeadlineExceeded:             "hook deadline exceeded",
		context.Canceled:                     "hook operation canceled",
		errNoSession:                         errNoSession.Error(),
		failPanic:                            string(failPanic),
		failPanicShell:                       string(failPanicShell),
		failUnknownClient:                    string(failUnknownClient),
		failNoHub:                            string(failNoHub),
		failNoPaths:                          string(failNoPaths),
		failBadTouch:                         string(failBadTouch),
		failBadProcessDir:                    string(failBadProcessDir),
		hubclient.ErrInvalidHostID:           "invalid host_id in client configuration",
		hookFailure(shellOverBudget):         shellOverBudget,
		hookFailure(shellReceiptWriteFailed): shellReceiptWriteFailed,
		hookFailure(shellReceiptReadFailed):  shellReceiptReadFailed,
		syntax:                               "invalid JSON",
		mismatch:                             "invalid JSON field type",
		&hubclient.Error{Code: "lost"}:       "hub request failed: lost",
		&hubclient.Error{Code: "teapot"}:     "hub request failed",
		decodedHubError(t, `{"error":{"code":"too_large","details":{"limit":"claim_limit"}}}`):        "hub request failed: too_large (claim_limit)",
		decodedHubError(t, `{"error":{"code":"too_large","details":{"limit":"request_body_limit"}}}`): "hub request failed: too_large (request_body_limit)",
		decodedHubError(t, `{"error":{"code":"too_large"}}`):                                          "hub request failed: too_large (unknown)",
		gitinfo.ErrStatusTooLarge:             failStatusTooLarge,
		syscall.Errno(2):                      syscall.Errno(2).Error(),
		io.ErrUnexpectedEOF:                   "incomplete hook input or hub response",
		errors.New("secret at /home/someone"): "dependency failure",
	}
	for err, want := range cases {
		if got := FailureCategory(failureText(err)); got != want {
			t.Errorf("FailureCategory(failureText(%v)) = %q, want %q", err, got, want)
		}
	}
}

func TestAuthorizationFailureCategoriesAllowlistReasons(t *testing.T) {
	for _, tc := range []struct{ code, details, want string }{
		{"unauthorized", `{"reason":"host_binding_required","host":"private host"}`, "hub request failed: unauthorized (host_binding_required)"},
		{"unauthorized", `{"reason":"host_mismatch","host":"private host"}`, "hub request failed: unauthorized (host_mismatch)"},
		{"unauthorized", `{"reason":"execution_unavailable","execution":"private execution"}`, "hub request failed: unauthorized (execution_unavailable)"},
		{"unauthorized", `{"reason":"private token"}`, "hub request failed: unauthorized"},
		{"unauthorized", `{"reason":42}`, "hub request failed: unauthorized"},
		{"unauthorized", ``, "hub request failed: unauthorized"},
		{"conflict", `{"reason":"host_mismatch"}`, "hub request failed: conflict"},
		{"forbidden", `{"reason":"private repository"}`, HubForbidden},
	} {
		err := &hubclient.Error{Code: tc.code, Message: "private error text", Details: json.RawMessage(tc.details)}
		if got := failureText(err); got != tc.want || FailureCategory(got) != tc.want {
			t.Errorf("code %q with details %q: log %q, bundle %q, want %q", tc.code, tc.details, got, FailureCategory(got), tc.want)
		}
	}
}

// A line failureText never writes, from an older iris or another writer, is "other", and
// so is any stage a run never records.
func TestFailureCategoryAndStageHideUnknownText(t *testing.T) {
	for _, text := range []string{
		"unknown tool secret-tool", "hub request failed: secret-code", "Post https://secret.example/v1",
		"hub request failed: too_large (secret)", "hub request failed: too_large ()",
		"hub request failed: unauthorized (private host)", "invalid host_id in client configuration: private host",
		"invalid JSONsecret", "", "hook deadline exceeded ",
	} {
		if got := FailureCategory(text); got != "other" {
			t.Errorf("FailureCategory(%q) = %q, want other", text, got)
		}
	}
	// An older log line without a limit detail stays categorized as too_large.
	if got := FailureCategory("hub request failed: too_large"); got != "hub request failed: too_large" {
		t.Errorf("FailureCategory(legacy too_large) = %q", got)
	}
	for _, stage := range []string{"secret stage", "", "Session"} {
		if got := FailureStage(stage); got != "other" {
			t.Errorf("FailureStage(%q) = %q, want other", stage, got)
		}
	}
	for _, stage := range []string{"antigravity", "session", "shell reconcile", stageObserved} {
		if got := FailureStage(stage); got != stage {
			t.Errorf("FailureStage(%q) = %q", stage, got)
		}
	}
}
