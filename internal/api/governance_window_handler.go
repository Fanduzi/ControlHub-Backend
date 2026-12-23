package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	governanceMaxBodyBytes    = 32 * 1024
	runbookAuthorMaxBodyBytes = 128 * 1024
)

type governanceWindowAPI interface {
	List(ctx context.Context, q model.GovernanceWindowListQuery) ([]model.GovernanceWindow, error)
	Get(ctx context.Context, id uint64) (model.GovernanceWindow, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.GovernanceWindowCreateRequest) (model.GovernanceWindow, error)
	Cancel(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.GovernanceWindowCancelRequest) (model.GovernanceWindow, error)
}

func handleListGovernanceWindows(svc governanceWindowAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseGovernanceWindowListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var items []model.GovernanceWindow
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, ""); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			items, callErr = svc.List(ctx, q)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		if items == nil {
			items = []model.GovernanceWindow{}
		}
		writeJSON(w, http.StatusOK, model.GovernanceWindowListResponse{Items: items})
	}
}

func handleGetGovernanceWindow(svc governanceWindowAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "governance window id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var win model.GovernanceWindow
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			win, callErr = svc.Get(ctx, id)
			return callErr
		}); err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, win)
	}
}

func handleCreateGovernanceWindow(svc governanceWindowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.GovernanceWindowCreateRequest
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

func handleCancelGovernanceWindow(svc governanceWindowAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "governance window id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.GovernanceWindowCancelRequest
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

func parseGovernanceWindowListQuery(rawQuery string) (model.GovernanceWindowListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.GovernanceWindowListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"windowKind":    {},
		"activeOnly":    {},
		"environmentId": {},
		"teamId":        {},
		"resourceId":    {},
	}
	for k := range values {
		if _, ok := allowed[k]; !ok {
			return model.GovernanceWindowListQuery{}, errors.New("unsupported query parameter: " + k)
		}
	}
	var q model.GovernanceWindowListQuery
	q.WindowKind = strings.TrimSpace(values.Get("windowKind"))
	if raw := strings.TrimSpace(values.Get("activeOnly")); raw != "" {
		b, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			return model.GovernanceWindowListQuery{}, errors.New("activeOnly must be a boolean")
		}
		q.ActiveOnly = b
	}
	if raw := strings.TrimSpace(values.Get("environmentId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "environmentId")
		if pErr != nil {
			return model.GovernanceWindowListQuery{}, pErr
		}
		q.EnvironmentID = &v
	}
	if raw := strings.TrimSpace(values.Get("teamId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "teamId")
		if pErr != nil {
			return model.GovernanceWindowListQuery{}, pErr
		}
		q.TeamID = &v
	}
	if raw := strings.TrimSpace(values.Get("resourceId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "resourceId")
		if pErr != nil {
			return model.GovernanceWindowListQuery{}, pErr
		}
		q.ResourceID = &v
	}
	return q, nil
}

func decodeGovernanceJSONBody(r *http.Request, maxBytes int64, allowEmpty bool, dst any) (int, string, string, bool) {
	if r.Body == nil {
		if allowEmpty {
			return 0, "", "", true
		}
		return http.StatusBadRequest, "validation_failed", "request body is required", false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return http.StatusBadRequest, "malformed_json", "failed to read request body", false
	}
	if int64(len(body)) > maxBytes {
		return http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds size limit", false
	}
	if !utf8.Valid(body) {
		return http.StatusBadRequest, "validation_failed", "request body must be valid UTF-8", false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if allowEmpty {
			return 0, "", "", true
		}
		return http.StatusBadRequest, "validation_failed", "request body is required", false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return http.StatusBadRequest, "validation_failed", "invalid request payload: " + err.Error(), false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return http.StatusBadRequest, "validation_failed", "request body must contain a single JSON object", false
	}
	return 0, "", "", true
}

func writeGovernanceError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrWebhookURLForbidden):
		writeJSONError(w, http.StatusBadRequest, "webhook_url_forbidden", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", err.Error())
	case errors.Is(err, service.ErrSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden), errors.Is(err, service.ErrChangeFreezeOverrideDenied):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrGovernanceWindowNotFound):
		writeJSONError(w, http.StatusNotFound, "governance_window_not_found", err.Error())
	case errors.Is(err, service.ErrGovernanceWindowAlreadyCancelled):
		writeJSONError(w, http.StatusConflict, "governance_window_already_cancelled", err.Error())
	case errors.Is(err, service.ErrChangeRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "change_not_found", err.Error())
	case errors.Is(err, service.ErrChangeInvalidTransition):
		writeJSONError(w, http.StatusConflict, "change_invalid_transition", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	case errors.Is(err, service.ErrChangeApprovalExpired):
		writeJSONError(w, http.StatusConflict, "change_approval_expired", err.Error())
	case errors.Is(err, service.ErrChangeFreezeActive):
		writeJSONError(w, http.StatusConflict, "change_freeze_active", err.Error())
	case errors.Is(err, service.ErrChangeSQLCriticalAckRequired):
		writeJSONError(w, http.StatusConflict, "change_sql_critical_ack_required", err.Error())
	case errors.Is(err, service.ErrChangeSQLPrecheckRequired):
		writeJSONError(w, http.StatusConflict, "change_sql_precheck_required", err.Error())
	case errors.Is(err, service.ErrChangeManagedSQLUseExecutionAPI):
		writeJSONError(w, http.StatusConflict, "change_managed_sql_use_execution_api", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_exec_plan_not_found", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanMismatch):
		writeJSONError(w, http.StatusConflict, "sql_exec_plan_mismatch", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanRejected):
		writeJSONError(w, http.StatusUnprocessableEntity, "sql_exec_plan_rejected", err.Error())
	case errors.Is(err, service.ErrSQLPrecheckNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_precheck_not_found", err.Error())
	case errors.Is(err, service.ErrSQLPrecheckTargetUnsupported):
		writeJSONError(w, http.StatusConflict, "sql_precheck_target_unsupported", err.Error())
	case errors.Is(err, service.ErrTeamSnippetNotFound):
		writeJSONError(w, http.StatusNotFound, "team_snippet_not_found", err.Error())
	case errors.Is(err, service.ErrTeamSnippetConflict):
		writeJSONError(w, http.StatusConflict, "team_snippet_conflict", err.Error())
	case errors.Is(err, service.ErrRunbookTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_target_not_found", err.Error())
	case errors.Is(err, service.ErrRunbookTargetConflict):
		writeJSONError(w, http.StatusConflict, "runbook_target_conflict", err.Error())
	case errors.Is(err, service.ErrRunbookTargetInUse):
		writeJSONError(w, http.StatusConflict, "runbook_target_in_use", err.Error())
	case errors.Is(err, service.ErrRunbookTargetDisabled):
		writeJSONError(w, http.StatusConflict, "runbook_target_disabled", err.Error())
	case errors.Is(err, service.ErrRunbookTargetVersionChanged):
		writeJSONError(w, http.StatusConflict, "target_version_changed", err.Error())
	case errors.Is(err, service.ErrRunbookNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_not_found", err.Error())
	case errors.Is(err, service.ErrRunbookSlugConflict):
		writeJSONError(w, http.StatusConflict, "runbook_slug_conflict", err.Error())
	case errors.Is(err, service.ErrRunbookNotPublished):
		writeJSONError(w, http.StatusConflict, "runbook_not_published", err.Error())
	case errors.Is(err, service.ErrRunbookExecutionNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_execution_not_found", err.Error())
	case errors.Is(err, service.ErrRunbookExecutionInvalidState):
		writeJSONError(w, http.StatusConflict, "runbook_execution_invalid_state", err.Error())
	case errors.Is(err, service.ErrRunbookApprovalExpired):
		writeJSONError(w, http.StatusConflict, "runbook_approval_expired", err.Error())
	case errors.Is(err, service.ErrIncidentNotFound):
		writeJSONError(w, http.StatusNotFound, "incident_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "owner_not_found", err.Error())
	case errors.Is(err, service.ErrConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}
