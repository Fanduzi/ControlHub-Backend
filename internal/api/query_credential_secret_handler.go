package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type queryCredentialSecretAPI interface {
	List(ctx context.Context) ([]model.QueryCredentialSecretSummary, error)
	Upsert(ctx context.Context, actor service.AuthenticatedUser, credentialRef string, input model.QueryCredentialSecretUpsertInput) (model.QueryCredentialSecretSummary, bool, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, credentialRef string) error
	RewrapAll(ctx context.Context, actor service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error)
}

var upsertQueryCredentialSecretAllowedFields = map[string][]string{
	"dsn": nil,
}

func handleListQueryCredentialSecrets(svc queryCredentialSecretAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		items, err := svc.List(r.Context())
		if err != nil {
			writeQueryCredentialSecretError(w, err)
			return
		}
		if items == nil {
			items = []model.QueryCredentialSecretSummary{}
		}
		writeJSON(w, http.StatusOK, model.QueryCredentialSecretListResponse{Items: items})
	}
}

func handleUpsertQueryCredentialSecret(svc queryCredentialSecretAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential secrets")
			return
		}
		credentialRef := chi.URLParam(r, "credentialRef")
		if err := model.ValidateCredentialRef(credentialRef); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.QueryCredentialSecretUpsertInput
		if err := decodeStrictUserAdminBody(r, false, upsertQueryCredentialSecretAllowedFields, &req,
			nullScalarField{"dsn", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := model.ValidateQueryCredentialSecretDSN(req.DSN); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		summary, _, err := svc.Upsert(r.Context(), actor, credentialRef, req)
		if err != nil {
			writeQueryCredentialSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, summary)
	}
}

func handleDeleteQueryCredentialSecret(svc queryCredentialSecretAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential secrets")
			return
		}
		credentialRef := chi.URLParam(r, "credentialRef")
		if err := model.ValidateCredentialRef(credentialRef); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, credentialRef); err != nil {
			writeQueryCredentialSecretError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleRewrapQueryCredentialSecrets(svc queryCredentialSecretAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential secrets")
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.RewrapAll(r.Context(), actor)
		if err != nil {
			writeQueryCredentialSecretError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func writeQueryCredentialSecretError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential secrets")
	case errors.Is(err, service.ErrValidationFailed), errors.Is(err, service.ErrQueryCredentialValidation):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialSecretNotFound):
		writeJSONError(w, http.StatusNotFound, "query_credential_secret_not_found", "managed query credential secret not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
