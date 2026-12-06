// Package api provides HTTP handlers for listing and killing active governed queries.
package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const killActiveQueryMaxBodyBytes = 4096

var killActiveQueryAllowedFields = map[string][]string{
	"reason": nil,
}

func handleListActiveQueries(svc queryExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		items, err := svc.ListActiveQueries(r.Context(), caller)
		if err != nil {
			writeActiveQueryError(w, err)
			return
		}
		if items == nil {
			items = []model.ActiveQueryItem{}
		}
		writeJSON(w, http.StatusOK, model.ActiveQueryListResponse{Items: items})
	}
}

func handleKillActiveQuery(svc queryExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		activeID := chi.URLParam(r, "activeId")
		if !model.IsValidActiveQueryID(activeID) {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid activeId")
			return
		}
		var req model.KillActiveQueryRequest
		if err := decodeKillActiveQueryBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if _, err := model.NormalizeKillReason(req.Reason); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		result, err := svc.KillActiveQuery(r.Context(), caller, activeID, req.Reason)
		if err != nil {
			writeActiveQueryError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

func activeQueryCallerFromContext(ctx context.Context) (service.AuthenticatedUser, bool) {
	actorUserID, ok := actorUserIDFromContext(ctx)
	if !ok || actorUserID == 0 {
		return service.AuthenticatedUser{}, false
	}
	role, _ := actorRoleFromContext(ctx)
	return service.AuthenticatedUser{
		ID:    actorUserID,
		Role:  role,
		Email: actorEmailFromContext(ctx),
	}, true
}

// decodeKillActiveQueryBody accepts either an empty request body or a single
// bounded JSON object carrying only the optional string field "reason".
func decodeKillActiveQueryBody(r *http.Request, target *model.KillActiveQueryRequest) error {
	if r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, killActiveQueryMaxBodyBytes+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > killActiveQueryMaxBodyBytes {
		return errors.New("request body too large")
	}
	if len(body) == 0 {
		return nil
	}
	if !utf8.Valid(body) {
		return errors.New("request body must be valid UTF-8")
	}
	if err := rejectDuplicateJSONFields(body); err != nil {
		return err
	}
	fields, err := strictJSONObjectFields(body, killActiveQueryAllowedFields)
	if err != nil {
		return err
	}
	if err := rejectNullScalars(fields, "", nullScalarField{"reason", "string"}); err != nil {
		return err
	}
	return decodeJSON(bytes.NewReader(body), target)
}

func writeActiveQueryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrActiveQueryNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
