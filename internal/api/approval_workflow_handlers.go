package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type approvalWorkflowAPI interface {
	List(ctx context.Context, actor service.AuthenticatedUser, ticketKind string) (model.ApprovalWorkflowPolicyListResponse, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ApprovalWorkflowPolicyUpsertRequest) (model.ApprovalWorkflowPolicy, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
}

func handleListApprovalWorkflows(svc approvalWorkflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		ticketKind, err := parseApprovalWorkflowListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), actor, ticketKind)
		if err != nil {
			writeApprovalWorkflowError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ApprovalWorkflowPolicy{}
		}
		for i := range resp.Items {
			if resp.Items[i].Stages == nil {
				resp.Items[i].Stages = []model.ApprovalWorkflowStageConfig{}
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateApprovalWorkflow(svc approvalWorkflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		var req model.ApprovalWorkflowPolicyUpsertRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeApprovalWorkflowError(w, err)
			return
		}
		if created.Stages == nil {
			created.Stages = []model.ApprovalWorkflowStageConfig{}
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateApprovalWorkflow(svc approvalWorkflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "approval workflow policy id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ApprovalWorkflowPolicyUpsertRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeApprovalWorkflowError(w, err)
			return
		}
		if updated.Stages == nil {
			updated.Stages = []model.ApprovalWorkflowStageConfig{}
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteApprovalWorkflow(svc approvalWorkflowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "approval workflow policy id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeApprovalWorkflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func parseApprovalWorkflowListQuery(rawQuery string) (string, error) {
	if strings.TrimSpace(rawQuery) == "" {
		return "", nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errors.New("malformed query string")
	}
	for k, vals := range values {
		if k != "ticketKind" {
			return "", errors.New("unsupported query parameter: " + k)
		}
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return "", errors.New("ticketKind must be a single non-empty value")
		}
	}
	return strings.TrimSpace(values.Get("ticketKind")), nil
}

func writeApprovalWorkflowError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrApprovalWorkflowPolicyNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrApprovalWorkflowPolicyConflict):
		writeJSONError(w, http.StatusConflict, "resource_conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}
