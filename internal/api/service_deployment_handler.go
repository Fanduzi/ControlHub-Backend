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
		var actor service.DeploymentActor
		if machine, ok := machinePrincipalFromContext(r.Context()); ok {
			if machine.PersonalOwnerID != 0 {
				writeJSONError(w, http.StatusForbidden, "machine_scope_denied", "machine credential scope is not permitted")
				return
			}
			actor.MachinePrincipalID = machine.ID
		} else if userID, ok := actorUserIDFromContext(r.Context()); ok {
			actor.UserID = userID
		} else {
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

func handleServiceInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, idErr := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		params, err := url.ParseQuery(r.URL.RawQuery)
		valid := err == nil && len(params) <= 1
		eventID := ""
		if valid && len(params) == 1 {
			values, ok := params["deployment"]
			valid = ok && len(values) == 1 && values[0] != "" && len(values[0]) <= 128
			if valid {
				eventID = values[0]
			}
		}
		if idErr != nil || !valid {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a resource ID and optional deployment event")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		result, err := deployments.InvestigateService(ctx, id, eventID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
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

func handleSaveInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		id, idErr := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if !ok || idErr != nil || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator and a resource ID")
			return
		}
		var request model.SaveInvestigationRequest
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 64<<10), &request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a bounded save request")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		run, err := deployments.SaveInvestigation(ctx, actor, id, request)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, run)
	}
}

func handleRerunInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		runID, idErr := parseUint64IDParam(chi.URLParam(r, "runId"), "investigation id")
		if !ok || idErr != nil || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator and an investigation ID")
			return
		}
		var request model.RerunInvestigationRequest
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 64<<10), &request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a bounded rerun request")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		run, err := deployments.RerunInvestigation(ctx, actor, runID, request.Conclusion, request.Visibility)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, run)
	}
}

func handleListInvestigations(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		if !ok || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		runs, err := deployments.ListInvestigations(ctx, actor)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, model.SavedInvestigationRunPage{Items: runs})
	}
}

func handleGetInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		runID, idErr := parseUint64IDParam(chi.URLParam(r, "runId"), "investigation id")
		if !ok || idErr != nil || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator and an investigation ID")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		run, err := deployments.GetInvestigation(ctx, actor, runID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, run)
	}
}

func handleListVisibleInvestigations(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator")
			return
		}
		params, err := url.ParseQuery(r.URL.RawQuery)
		scope := model.InvestigationScopeAll
		valid := err == nil && len(params) <= 1
		if valid && len(params) == 1 {
			values, exists := params["scope"]
			valid = exists && len(values) == 1 && model.ValidInvestigationScope(values[0])
			if valid {
				scope = values[0]
			}
		}
		if !valid {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "scope must be all, personal, or shared")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		runs, err := deployments.ListVisibleInvestigations(ctx, actor, scope)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, model.SavedInvestigationRunPage{Items: runs})
	}
}

func handleGetVisibleInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		runID, idErr := parseUint64IDParam(chi.URLParam(r, "runId"), "investigation id")
		if !ok || idErr != nil || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator and an investigation ID")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		run, err := deployments.GetVisibleInvestigation(ctx, actor, runID)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, run)
	}
}

func handleRerunVisibleInvestigation(deployments *service.DeploymentService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorUserIDFromContext(r.Context())
		runID, idErr := parseUint64IDParam(chi.URLParam(r, "runId"), "investigation id")
		if !ok || idErr != nil || r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected an authenticated operator and an investigation ID")
			return
		}
		var request model.RerunInvestigationRequest
		if err := decodeJSON(http.MaxBytesReader(w, r.Body, 64<<10), &request); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "expected a bounded rerun request")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		run, err := deployments.RerunVisibleInvestigation(ctx, actor, runID, request.Conclusion, request.Visibility)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, run)
	}
}
