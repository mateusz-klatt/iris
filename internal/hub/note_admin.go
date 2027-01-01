package hub

import (
	jsonv2 "encoding/json/v2"
	"net/http"

	"github.com/mateusz-klatt/iris/internal/store"
)

const (
	noteAdminStatusPath          = "/v1/admin/notes/status"
	noteAdminConfirmDayPath      = "/v1/admin/notes/confirm-day"
	noteAdminConfirmDayBodyLimit = 1024
)

func noteAdminStatusRequest(r *http.Request) bool {
	return r.URL.Path == noteAdminStatusPath && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

func noteAdminConfirmDayRequest(r *http.Request) bool {
	return r.URL.Path == noteAdminConfirmDayPath && r.Method == http.MethodPost
}

// ServeHTTP checks the owner credential before reading either request.
func (h *Hub) noteAdminRoutes() {
	h.mux.HandleFunc("GET "+noteAdminStatusPath, h.noteAdminStatus)
	h.mux.HandleFunc("POST "+noteAdminConfirmDayPath, h.noteAdminConfirmDay)
}

func (h *Hub) noteAdminStatus(w http.ResponseWriter, r *http.Request) {
	status, err := h.store.NoteAdminStatus(requestPrincipal(r).machineContext(r.Context()))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, status)
}

func (h *Hub) noteAdminConfirmDay(w http.ResponseWriter, r *http.Request) {
	var input store.NoteDayInput
	if err := jsonv2.UnmarshalRead(r.Body, &input, jsonv2.RejectUnknownMembers(true)); err != nil ||
		input.Stream == "" || input.PreviousDay == "" || input.Day == "" {
		writeError(w, &store.Error{Code: "bad_request", Message: "invalid note day confirmation"})
		return
	}
	result, err := h.store.ConfirmNoteDay(requestPrincipal(r).machineContext(r.Context()), input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, result)
}
