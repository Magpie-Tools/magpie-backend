package server

import (
	"errors"
	"net/http"

	"maglane/internal/searxng"
)

type searxngRoutes struct {
	service *searxng.Service
}

func (sr searxngRoutes) getStatus(w http.ResponseWriter, r *http.Request) {
	if sr.service == nil {
		writeError(w, "SearXNG plugin service is unavailable", http.StatusServiceUnavailable)
		return
	}
	status, err := sr.service.Status(r.Context())
	if err != nil {
		writeError(w, "Could not load SearXNG plugin status", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// runNow starts a discovery cycle in the background. A cycle can take longer
// than the API write deadline, so the outcome is read from the status endpoint.
func (sr searxngRoutes) runNow(w http.ResponseWriter, r *http.Request) {
	if sr.service == nil {
		writeError(w, "SearXNG plugin service is unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := sr.service.TriggerRun(); err != nil {
		switch {
		case errors.Is(err, searxng.ErrNotEnabled):
			writeError(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, searxng.ErrRunInProgress):
			writeError(w, err.Error(), http.StatusConflict)
		default:
			writeError(w, "SearXNG plugin service is not running", http.StatusServiceUnavailable)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (sr searxngRoutes) listEligibleWorkspaces(w http.ResponseWriter, r *http.Request) {
	if sr.service == nil {
		writeError(w, "SearXNG plugin service is unavailable", http.StatusServiceUnavailable)
		return
	}
	workspaces, err := sr.service.ListEligibleWorkspaces(r.Context())
	if err != nil {
		writeError(w, "Could not load eligible admin workspaces", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, workspaces)
}
