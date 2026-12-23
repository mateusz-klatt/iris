package hub

import (
	"net/http"

	"github.com/mateusz-klatt/iris/internal/store"
)

// connectorRoutes are the owner's management of remote MCP connector clients (ADR 045). Only
// the hub's own token may register a shared client, because it can act as any person who approves
// it. The owner's list and removal also cover the clients that people register for themselves.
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

// connectorSelfRegistration is whether a person may register a connector client in the console.
// Without it they can still list and remove the ones they have.
func (h *Hub) connectorSelfRegistration() bool { return h.connectors && h.connectorSelfRegister }

// connectorAddOwn registers a client that only the signed-in person can approve (ADR 050). It asks
// for their current password, because whoever holds the new client's secret could otherwise turn a
// moment at an unlocked browser into a connection that outlives the session. The fields are checked
// first, so a mistake in the form does not use up a password attempt.
func (h *Hub) connectorAddOwn(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !h.connectorSelfRegistration() {
		writeError(w, &store.Error{Code: "not_found", Message: "unknown console route"})
		return
	}
	account, err := h.store.ConsoleSessionAccount(r.Context(), p.SessionDigest)
	if err != nil {
		writeError(w, err)
		return
	}
	var input struct {
		Name        string `json:"name"`
		RedirectURI string `json:"redirect_uri"`
		AuthMethod  string `json:"auth_method"`
		Current     string `json:"current_password"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if err = store.ValidateConnectorClient(input.Name, []string{input.RedirectURI}, input.AuthMethod); err != nil {
		writeError(w, err)
		return
	}
	if !h.consoleCurrentPassword(w, account, input.Current) {
		return
	}
	client, secret, err := h.store.AddOwnConnectorClient(r.Context(), p, account, input.Name, input.RedirectURI, input.AuthMethod)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, map[string]any{"client": client, "client_secret": secret})
}

// connectorRemoveOwn removes one of the person's own clients and ends its connections.
func (h *Hub) connectorRemoveOwn(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var input struct {
		ID string `json:"id"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if err := h.store.RemoveOwnConnectorClient(r.Context(), p, input.ID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]any{})
}
