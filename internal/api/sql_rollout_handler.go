package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type sqlRolloutAPI interface {
	ListPipelines(ctx context.Context, actor service.AuthenticatedUser, owningTeamID uint64) (model.SQLRolloutPipelineListResponse, error)
	GetPipeline(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.SQLRolloutPipeline, error)
	CreatePipeline(ctx context.Context, actor service.AuthenticatedUser, req model.SQLRolloutPipelineCreateRequest) (model.SQLRolloutPipeline, error)
	UpdatePipeline(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.SQLRolloutPipelineUpdateRequest) (model.SQLRolloutPipeline, error)
	DeletePipeline(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	ListRuns(ctx context.Context, actor service.AuthenticatedUser, status string, pipelineID uint64, limit int) (model.SQLRolloutRunListResponse, error)
	GetRun(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.SQLRolloutRun, error)
	CreateRun(ctx context.Context, actor service.AuthenticatedUser, req model.SQLRolloutCreateRequest) (model.SQLRolloutRun, error)
	CompileStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32, req model.SQLRolloutStageCompileRequest) (model.SQLRolloutRun, error)
	SubmitStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32) (model.SQLRolloutRun, error)
	ApproveStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32, req model.SQLRolloutStageApproveRequest) (model.SQLRolloutRun, error)
	ExecuteStage(ctx context.Context, actor service.AuthenticatedUser, runID uint64, stageOrdinal uint32, req model.SQLRolloutStageExecuteRequest) (model.SQLRolloutStageExecuteResponse, error)
	PauseRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64, req model.SQLRolloutPauseRequest) (model.SQLRolloutRun, error)
	ResumeRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error)
	CancelRun(ctx context.Context, actor service.AuthenticatedUser, runID uint64) (model.SQLRolloutRun, error)
}

func parseStageOrdinalParam(raw string) (uint32, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil || v == 0 || v > model.MaxSQLRolloutStagesPerPipeline {
		return 0, errors.New("stageOrdinal must be between 1 and 10")
	}
	return uint32(v), nil
}

func handleListSQLRolloutPipelines(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var owningTeamID uint64
		if raw := strings.TrimSpace(r.URL.Query().Get("owningTeamId")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || parsed == 0 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "owningTeamId must be a positive integer")
				return
			}
			owningTeamID = parsed
		}
		res, err := svc.ListPipelines(r.Context(), actor, owningTeamID)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.SQLRolloutPipeline{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleGetSQLRolloutPipeline(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout pipeline id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetPipeline(r.Context(), actor, id)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateSQLRolloutPipeline(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var req model.SQLRolloutPipelineCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreatePipeline(r.Context(), actor, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateSQLRolloutPipeline(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout pipeline id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.SQLRolloutPipelineUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdatePipeline(r.Context(), actor, id, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteSQLRolloutPipeline(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout pipeline id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeletePipeline(r.Context(), actor, id); err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleListSQLRollouts(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		q := r.URL.Query()
		statusFilter := strings.TrimSpace(q.Get("status"))
		if statusFilter != "" {
			switch statusFilter {
			case model.SQLRolloutStatusDraft,
				model.SQLRolloutStatusInProgress,
				model.SQLRolloutStatusPaused,
				model.SQLRolloutStatusCompleted,
				model.SQLRolloutStatusFailed,
				model.SQLRolloutStatusCancelled:
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid status filter")
				return
			}
		}
		var pipelineID uint64
		if raw := strings.TrimSpace(q.Get("pipelineId")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || parsed == 0 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "pipelineId must be a positive integer")
				return
			}
			pipelineID = parsed
		}
		limit := 50
		if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
			parsed, err := strconv.Atoi(rawLim)
			if err != nil || parsed < 1 || parsed > 100 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 100")
				return
			}
			limit = parsed
		}
		res, err := svc.ListRuns(r.Context(), actor, statusFilter, pipelineID, limit)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.SQLRolloutRun{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleGetSQLRollout(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetRun(r.Context(), actor, id)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateSQLRollout(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		var req model.SQLRolloutCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateRun(r.Context(), actor, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleCompileSQLRolloutStage(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		stageOrd, err := parseStageOrdinalParam(chi.URLParam(r, "stageOrdinal"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.SQLRolloutStageCompileRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.CompileStage(r.Context(), actor, id, stageOrd, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func handleSubmitSQLRolloutStage(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		stageOrd, err := parseStageOrdinalParam(chi.URLParam(r, "stageOrdinal"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.SubmitStage(r.Context(), actor, id, stageOrd)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func handleApproveSQLRolloutStage(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		stageOrd, err := parseStageOrdinalParam(chi.URLParam(r, "stageOrdinal"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.SQLRolloutStageApproveRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.ApproveStage(r.Context(), actor, id, stageOrd, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func handleExecuteSQLRolloutStage(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		stageOrd, err := parseStageOrdinalParam(chi.URLParam(r, "stageOrdinal"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.SQLRolloutStageExecuteRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		res, err := svc.ExecuteStage(r.Context(), actor, id, stageOrd, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		if res.Execution.Steps == nil {
			res.Execution.Steps = []model.ChangeSQLExecutionStep{}
		}
		writeJSON(w, http.StatusCreated, res)
	}
}

func handlePauseSQLRollout(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.SQLRolloutPauseRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.PauseRun(r.Context(), actor, id, req)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func handleResumeSQLRollout(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.ResumeRun(r.Context(), actor, id)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func handleCancelSQLRollout(svc sqlRolloutAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "sql rollout run id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, true, &empty); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		run, err := svc.CancelRun(r.Context(), actor, id)
		if err != nil {
			writeSQLRolloutError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}
}

func writeSQLRolloutError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrSQLRolloutPipelineNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_rollout_pipeline_not_found", err.Error())
	case errors.Is(err, service.ErrSQLRolloutPipelineConflict):
		writeJSONError(w, http.StatusConflict, "sql_rollout_pipeline_conflict", err.Error())
	case errors.Is(err, service.ErrSQLRolloutPipelineInUse):
		writeJSONError(w, http.StatusConflict, "sql_rollout_pipeline_in_use", err.Error())
	case errors.Is(err, service.ErrSQLRolloutRunNotFound):
		writeJSONError(w, http.StatusNotFound, "sql_rollout_run_not_found", err.Error())
	case errors.Is(err, service.ErrSQLRolloutInvalidState):
		writeJSONError(w, http.StatusConflict, "sql_rollout_invalid_state", err.Error())
	case errors.Is(err, service.ErrSQLRolloutStageDigestStale):
		writeJSONError(w, http.StatusConflict, "sql_rollout_stage_digest_stale", err.Error())
	case errors.Is(err, service.ErrSQLRolloutStageGateBlocked):
		writeJSONError(w, http.StatusConflict, "sql_rollout_stage_gate_blocked", err.Error())
	case errors.Is(err, service.ErrChangeSQLCriticalAckRequired):
		writeJSONError(w, http.StatusConflict, "change_sql_critical_ack_required", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	default:
		writeSQLExecError(w, err)
	}
}
