package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type statusPageAPI interface {
	ListComponents(ctx context.Context, actor service.AuthenticatedUser) (model.StatusPageComponentListResponse, error)
	CreateComponent(ctx context.Context, actor service.AuthenticatedUser, req model.StatusPageComponentCreateRequest) (model.StatusPageComponent, error)
	UpdateComponent(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.StatusPageComponentPatchRequest) (model.StatusPageComponent, error)
	DeleteComponent(ctx context.Context, actor service.AuthenticatedUser, id uint64) error

	ListIncidentUpdates(ctx context.Context, actor service.AuthenticatedUser, incidentID uint64) (model.IncidentStatusUpdateListResponse, error)
	CreateIncidentUpdate(ctx context.Context, actor service.AuthenticatedUser, incidentID uint64, req model.IncidentStatusUpdateCreateRequest) (model.IncidentStatusUpdate, error)
	UpdateIncidentUpdate(ctx context.Context, actor service.AuthenticatedUser, incidentID, updateID uint64, req model.IncidentStatusUpdatePatchRequest) (model.IncidentStatusUpdate, error)

	GetOverview(ctx context.Context, actor service.AuthenticatedUser) (model.StatusOverviewResponse, error)
}

// requireGlobalAdminActor enforces that the authenticated admin actor is not
// restricted to scoped access_mode/AccessScope, emitting an auth.authorization
// denied audit event on rejection (Security P2-2).
func requireGlobalAdminActor(emitter service.AuthAuditEmitter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor, ok := actorFromContext(r.Context())
			if !ok {
				writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
				return
			}
			if !isGlobalAdminActor(actor) {
				if emitter != nil {
					actorID := actor.ID
					emitter.EmitAuthAudit("auth.authorization", "denied", &actorID, nil)
				}
				writeJSONError(w, http.StatusForbidden, "forbidden", "global administrator role required")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func handleGetStatusOverview(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetOverview(r.Context(), actor)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleListStatusPageComponents(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global administrator role required")
			return
		}
		resp, err := svc.ListComponents(r.Context(), actor)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.StatusPageComponent{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateStatusPageComponent(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global administrator role required")
			return
		}
		var req model.StatusPageComponentCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateComponent(r.Context(), actor, req)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateStatusPageComponent(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global administrator role required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "status component id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.StatusPageComponentPatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateComponent(r.Context(), actor, id, req)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteStatusPageComponent(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global administrator role required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "status component id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteComponent(r.Context(), actor, id); err != nil {
			writeStatusPageError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleListIncidentStatusUpdates(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.ListIncidentUpdates(r.Context(), actor, incidentID)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.IncidentStatusUpdate{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateIncidentStatusUpdate(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentStatusUpdateCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateIncidentUpdate(r.Context(), actor, incidentID, req)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateIncidentStatusUpdate(svc statusPageAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updateID, err := parseUint64IDParam(chi.URLParam(r, "updateId"), "status update id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentStatusUpdatePatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateIncidentUpdate(r.Context(), actor, incidentID, updateID, req)
		if err != nil {
			writeStatusPageError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func writeStatusPageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", "resource not found")
	case errors.Is(err, service.ErrIncidentNotFound):
		writeJSONError(w, http.StatusNotFound, "incident_not_found", "incident not found")
	case errors.Is(err, service.ErrStatusComponentNotFound):
		writeJSONError(w, http.StatusNotFound, "status_component_not_found", "status page component not found")
	case errors.Is(err, service.ErrStatusUpdateNotFound):
		writeJSONError(w, http.StatusNotFound, "status_update_not_found", "incident status update not found")
	case errors.Is(err, service.ErrStatusComponentConflict):
		writeJSONError(w, http.StatusConflict, "status_component_conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
