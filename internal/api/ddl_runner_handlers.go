package api

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type dbDDLRunnerAPI interface {
	ListRunners(ctx context.Context, actor service.AuthenticatedUser) (model.DBDDLRunnerListResponse, error)
	CreateRunner(ctx context.Context, actor service.AuthenticatedUser, req model.DBDDLRunnerCreateRequest) (model.DBDDLRunnerIssueResponse, error)
	UpdateRunner(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDDLRunnerUpdateRequest) (model.DBDDLRunner, error)
	RotateToken(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDDLRunnerRotateTokenRequest) (model.DBDDLRunnerIssueResponse, error)
	DeleteRunner(ctx context.Context, actor service.AuthenticatedUser, id uint64) error

	AuthenticateRunner(ctx context.Context, rawToken, presentedDigest string) (model.DBDDLRunner, error)
	RecordHeartbeat(ctx context.Context, runner model.DBDDLRunner, req model.DDLRunnerHeartbeatRequest) (model.DDLRunnerHeartbeatResponse, error)
	ClaimJob(ctx context.Context, runner model.DBDDLRunner) (model.DDLRunnerClaimedJob, error)
	RenewLease(ctx context.Context, runner model.DBDDLRunner, execID uint64, req model.DDLRunnerLeaseRequest) (model.DDLRunnerLeaseResponse, error)
	CompleteJob(ctx context.Context, runner model.DBDDLRunner, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error)
}

// registerDDLRunnerProtocolRoutes mounts the pull-mode /ddl-runner/... endpoints
// strictly outside Operator JWT middleware behind chdr_* runner authentication.
func registerDDLRunnerProtocolRoutes(router *chi.Mux, deps Dependencies) {
	if deps.DBDDLRunnerService == nil {
		return
	}
	router.Group(func(r chi.Router) {
		r.Use(requireDDLRunnerAuth(deps.DBDDLRunnerService, deps.MetricsRegistry))
		r.Post("/ddl-runner/heartbeat", handleDDLRunnerHeartbeat(deps.DBDDLRunnerService, deps.MetricsRegistry))
		r.Post("/ddl-runner/claim", handleDDLRunnerClaim(deps.DBDDLRunnerService, deps.MetricsRegistry))
		r.Post("/ddl-runner/executions/{id}/lease", handleDDLRunnerLease(deps.DBDDLRunnerService))
		r.Post("/ddl-runner/executions/{id}/complete", handleDDLRunnerComplete(deps.DBDDLRunnerService))
	})
}

func handleListDBDDLRunners(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		resp, err := svc.ListRunners(r.Context(), actor)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBDDLRunner{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateDBDDLRunner(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		var req model.DBDDLRunnerCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		issued, err := svc.CreateRunner(r.Context(), actor, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, issued)
	}
}

func handleUpdateDBDDLRunner(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runner id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DBDDLRunnerUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateRunner(r.Context(), actor, id, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRotateDBDDLRunnerToken(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runner id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DBDDLRunnerRotateTokenRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		issued, err := svc.RotateToken(r.Context(), actor, id, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, issued)
	}
}

func handleDeleteDBDDLRunner(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "runner id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteRunner(r.Context(), actor, id); err != nil {
			writeSQLExecError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleDDLRunnerHeartbeat(svc dbDDLRunnerAPI, reg *metrics.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runner, ok := ddlRunnerFromContext(r.Context())
		if !ok {
			if reg != nil {
				reg.RecordDDLRunnerHeartbeat("rejected")
			}
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication required")
			return
		}
		var req model.DDLRunnerHeartbeatRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &req); !ok {
			if reg != nil {
				reg.RecordDDLRunnerHeartbeat("rejected")
			}
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.RecordHeartbeat(r.Context(), runner, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleDDLRunnerClaim(svc dbDDLRunnerAPI, reg *metrics.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runner, ok := ddlRunnerFromContext(r.Context())
		if !ok {
			if reg != nil {
				reg.RecordDDLRunnerClaim("none", "rejected")
			}
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication required")
			return
		}
		var empty struct{}
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, true, &empty); !ok {
			if reg != nil {
				reg.RecordDDLRunnerClaim("none", "rejected")
			}
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.ClaimJob(r.Context(), runner)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleDDLRunnerLease(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runner, ok := ddlRunnerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication required")
			return
		}
		execID, err := parseUint64IDParam(chi.URLParam(r, "id"), "execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DDLRunnerLeaseRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.RenewLease(r.Context(), runner, execID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleDDLRunnerComplete(svc dbDDLRunnerAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		runner, ok := ddlRunnerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "DDL runner authentication required")
			return
		}
		execID, err := parseUint64IDParam(chi.URLParam(r, "id"), "execution id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DDLRunnerCompleteRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlExecMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		resp, err := svc.CompleteJob(r.Context(), runner, execID, req)
		if err != nil {
			writeSQLExecError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}
