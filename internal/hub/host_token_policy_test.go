package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestEnforcedStoreDoesNotServeThroughLegacyRoutes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkRestoredWithHostTokens(t.Context(), path, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	h := New(s, "local-owner", []string{"iris.test"})
	r := httptest.NewRequest(http.MethodGet, "http://iris.test/v1/status", nil)
	r.Header.Set("Authorization", "Bearer local-owner")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("an enforced store served through legacy ingress: %d", w.Code)
	}
}
