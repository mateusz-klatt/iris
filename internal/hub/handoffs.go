package hub

import (
	"net/http"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// handoffRoutes are the routes that local agents use for handoffs (ADR 057). Each request is a POST
// with a JSON body, also a read: a proxy may log an address, and a task's name must not get there.
func (h *Hub) handoffRoutes() {
	h.mux.HandleFunc("POST "+hubclient.BindExistingPath, h.bindExisting)
	h.mux.HandleFunc("POST "+hubclient.ListHandoffsPath, h.localHandoffs("handoffs/list"))
	h.mux.HandleFunc("POST "+hubclient.ReadHandoffPath, h.localHandoffs("handoffs/read"))
	h.mux.HandleFunc("POST "+hubclient.RecordHandoffPath, h.localHandoffs("handoffs/record"))
}

// handoffReadRequest says that answering r must write nothing, also when the answer is a refusal. So the use
// of its token isn't counted and a refused token isn't looked up by name: both wait for the writer.
func handoffReadRequest(r *http.Request) bool {
	switch r.URL.Path {
	case hubclient.BindExistingPath, hubclient.ListHandoffsPath, hubclient.ReadHandoffPath:
		return true
	}
	return false
}

func (h *Hub) bindExisting(w http.ResponseWriter, r *http.Request) {
	var by hubclient.ExistingRequest
	if !machineDecode(w, r, &by) {
		return
	}
	out, err := h.store.BindExisting(r.Context(), requestPrincipal(r).machinePrincipal(), store.Request{
		Client: by.Client, Host: by.Host, Execution: by.Execution, SessionID: by.SessionID,
		ClientPID: by.ClientPID, ClientPIDStartMS: by.ClientPIDStartMS,
	})
	writeResult(w, out, err)
}

func (h *Hub) localHandoffs(operation string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req store.NoteRequest
		if !machineDecode(w, r, &req) {
			return
		}
		out, err := h.store.Notes(requestPrincipal(r).machineContext(r.Context()), operation, req)
		writeResult(w, out, err)
	}
}

func writeResult(w http.ResponseWriter, out map[string]any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, out)
}
