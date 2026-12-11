package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type sreMetricsAPI interface {
	GetSummary(ctx context.Context, q model.SREMetricsQuery) (model.SREMetricsResponse, error)
	GetTrends(ctx context.Context, q model.SREMetricsQuery) (model.SRETrendsResponse, error)
}

func handleGetSREMetrics(svc sreMetricsAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseSREMetricsQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.SREMetricsResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, model.NormalizeEnvironmentTier(q.Tier)); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.GetSummary(ctx, q)
			return callErr
		}); err != nil {
			writeSREMetricsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetSRETrends(svc sreMetricsAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseSREMetricsQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.SRETrendsResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, model.NormalizeEnvironmentTier(q.Tier)); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.GetTrends(ctx, q)
			return callErr
		}); err != nil {
			writeSREMetricsError(w, err)
			return
		}
		if resp.Points == nil {
			resp.Points = []model.SRETrendPoint{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseSREMetricsQuery(rawQuery string) (model.SREMetricsQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.SREMetricsQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"window":        {},
		"teamId":        {},
		"environmentId": {},
		"tier":          {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.SREMetricsQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.SREMetricsQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	var q model.SREMetricsQuery
	if raw, ok := values["window"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.SREMetricsQuery{}, errors.New("window must be one of 7d, 30d, 90d")
		}
		q.Window = v
	}
	if raw, ok := values["tier"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.SREMetricsQuery{}, errors.New("tier must be a valid environment tier")
		}
		q.Tier = v
	}
	if raw, ok := values["teamId"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.SREMetricsQuery{}, errors.New("teamId must be a positive integer")
		}
		id, pErr := parseUint64IDParam(v, "teamId")
		if pErr != nil {
			return model.SREMetricsQuery{}, pErr
		}
		q.TeamID = &id
	}
	if raw, ok := values["environmentId"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return model.SREMetricsQuery{}, errors.New("environmentId must be a positive integer")
		}
		id, pErr := parseUint64IDParam(v, "environmentId")
		if pErr != nil {
			return model.SREMetricsQuery{}, pErr
		}
		q.EnvironmentID = &id
	}
	return q, nil
}

func writeSREMetricsError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", "team not found")
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", "environment not found")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
