package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type kmsSecurityAPI interface {
	Status(ctx context.Context, actor service.AuthenticatedUser) (model.KMSStatusResponse, error)
	SelfTest(ctx context.Context, actor service.AuthenticatedUser) (model.KMSSelfTestResponse, error)
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.UnifiedVaultRewrapResult, error)
}

func isGlobalAdminActor(actor service.AuthenticatedUser) bool {
	return actor.Role == adminRoleName && actor.AccessMode != model.AccessModeScoped && actor.AccessScope.Unrestricted && !actor.AccessScope.IsRestricted()
}

func handleGetKMSStatus(svc kmsSecurityAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to inspect KMS status")
			return
		}
		res, err := svc.Status(r.Context(), actor)
		if err != nil {
			writeKMSSecurityError(w, err)
			return
		}
		if res.Tables == nil {
			res.Tables = []model.VaultTableSecretInventory{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleTestKMS(svc kmsSecurityAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to run KMS self-test")
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.SelfTest(r.Context(), actor)
		if err != nil {
			writeKMSSecurityError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleUnifiedVaultRewrap(svc kmsSecurityAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if !isGlobalAdminActor(actor) {
			writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required to rewrap vault secrets")
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeKMSSecurityError(w, err)
			return
		}
		if res.Tables == nil {
			res.Tables = []model.VaultTableRewrapResult{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func writeKMSSecurityError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrKMSUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "kms_unavailable", "external KMS provider check or round-trip failed")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
