// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"net/http"

	"github.com/fan/controlhub/internal/model"
)

type readinessChecker interface {
	Check(ctx context.Context) (model.ReadinessResponse, bool)
}

func handleReadiness(checker readinessChecker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if checker == nil {
			writeJSON(w, http.StatusOK, model.ReadinessResponse{Status: "ready"})
			return
		}
		report, ok := checker.Check(r.Context())
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, report)
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}
