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

type runbookExecutionAPI interface {
	List(ctx context.Context, q model.RunbookExecutionListQuery) (model.RunbookExecutionListResponse, error)
	Get(ctx context.Context, id uint64) (model.RunbookExecution, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, runbookID uint64, req model.RunbookExecutionCreateRequest) (model.RunbookExecution, error)
	Approve(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.RunbookExecutionApproveRequest) (model.RunbookExecution, error)
	Reject(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.RunbookExecutionRejectRequest) (model.RunbookExecution, error)
	Execute(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.RunbookExecutionExecuteRequest) (model.RunbookExecution, error)
	Cancel(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.RunbookExecution, error)
}

func handleListRunbookExecutions(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseRunbookExecutionListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), q)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.RunbookExecution{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		runbookID, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookExecutionCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, runbookID, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleApproveRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookExecutionApproveRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Approve(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRejectRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookExecutionRejectRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Reject(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleExecuteRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookExecutionExecuteRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Execute(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleCancelRunbookExecution(svc runbookExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Cancel(r.Context(), actor, id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func parseRunbookExecutionListQuery(rawQuery string) (model.RunbookExecutionListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.RunbookExecutionListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"runbookId":  {},
		"incidentId": {},
		"changeId":   {},
		"status":     {},
		"page":       {},
		"pageSize":   {},
	}
	for k := range values {
		if _, ok := allowed[k]; !ok {
			return model.RunbookExecutionListQuery{}, errors.New("unsupported query parameter: " + k)
		}
	}
	var q model.RunbookExecutionListQuery
	q.Statuses = splitCommaParams(values["status"])
	if raw := strings.TrimSpace(values.Get("runbookId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "runbookId")
		if pErr != nil {
			return model.RunbookExecutionListQuery{}, pErr
		}
		q.RunbookID = &v
	}
	if raw := strings.TrimSpace(values.Get("incidentId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "incidentId")
		if pErr != nil {
			return model.RunbookExecutionListQuery{}, pErr
		}
		q.IncidentID = &v
	}
	if raw := strings.TrimSpace(values.Get("changeId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "changeId")
		if pErr != nil {
			return model.RunbookExecutionListQuery{}, pErr
		}
		q.ChangeID = &v
	}
	if raw := strings.TrimSpace(values.Get("page")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.RunbookExecutionListQuery{}, errors.New("page must be a positive integer")
		}
		q.Page = v
	}
	if raw := strings.TrimSpace(values.Get("pageSize")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.RunbookExecutionListQuery{}, errors.New("pageSize must be a positive integer")
		}
		q.PageSize = v
	}
	return q, nil
}
