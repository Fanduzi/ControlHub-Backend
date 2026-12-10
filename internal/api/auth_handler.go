// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func handleLogin(authService *service.AuthService, emitter service.AuthAuditEmitter, limiter *loginRateLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, loginBodyMaxBytes)
		var req model.LoginRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_payload", "invalid payload")
			return
		}
		if strings.TrimSpace(req.TOTPCode) != "" && strings.TrimSpace(req.RecoveryCode) != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "totpCode and recoveryCode are mutually exclusive")
			return
		}

		if !limiter.AllowContext(r.Context(), r.RemoteAddr, req.Email) {
			writeLoginRateLimited(w)
			return
		}

		resp, usedRecoveryCode, err := authService.LoginWithMFARecoveryContext(r.Context(), req.Email, req.Password, req.TOTPCode, req.RecoveryCode)
		if err != nil {
			if errors.Is(err, service.ErrValidationFailed) {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
				return
			}
			if errors.Is(err, service.ErrLoginConcurrencyLimited) {
				writeLoginRateLimited(w)
				return
			}
			if errors.Is(err, service.ErrMFARequired) {
				writeJSONError(w, http.StatusUnauthorized, "mfa_required", service.ErrMFARequired.Error())
				return
			}
			if errors.Is(err, service.ErrInvalidMFACode) {
				var actorID *uint64
				var rejected *service.MFARejectedError
				if errors.As(err, &rejected) && rejected.UserID > 0 {
					id := rejected.UserID
					actorID = &id
				}
				emitter.EmitAuthAudit("auth.mfa.rejected", "rejected", actorID, nil)
				writeJSONError(w, http.StatusUnauthorized, "invalid_mfa_code", service.ErrInvalidMFACode.Error())
				return
			}
			if errors.Is(err, service.ErrInvalidCredentials) {
				emitter.EmitAuthAudit("auth.login", "rejected", nil, nil)
				writeJSONError(w, http.StatusUnauthorized, "invalid_credentials", err.Error())
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		if usedRecoveryCode {
			emitter.EmitAuthAudit("auth.mfa.recovery_code_used", "succeeded", &resp.UserID, nil)
		}
		// Succeeded login: emit event with the verified actor ID. The user was
		// authenticated by the service layer; this is a trusted, verified identity.
		emitter.EmitAuthAudit("auth.login", "succeeded", &resp.UserID, nil)
		writeJSON(w, http.StatusOK, resp)
	}
}
