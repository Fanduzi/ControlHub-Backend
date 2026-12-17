// Package api provides HTTP handlers for operator online presence and active duration statistics.
package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const presenceHeartbeatMaxBodyBytes = 2048

type presenceAPI interface {
	Heartbeat(ctx context.Context, actor service.AuthenticatedUser, req model.PresenceHeartbeatRequest) (model.PresenceHeartbeatResponse, error)
	GetPresence(ctx context.Context, actor service.AuthenticatedUser, rangeParam string) (model.TeamPresenceResponse, error)
}

var presenceHeartbeatAllowedFields = map[string][]string{
	"clientId": nil,
	"osLabel":  nil,
}

func handlePresenceHeartbeat(svc presenceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.PresenceHeartbeatRequest
		if err := decodeStrictBoundedUserBody(r, presenceHeartbeatMaxBodyBytes, false, presenceHeartbeatAllowedFields, &req,
			nullScalarField{"clientId", "string"},
			nullScalarField{"osLabel", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Heartbeat(r.Context(), actor, req)
		if err != nil {
			writePresenceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetPresence(svc presenceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var rangeParam string
		if raw, exists := r.URL.Query()["range"]; exists {
			if len(raw) != 1 || raw[0] == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "range parameter must be a single non-empty value")
				return
			}
			rangeParam = raw[0]
		}
		resp, err := svc.GetPresence(r.Context(), actor, rangeParam)
		if err != nil {
			writePresenceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func writePresenceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
