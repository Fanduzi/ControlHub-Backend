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

type changeRequestAPI interface {
	List(ctx context.Context, q model.ChangeRequestListQuery) (model.ChangeRequestListResponse, error)
	Get(ctx context.Context, id uint64) (model.ChangeRequest, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.ChangeRequestCreateRequest) (model.ChangeRequest, error)
	Patch(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestPatchRequest) (model.ChangeRequest, error)
	Submit(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.ChangeRequest, error)
	Withdraw(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.ChangeRequest, error)
	Approve(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestApproveRequest) (model.ChangeRequest, error)
	Reject(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestRejectRequest) (model.ChangeRequest, error)
	Start(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestStartRequest) (model.ChangeRequest, error)
	Complete(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestCompleteRequest) (model.ChangeRequest, error)
	Cancel(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ChangeRequestCancelRequest) (model.ChangeRequest, error)
}

func handleListChanges(svc changeRequestAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseChangeListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.ChangeRequestListResponse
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
			resp.Items = []model.ChangeRequest{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetChange(svc changeRequestAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var item model.ChangeRequest
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			item, callErr = svc.Get(ctx, id)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateChange(svc changeRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.ChangeRequestCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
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

func handlePatchChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestPatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Patch(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleSubmitChange(svc changeRequestAPI) http.HandlerFunc {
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
		updated, err := svc.Submit(r.Context(), actor, id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleWithdrawChange(svc changeRequestAPI) http.HandlerFunc {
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
		updated, err := svc.Withdraw(r.Context(), actor, id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleApproveChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestApproveRequest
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

func handleRejectChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestRejectRequest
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

func handleStartChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestStartRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Start(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleCompleteChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestCompleteRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Complete(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleCancelChange(svc changeRequestAPI) http.HandlerFunc {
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
		var req model.ChangeRequestCancelRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Cancel(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func parseChangeListQuery(rawQuery string) (model.ChangeRequestListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.ChangeRequestListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"status":        {},
		"riskLevel":     {},
		"changeType":    {},
		"teamId":        {},
		"environmentId": {},
		"resourceId":    {},
		"incidentId":    {},
		"q":             {},
		"page":          {},
		"pageSize":      {},
	}
	for k := range values {
		if _, ok := allowed[k]; !ok {
			return model.ChangeRequestListQuery{}, errors.New("unsupported query parameter: " + k)
		}
	}
	var q model.ChangeRequestListQuery
	q.Statuses = splitCommaParams(values["status"])
	q.RiskLevels = splitCommaParams(values["riskLevel"])
	q.ChangeTypes = splitCommaParams(values["changeType"])
	q.Query = strings.TrimSpace(values.Get("q"))
	if raw := strings.TrimSpace(values.Get("teamId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "teamId")
		if pErr != nil {
			return model.ChangeRequestListQuery{}, pErr
		}
		q.TeamID = &v
	}
	if raw := strings.TrimSpace(values.Get("environmentId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "environmentId")
		if pErr != nil {
			return model.ChangeRequestListQuery{}, pErr
		}
		q.EnvironmentID = &v
	}
	if raw := strings.TrimSpace(values.Get("resourceId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "resourceId")
		if pErr != nil {
			return model.ChangeRequestListQuery{}, pErr
		}
		q.ResourceID = &v
	}
	if raw := strings.TrimSpace(values.Get("incidentId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "incidentId")
		if pErr != nil {
			return model.ChangeRequestListQuery{}, pErr
		}
		q.IncidentID = &v
	}
	if raw := strings.TrimSpace(values.Get("page")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.ChangeRequestListQuery{}, errors.New("page must be a positive integer")
		}
		q.Page = v
	}
	if raw := strings.TrimSpace(values.Get("pageSize")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.ChangeRequestListQuery{}, errors.New("pageSize must be a positive integer")
		}
		q.PageSize = v
	}
	return q, nil
}

func splitCommaParams(values []string) []string {
	var out []string
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}
