//go:build playwright

package hub

import (
	"fmt"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// TestServeConnectorPlaywright hosts a disposable hub for web/e2e/connect.spec.ts.
// The browser uses its real OAuth routes, console session and consent API.
func TestServeConnectorPlaywright(t *testing.T) {
	servePlaywright(t, "IRIS_CONNECT", func(h *Hub, s *store.Store) []string {
		h.EnableConnectorSend()
		h.EnableConnectorPeople()
		h.EnableConnectorHandoffs(true)
		h.EnableConnectorSelfRegister()
		if err := h.EnableConnectors(); err != nil {
			t.Fatal(err)
		}
		client, _ := addConnectorClient(t, h, connectorCallback, "")
		// Enough repositories to push the page's buttons out of view if their list were open.
		grants := []store.ConsoleGrant{}
		for i := range 30 {
			grants = append(grants, store.ConsoleGrant{RepositoryID: playwrightRepository(t, s, fmt.Sprintf("/project-%d", i)), Mode: "ro"})
		}
		playwrightAccount(t, s, "person", "A person", "member", grants)
		return []string{client.ID}
	})
}
