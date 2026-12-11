package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type alertIntegrationAPI interface {
	List(ctx context.Context) ([]model.AlertIntegration, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.AlertIntegrationCreateRequest) (model.AlertIntegrationWithSecret, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.AlertIntegrationUpdateRequest) (model.AlertIntegration, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RotateSecret(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.AlertIntegrationWithSecret, error)
}

var (
	createAlertIntegrationAllowedFields = map[string][]string{
		"name":                 nil,
		"provider":             nil,
		"hmacEnabled":          nil,
		"externalSystem":       nil,
		"allowedEnvironmentId": nil,
		"allowedOwnerId":       nil,
		"defaultEnvironmentId": nil,
		"defaultTeamId":        nil,
		"maxPriority":          nil,
		"isActive":             nil,
	}
	updateAlertIntegrationAllowedFields = map[string][]string{
		"name":                 nil,
		"hmacEnabled":          nil,
		"externalSystem":       nil,
		"allowedEnvironmentId": nil,
		"allowedOwnerId":       nil,
		"defaultEnvironmentId": nil,
		"defaultTeamId":        nil,
		"maxPriority":          nil,
		"isActive":             nil,
	}
)

func handleListAlertIntegrations(svc alertIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		items, err := svc.List(r.Context())
		if err != nil {
			writeAlertIntegrationError(w, err)
			return
		}
		if items == nil {
			items = []model.AlertIntegration{}
		}
		writeJSON(w, http.StatusOK, model.AlertIntegrationListResponse{Items: items})
	}
}

func handleCreateAlertIntegration(svc alertIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.AlertIntegrationCreateRequest
		if err := decodeStrictUserAdminBody(r, false, createAlertIntegrationAllowedFields, &req,
			nullScalarField{"name", "string"},
			nullScalarField{"provider", "string"},
			nullScalarField{"hmacEnabled", "boolean"},
			nullScalarField{"maxPriority", "string"},
			nullScalarField{"isActive", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeAlertIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateAlertIntegration(svc alertIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "alert integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		body, err := readStrictBody(r, userAdminMaxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectDuplicateJSONFields(body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		fields, err := strictJSONObjectFields(body, updateAlertIntegrationAllowedFields)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectNullScalars(fields, "",
			nullScalarField{"name", "string"},
			nullScalarField{"hmacEnabled", "boolean"},
			nullScalarField{"maxPriority", "string"},
			nullScalarField{"isActive", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.AlertIntegrationUpdateRequest
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if _, ok := fields["externalSystem"]; ok {
			req.ExternalSystemSet = true
		}
		if _, ok := fields["allowedEnvironmentId"]; ok {
			req.AllowedEnvironmentIDSet = true
		}
		if _, ok := fields["allowedOwnerId"]; ok {
			req.AllowedOwnerIDSet = true
		}
		if _, ok := fields["defaultEnvironmentId"]; ok {
			req.DefaultEnvironmentIDSet = true
		}
		if _, ok := fields["defaultTeamId"]; ok {
			req.DefaultTeamIDSet = true
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeAlertIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteAlertIntegration(svc alertIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "alert integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeAlertIntegrationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRotateAlertIntegrationSecret(svc alertIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "alert integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		rotated, err := svc.RotateSecret(r.Context(), actor, id)
		if err != nil {
			writeAlertIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rotated)
	}
}

func writeAlertIntegrationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrAlertIntegrationNotFound):
		writeJSONError(w, http.StatusNotFound, "alert_integration_not_found", "alert integration not found")
	case errors.Is(err, service.ErrAlertIntegrationKeyConflict):
		writeJSONError(w, http.StatusConflict, "alert_integration_key_conflict", err.Error())
	case errors.Is(err, service.ErrAlertIntegrationInUse), errors.Is(err, service.ErrConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "owner_not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
