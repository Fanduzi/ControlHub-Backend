package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const workbookEngineConfigMaxBodyBytes = 72 << 10

type workbookEngineConfigAPI interface {
	List(ctx context.Context) ([]model.WorkbookEngineConfigSummary, error)
	Get(ctx context.Context, resourceID uint64) (model.WorkbookEngineConfigSummary, error)
	Upsert(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64, input model.WorkbookEngineConfigUpsertInput) (model.WorkbookEngineConfigSummary, bool, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64) error
}

var upsertWorkbookEngineConfigAllowedFields = map[string][]string{
	"engine":            nil,
	"credentialRef":     nil,
	"environmentPolicy": nil,
	"enabled":           nil,
	"config":            nil,
}

func handleListWorkbookEngineConfigs(svc workbookEngineConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		items, err := svc.List(r.Context())
		if err != nil {
			writeWorkbookEngineConfigError(w, err)
			return
		}
		if items == nil {
			items = []model.WorkbookEngineConfigSummary{}
		}
		writeJSON(w, http.StatusOK, model.WorkbookEngineConfigListResponse{Items: items})
	}
}

func handleGetWorkbookEngineConfig(svc workbookEngineConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "resourceId"), "resourceId")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), resourceID)
		if err != nil {
			writeWorkbookEngineConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleUpsertWorkbookEngineConfig(svc workbookEngineConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage workbook engine configs")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "resourceId"), "resourceId")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		req, err := decodeStrictWorkbookEngineConfigUpsert(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		summary, _, err := svc.Upsert(r.Context(), actor, resourceID, req)
		if err != nil {
			writeWorkbookEngineConfigError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, summary)
	}
}

func handleDeleteWorkbookEngineConfig(svc workbookEngineConfigAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage workbook engine configs")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "resourceId"), "resourceId")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, resourceID); err != nil {
			writeWorkbookEngineConfigError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func decodeStrictWorkbookEngineConfigUpsert(r *http.Request) (model.WorkbookEngineConfigUpsertInput, error) {
	if r.Body == nil {
		return model.WorkbookEngineConfigUpsertInput{}, errors.New("request body is required")
	}
	body, err := readStrictBody(r, workbookEngineConfigMaxBodyBytes)
	if err != nil {
		return model.WorkbookEngineConfigUpsertInput{}, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return model.WorkbookEngineConfigUpsertInput{}, errors.New("request body is required")
	}
	fields, err := strictJSONObjectFields(body, upsertWorkbookEngineConfigAllowedFields)
	if err != nil {
		return model.WorkbookEngineConfigUpsertInput{}, err
	}
	for _, required := range []string{"engine", "credentialRef", "environmentPolicy", "enabled", "config"} {
		if _, exists := fields[required]; !exists {
			return model.WorkbookEngineConfigUpsertInput{}, errors.New(required + " is required")
		}
	}
	if err := rejectNullScalars(fields, "",
		nullScalarField{"engine", "string"},
		nullScalarField{"credentialRef", "string"},
		nullScalarField{"environmentPolicy", "string"},
		nullScalarField{"enabled", "boolean"},
		nullScalarField{"config", "object"},
	); err != nil {
		return model.WorkbookEngineConfigUpsertInput{}, err
	}
	cfgTrimmed := bytes.TrimSpace(fields["config"])
	if len(cfgTrimmed) == 0 || cfgTrimmed[0] != '{' {
		return model.WorkbookEngineConfigUpsertInput{}, errors.New("config must be a JSON object")
	}
	var req model.WorkbookEngineConfigUpsertInput
	if err := json.Unmarshal(body, &req); err != nil {
		return model.WorkbookEngineConfigUpsertInput{}, errors.New("invalid JSON request body")
	}
	return req, nil
}

func writeWorkbookEngineConfigError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrWorkbookEngineConfigForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage workbook engine configs")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", "resource not found")
	case errors.Is(err, service.ErrWorkbookEngineConfigNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "workbook engine config not found")
	case errors.Is(err, service.ErrResourceArchived):
		writeJSONError(w, http.StatusConflict, "resource_archived", "cannot configure an archived resource")
	case errors.Is(err, service.ErrConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
