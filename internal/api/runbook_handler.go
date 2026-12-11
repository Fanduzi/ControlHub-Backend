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

type runbookAPI interface {
	List(ctx context.Context, q model.RunbookListQuery) (model.RunbookListResponse, error)
	GetDetail(ctx context.Context, id uint64) (model.RunbookDetail, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.RunbookCreateRequest) (model.RunbookDetail, error)
	CreateVersion(ctx context.Context, actor service.AuthenticatedUser, runbookID uint64, req model.RunbookVersionCreateRequest) (model.RunbookVersion, error)
	Publish(ctx context.Context, actor service.AuthenticatedUser, runbookID uint64, req model.RunbookPublishRequest) (model.Runbook, error)
	Archive(ctx context.Context, actor service.AuthenticatedUser, runbookID uint64) (model.Runbook, error)
	DryRun(ctx context.Context, runbookID uint64, req model.RunbookDryRunRequest) (model.RunbookDryRunResponse, error)
}

func handleListRunbooks(svc runbookAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseRunbookListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.RunbookListResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, ""); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.List(ctx, q)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.Runbook{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetRunbook(svc runbookAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var detail model.RunbookDetail
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			detail, callErr = svc.GetDetail(ctx, id)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

func handleCreateRunbook(svc runbookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.RunbookCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, runbookAuthorMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleCreateRunbookVersion(svc runbookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookVersionCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, runbookAuthorMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		ver, err := svc.CreateVersion(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, ver)
	}
}

func handlePublishRunbook(svc runbookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookPublishRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Publish(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleArchiveRunbook(svc runbookAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Archive(r.Context(), actor, id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDryRunRunbook(svc runbookAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runbook id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.RunbookDryRunRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var resp model.RunbookDryRunResponse
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.DryRun(ctx, id, req)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseRunbookListQuery(rawQuery string) (model.RunbookListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.RunbookListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"status":        {},
		"actionKind":    {},
		"ruleKey":       {},
		"resourceType":  {},
		"teamId":        {},
		"environmentId": {},
		"q":             {},
		"page":          {},
		"pageSize":      {},
	}
	for k := range values {
		if _, ok := allowed[k]; !ok {
			return model.RunbookListQuery{}, errors.New("unsupported query parameter: " + k)
		}
	}
	var q model.RunbookListQuery
	q.Status = strings.TrimSpace(values.Get("status"))
	q.ActionKind = strings.TrimSpace(values.Get("actionKind"))
	q.RuleKey = strings.TrimSpace(values.Get("ruleKey"))
	q.ResourceType = strings.TrimSpace(values.Get("resourceType"))
	q.Query = strings.TrimSpace(values.Get("q"))
	if raw := strings.TrimSpace(values.Get("teamId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "teamId")
		if pErr != nil {
			return model.RunbookListQuery{}, pErr
		}
		q.TeamID = &v
	}
	if raw := strings.TrimSpace(values.Get("environmentId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "environmentId")
		if pErr != nil {
			return model.RunbookListQuery{}, pErr
		}
		q.EnvironmentID = &v
	}
	if raw := strings.TrimSpace(values.Get("page")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.RunbookListQuery{}, errors.New("page must be a positive integer")
		}
		q.Page = v
	}
	if raw := strings.TrimSpace(values.Get("pageSize")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.RunbookListQuery{}, errors.New("pageSize must be a positive integer")
		}
		q.PageSize = v
	}
	return q, nil
}
