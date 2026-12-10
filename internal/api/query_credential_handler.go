// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// queryCredentialAPI is the handler-level interface the credential service
// satisfies. Depending on the small interface (not the concrete struct) keeps
// handlers thin and lets tests substitute a stub. The actor is taken from the
// verified token (context), never from the request body.
type queryCredentialAPI interface {
	TestConnection(ctx context.Context, actor service.AuthenticatedUser, targetID uint64, databaseName string) (model.QueryConnectionTestResult, error)
	GetStatus(ctx context.Context, targetID uint64, databaseName string) (model.QueryCredentialStatusResponse, error)
	GetStatusesBatch(ctx context.Context, targetIDs []uint64) (model.QueryCredentialBatchStatusResponse, error)
	Upsert(ctx context.Context, actor service.AuthenticatedUser, targetID uint64, databaseName string, req model.QueryCredentialUpsertRequest) (model.QueryCredentialStatusResponse, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, targetID uint64, databaseName string) error
}

// adminRoleName is the canonical role permitted to write/delete credential
// metadata. It mirrors the seeded admin role (internal/api/test_server.go) and
// service.adminRole; only this role receives a non-403 on PUT/DELETE.
const adminRoleName = "admin"

// handleGetQueryCredential handles GET /query-targets/{id}/credential. It returns
// the metadata-only status response (never a DSN). Any authenticated actor with a
// fresh bearer token may read.
func handleGetQueryCredential(svc queryCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.GetStatus(r.Context(), targetID, r.URL.Query().Get("database"))
		if err != nil {
			writeQueryCredentialError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleGetQueryCredentialsBatch handles GET /query-targets/credentials?targetId=...
// returning metadata-only credential statuses for up to MaxQueryCredentialBatchTargets
// targets in a single request (never returning a DSN, password, host, or port).
func handleGetQueryCredentialsBatch(svc queryCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		targetIDs, err := parseUint64QueryValues(q["targetId"], "targetId")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if len(targetIDs) == 0 {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "targetId is required")
			return
		}
		if len(targetIDs) > model.MaxQueryCredentialBatchTargets {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "at most 100 targetId values are allowed")
			return
		}
		resp, err := svc.GetStatusesBatch(r.Context(), targetIDs)
		if err != nil {
			writeQueryCredentialError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handlePutQueryCredential handles PUT /query-targets/{id}/credential. It decodes
// the request strictly (rejecting any unknown field — including DSN, password,
// host, port, or actor fields), enforces the admin-only boundary, validates the
// request contract, then upserts. The actor is taken from the verified token. The
// response carries metadata only.
func handlePutQueryCredential(svc queryCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.QueryCredentialUpsertRequest
		if err := decodeJSONBody(r, &req); err != nil {
			// Strict decoding rejects unknown fields, including any DSN, password,
			// host, port, or actor field — these must never be accepted.
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential metadata")
			return
		}
		if err := req.Validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Upsert(r.Context(), actor, targetID, r.URL.Query().Get("database"), req)
		if err != nil {
			writeQueryCredentialError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handleDeleteQueryCredential handles DELETE /query-targets/{id}/credential. It
// enforces the admin-only boundary and returns 204 on success.
func handleDeleteQueryCredential(svc queryCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		if actor.Role != adminRoleName {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin role required to manage credential metadata")
			return
		}
		if err := svc.Delete(r.Context(), actor, targetID, r.URL.Query().Get("database")); err != nil {
			writeQueryCredentialError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleTestQueryConnection(svc queryCredentialAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorFromContext(r.Context())
		if !ok || actor.Role != adminRoleName {
			writeQueryCredentialError(w, service.ErrQueryCredentialForbidden)
			return
		}
		targetID, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryCredentialError(w, service.ErrQueryCredentialValidation)
			return
		}
		params, err := url.ParseQuery(r.URL.RawQuery)
		databases := params["database"]
		if err != nil || len(params) > 1 || (len(params) == 1 && (len(databases) != 1 || databases[0] == "")) {
			writeQueryCredentialError(w, service.ErrQueryCredentialValidation)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1))
		if err != nil || len(body) != 0 {
			writeQueryCredentialError(w, service.ErrQueryCredentialValidation)
			return
		}
		result, err := svc.TestConnection(r.Context(), actor, targetID, params.Get("database"))
		if err != nil {
			writeQueryCredentialError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, result)
	}
}

// actorFromContext builds the authenticated actor from the id and role stored by
// the auth middleware. The role gates admin-only writes; the id is attributed to
// audit rows. Both come from VerifyToken current-state checks (Authorization
// Version + active role), never from client-supplied identity headers.
func actorFromContext(ctx context.Context) (service.AuthenticatedUser, bool) {
	if user, ok := actorUserFromContext(ctx); ok && user.ID != 0 {
		return user, true
	}
	id, ok := actorUserIDFromContext(ctx)
	if !ok {
		return service.AuthenticatedUser{}, false
	}
	role, _ := actorRoleFromContext(ctx)
	return service.AuthenticatedUser{
		ID:          id,
		Role:        role,
		Email:       actorEmailFromContext(ctx),
		AccessScope: model.UnrestrictedAccessScope(),
	}, true
}

// writeQueryCredentialError maps a service sentinel to a controlled HTTP response.
// No validation, authorization, or not-found issue becomes a 500; only unexpected
// persistence failures do.
func writeQueryCredentialError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrQueryCredentialValidation):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
