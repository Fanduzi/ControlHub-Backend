package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type webhookAPI interface {
	List(ctx context.Context) ([]model.GovernanceWebhook, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	TestPing(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.GovernanceWebhookTestResult, error)
}

var (
	createWebhookAllowedFields = map[string][]string{
		"name":          nil,
		"url":           nil,
		"signingSecret": nil,
		"eventTypes":    nil,
		"isActive":      nil,
	}
	updateWebhookAllowedFields = map[string][]string{
		"name":          nil,
		"url":           nil,
		"signingSecret": nil,
		"eventTypes":    nil,
		"isActive":      nil,
	}
)

func handleListWebhooks(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		items, err := svc.List(r.Context())
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		if items == nil {
			items = []model.GovernanceWebhook{}
		}
		writeJSON(w, http.StatusOK, struct {
			Items           []model.GovernanceWebhook `json:"items"`
			SupportedEvents []string                  `json:"supportedEvents"`
		}{
			Items:           items,
			SupportedEvents: model.SupportedGovernanceWebhookEvents(),
		})
	}
}

func handleCreateWebhook(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.GovernanceWebhookCreateInput
		if err := decodeStrictUserAdminBody(r, false, createWebhookAllowedFields, &req,
			nullScalarField{"name", "string"},
			nullScalarField{"url", "string"},
			nullScalarField{"signingSecret", "string"},
			nullScalarField{"isActive", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateWebhook(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "webhook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GovernanceWebhookUpdateInput
		if err := decodeStrictUserAdminBody(r, false, updateWebhookAllowedFields, &req,
			nullScalarField{"name", "string"},
			nullScalarField{"url", "string"},
			nullScalarField{"signingSecret", "string"},
			nullScalarField{"isActive", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteWebhook(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "webhook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeWebhookError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleTestWebhook(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "webhook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		result, err := svc.TestPing(r.Context(), actor, id)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func writeWebhookError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrWebhookURLForbidden):
		writeJSONError(w, http.StatusBadRequest, "webhook_url_forbidden", err.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrWebhookNotFound):
		writeJSONError(w, http.StatusNotFound, "webhook_not_found", "governance webhook not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
