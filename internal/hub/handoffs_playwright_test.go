//go:build playwright

package hub

import (
	"io"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

// TestServeHandoffsPlaywright hosts a disposable hub for web/e2e/handoffs.spec.ts: one repository,
// an operator and a member who may write there.
func TestServeHandoffsPlaywright(t *testing.T) {
	servePlaywright(t, "IRIS_HANDOFFS", func(_ *Hub, s *store.Store) []string {
		if _, err := s.EnableNotes(t.Context(), store.NoteLimits{}); err != nil {
			t.Fatal(err)
		}
		repository := playwrightRepository(t, s, "/parser")
		playwrightAccount(t, s, "operator", "An operator", "operator", nil)
		playwrightAccount(t, s, "member", "A member", "member", []store.ConsoleGrant{{RepositoryID: repository, Mode: "rw"}})
		// It empties the repository after a deletion of all handoffs.
		go s.RunNoteMaintenance(t.Context(), time.Second, io.Discard)
		return []string{repository}
	})
}
