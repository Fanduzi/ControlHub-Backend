package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type webhookAPI interface {
	List(ctx context.Context) ([]model.GovernanceWebhook, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
	TestPing(ctx context.Context, actor service.AuthenticatedUser, id uint64, eventType string) (model.GovernanceWebhookTestResult, error)
	ListDeliveries(ctx context.Context, webhookID uint64, limit int) ([]model.GovernanceWebhookDelivery, error)
	ReplayDelivery(ctx context.Context, actor service.AuthenticatedUser, webhookID, deliveryID uint64) (model.GovernanceWebhookDelivery, error)
}

var (
	createWebhookAllowedFields = map[string][]string{
		"name":          nil,
		"url":           nil,
		"signingSecret": nil,
		"eventTypes":    nil,
		"payloadFormat": nil,
		"isActive":      nil,
		"teamId":        nil,
	}
	updateWebhookAllowedFields = map[string][]string{
		"name":          nil,
		"url":           nil,
		"signingSecret": nil,
		"eventTypes":    nil,
		"payloadFormat": nil,
		"isActive":      nil,
		"teamId":        nil,
	}
	testWebhookAllowedFields = map[string][]string{
		"eventType": nil,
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
			Items                   []model.GovernanceWebhook `json:"items"`
			SupportedEvents         []string                  `json:"supportedEvents"`
			SupportedPayloadFormats []string                  `json:"supportedPayloadFormats"`
		}{
			Items:                   items,
			SupportedEvents:         model.SupportedGovernanceWebhookEvents(),
			SupportedPayloadFormats: model.SupportedGovernanceWebhookPayloadFormats(),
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
			nullScalarField{"payloadFormat", "string"},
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
		body, err := readStrictBody(r, userAdminMaxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		fields, err := strictJSONObjectFields(body, updateWebhookAllowedFields)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectNullScalars(fields, "",
			nullScalarField{"name", "string"},
			nullScalarField{"url", "string"},
			nullScalarField{"signingSecret", "string"},
			nullScalarField{"payloadFormat", "string"},
			nullScalarField{"isActive", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GovernanceWebhookUpdateInput
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if _, hasTeam := fields["teamId"]; hasTeam {
			req.TeamIDSet = true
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
		var req model.GovernanceWebhookTestRequest
		if err := decodeStrictUserAdminBody(r, true, testWebhookAllowedFields, &req,
			nullScalarField{"eventType", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		result, err := svc.TestPing(r.Context(), actor, id, req.EventType)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func handleListWebhookDeliveries(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "webhook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		limit := 50
		for key, values := range query {
			if key != "limit" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
			if len(values) != 1 || values[0] == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "limit must be a single integer between 1 and 100")
				return
			}
			parsed, convErr := strconv.Atoi(values[0])
			if convErr != nil || parsed < 1 || parsed > 100 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 100")
				return
			}
			limit = parsed
		}
		items, err := svc.ListDeliveries(r.Context(), id, limit)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		if items == nil {
			items = []model.GovernanceWebhookDelivery{}
		}
		writeJSON(w, http.StatusOK, model.GovernanceWebhookDeliveryListResponse{Items: items})
	}
}

func handleReplayWebhookDelivery(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		webhookID, err := parseUint64IDParam(chi.URLParam(r, "id"), "webhook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		deliveryID, err := parseUint64IDParam(chi.URLParam(r, "deliveryId"), "delivery id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		replayed, err := svc.ReplayDelivery(r.Context(), actor, webhookID, deliveryID)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, replayed)
	}
}

func handleRewrapWebhooks(svc webhookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage governance webhooks")
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func writeWebhookError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage governance webhooks")
	case errors.Is(err, service.ErrWebhookURLForbidden):
		writeJSONError(w, http.StatusBadRequest, "webhook_url_forbidden", err.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrWebhookFormatChanged):
		writeJSONError(w, http.StatusConflict, "webhook_format_changed", service.ErrWebhookFormatChanged.Error())
	case errors.Is(err, service.ErrWebhookNotFound):
		writeJSONError(w, http.StatusNotFound, "webhook_not_found", "governance webhook not found")
	case errors.Is(err, service.ErrWebhookDeliveryNotFound):
		writeJSONError(w, http.StatusNotFound, "webhook_delivery_not_found", "governance webhook delivery not found")
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
