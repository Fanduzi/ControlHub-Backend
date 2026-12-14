package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type gitopsSQLAPI interface {
	ListIntegrations(ctx context.Context, actor service.AuthenticatedUser) (model.GitOpsSQLIntegrationListResponse, error)
	CreateIntegration(ctx context.Context, actor service.AuthenticatedUser, req model.GitOpsSQLIntegrationCreateRequest) (model.GitOpsSQLIntegrationIssueResponse, error)
	UpdateIntegration(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.GitOpsSQLIntegrationUpdateRequest) (model.GitOpsSQLIntegration, error)
	RotateSecret(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.GitOpsSQLRotateSecretRequest) (model.GitOpsSQLIntegrationIssueResponse, error)
	DeleteIntegration(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
	ProcessWebhook(ctx context.Context, clientIP, integrationKey string, headers service.GitOpsSQLWebhookHeaders, rawBody []byte) (model.GitOpsSQLWebhookReceiptResponse, error)
	ListRevisions(ctx context.Context, actor service.AuthenticatedUser, status string, integrationID uint64, limit int) (model.GitOpsSQLRevisionListResponse, error)
	GetRevision(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error)
	RejectRevision(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.GitOpsSQLRevision, error)
	AdoptRevision(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.GitOpsSQLAdoptRequest) (model.SQLRolloutRun, error)
}

func handleListGitOpsSQLIntegrations(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		res, err := svc.ListIntegrations(r.Context(), actor)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.GitOpsSQLIntegration{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleCreateGitOpsSQLIntegration(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var req model.GitOpsSQLIntegrationCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.CreateIntegration(r.Context(), actor, req)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, res)
	}
}

func handleUpdateGitOpsSQLIntegration(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GitOpsSQLIntegrationUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateIntegration(r.Context(), actor, id, req)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRotateGitOpsSQLSecret(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GitOpsSQLRotateSecretRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.RotateSecret(r.Context(), actor, id, req)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleDeleteGitOpsSQLIntegration(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql integration id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteIntegration(r.Context(), actor, id); err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRewrapGitOpsSQLIntegrations(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// handleGitOpsSQLWebhook serves public POST /api/v1/gitops-sql-webhooks/{integrationKey}
// outside operator JWT middleware with strict Content-Encoding, 256 KiB cap,
// provider-specific constant-time authentication, and immutable revision intake.
func handleGitOpsSQLWebhook(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "compressed request bodies are not supported for GitOps SQL webhooks")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, model.MaxGitOpsSQLWebhookBodyBytes)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "GitOps SQL webhook payload exceeds 256 KiB limit")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "failed to read GitOps SQL webhook payload")
			return
		}

		deliveryID := strings.TrimSpace(r.Header.Get("X-GitOps-Delivery"))
		if deliveryID == "" {
			deliveryID = strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
		}
		if deliveryID == "" {
			deliveryID = strings.TrimSpace(r.Header.Get("X-Gitlab-Event-UUID"))
		}
		if deliveryID == "" {
			deliveryID = strings.TrimSpace(r.Header.Get("X-ControlHub-Delivery-ID"))
		}
		headers := service.GitOpsSQLWebhookHeaders{
			DeliveryID:       deliveryID,
			GitHubSignature:  r.Header.Get("X-Hub-Signature-256"),
			GitLabToken:      r.Header.Get("X-Gitlab-Token"),
			GenericSignature: r.Header.Get("X-ControlHub-Signature-256"),
			Authorization:    r.Header.Get("Authorization"),
		}
		res, err := svc.ProcessWebhook(r.Context(), extractRemoteHost(r.RemoteAddr), chi.URLParam(r, "integrationKey"), headers, rawBody)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListGitOpsSQLRevisions(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		q := r.URL.Query()
		statusFilter := strings.TrimSpace(q.Get("status"))
		if statusFilter != "" {
			switch statusFilter {
			case model.GitOpsSQLRevisionPendingAdoption,
				model.GitOpsSQLRevisionAdopted,
				model.GitOpsSQLRevisionSuperseded,
				model.GitOpsSQLRevisionRejected:
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid status filter")
				return
			}
		}
		var integrationID uint64
		if rawID := strings.TrimSpace(q.Get("integrationId")); rawID != "" {
			parsed, err := strconv.ParseUint(rawID, 10, 64)
			if err != nil || parsed == 0 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "integrationId must be a positive integer")
				return
			}
			integrationID = parsed
		}
		limit := 50
		if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
			parsed, err := strconv.Atoi(rawLim)
			if err != nil || parsed < 1 || parsed > 100 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 100")
				return
			}
			limit = parsed
		}
		res, err := svc.ListRevisions(r.Context(), actor, statusFilter, integrationID, limit)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.GitOpsSQLRevision{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleGetGitOpsSQLRevision(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql revision id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetRevision(r.Context(), actor, id)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleRejectGitOpsSQLRevision(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql revision id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		item, err := svc.RejectRevision(r.Context(), actor, id)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleAdoptGitOpsSQLRevision(svc gitopsSQLAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "gitops sql revision id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GitOpsSQLAdoptRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.AdoptRevision(r.Context(), actor, id, req)
		if err != nil {
			writeGitOpsSQLError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, run)
	}
}

func writeGitOpsSQLError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrGitOpsWebhookUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid GitOps SQL webhook credentials")
	case errors.Is(err, service.ErrGitOpsWebhookRateLimited):
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "gitops_webhook_rate_limited", err.Error())
	case errors.Is(err, service.ErrGitOpsWebhookDeliveryConflict):
		writeJSONError(w, http.StatusConflict, "gitops_webhook_delivery_conflict", err.Error())
	case errors.Is(err, service.ErrGitOpsIntegrationNotFound):
		writeJSONError(w, http.StatusNotFound, "gitops_integration_not_found", err.Error())
	case errors.Is(err, service.ErrGitOpsIntegrationConflict):
		writeJSONError(w, http.StatusConflict, "gitops_integration_conflict", err.Error())
	case errors.Is(err, service.ErrGitOpsIntegrationInUse):
		writeJSONError(w, http.StatusConflict, "gitops_integration_in_use", err.Error())
	case errors.Is(err, service.ErrGitOpsRevisionNotFound):
		writeJSONError(w, http.StatusNotFound, "gitops_revision_not_found", err.Error())
	case errors.Is(err, service.ErrGitOpsRevisionInvalidTransition):
		writeJSONError(w, http.StatusConflict, "gitops_revision_invalid_transition", err.Error())
	default:
		writeSQLRolloutError(w, err)
	}
}
