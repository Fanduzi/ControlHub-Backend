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

const sqlPrecheckMaxBodyBytes = 128 * 1024

type sqlPrecheckAPI interface {
	LintPreview(ctx context.Context, actor service.AuthenticatedUser, req model.SQLLintRequest) (model.SQLLintResponse, error)
	List(ctx context.Context, changeID uint64, page, pageSize int) (model.ChangeSQLPrecheckListResponse, error)
	Get(ctx context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, error)
	Attach(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLPrecheckCreateRequest) (model.ChangeSQLPrecheck, error)
}

func handleSQLLintPreview(svc sqlPrecheckAPI, budget ...service.PersonalQueryBudget) http.HandlerFunc {
	var personalBudget service.PersonalQueryBudget
	if len(budget) > 0 {
		personalBudget = budget[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := resolveHumanOrPersonalActor(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		var req model.SQLLintRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlPrecheckMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var resp model.SQLLintResponse
		if err := runPersonalSRECall(r.Context(), personalBudget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.LintPreview(ctx, actor, req)
			return callErr
		}); err != nil {
			if writePersonalSREError(w, err) {
				return
			}
			writeSQLPrecheckError(w, err)
			return
		}
		if resp.Findings == nil {
			resp.Findings = []model.SQLPrecheckFinding{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleListChangeSQLPrechecks(svc sqlPrecheckAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		page, pageSize, err := parseSimplePageQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), changeID, page, pageSize)
		if err != nil {
			writeSQLPrecheckError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ChangeSQLPrecheck{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetChangeSQLPrecheck(svc sqlPrecheckAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		precheckID, err := parseUint64IDParam(chi.URLParam(r, "precheckId"), "precheck id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), changeID, precheckID)
		if err != nil {
			writeSQLPrecheckError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleAttachChangeSQLPrecheck(svc sqlPrecheckAPI, budget ...service.PersonalQueryBudget) http.HandlerFunc {
	var personalBudget service.PersonalQueryBudget
	if len(budget) > 0 {
		personalBudget = budget[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := resolveHumanOrPersonalActor(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLPrecheckCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlPrecheckMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var created model.ChangeSQLPrecheck
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), personalBudget, func(ctx context.Context) error {
			var callErr error
			created, callErr = svc.Attach(ctx, actor, changeID, req)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeSQLPrecheckError(w, budgetErr)
			return
		} else if fnErr != nil {
			writeSQLPrecheckError(w, fnErr)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func parseSimplePageQuery(rawQuery string) (int, int, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, 0, errors.New("malformed query string")
	}
	for k := range values {
		if k != "page" && k != "pageSize" {
			return 0, 0, errors.New("unsupported query parameter: " + k)
		}
	}
	var page, pageSize int
	if raw := strings.TrimSpace(values.Get("page")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return 0, 0, errors.New("page must be a positive integer")
		}
		page = v
	}
	if raw := strings.TrimSpace(values.Get("pageSize")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return 0, 0, errors.New("pageSize must be a positive integer")
		}
		pageSize = v
	}
	return page, pageSize, nil
}

func writeSQLPrecheckError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryRateLimited):
		w.Header().Set("Retry-After", "5")
		writeJSONError(w, http.StatusTooManyRequests, "query_rate_limited", "live SQL precheck concurrency limit reached; retry shortly")
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", err.Error())
	case errors.Is(err, service.ErrSchemaConnectionNotFound):
		writeJSONError(w, http.StatusNotFound, "query_connection_not_found", "query connection not found")
	case errors.Is(err, service.ErrSchemaConnectionDisabled):
		writeJSONError(w, http.StatusForbidden, "query_connection_disabled", "query connection disabled")
	case errors.Is(err, service.ErrSchemaBindingMismatch):
		writeJSONError(w, http.StatusForbidden, "dsn_binding_mismatch", "dsn binding mismatch")
	default:
		writeGovernanceError(w, err)
	}
}
