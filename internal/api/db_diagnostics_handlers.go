package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const dbDiagMaxBodyBytes = 64 * 1024

type dbDiagnosticsAPI interface {
	ListCredentials(ctx context.Context, actor service.AuthenticatedUser) (model.DBDiagCredentialListResponse, error)
	CreateCredential(ctx context.Context, actor service.AuthenticatedUser, req model.DBDiagCredentialCreateRequest) (model.DBDiagCredential, error)
	UpdateCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDiagCredentialUpdateRequest) (model.DBDiagCredential, error)
	DeleteCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	TestCredential(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DBDiagCredentialTestResult, error)

	ListTargets(ctx context.Context, actor service.AuthenticatedUser) (model.DBDiagTargetListResponse, error)
	CreateTarget(ctx context.Context, actor service.AuthenticatedUser, req model.DBDiagTargetCreateRequest) (model.DBDiagTarget, error)
	UpdateTarget(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DBDiagTargetUpdateRequest) (model.DBDiagTarget, error)
	DeleteTarget(ctx context.Context, actor service.AuthenticatedUser, id uint64) error

	GetOverview(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64) (model.DBDiagOverviewResponse, error)
	GetHistory(ctx context.Context, actor service.AuthenticatedUser, resourceID uint64, page, pageSize int) (model.DBDiagHistoryResponse, error)
}

func handleListDBDiagCredentials(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		resp, err := svc.ListCredentials(r.Context(), actor)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBDiagCredential{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateDBDiagCredential(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		var req model.DBDiagCredentialCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dbDiagMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.CreateCredential(r.Context(), actor, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateDBDiagCredential(svc dbDiagnosticsAPI) http.HandlerFunc {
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
		var req model.DBDiagCredentialUpdateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, dbDiagMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.UpdateCredential(r.Context(), actor, id, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteDBDiagCredential(svc dbDiagnosticsAPI) http.HandlerFunc {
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
			writeDBDiagnosticsError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleTestDBDiagCredential(svc dbDiagnosticsAPI) http.HandlerFunc {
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
			writeDBDiagnosticsError(w, err)
			return
		}
		if res.Warnings == nil {
			res.Warnings = []string{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleListDBDiagTargets(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		resp, err := svc.ListTargets(r.Context(), actor)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBDiagTarget{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateDBDiagTarget(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		raw, status, code, msg, ok := readBoundedJSONBytes(r, dbDiagMaxBodyBytes)
		if !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var keyPresence map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keyPresence); err != nil || keyPresence == nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be a JSON object")
			return
		}
		var req model.DBDiagTargetCreateRequest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "multiple JSON values are not allowed")
			return
		}
		_, req.ThresholdsSet = keyPresence["thresholds"]

		created, err := svc.CreateTarget(r.Context(), actor, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if created.MonitoredReplicaResourceIDs == nil {
			created.MonitoredReplicaResourceIDs = []uint64{}
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateDBDiagTarget(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		raw, status, code, msg, ok := readBoundedJSONBytes(r, dbDiagMaxBodyBytes)
		if !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var keyPresence map[string]json.RawMessage
		if err := json.Unmarshal(raw, &keyPresence); err != nil || keyPresence == nil {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "request body must be a JSON object")
			return
		}
		var req model.DBDiagTargetUpdateRequest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeJSONError(w, http.StatusBadRequest, "malformed_json", "multiple JSON values are not allowed")
			return
		}
		_, req.MonitoredReplicaResourceIDsSet = keyPresence["monitoredReplicaResourceIds"]
		_, req.TiCDCConfigSet = keyPresence["ticdcConfig"]
		_, req.BinlogServerConfigSet = keyPresence["binlogServerConfig"]
		_, req.ThresholdsSet = keyPresence["thresholds"]

		updated, err := svc.UpdateTarget(r.Context(), actor, id, req)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if updated.MonitoredReplicaResourceIDs == nil {
			updated.MonitoredReplicaResourceIDs = []uint64{}
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteDBDiagTarget(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := requireGlobalAdminContext(w, r)
		if !ok {
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteTarget(r.Context(), actor, id); err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleGetDatabaseDiagnosticsOverview(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.GetOverview(r.Context(), actor, resourceID)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		normalizeDBDiagOverviewResponse(&resp)
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetDatabaseDiagnosticsHistory(svc dbDiagnosticsAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		page, pageSize, err := parseSimplePageQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.GetHistory(r.Context(), actor, resourceID, page, pageSize)
		if err != nil {
			writeDBDiagnosticsError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.DBDiagSnapshotRecord{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func requireGlobalAdminContext(w http.ResponseWriter, r *http.Request) (service.AuthenticatedUser, bool) {
	actor, ok := actorFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
		return service.AuthenticatedUser{}, false
	}
	if !isGlobalAdminActor(actor) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required")
		return service.AuthenticatedUser{}, false
	}
	return actor, true
}

func readBoundedJSONBytes(r *http.Request, maxBytes int64) ([]byte, int, string, string, bool) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, "malformed_json", "request body is required", false
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, http.StatusBadRequest, "malformed_json", "failed to read request body", false
	}
	if int64(len(raw)) > maxBytes {
		return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds size limit", false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, http.StatusBadRequest, "malformed_json", "request body is required", false
	}
	return raw, 0, "", "", true
}

func normalizeDBDiagOverviewResponse(resp *model.DBDiagOverviewResponse) {
	if resp.Locks.Sessions == nil {
		resp.Locks.Sessions = []model.DBDiagSessionItem{}
	}
	if resp.Locks.BlockingWaits == nil {
		resp.Locks.BlockingWaits = []model.DBDiagLockWaitEdge{}
	}
	if resp.Locks.MetadataLockWaits == nil {
		resp.Locks.MetadataLockWaits = []model.DBDiagMetadataLockItem{}
	}
	if resp.Replication.Channels == nil {
		resp.Replication.Channels = []model.DBDiagReplicaChannel{}
	}
	if resp.Replication.GroupMembers == nil {
		resp.Replication.GroupMembers = []model.DBDiagGroupReplicationMember{}
	}
	if resp.SlowDigests.Items == nil {
		resp.SlowDigests.Items = []model.DBDiagSlowDigestItem{}
	}
}

func writeDBDiagnosticsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "global admin role required")
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrDBDiagCredentialNotFound):
		writeJSONError(w, http.StatusNotFound, "db_diag_credential_not_found", "database diagnostic credential not found")
	case errors.Is(err, service.ErrDBDiagCredentialConflict):
		writeJSONError(w, http.StatusConflict, "db_diag_credential_conflict", "database diagnostic credential conflict")
	case errors.Is(err, service.ErrDBDiagCredentialInUse):
		writeJSONError(w, http.StatusConflict, "db_diag_credential_in_use", "database diagnostic credential is referenced by one or more targets")
	case errors.Is(err, service.ErrDBDiagCredentialOverprivileged):
		writeJSONError(w, http.StatusUnprocessableEntity, "db_diag_credential_overprivileged", "database diagnostic credential exceeds least-privilege policy")
	case errors.Is(err, service.ErrDBDiagTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "db_diag_target_not_found", "database diagnostic target not found")
	case errors.Is(err, service.ErrDBDiagTargetConflict):
		writeJSONError(w, http.StatusConflict, "db_diag_target_conflict", "database diagnostic target conflict")
	case errors.Is(err, service.ErrDBDiagTargetDrift):
		writeJSONError(w, http.StatusConflict, "db_diag_target_drift", "database diagnostic target endpoint drifted from live CMDB profile")
	case errors.Is(err, service.ErrDBDiagTargetUnsupported):
		writeJSONError(w, http.StatusBadRequest, "db_diag_target_unsupported", err.Error())
	case errors.Is(err, service.ErrDBDiagUnreachable):
		writeJSONError(w, http.StatusBadGateway, "db_diag_unreachable", "database diagnostic target is unreachable")
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", "resource not found")
	case errors.Is(err, service.ErrResourceArchived):
		writeJSONError(w, http.StatusConflict, "resource_archived", "resource is archived")
	case errors.Is(err, service.ErrQueryRateLimited):
		w.Header().Set("Retry-After", "1")
		writeJSONError(w, http.StatusTooManyRequests, "query_rate_limited", "concurrent diagnostics limit reached")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
