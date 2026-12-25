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

type changePreflightAPI interface {
	Evaluate(ctx context.Context, changeID uint64) (model.ChangePreflightResult, error)
	EvaluateAndPersist(ctx context.Context, actor service.AuthenticatedUser, changeID uint64) (model.ChangePreflightResult, error)
	History(ctx context.Context, changeID uint64, limit int) (model.ChangePreflightHistoryResponse, error)
	EvaluateRolloutStage(ctx context.Context, rolloutID uint64, stageOrdinal uint32) (model.SQLRolloutStagePreflightResponse, error)
}

func handleGetChangePreflight(svc changePreflightAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameters")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var res model.ChangePreflightResult
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			res, callErr = svc.Evaluate(ctx, id)
			return callErr
		}); err != nil {
			writeChangePreflightError(w, err)
			return
		}
		ensurePreflightResultSlices(&res)
		writeJSON(w, http.StatusOK, res)
	}
}

func handleCreateChangePreflight(svc changePreflightAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.EvaluateAndPersist(r.Context(), actor, id)
		if err != nil {
			writeChangePreflightError(w, err)
			return
		}
		ensurePreflightResultSlices(&res)
		writeJSON(w, http.StatusCreated, res)
	}
}

func handleListChangePreflightHistory(svc changePreflightAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		limit, err := parsePreflightHistoryLimit(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.ChangePreflightHistoryResponse
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.History(ctx, id, limit)
			return callErr
		}); err != nil {
			writeChangePreflightError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ChangePreflightResult{}
		}
		for i := range resp.Items {
			ensurePreflightResultSlices(&resp.Items[i])
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetSQLRolloutStagePreflight(svc changePreflightAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameters")
			return
		}
		rolloutID, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		stageOrdinal, err := parseStageOrdinalParam(chi.URLParam(r, "stageOrdinal"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.EvaluateRolloutStage(r.Context(), rolloutID, stageOrdinal)
		if err != nil {
			writeChangePreflightError(w, err)
			return
		}
		if resp.Targets == nil {
			resp.Targets = []model.SQLRolloutStagePreflightTargetItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parsePreflightHistoryLimit(rawQuery string) (int, error) {
	if strings.TrimSpace(rawQuery) == "" {
		return model.DefaultPreflightHistoryLimit, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, errors.New("malformed query string")
	}
	for k, vals := range values {
		if k != "limit" {
			return 0, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return 0, errors.New("limit must be a single positive integer between 1 and 20")
		}
	}
	raw := strings.TrimSpace(values.Get("limit"))
	if raw == "" {
		return model.DefaultPreflightHistoryLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > model.MaxPreflightHistoryLimit {
		return 0, errors.New("limit must be between 1 and 20")
	}
	return n, nil
}

func ensurePreflightResultSlices(res *model.ChangePreflightResult) {
	if res.Checks == nil {
		res.Checks = []model.ChangePreflightCheckItem{}
	}
	for i := range res.Checks {
		if res.Checks[i].Metrics == nil {
			res.Checks[i].Metrics = map[string]any{}
		}
	}
	if res.AffectedOwners == nil {
		res.AffectedOwners = []model.ChangePreflightAffectedOwner{}
	}
}

func writeChangePreflightError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	if errors.Is(err, service.ErrQueryTimeout) || errors.Is(err, context.DeadlineExceeded) {
		writeJSONError(w, http.StatusGatewayTimeout, "query_timeout", "pre-flight context load exceeded evaluation budget")
		return
	}
	if errors.Is(err, service.ErrSQLRolloutRunNotFound) {
		writeJSONError(w, http.StatusNotFound, "sql_rollout_run_not_found", err.Error())
		return
	}
	writeGovernanceError(w, err)
}
