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

type expiryRadarAPI interface {
	List(ctx context.Context, actor service.AuthenticatedUser, q model.ExpiryRadarListQuery) (model.ExpiryRadarListResponse, error)
}

func handleListExpiryRadar(svc expiryRadarAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		q, err := parseExpiryRadarListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), actor, q)
		if err != nil {
			writeExpiryRadarError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ExpiryRadarItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseExpiryRadarListQuery(rawQuery string) (model.ExpiryRadarListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.ExpiryRadarListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"itemKind":      {},
		"bucket":        {},
		"environmentId": {},
		"horizonDays":   {},
		"page":          {},
		"pageSize":      {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.ExpiryRadarListQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.ExpiryRadarListQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	q := model.ExpiryRadarListQuery{
		HorizonDays: model.DefaultExpiryHorizonDays,
		Page:        model.DefaultPage,
		PageSize:    model.DefaultExpiryRadarListPageSize,
	}
	if raw, ok := values["itemKind"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return q, errors.New("itemKind must not be empty")
		}
		q.ItemKind = v
	}
	if raw, ok := values["bucket"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return q, errors.New("bucket must not be empty")
		}
		q.Bucket = v
	}
	if raw, ok := values["environmentId"]; ok {
		id, pErr := parseSingleUint64QueryParam("environmentId", raw)
		if pErr != nil {
			return q, pErr
		}
		q.EnvironmentID = &id
	}
	if raw, ok := values["horizonDays"]; ok {
		h, pErr := parseBoundedIntQueryParam("horizonDays", raw, 1, model.MaxExpiryHorizonDays)
		if pErr != nil {
			return q, pErr
		}
		q.HorizonDays = h
	}
	if raw, ok := values["page"]; ok {
		p, pErr := parseBoundedIntQueryParam("page", raw, 1, model.MaxPage)
		if pErr != nil {
			return q, pErr
		}
		q.Page = p
	}
	if raw, ok := values["pageSize"]; ok {
		ps, pErr := parseBoundedIntQueryParam("pageSize", raw, 1, model.MaxExpiryRadarListPageSize)
		if pErr != nil {
			return q, pErr
		}
		q.PageSize = ps
	}
	return q, nil
}

func writeExpiryRadarError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
