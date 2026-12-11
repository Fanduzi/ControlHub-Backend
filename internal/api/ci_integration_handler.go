package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type ciIntegrationAPI interface {
	List(ctx context.Context, actor service.AuthenticatedUser) ([]model.CIIntegration, error)
	Get(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.CIIntegration, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.CIIntegrationCreateRequest) (model.CIIntegrationWithSecret, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.CIIntegrationUpdateRequest) (model.CIIntegration, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
	ProcessWebhook(ctx context.Context, clientIP, integrationKey string, headers service.CIWebhookHeaders, rawBody []byte) (model.CIWebhookReceiptResult, error)
}

func handleListCIIntegrations(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		items, err := svc.List(r.Context(), actor)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		if items == nil {
			items = []model.CIIntegration{}
		}
		writeJSON(w, http.StatusOK, model.CIIntegrationListResponse{Items: items})
	}
}

func handleGetCIIntegration(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "CI integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), actor, id)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateCIIntegration(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.CIIntegrationCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateCIIntegration(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "CI integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		rawBytes, status, code, msg, ok := readStrictGovernanceBody(r, governanceMaxBodyBytes)
		if !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid JSON request body")
			return
		}
		var req model.CIIntegrationUpdateRequest
		dec := json.NewDecoder(strings.NewReader(string(rawBytes)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "request body must contain a single JSON object")
			return
		}
		if _, exists := rawMap["allowedEnvironmentId"]; exists {
			req.AllowedEnvironmentIDSet = true
		}
		if _, exists := rawMap["defaultEnvironmentId"]; exists {
			req.DefaultEnvironmentIDSet = true
		}
		if _, exists := rawMap["defaultTeamId"]; exists {
			req.DefaultTeamIDSet = true
		}
		if _, exists := rawMap["allowedSourceUrlPrefix"]; exists {
			req.AllowedSourceURLPrefixSet = true
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteCIIntegration(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "CI integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRewrapCIIntegrations(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// handleCIWebhook serves public POST /api/v1/ci-webhooks/{integrationKey}
// outside operator JWT middleware with strict Content-Encoding, 256 KiB cap,
// provider-specific constant-time authentication, and ADR-8 receipt guardrails.
func handleCIWebhook(svc ciIntegrationAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "compressed request bodies are not supported for CI webhooks")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, model.MaxCIWebhookBodyBytes)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "CI webhook payload exceeds 256 KiB limit")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "failed to read CI webhook payload")
			return
		}

		headers := service.CIWebhookHeaders{
			GitHubSignature256:     r.Header.Get("X-Hub-Signature-256"),
			GitHubDelivery:         r.Header.Get("X-GitHub-Delivery"),
			GitLabToken:            r.Header.Get("X-Gitlab-Token"),
			BearerToken:            extractOptionalBearerToken(r.Header.Get("Authorization")),
			ControlHubTimestamp:    r.Header.Get("X-ControlHub-Timestamp"),
			ControlHubSignature256: r.Header.Get("X-ControlHub-Signature-256"),
		}
		res, err := svc.ProcessWebhook(r.Context(), extractRemoteHost(r.RemoteAddr), chi.URLParam(r, "integrationKey"), headers, rawBody)
		if err != nil {
			writeCIIntegrationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func writeCIIntegrationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrCIWebhookUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid CI webhook credentials")
	case errors.Is(err, service.ErrCIWebhookRateLimited):
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "ci_webhook_rate_limited", "CI webhook rate limit exceeded")
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrCIIntegrationNotFound):
		writeJSONError(w, http.StatusNotFound, "ci_integration_not_found", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrChangeRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "change_not_found", err.Error())
	case errors.Is(err, service.ErrCICorrelationFailed):
		writeJSONError(w, http.StatusUnprocessableEntity, "ci_correlation_failed", err.Error())
	case errors.Is(err, service.ErrCIIntegrationInUse):
		writeJSONError(w, http.StatusConflict, "ci_integration_in_use", err.Error())
	case errors.Is(err, service.ErrCIIntegrationVersionConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrDeploymentReceiptConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrCIChangeScopeMismatch):
		writeJSONError(w, http.StatusConflict, "change_scope_mismatch", err.Error())
	case errors.Is(err, service.ErrChangeInvalidTransition):
		writeJSONError(w, http.StatusConflict, "change_invalid_transition", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	case errors.Is(err, service.ErrChangeApprovalExpired):
		writeJSONError(w, http.StatusConflict, "change_approval_expired", err.Error())
	case errors.Is(err, service.ErrChangeFreezeActive):
		writeJSONError(w, http.StatusConflict, "change_freeze_active", err.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
