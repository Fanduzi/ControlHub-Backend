package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type discoveryRunAPI interface {
	List(ctx context.Context, q model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error)
}

func handleListDiscoveryRuns(svc discoveryRunAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseDiscoveryRunListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.DiscoveryRunListResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, ""); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.List(ctx, q)
			return callErr
		}); err != nil {
			if writePersonalSREError(w, err) {
				return
			}
			switch {
			case errors.Is(err, service.ErrValidationFailed):
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			case errors.Is(err, service.ErrEnvironmentNotFound):
				writeJSONError(w, http.StatusNotFound, "environment_not_found", "environment not found")
			default:
				writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			}
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DiscoveryRun{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseDiscoveryRunListQuery(rawQuery string) (model.DiscoveryRunListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.DiscoveryRunListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"page":          {},
		"pageSize":      {},
		"source":        {},
		"environmentId": {},
		"status":        {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.DiscoveryRunListQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.DiscoveryRunListQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	q := model.DiscoveryRunListQuery{
		Page:     model.DefaultPage,
		PageSize: model.DefaultDiscoveryRunsPageSize,
	}
	if raw, ok := values["page"]; ok {
		v := strings.TrimSpace(raw[0])
		p, pErr := strconv.Atoi(v)
		if pErr != nil || p < 1 || p > model.MaxPage {
			return model.DiscoveryRunListQuery{}, errors.New("page must be a positive integer")
		}
		q.Page = p
	}
	if raw, ok := values["pageSize"]; ok {
		v := strings.TrimSpace(raw[0])
		ps, pErr := strconv.Atoi(v)
		if pErr != nil || ps < 1 || ps > model.MaxDiscoveryRunsPageSize {
			return model.DiscoveryRunListQuery{}, errors.New("pageSize must be between 1 and 100")
		}
		q.PageSize = ps
	}
	if raw, ok := values["environmentId"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.DiscoveryRunListQuery{}, errors.New("environmentId must be a positive integer")
		}
		envID, pErr := parseUint64IDParam(v, "environmentId")
		if pErr != nil {
			return model.DiscoveryRunListQuery{}, pErr
		}
		q.EnvironmentID = &envID
	}
	if raw, ok := values["source"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.DiscoveryRunListQuery{}, errors.New("source must not be empty")
		}
		q.Source = v
	}
	if raw, ok := values["status"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.DiscoveryRunListQuery{}, errors.New("status must not be empty")
		}
		q.Status = v
	}
	return q, nil
}
