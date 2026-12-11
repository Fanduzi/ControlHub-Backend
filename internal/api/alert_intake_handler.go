package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type alertIntakeAPI interface {
	Ingest(ctx context.Context, clientIP, integrationKey, bearerSecret, timestampHeader, signatureHeader string, rawBody []byte) (model.AlertIngestResult, error)
	ListSilences(ctx context.Context, includeExpired bool) ([]model.AlertSilence, error)
	CreateSilence(ctx context.Context, actor service.AuthenticatedUser, req model.AlertSilenceCreateRequest) (model.AlertSilence, error)
	ExpireSilence(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
}

var createAlertSilenceAllowedFields = map[string][]string{
	"name":               nil,
	"reason":             nil,
	"scopeEnvironmentId": nil,
	"scopeOwnerId":       nil,
	"teamId":             nil,
	"resourceId":         nil,
	"severity":           nil,
	"matchers":           nil,
	"startsAt":           nil,
	"endsAt":             nil,
}

// handleIngestAlerts serves POST /api/v1/alert-webhooks/{integrationKey}
// outside operator JWT middleware, authenticated strictly by per-integration
// secret/HMAC with strict Content-Encoding and 256 KiB body caps ([W1-P0-2], [W1-P0-5]).
func handleIngestAlerts(svc alertIntakeAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "compressed request bodies are not supported for alert intake")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, model.MaxAlertIngestBodyBytes)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "alert webhook payload exceeds 256 KiB limit")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "failed to read alert webhook payload")
			return
		}

		clientIP := extractRemoteHost(r.RemoteAddr)
		integrationKey := chi.URLParam(r, "integrationKey")
		bearerSecret := extractOptionalBearerToken(r.Header.Get("Authorization"))
		tsHeader := strings.TrimSpace(r.Header.Get("X-ControlHub-Timestamp"))
		sigHeader := strings.TrimSpace(r.Header.Get("X-ControlHub-Signature-256"))
		if sigHeader == "" {
			sigHeader = strings.TrimSpace(r.Header.Get("X-ControlHub-Alert-Signature"))
		}

		res, err := svc.Ingest(r.Context(), clientIP, integrationKey, bearerSecret, tsHeader, sigHeader, rawBody)
		if err != nil {
			writeAlertIngestError(w, err)
			return
		}
		if res.IncidentKeys == nil {
			res.IncidentKeys = []string{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListAlertSilences(svc alertIntakeAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		includeExpired := false
		for key, values := range query {
			if key != "includeExpired" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
			if len(values) != 1 || values[0] == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "includeExpired must be true or false")
				return
			}
			parsed, parseErr := strconv.ParseBool(values[0])
			if parseErr != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "includeExpired must be true or false")
				return
			}
			includeExpired = parsed
		}
		items, err := svc.ListSilences(r.Context(), includeExpired)
		if err != nil {
			writeAlertSilenceError(w, err)
			return
		}
		if items == nil {
			items = []model.AlertSilence{}
		}
		writeJSON(w, http.StatusOK, model.AlertSilenceListResponse{Items: items})
	}
}

func handleCreateAlertSilence(svc alertIntakeAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.AlertSilenceCreateRequest
		if err := decodeStrictUserAdminBody(r, false, createAlertSilenceAllowedFields, &req,
			nullScalarField{"name", "string"},
			nullScalarField{"reason", "string"},
			nullScalarField{"endsAt", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreateSilence(r.Context(), actor, req)
		if err != nil {
			writeAlertSilenceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleExpireAlertSilence(svc alertIntakeAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "alert silence id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.ExpireSilence(r.Context(), actor, id); err != nil {
			writeAlertSilenceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func extractRemoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(remoteAddr)
}

func extractOptionalBearerToken(authHeader string) string {
	trimmed := strings.TrimSpace(authHeader)
	if len(trimmed) < len("Bearer ") {
		return ""
	}
	if !strings.EqualFold(trimmed[:len("Bearer ")], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(trimmed[len("Bearer "):])
}

func writeAlertIngestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrAlertIngestUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid alert integration credentials")
	case errors.Is(err, service.ErrAlertIngestRateLimited):
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "alert_ingest_rate_limited", "alert intake rate limit exceeded")
	case errors.Is(err, service.ErrAlertPayloadTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", err.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}

func writeAlertSilenceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrAlertSilenceNotFound):
		writeJSONError(w, http.StatusNotFound, "alert_silence_not_found", "alert silence not found")
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "owner_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
