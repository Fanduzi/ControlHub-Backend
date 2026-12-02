package api

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func handleRecordDeployment(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "missing authenticated deployment actor")
			return
		}
		var receipt model.DeploymentReceipt
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 4096), &receipt); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a bounded deployment receipt")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		stored, err := deployments.Record(ctx, actor, receipt)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, stored)
	}
}

func handleDeploymentInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, idErr := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		params, err := url.ParseQuery(r.URL.RawQuery)
		if idErr != nil || err != nil || (len(params) > 0 && (len(params) != 1 || len(params["at"]) != 1)) {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a resource ID and optional symptom time")
			return
		}
		var at time.Time
		if len(params) > 0 {
			at, err = time.Parse(time.RFC3339Nano, params.Get("at"))
			if err != nil || at.IsZero() {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid symptom time")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		result, err := deployments.Investigate(ctx, id, at)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
	}
}
