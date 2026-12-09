package hub

import (
	"net/http"

	"github.com/mateusz-klatt/iris/internal/store"
)

// connectorRoutes are the owner's management of remote MCP connector clients (ADR 045). Only
// the hub's own token may register a client: a client can act as any person who approves it.
// A new client's secret is in the one response that creates it and is never logged.
func (h *Hub) connectorRoutes() {
	h.mux.HandleFunc("GET /v1/connector/clients", func(w http.ResponseWriter, r *http.Request) {
		if !h.ownerOnly(w, r) {
			return
		}
		clients, err := h.store.ListConnectorClients(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"clients": clients})
	})
	h.mux.HandleFunc("POST /v1/connector/clients", func(w http.ResponseWriter, r *http.Request) {
		if !h.ownerOnly(w, r) {
			return
		}
		var input struct {
			Name         string   `json:"name"`
			RedirectURIs []string `json:"redirect_uris"`
			AuthMethod   string   `json:"auth_method"`
		}
		if !decodeTokenInput(r, &input) {
			writeError(w, &store.Error{Code: "bad_request", Message: "invalid JSON request"})
			return
		}
		client, secret, err := h.store.AddConnectorClient(r.Context(), input.Name, input.RedirectURIs, input.AuthMethod)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"client": client, "client_secret": secret})
	})
	h.mux.HandleFunc("DELETE /v1/connector/clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !h.ownerOnly(w, r) {
			return
		}
		if err := h.store.RemoveConnectorClient(r.Context(), r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"removed": r.PathValue("id")})
	})
}
