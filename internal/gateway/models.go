package gateway

import (
	"net/http"
	"strings"
)

// modelObject is the OpenAI-compatible /v1/models entry.
type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type modelList struct {
	Object string        `json:"object"`
	Data   []modelObject `json:"data"`
}

// handleModels serves the OpenAI-compatible model catalog so clients (and
// health probes) can discover the public model names this relay exposes.
func (h *Handler) handleModels(w http.ResponseWriter, _ *http.Request) {
	models := h.deps.Config.Models
	data := make([]modelObject, 0, len(models))
	for _, m := range models {
		name := strings.TrimSpace(m.PublicName)
		if name == "" {
			continue
		}
		data = append(data, modelObject{ID: name, Object: "model", OwnedBy: "roost"})
	}
	writeJSON(w, http.StatusOK, modelList{Object: "list", Data: data})
}

// handleModel serves one model entry by public name.
func (h *Handler) handleModel(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("model"))
	if name == "" {
		writeAPIError(w, apiError{status: http.StatusNotFound, code: CodeNotFound, message: "no such model"})
		return
	}
	for _, m := range h.deps.Config.Models {
		if m.PublicName == name {
			writeJSON(w, http.StatusOK, modelObject{ID: name, Object: "model", OwnedBy: "roost"})
			return
		}
	}
	writeAPIError(w, apiError{status: http.StatusNotFound, code: CodeNotFound, message: "no such model"})
}
