package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const disclosureDiscoveryMaxBodyBytes = 64 * 1024

type disclosureDiscoveryAPI interface {
	Discover(ctx context.Context, actor service.AuthenticatedUser, req model.DisclosureDiscoveryRequest) (model.DisclosureDiscoveryResponse, error)
	ApplySuggestions(ctx context.Context, actor service.AuthenticatedUser, req model.DisclosureDiscoveryApplyRequest) (model.DisclosureDiscoveryApplyResponse, error)
}

func handleDisclosureDiscover(svc disclosureDiscoveryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required for disclosure discovery")
			return
		}
		var req model.DisclosureDiscoveryRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, disclosureDiscoveryMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.Discover(r.Context(), actor, req)
		if err != nil {
			writeDisclosureDiscoveryError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DisclosureDiscoveryItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleDisclosureApplySuggestions(svc disclosureDiscoveryAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required for disclosure discovery")
			return
		}
		var req model.DisclosureDiscoveryApplyRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, disclosureDiscoveryMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.ApplySuggestions(r.Context(), actor, req)
		if err != nil {
			writeDisclosureDiscoveryError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func writeDisclosureDiscoveryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrDisclosureDiscoveryStale):
		writeJSONError(w, http.StatusConflict, "disclosure_discovery_stale", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrValidationFailed), errors.Is(err, service.ErrSchemaValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionNotFound):
		writeJSONError(w, http.StatusNotFound, "query_connection_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionDisabled):
		writeJSONError(w, http.StatusForbidden, "query_connection_disabled", err.Error())
	case errors.Is(err, service.ErrSchemaBindingMismatch):
		writeJSONError(w, http.StatusForbidden, "dsn_binding_mismatch", err.Error())
	case errors.Is(err, service.ErrSchemaNotAllowed):
		writeJSONError(w, http.StatusForbidden, "schema_not_allowed", err.Error())
	case errors.Is(err, service.ErrSchemaNotFound):
		writeJSONError(w, http.StatusNotFound, "schema_not_found", err.Error())
	case errors.Is(err, service.ErrSchemaTimeout):
		writeJSONError(w, http.StatusRequestTimeout, "schema_timeout", err.Error())
	case errors.Is(err, service.ErrSchemaBackendError):
		writeJSONError(w, http.StatusBadGateway, "schema_backend_error", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected disclosure discovery error")
	}
}
