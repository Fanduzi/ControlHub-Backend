package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type runbookTargetAPI interface {
	List(ctx context.Context, actor service.AuthenticatedUser) ([]model.RunbookTarget, error)
	Get(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.RunbookTarget, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.RunbookTargetCreateRequest) (model.RunbookTarget, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.RunbookTargetUpdateRequest) (model.RunbookTarget, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
}

func handleListRunbookTargets(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		items, err := svc.List(r.Context(), actor)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		if items == nil {
			items = []model.RunbookTarget{}
		}
		writeJSON(w, http.StatusOK, model.RunbookTargetListResponse{Items: items})
	}
}

func handleGetRunbookTarget(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), actor, id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateRunbookTarget(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.RunbookTargetCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateRunbookTarget(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookTargetUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteRunbookTarget(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeGovernanceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRewrapRunbookTargets(svc runbookTargetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage runbook targets")
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}
