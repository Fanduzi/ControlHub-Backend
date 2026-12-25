package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const sqlExecMaxBodyBytes = 128 * 1024

type dbExecCredentialAPI interface {
	ListCredentials(ctx context.Context, actor service.AuthenticatedUser) (model.DBExecCredentialListResponse, error)
	ListScopedCredentials(ctx context.Context, actor service.AuthenticatedUser, resourceID *uint64) (model.DBExecCredentialSummaryListResponse, error)
	CreateCredential(ctx context.Context, actor service.AuthenticatedUser, req model.DBExecCredentialCreateRequest) (model.DBExecCredential, error)
	UpdateCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBExecCredentialUpdateRequest) (model.DBExecCredential, error)
	DeleteCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	TestCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DBExecCredentialTestResult, error)
}

type sqlExecPlanAPI interface {
	List(ctx context.Context, changeID uint64, page, pageSize int) (model.ChangeSQLExecutionPlanListResponse, error)
	CompileAndAttach(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionPlanCreateRequest) (model.ChangeSQLExecutionPlan, error)
}

type sqlExecAPI interface {
	GetExecution(ctx context.Context, changeID uint64) (model.ChangeSQLExecution, error)
	AdmitExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error)
	ScheduleExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionScheduleRequest) (model.ChangeRequest, error)
	CancelScheduledExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionScheduleCancelRequest) (model.ChangeRequest, error)
	ReconcileExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionReconcileRequest) (model.ChangeSQLExecution, error)
	ControlExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error)
	RollbackExecution(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionRollbackRequest) (model.ChangeSQLExecutionRollbackResponse, error)
	ApproveCutover(ctx context.Context, actor service.AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionCutoverRequest) (model.ChangeSQLExecution, error)
	RequestFlashbackPlan(ctx context.Context, actor service.AuthenticatedUser, changeID uint64) (model.ChangeSQLExecutionFlashbackPlanResponse, error)
}

func handleListDBExecCredentials(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		resp, err := svc.ListCredentials(r.Context(), actor)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBExecCredential{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleListScopedDBExecCredentials(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var resourceID *uint64
		if vals, exists := r.URL.Query()["resourceId"]; exists {
			if len(vals) != 1 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "resourceId must be specified at most once")
				return
			}
			parsed, err := parseUint64IDParam(vals[0], "resourceId")
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
				return
			}
			resourceID = &parsed
		}
		resp, err := svc.ListScopedCredentials(r.Context(), actor, resourceID)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBExecCredentialSummary{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateDBExecCredential(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		var req model.DBExecCredentialCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateCredential(r.Context(), actor, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateDBExecCredential(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "credential id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DBExecCredentialUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateCredential(r.Context(), actor, id, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteDBExecCredential(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "credential id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteCredential(r.Context(), actor, id); err != nil {
			writeSQLExecError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleTestDBExecCredential(svc dbExecCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "credential id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.TestCredential(r.Context(), actor, id)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListChangeSQLExecutionPlans(svc sqlExecPlanAPI) http.HandlerFunc {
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
			writeSQLExecError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ChangeSQLExecutionPlan{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCompileChangeSQLExecutionPlan(svc sqlExecPlanAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionPlanCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CompileAndAttach(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleGetChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		execItem, err := svc.GetExecution(r.Context(), changeID)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if execItem.Steps == nil {
			execItem.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusOK, execItem)
	}
}

func handleAdmitChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionAdmitRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		execItem, err := svc.AdmitExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if execItem.Steps == nil {
			execItem.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusCreated, execItem)
	}
}

func handleScheduleChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionScheduleRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.ScheduleExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleCancelChangeSQLExecutionSchedule(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionScheduleCancelRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.CancelScheduledExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleReconcileChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionReconcileRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		execItem, err := svc.ReconcileExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if execItem.Steps == nil {
			execItem.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusOK, execItem)
	}
}

func handleControlChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionControlRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		execItem, err := svc.ControlExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if execItem.Steps == nil {
			execItem.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusOK, execItem)
	}
}

func handleRollbackChangeSQLExecution(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionRollbackRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.RollbackExecution(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if resp.Execution.Steps == nil {
			resp.Execution.Steps = []model.ChangeSQLExecutionStep{}
		}
		status := http.StatusOK
		if resp.Execution.Status == model.SQLExecStatusQueued {
			status = http.StatusAccepted
		}
		writeJSON(w, status, resp)
	}
}

func handleApproveChangeSQLExecutionCutover(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ChangeSQLExecutionCutoverRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		execItem, err := svc.ApproveCutover(r.Context(), actor, changeID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if execItem.Steps == nil {
			execItem.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusOK, execItem)
	}
}

func handleRequestChangeSQLFlashbackPlan(svc sqlExecAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		changeID, err := parseUint64IDParam(chi.URLParam(r, "id"), "change id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.RequestFlashbackPlan(r.Context(), actor, changeID)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	}
}

func writeSQLExecError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrInvalidMFACode):
		writeJSONError(w, http.StatusUnauthorized, "invalid_mfa_code", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", err.Error())
	case errors.Is(err, service.ErrSQLExecStepUpRequired):
		writeJSONError(w, http.StatusForbidden, "sql_exec_step_up_required", err.Error())
	case errors.Is(err, service.ErrSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, service.ErrDDLRunnerUnauthorized):
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", err.Error())
	case errors.Is(err, service.ErrDDLRunnerDigestMismatch):
		writeJSONError(w, http.StatusForbidden, "ddl_runner_digest_mismatch", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden), errors.Is(err, service.ErrChangeFreezeOverrideDenied):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrDBExecCredentialNotFound):
		writeJSONError(w, http.StatusNotFound, "db_exec_credential_not_found", err.Error())
	case errors.Is(err, service.ErrDBDDLRunnerNotFound):
		writeJSONError(w, http.StatusNotFound, "db_ddl_runner_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", err.Error())
	case errors.Is(err, service.ErrChangeRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "change_not_found", err.Error())
	case errors.Is(err, service.ErrGovernanceWindowNotFound):
		writeJSONError(w, http.StatusNotFound, "governance_window_not_found", err.Error())
	case errors.Is(err, service.ErrGovernanceWindowAlreadyCancelled):
		writeJSONError(w, http.StatusConflict, "governance_window_already_cancelled", err.Error())
	case errors.Is(err, service.ErrSQLRolloutRunNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_rollout_run_not_found", err.Error())
	case errors.Is(err, service.ErrSQLPrecheckNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_precheck_not_found", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_exec_plan_not_found", err.Error())
	case errors.Is(err, service.ErrSQLExecNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_exec_not_found", err.Error())
	case errors.Is(err, service.ErrDBExecCredentialConflict):
		writeJSONError(w, http.StatusConflict, "db_exec_credential_conflict", err.Error())
	case errors.Is(err, service.ErrDBExecCredentialInUse):
		writeJSONError(w, http.StatusConflict, "db_exec_credential_in_use", err.Error())
	case errors.Is(err, service.ErrDBDDLRunnerConflict):
		writeJSONError(w, http.StatusConflict, "db_ddl_runner_conflict", err.Error())
	case errors.Is(err, service.ErrDBDDLRunnerInUse):
		writeJSONError(w, http.StatusConflict, "db_ddl_runner_in_use", err.Error())
	case errors.Is(err, service.ErrChangeManagedSQLUseExecutionAPI):
		writeJSONError(w, http.StatusConflict, "change_managed_sql_use_execution_api", err.Error())
	case errors.Is(err, service.ErrChangeInvalidTransition):
		writeJSONError(w, http.StatusConflict, "change_invalid_transition", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	case errors.Is(err, service.ErrChangeApprovalExpired):
		writeJSONError(w, http.StatusConflict, "change_approval_expired", err.Error())
	case errors.Is(err, service.ErrChangeFreezeActive):
		writeJSONError(w, http.StatusConflict, "change_freeze_active", err.Error())
	case errors.Is(err, service.ErrSQLPrecheckTargetUnsupported):
		writeJSONError(w, http.StatusConflict, "sql_precheck_target_unsupported", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanMismatch):
		writeJSONError(w, http.StatusConflict, "sql_exec_plan_mismatch", err.Error())
	case errors.Is(err, service.ErrSQLExecInvalidState):
		writeJSONError(w, http.StatusConflict, "sql_exec_invalid_state", err.Error())
	case errors.Is(err, service.ErrSQLExecTargetBusy):
		writeJSONError(w, http.StatusConflict, "sql_exec_target_busy", err.Error())
	case errors.Is(err, service.ErrSQLExecRollbackUnavailable):
		writeJSONError(w, http.StatusConflict, "sql_exec_rollback_unavailable", err.Error())
	case errors.Is(err, service.ErrSQLRolloutStageGateBlocked):
		writeJSONError(w, http.StatusConflict, "sql_rollout_stage_gate_blocked", err.Error())
	case errors.Is(err, service.ErrSQLRolloutStageDigestStale):
		writeJSONError(w, http.StatusConflict, "sql_rollout_stage_digest_stale", err.Error())
	case errors.Is(err, service.ErrSQLRolloutInvalidState):
		writeJSONError(w, http.StatusConflict, "sql_rollout_invalid_state", err.Error())
	case errors.Is(err, service.ErrConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, service.ErrSQLExecDDLAlgorithmUnsupported):
		writeJSONError(w, http.StatusUnprocessableEntity, "sql_exec_ddl_algorithm_unsupported", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanRejected):
		writeJSONError(w, http.StatusUnprocessableEntity, "sql_exec_plan_rejected", err.Error())
	case errors.Is(err, service.ErrSQLExecLagTimeout):
		writeJSONError(w, http.StatusGatewayTimeout, "sql_exec_lag_timeout", err.Error())
	case errors.Is(err, service.ErrSQLExecCommitAmbiguous):
		writeJSONError(w, http.StatusBadGateway, "sql_exec_commit_ambiguous", err.Error())
	case errors.Is(err, service.ErrDBExecCredentialUnreachable):
		writeJSONError(w, http.StatusBadGateway, "db_exec_credential_unreachable", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}
