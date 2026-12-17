package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type dbHealthDigestAPI interface {
	Preview(ctx context.Context, actor service.AuthenticatedUser, lookbackHours int) (model.DBHealthDigestSummary, error)
}

func handlePreviewDBHealthDigest(svc dbHealthDigestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		lookbackHours, err := parseDBHealthDigestPreviewQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		summary, err := svc.Preview(r.Context(), actor, lookbackHours)
		if err != nil {
			writeDBHealthDigestError(w, err)
			return
		}
		if summary.TopDegradedTargets == nil {
			summary.TopDegradedTargets = []model.DBHealthDigestDegradedTarget{}
		}
		if summary.TopSlowQueries == nil {
			summary.TopSlowQueries = []model.DBHealthDigestSlowQuery{}
		}
		writeJSON(w, http.StatusOK, summary)
	}
}

func parseDBHealthDigestPreviewQuery(rawQuery string) (int, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, errors.New("malformed query string")
	}
	lookback := model.DefaultDBHealthDigestLookbackHours
	for k, vals := range values {
		if k != "lookbackHours" {
			return 0, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return 0, errors.New("query parameter must not be repeated: " + k)
		}
		parsed, pErr := parseBoundedIntQueryParam("lookbackHours", vals, model.MinDBHealthDigestLookbackHours, model.MaxDBHealthDigestLookbackHours)
		if pErr != nil {
			return 0, pErr
		}
		lookback = parsed
	}
	return lookback, nil
}

func writeDBHealthDigestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
