package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type securityPolicyAPI interface {
	Get(ctx context.Context) (model.SecurityPolicy, error)
	GetForActor(ctx context.Context, actor service.AuthenticatedUser) (model.SecurityPolicyMeResponse, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, req model.UpdateSecurityPolicyRequest) (model.SecurityPolicy, error)
}

var updateSecurityPolicyAllowedFields = map[string][]string{
	"requireMfaForAdmins":           nil,
	"requireMfaForProductionAccess": nil,
	"requireMfaForAllUsers":         nil,
}

func handleGetMySecurityPolicy(svc securityPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetForActor(r.Context(), actor)
		if err != nil {
			writeSecurityPolicyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetAdminSecurityPolicy(svc securityPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		policy, err := svc.Get(r.Context())
		if err != nil {
			writeSecurityPolicyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, policy)
	}
}

func handleUpdateAdminSecurityPolicy(svc securityPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UpdateSecurityPolicyRequest
		if err := decodeStrictUserAdminBody(r, false, updateSecurityPolicyAllowedFields, &req,
			nullScalarField{"requireMfaForAdmins", "boolean"},
			nullScalarField{"requireMfaForProductionAccess", "boolean"},
			nullScalarField{"requireMfaForAllUsers", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		saved, err := svc.Update(r.Context(), actor, req)
		if err != nil {
			writeSecurityPolicyError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, saved)
	}
}

func writeSecurityPolicyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
	case errors.Is(err, service.ErrActorMFAEnrollmentRequired):
		writeJSONError(w, http.StatusConflict, "actor_mfa_enrollment_required", service.ErrActorMFAEnrollmentRequired.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
