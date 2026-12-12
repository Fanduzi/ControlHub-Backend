package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type probeConfigAPI interface {
	List(ctx context.Context, envID *uint64, enabledOnly bool) ([]model.ResourceProbeConfig, error)
	Get(ctx context.Context, resourceID uint64) (model.ResourceProbeConfig, error)
	Upsert(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.ResourceProbeConfigUpsertRequest) (model.ResourceProbeConfig, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64) error
}

var upsertProbeConfigAllowedFields = map[string][]string{
	"protocol":       nil,
	"port":           nil,
	"path":           nil,
	"expectedStatus": nil,
	"tlsServerName":  nil,
	"targetHost":     nil,
	"enabled":        nil,
}

func handleListResourceProbeConfigs(svc probeConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		var (
			envID       *uint64
			enabledOnly bool
		)
		for key, vals := range values {
			switch key {
			case "environmentId":
				if len(vals) != 1 || vals[0] == "" {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", "environmentId must be a single positive integer")
					return
				}
				parsed, pErr := parseUint64IDParam(vals[0], "environmentId")
				if pErr != nil {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", pErr.Error())
					return
				}
				envID = &parsed
			case "enabledOnly":
				if len(vals) != 1 || vals[0] == "" {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", "enabledOnly must be true or false")
					return
				}
				b, bErr := strconv.ParseBool(vals[0])
				if bErr != nil {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", "enabledOnly must be true or false")
					return
				}
				enabledOnly = b
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
		}

		items, err := svc.List(r.Context(), envID, enabledOnly)
		if err != nil {
			writeProbeConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.ResourceProbeConfigListResponse{Items: items})
	}
}

func handleGetResourceProbeConfig(svc probeConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		cfg, err := svc.Get(r.Context(), resourceID)
		if err != nil {
			writeProbeConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cfg)
	}
}

func handleUpsertResourceProbeConfig(svc probeConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ResourceProbeConfigUpsertRequest
		if err := decodeStrictUserAdminBody(r, false, upsertProbeConfigAllowedFields, &req,
			nullScalarField{"protocol", "string"},
			nullScalarField{"enabled", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		cfg, err := svc.Upsert(r.Context(), actor, resourceID, req)
		if err != nil {
			writeProbeConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cfg)
	}
}

func handleDeleteResourceProbeConfig(svc probeConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, resourceID); err != nil {
			writeProbeConfigError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func writeProbeConfigError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin access required")
	case errors.Is(err, service.ErrProbeConfigNotFound):
		writeJSONError(w, http.StatusNotFound, "probe_config_not_found", err.Error())
	default:
		writeServiceError(w, err)
	}
}
