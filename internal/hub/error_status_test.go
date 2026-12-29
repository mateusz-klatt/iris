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
