package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type imCallbackAPI interface {
	ListConfigs(ctx context.Context, actor service.AuthenticatedUser) ([]model.IMCallbackConfig, error)
	GetConfig(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.IMCallbackConfig, error)
	CreateConfig(ctx context.Context, actor service.AuthenticatedUser, req model.IMCallbackConfigCreateRequest) (model.IMCallbackConfig, error)
	UpdateConfig(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.IMCallbackConfigUpdateRequest) (model.IMCallbackConfig, error)
	DeleteConfig(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
	ListIdentities(ctx context.Context, actor service.AuthenticatedUser, userID *uint64, provider string) ([]model.UserIMIdentity, error)
	CreateIdentity(ctx context.Context, actor service.AuthenticatedUser, req model.UserIMIdentityCreateRequest) (model.UserIMIdentity, error)
	DeleteIdentity(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	ProcessCallback(ctx context.Context, clientIP, callbackKey string, headers service.IMCallbackHeaders, rawBody []byte) (model.IMCallbackActionResult, error)
}

func handleListIMCallbacks(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		items, err := svc.ListConfigs(r.Context(), actor)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		if items == nil {
			items = []model.IMCallbackConfig{}
		}
		writeJSON(w, http.StatusOK, model.IMCallbackConfigListResponse{Items: items})
	}
}

func handleGetIMCallback(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "im callback id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetConfig(r.Context(), actor, id)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateIMCallback(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.IMCallbackConfigCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateConfig(r.Context(), actor, req)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateIMCallback(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "im callback id")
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
		var req model.IMCallbackConfigUpdateRequest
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
		if _, exists := rawMap["verificationToken"]; exists {
			req.VerificationTokenSet = true
		}
		updated, err := svc.UpdateConfig(r.Context(), actor, id, req)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteIMCallback(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "im callback id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteConfig(r.Context(), actor, id); err != nil {
			writeIMCallbackError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRewrapIMCallbacks(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListIMIdentities(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		var (
			userID   *uint64
			provider string
		)
		for key, values := range query {
			if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", key+" must be a single non-empty value")
				return
			}
			switch key {
			case "userId":
				parsed, pErr := strconv.ParseUint(strings.TrimSpace(values[0]), 10, 64)
				if pErr != nil || parsed == 0 {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", "userId must be a positive integer")
					return
				}
				userID = &parsed
			case "provider":
				provider = strings.TrimSpace(values[0])
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
		}
		items, err := svc.ListIdentities(r.Context(), actor, userID, provider)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		if items == nil {
			items = []model.UserIMIdentity{}
		}
		writeJSON(w, http.StatusOK, model.UserIMIdentityListResponse{Items: items})
	}
}

func handleCreateIMIdentity(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UserIMIdentityCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateIdentity(r.Context(), actor, req)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleDeleteIMIdentity(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "im identity id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteIdentity(r.Context(), actor, id); err != nil {
			writeIMCallbackError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleIMCallback serves public POST /api/v1/im-callbacks/{callbackKey}
// outside operator JWT middleware with strict Content-Encoding, 256 KiB cap,
// constant-time cryptographic verification, replay protection, and ADR-7 non-prod enforcement.
func handleIMCallback(svc imCallbackAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
			writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "compressed request bodies are not supported for IM callbacks")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, model.MaxIMCallbackBodyBytes)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "IM callback payload exceeds 256 KiB limit")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "failed to read IM callback payload")
			return
		}

		q := r.URL.Query()
		headers := service.IMCallbackHeaders{
			ContentType:           r.Header.Get("Content-Type"),
			SlackTimestamp:        r.Header.Get("X-Slack-Request-Timestamp"),
			SlackSignature:        r.Header.Get("X-Slack-Signature"),
			LarkTimestamp:         r.Header.Get("X-Lark-Request-Timestamp"),
			LarkNonce:             r.Header.Get("X-Lark-Request-Nonce"),
			LarkSignature:         r.Header.Get("X-Lark-Signature"),
			WeComMsgSignature:     firstNonEmptyHeaderOrQuery(r.Header.Get("X-WeCom-Msg-Signature"), q.Get("msg_signature")),
			WeComTimestamp:        firstNonEmptyHeaderOrQuery(r.Header.Get("X-WeCom-Msg-Timestamp"), q.Get("timestamp")),
			WeComNonce:            firstNonEmptyHeaderOrQuery(r.Header.Get("X-WeCom-Msg-Nonce"), q.Get("nonce")),
			WeComHMACTimestamp:    r.Header.Get("X-WeCom-Timestamp"),
			WeComHMACNonce:        r.Header.Get("X-WeCom-Nonce"),
			WeComHMACSignature:    r.Header.Get("X-WeCom-Signature"),
			DingTalkTimestamp:     r.Header.Get("timestamp"),
			DingTalkSign:          r.Header.Get("sign"),
			DingTalkBodySignature: r.Header.Get("X-ControlHub-Body-Signature"),
		}

		res, err := svc.ProcessCallback(r.Context(), extractRemoteHost(r.RemoteAddr), chi.URLParam(r, "callbackKey"), headers, rawBody)
		if err != nil {
			writeIMCallbackError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func firstNonEmptyHeaderOrQuery(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

func readStrictGovernanceBody(r *http.Request, maxBytes int64) ([]byte, int, string, string, bool) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, "validation_failed", "request body is required", false
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, http.StatusBadRequest, "validation_failed", "failed to read request body", false
	}
	if int64(len(raw)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum allowed size", false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, http.StatusBadRequest, "validation_failed", "request body is required", false
	}
	return raw, 0, "", "", true
}

func writeIMCallbackError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrIMCallbackUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid IM callback credentials")
	case errors.Is(err, service.ErrIMCallbackRateLimited):
		w.Header().Set("Retry-After", "60")
		writeJSONError(w, http.StatusTooManyRequests, "im_callback_rate_limited", "IM callback rate limit exceeded")
	case errors.Is(err, service.ErrIMCallbackReplayed):
		writeJSONError(w, http.StatusConflict, "callback_replayed", "IM callback has already been processed")
	case errors.Is(err, service.ErrIMCallbackProductionForbidden):
		writeJSONError(w, http.StatusForbidden, "im_callback_production_forbidden", err.Error())
	case errors.Is(err, service.ErrIMIdentityNotBound):
		writeJSONError(w, http.StatusForbidden, "im_identity_not_bound", err.Error())
	case errors.Is(err, service.ErrIMActorForbidden):
		writeJSONError(w, http.StatusForbidden, "im_actor_forbidden", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", err.Error())
	case errors.Is(err, service.ErrSelfApprovalForbidden),
		errors.Is(err, service.ErrQueryAccessSelfApprovalForbidden),
		errors.Is(err, service.ErrDataExportSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden), errors.Is(err, service.ErrQueryAccessForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrIMCallbackConfigNotFound):
		writeJSONError(w, http.StatusNotFound, "im_callback_not_found", err.Error())
	case errors.Is(err, service.ErrIMIdentityNotFound):
		writeJSONError(w, http.StatusNotFound, "im_identity_not_found", err.Error())
	case errors.Is(err, service.ErrUserNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrChangeRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "change_not_found", err.Error())
	case errors.Is(err, service.ErrRunbookExecutionNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_execution_not_found", err.Error())
	case errors.Is(err, service.ErrRunbookTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_target_not_found", err.Error())
	case errors.Is(err, service.ErrQueryAccessRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrDataExportNotFound):
		writeJSONError(w, http.StatusNotFound, "data_export_not_found", err.Error())
	case errors.Is(err, service.ErrIMIdentityConflict):
		writeJSONError(w, http.StatusConflict, "im_identity_conflict", err.Error())
	case errors.Is(err, service.ErrIMCallbackVersionConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrChangeInvalidTransition):
		writeJSONError(w, http.StatusConflict, "change_invalid_transition", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	case errors.Is(err, service.ErrChangeSQLCriticalAckRequired):
		writeJSONError(w, http.StatusConflict, "change_sql_critical_ack_required", err.Error())
	case errors.Is(err, service.ErrRunbookExecutionInvalidState):
		writeJSONError(w, http.StatusConflict, "runbook_execution_invalid_state", err.Error())
	case errors.Is(err, service.ErrRunbookTargetVersionChanged):
		writeJSONError(w, http.StatusConflict, "target_version_changed", err.Error())
	case errors.Is(err, service.ErrRunbookTargetDisabled):
		writeJSONError(w, http.StatusConflict, "runbook_target_disabled", err.Error())
	case errors.Is(err, service.ErrQueryAccessRequestConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrDataExportConflict):
		writeJSONError(w, http.StatusConflict, "data_export_conflict", err.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
