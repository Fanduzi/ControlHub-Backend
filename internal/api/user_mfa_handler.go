package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type userMFAAPI interface {
	Status(ctx context.Context, actor service.AuthenticatedUser) (model.UserMFATOTPStatusResponse, error)
	Enroll(ctx context.Context, actor service.AuthenticatedUser) (model.UserMFATOTPEnrollResponse, error)
	VerifyAndEnable(ctx context.Context, actor service.AuthenticatedUser, req model.UserMFATOTPVerifyRequest) (model.UserMFATOTPVerifyResponse, error)
	RegenerateRecoveryCodes(ctx context.Context, actor service.AuthenticatedUser, req model.UserMFATOTPRecoveryCodesRegenerateRequest) (model.UserMFATOTPRecoveryCodesRegenerateResponse, error)
	Disable(ctx context.Context, actor service.AuthenticatedUser, req model.UserMFATOTPDisableRequest) (model.UserMFATOTPStatusResponse, error)
	AdminResetMFA(ctx context.Context, adminActor service.AuthenticatedUser, targetUserID uint64) (model.SessionMutationResponse, error)
}

var (
	verifyMFATOTPAllowedFields = map[string][]string{
		"code": nil,
	}
	disableMFATOTPAllowedFields = map[string][]string{
		"currentPassword": nil,
		"code":            nil,
	}
	regenerateMFARecoveryCodesAllowedFields = map[string][]string{
		"currentPassword": nil,
		"code":            nil,
	}
)

func handleGetOwnMFATOTP(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.Status(r.Context(), actor)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleEnrollOwnMFATOTP(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Enroll(r.Context(), actor)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleVerifyOwnMFATOTP(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UserMFATOTPVerifyRequest
		if err := decodeStrictUserAdminBody(r, false, verifyMFATOTPAllowedFields, &req,
			nullScalarField{"code", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.VerifyAndEnable(r.Context(), actor, req)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleRegenerateOwnMFARecoveryCodes(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UserMFATOTPRecoveryCodesRegenerateRequest
		if err := decodeStrictUserAdminBody(r, false, regenerateMFARecoveryCodesAllowedFields, &req,
			nullScalarField{"currentPassword", "string"},
			nullScalarField{"code", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.RegenerateRecoveryCodes(r.Context(), actor, req)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleDisableOwnMFATOTP(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UserMFATOTPDisableRequest
		if err := decodeStrictUserAdminBody(r, false, disableMFATOTPAllowedFields, &req,
			nullScalarField{"currentPassword", "string"},
			nullScalarField{"code", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Disable(r.Context(), actor, req)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleAdminResetUserMFA(svc userMFAAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "user id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.AdminResetMFA(r.Context(), actor, id)
		if err != nil {
			writeUserMFAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func writeUserMFAError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrInvalidMFACode):
		writeJSONError(w, http.StatusBadRequest, "invalid_mfa_code", service.ErrInvalidMFACode.Error())
	case errors.Is(err, service.ErrInvalidCredentials):
		// Return 403 (not 401) for incorrect currentPassword on /me/mfa/totp/disable
		// so the operator's already-verified BFF session cookie is preserved.
		writeJSONError(w, http.StatusForbidden, "invalid_credentials", err.Error())
	case errors.Is(err, service.ErrLoginConcurrencyLimited):
		writeLoginRateLimited(w)
	case errors.Is(err, service.ErrMFARequiredByPolicy):
		writeJSONError(w, http.StatusConflict, "mfa_required_by_policy", service.ErrMFARequiredByPolicy.Error())
	case errors.Is(err, service.ErrSelfActionForbidden):
		writeJSONError(w, http.StatusForbidden, "self_action_forbidden", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
	case errors.Is(err, service.ErrUserNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
