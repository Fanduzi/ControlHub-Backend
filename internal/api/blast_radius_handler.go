package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type blastRadiusAPI interface {
	Analyze(ctx context.Context, rootID uint64, depth int) (*model.BlastRadiusResponse, error)
}

func handleGetBlastRadius(svc blastRadiusAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rootID, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		depth := 0
		for key, vals := range values {
			if key != "depth" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
			if len(vals) != 1 || vals[0] == "" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "depth must be a single integer between 1 and 32")
				return
			}
			parsed, pErr := parseTopologyDepth(vals[0])
			if pErr != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", pErr.Error())
				return
			}
			depth = parsed
		}

		var resp *model.BlastRadiusResponse
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.Analyze(ctx, rootID, depth)
			return callErr
		}); err != nil {
			if !writePersonalSREError(w, err) {
				writeServiceError(w, err)
			}
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}
