package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestWriteErrorMapsUnavailableToServiceUnavailable(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, &store.Error{Code: "unavailable", Message: "search is being prepared"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "unavailable" || body.Error.Message != "search is being prepared" {
		t.Fatalf("unexpected error payload: %+v", body)
	}
}

// A refusal about a note keeps its code and details in the body. The status and Retry-After tell the
// same to a proxy and to a client that doesn't know the code (ADR 057).
func TestNoteRefusalsHaveAStatusAndSayWhenToTryAgain(t *testing.T) {
	for _, tc := range []struct {
		code    string
		details any
		status  int
		retry   string
	}{
		{"notes_off", nil, http.StatusForbidden, ""},
		{"scope_closed", map[string]any{"reason": "purge"}, http.StatusConflict, ""},
		{"stale_generation", nil, http.StatusConflict, ""},
		{"stale_stream", nil, http.StatusConflict, ""},
		{"history_expired", map[string]any{"earliest": "2027-01-01T00:00:00.000Z"}, http.StatusGone, ""},
		{"temporarily_unavailable", nil, http.StatusServiceUnavailable, "60"},
		{"rate_limited", map[string]any{"retry_after_s": 12}, http.StatusTooManyRequests, "12"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeError(w, &store.Error{Code: tc.code, Message: "refused", Details: tc.details})
			if w.Code != tc.status || w.Header().Get("Retry-After") != tc.retry {
				t.Errorf("status %d and Retry-After %q, want %d and %q", w.Code, w.Header().Get("Retry-After"), tc.status, tc.retry)
			}
			details, err := json.Marshal(tc.details)
			if err != nil {
				t.Fatal(err)
			}
			if tc.details == nil {
				details = []byte("{}")
			}
			if want := `{"error":{"code":"` + tc.code + `","message":"refused","details":` + string(details) + "}}\n"; w.Body.String() != want {
				t.Errorf("body %s, want %s", w.Body, want)
			}
		})
	}
}

// The hub's own limits set Retry-After before they refuse, and their refusal has no number in its details.
// In any other refusal retry_after_s is a detail like the rest and sets no header.
func TestOnlyARateLimitTakesRetryAfterFromItsDetails(t *testing.T) {
	for _, tc := range []struct {
		name, code, details string
		status              int
		carried             any
	}{
		{"a limit without a number", "rate_limited", "{}", http.StatusTooManyRequests, nil},
		{"another refusal with a number", "conflict", `{"retry_after_s":12}`, http.StatusConflict, map[string]any{"retry_after_s": 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, set := range []string{"", "7"} {
				w := httptest.NewRecorder()
				if set != "" {
					w.Header().Set("Retry-After", set)
				}
				writeError(w, &store.Error{Code: tc.code, Message: "refused", Details: tc.carried})
				if w.Code != tc.status || w.Header().Get("Retry-After") != set {
					t.Errorf("status %d and Retry-After %q, want %d and %q", w.Code, w.Header().Get("Retry-After"), tc.status, set)
				}
				if want := `{"error":{"code":"` + tc.code + `","message":"refused","details":` + tc.details + "}}\n"; w.Body.String() != want {
					t.Errorf("body %s, want %s", w.Body, want)
				}
			}
		})
	}
}
