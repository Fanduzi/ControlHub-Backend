// Package api provides HTTP handlers for team member administration and
// self-service operator account security.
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

const (
	userAdminMaxBodyBytes   = 8192
	userProfileMaxBodyBytes = 4096
)

type userAdminAPI interface {
	ListUsers(ctx context.Context, filter model.ManagedUserListFilter) ([]model.ManagedUser, error)
	CreateUser(ctx context.Context, actor service.AuthenticatedUser, req model.CreateUserRequest) (model.ManagedUser, error)
	UpdateUser(ctx context.Context, actor service.AuthenticatedUser, targetUserID uint64, req model.UpdateUserRequest) (model.ManagedUser, error)
	RevokeUserSessions(ctx context.Context, actor service.AuthenticatedUser, targetUserID uint64) (model.SessionMutationResponse, error)
	ChangeOwnPassword(ctx context.Context, actor service.AuthenticatedUser, req model.ChangeOwnPasswordRequest) (model.SessionMutationResponse, error)
	RevokeOwnSessions(ctx context.Context, actor service.AuthenticatedUser, req model.RevokeOwnSessionsRequest) (model.SessionMutationResponse, error)
	GetOwnProfile(ctx context.Context, actor service.AuthenticatedUser) (model.UserProfileResponse, error)
	UpdateOwnProfile(ctx context.Context, actor service.AuthenticatedUser, req model.UpdateOwnProfileRequest) (model.UserProfileResponse, error)
}

var (
	createUserAllowedFields = map[string][]string{
		"email":       nil,
		"displayName": nil,
		"role":        nil,
		"accessMode":  nil,
		"password":    nil,
	}
	updateUserAllowedFields = map[string][]string{
		"displayName": nil,
		"role":        nil,
		"accessMode":  nil,
		"isActive":    nil,
		"password":    nil,
	}
	emptyBodyAllowedFields         = map[string][]string{}
	changeOwnPasswordAllowedFields = map[string][]string{
		"currentPassword": nil,
		"newPassword":     nil,
	}
	revokeOwnSessionsAllowedFields = map[string][]string{
		"currentPassword": nil,
	}
	updateOwnProfileAllowedFields = map[string][]string{
		"displayName": nil,
		"avatarKey":   nil,
	}
)

func handleListManagedUsers(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		filter, err := parseManagedUserListFilter(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := svc.ListUsers(r.Context(), filter)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		if items == nil {
			items = []model.ManagedUser{}
		}
		writeJSON(w, http.StatusOK, model.ManagedUserListResponse{Items: items})
	}
}

func handleCreateManagedUser(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.CreateUserRequest
		if err := decodeStrictUserAdminBody(r, false, createUserAllowedFields, &req,
			nullScalarField{"email", "string"},
			nullScalarField{"displayName", "string"},
			nullScalarField{"role", "string"},
			nullScalarField{"accessMode", "string"},
			nullScalarField{"password", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreateUser(r.Context(), actor, req)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateManagedUser(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "user id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.UpdateUserRequest
		if err := decodeStrictUserAdminBody(r, false, updateUserAllowedFields, &req,
			nullScalarField{"displayName", "string"},
			nullScalarField{"role", "string"},
			nullScalarField{"accessMode", "string"},
			nullScalarField{"isActive", "boolean"},
			nullScalarField{"password", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.UpdateUser(r.Context(), actor, id, req)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRevokeManagedUserSessions(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "user id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.RevokeUserSessions(r.Context(), actor, id)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleChangeOwnPassword(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.ChangeOwnPasswordRequest
		if err := decodeStrictUserAdminBody(r, false, changeOwnPasswordAllowedFields, &req,
			nullScalarField{"currentPassword", "string"},
			nullScalarField{"newPassword", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.ChangeOwnPassword(r.Context(), actor, req)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleRevokeOwnSessions(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.RevokeOwnSessionsRequest
		if err := decodeStrictUserAdminBody(r, false, revokeOwnSessionsAllowedFields, &req,
			nullScalarField{"currentPassword", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.RevokeOwnSessions(r.Context(), actor, req)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetOwnProfile(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp, err := svc.GetOwnProfile(r.Context(), actor)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleUpdateOwnProfile(svc userAdminAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.UpdateOwnProfileRequest
		if err := decodeStrictBoundedUserBody(r, userProfileMaxBodyBytes, false, updateOwnProfileAllowedFields, &req,
			nullScalarField{"displayName", "string"},
			nullScalarField{"avatarKey", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.UpdateOwnProfile(r.Context(), actor, req)
		if err != nil {
			writeUserAdminError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseManagedUserListFilter(r *http.Request) (model.ManagedUserListFilter, error) {
	q := r.URL.Query()
	var filter model.ManagedUserListFilter
	if raw, ok := q["q"]; ok {
		if len(raw) != 1 {
			return filter, errors.New("q parameter must be a single value")
		}
		filter.Query = raw[0]
	}
	if raw, ok := q["role"]; ok {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("role parameter must be a single non-empty value")
		}
		filter.Role = raw[0]
	}
	if raw, ok := q["status"]; ok {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("status parameter must be a single non-empty value")
		}
		filter.Status = raw[0]
	}
	return filter, nil
}

func decodeStrictUserAdminBody(r *http.Request, allowEmpty bool, allowed map[string][]string, target any, scalars ...nullScalarField) error {
	return decodeStrictBoundedUserBody(r, userAdminMaxBodyBytes, allowEmpty, allowed, target, scalars...)
}

func decodeStrictBoundedUserBody(r *http.Request, maxBytes int64, allowEmpty bool, allowed map[string][]string, target any, scalars ...nullScalarField) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return errors.New("request body is required")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > maxBytes {
		return errors.New("request body too large")
	}
	if !utf8.Valid(body) {
		return errors.New("request body must be valid UTF-8")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if allowEmpty {
			return nil
		}
		return errors.New("request body is required")
	}
	if err := rejectDuplicateJSONFields(body); err != nil {
		return err
	}
	fields, err := strictJSONObjectFields(body, allowed)
	if err != nil {
		return err
	}
	if err := rejectNullScalars(fields, "", scalars...); err != nil {
		return err
	}
	if err := decodeJSON(bytes.NewReader(body), target); err != nil {
		return errors.New("invalid request payload")
	}
	return nil
}

func writeUserAdminError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrInvalidCredentials):
		// Return 403 (not 401) for an incorrect currentPassword on /me/* so the
		// operator's already-verified BFF session cookie is not cleared by a typo.
		writeJSONError(w, http.StatusForbidden, "invalid_credentials", err.Error())
	case errors.Is(err, service.ErrLoginConcurrencyLimited):
		writeLoginRateLimited(w)
	case errors.Is(err, service.ErrSelfActionForbidden):
		writeJSONError(w, http.StatusForbidden, "self_action_forbidden", err.Error())
	case errors.Is(err, service.ErrUserNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrUserEmailConflict):
		writeJSONError(w, http.StatusConflict, "user_email_conflict", err.Error())
	case errors.Is(err, service.ErrLastAdminProtected):
		writeJSONError(w, http.StatusConflict, "last_admin_protected", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
