package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type serviceSLOAPI interface {
	List(ctx context.Context, q model.ServiceSLOListQuery) (model.ServiceSLOListResponse, error)
	Get(ctx context.Context, id uint64) (model.ServiceSLOWithEvaluation, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.ServiceSLOCreateRequest) (model.ServiceSLOWithEvaluation, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ServiceSLOPatchRequest) (model.ServiceSLOWithEvaluation, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
}

func handleListServiceSLOs(svc serviceSLOAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseServiceSLOListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.ServiceSLOListResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, ""); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.List(ctx, q)
			return callErr
		}); err != nil {
			writeServiceSLOError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ServiceSLOWithEvaluation{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetServiceSLO(svc serviceSLOAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "slo id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var item model.ServiceSLOWithEvaluation
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			item, callErr = svc.Get(ctx, id)
			return callErr
		}); err != nil {
			writeServiceSLOError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateServiceSLO(svc serviceSLOAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.ServiceSLOCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeServiceSLOError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateServiceSLO(svc serviceSLOAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "slo id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ServiceSLOPatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeServiceSLOError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteServiceSLO(svc serviceSLOAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "slo id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeServiceSLOError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func parseServiceSLOListQuery(rawQuery string) (model.ServiceSLOListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.ServiceSLOListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"resourceId":    {},
		"environmentId": {},
		"sliKind":       {},
		"isActive":      {},
		"page":          {},
		"pageSize":      {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.ServiceSLOListQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.ServiceSLOListQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	q := model.ServiceSLOListQuery{
		Page:     model.DefaultPage,
		PageSize: model.DefaultSLOListPageSize,
	}
	if raw, ok := values["resourceId"]; ok {
		id, pErr := parseSingleUint64QueryParam("resourceId", raw)
		if pErr != nil {
			return q, pErr
		}
		q.ResourceID = &id
	}
	if raw, ok := values["environmentId"]; ok {
		id, pErr := parseSingleUint64QueryParam("environmentId", raw)
		if pErr != nil {
			return q, pErr
		}
		q.EnvironmentID = &id
	}
	if raw, ok := values["sliKind"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return q, errors.New("sliKind must not be empty")
		}
		q.SLIKind = v
	}
	if raw, ok := values["isActive"]; ok {
		v := strings.TrimSpace(raw[0])
		parsed, pErr := strconv.ParseBool(v)
		if pErr != nil {
			return q, errors.New("isActive must be true or false")
		}
		q.IsActive = &parsed
	}
	if raw, ok := values["page"]; ok {
		p, pErr := parseBoundedIntQueryParam("page", raw, 1, model.MaxPage)
		if pErr != nil {
			return q, pErr
		}
		q.Page = p
	}
	if raw, ok := values["pageSize"]; ok {
		ps, pErr := parseBoundedIntQueryParam("pageSize", raw, 1, model.MaxSLOListPageSize)
		if pErr != nil {
			return q, pErr
		}
		q.PageSize = ps
	}
	return q, nil
}

func writeServiceSLOError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrSLONotFound):
		writeJSONError(w, http.StatusNotFound, "slo_not_found", "service SLO not found")
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", "resource not found")
	case errors.Is(err, service.ErrSLOConflict):
		writeJSONError(w, http.StatusConflict, "slo_conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
