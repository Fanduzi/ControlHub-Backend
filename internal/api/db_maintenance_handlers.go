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

type dbMaintenanceAPI interface {
	GetMaintenanceLockStatus(ctx context.Context, resourceID uint64) (model.DBClusterMaintenanceLockResponse, error)
	EstimateArchive(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64, req model.DBArchiveEstimateRequest) (model.DBArchiveEstimateResponse, error)
	ScanGhostOrphans(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64, cooldownHours int) (model.DBGhostOrphanScanResponse, error)
}

func registerDBMaintenanceRoutes(
	router *chi.Mux,
	deps Dependencies,
	emitter service.AuthAuditEmitter,
) {
	if deps.DBMaintenanceService == nil {
		return
	}
	fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)

	// Read-only cluster maintenance lock status admits fresh Operator Session
	// OR personally owned ops:read Machine Credential (MCP Tool #42).
	opsRead := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeOpsRead, fresh)
	router.With(opsRead).Get("/databases/{id}/maintenance-lock", handleGetDatabaseMaintenanceLock(deps.DBMaintenanceService, deps.PersonalQueryBudget))

	// Operator-session-only maintenance discovery & pre-plan estimation endpoints.
	router.Group(func(r chi.Router) {
		r.Use(fresh)
		r.Get("/databases/{id}/maintenance/ghost-orphans", handleScanDatabaseGhostOrphans(deps.DBMaintenanceService))
	})
	router.Group(func(r chi.Router) {
		r.Use(fresh)
		r.Use(requireNonViewerActor(emitter))
		r.Post("/databases/{id}/maintenance/archive-estimate", handleEstimateDatabaseArchive(deps.DBMaintenanceService))
	})
}

func handleGetDatabaseMaintenanceLock(svc dbMaintenanceAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, ok := actorFromContext(r.Context()); !ok {
			if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
				writeMachineCredentialError(w, service.ErrMachineScopeDenied)
				return
			}
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if r.URL.RawQuery != "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameters")
			return
		}

		var resp model.DBClusterMaintenanceLockResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetMaintenanceLockStatus(ctx, resourceID)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeDBMaintenanceError(w, fnErr)
			return
		}
		if resp.MemberResourceIDs == nil {
			resp.MemberResourceIDs = []uint64{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleEstimateDatabaseArchive(svc dbMaintenanceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DBArchiveEstimateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dbDiagMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.EstimateArchive(r.Context(), actor, resourceID, req)
		if err != nil {
			writeDBMaintenanceError(w, err)
			return
		}
		if resp.RejectionReasons == nil {
			resp.RejectionReasons = []string{}
		}
		if resp.Warnings == nil {
			resp.Warnings = []string{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleScanDatabaseGhostOrphans(svc dbMaintenanceAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		cooldownHours, err := parseGhostOrphanCooldownQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.ScanGhostOrphans(r.Context(), actor, resourceID, cooldownHours)
		if err != nil {
			writeDBMaintenanceError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBGhostOrphanItem{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseGhostOrphanCooldownQuery(rawQuery string) (int, error) {
	if rawQuery == "" {
		return model.DefaultGhostOrphanCooldownHours, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return 0, errors.New("invalid query parameters")
	}
	cooldown := model.DefaultGhostOrphanCooldownHours
	for key, vals := range values {
		if len(vals) != 1 {
			return 0, errors.New(key + " must be a single value")
		}
		val := strings.TrimSpace(vals[0])
		switch key {
		case "cooldownHours":
			n, pErr := strconv.Atoi(val)
			if pErr != nil || n < model.MinGhostOrphanCooldownHours || n > model.MaxGhostOrphanCooldownHours {
				return 0, errors.New("cooldownHours must be an integer between 24 and 720")
			}
			cooldown = n
		default:
			return 0, errors.New("unsupported query parameter: " + key)
		}
	}
	return cooldown, nil
}

func writeDBMaintenanceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrDBExecCredentialNotFound):
		writeJSONError(w, http.StatusNotFound, "db_exec_credential_not_found", err.Error())
	case errors.Is(err, service.ErrDBExecCredentialUnreachable):
		writeJSONError(w, http.StatusBadGateway, "db_exec_credential_unreachable", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanMismatch):
		writeJSONError(w, http.StatusConflict, "sql_exec_plan_mismatch", err.Error())
	case errors.Is(err, service.ErrSQLExecPlanRejected):
		writeJSONError(w, http.StatusUnprocessableEntity, "sql_exec_plan_rejected", err.Error())
	case errors.Is(err, service.ErrSQLExecTargetBusy):
		writeJSONError(w, http.StatusConflict, "sql_exec_target_busy", err.Error())
	default:
		writeDBDiagnosticsError(w, err)
	}
}
