package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type teamAPI interface {
	ListPublic(ctx context.Context) ([]model.TeamSummary, error)
	ListAdmin(ctx context.Context, includeArchived bool) ([]model.AdminTeam, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.CreateTeamRequest) (model.AdminTeam, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, teamID uint64, req model.UpdateTeamRequest) (model.AdminTeam, error)
	Archive(ctx context.Context, actor service.AuthenticatedUser, teamID uint64) error
	ListMembers(ctx context.Context, teamID uint64) ([]model.TeamMember, error)
	UpsertMember(ctx context.Context, actor service.AuthenticatedUser, teamID, userID uint64, req model.UpsertTeamMemberRequest) (model.TeamMember, error)
	RemoveMember(ctx context.Context, actor service.AuthenticatedUser, teamID, userID uint64) error
	ReplaceScopes(ctx context.Context, actor service.AuthenticatedUser, teamID uint64, req model.ReplaceTeamScopesRequest) (model.TeamScopeListResponse, error)
}

var (
	createTeamAllowedFields = map[string][]string{
		"slug":        nil,
		"name":        nil,
		"description": nil,
		"ownerId":     nil,
	}
	updateTeamAllowedFields = map[string][]string{
		"name":        nil,
		"description": nil,
		"ownerId":     nil,
	}
	upsertTeamMemberAllowedFields = map[string][]string{
		"role": nil,
	}
	replaceTeamScopesAllowedFields = map[string][]string{
		"scopes": nil,
	}
)

func handleListPublicTeams(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items, err := svc.ListPublic(r.Context())
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.TeamListResponse{Items: items})
	}
}

func handleListAdminTeams(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		includeArchived, err := parseOptionalBoolQueryParam(r, "includeArchived")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := svc.ListAdmin(r.Context(), includeArchived)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.AdminTeamListResponse{Items: items})
	}
}

func handleCreateTeam(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.CreateTeamRequest
		if err := decodeStrictUserAdminBody(r, false, createTeamAllowedFields, &req,
			nullScalarField{"slug", "string"},
			nullScalarField{"name", "string"},
			nullScalarField{"description", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateTeam(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		body, err := readStrictBody(r, userAdminMaxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		fields, err := strictJSONObjectFields(body, updateTeamAllowedFields)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectNullScalars(fields, "",
			nullScalarField{"name", "string"},
			nullScalarField{"description", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.UpdateTeamRequest
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if _, hasOwner := fields["ownerId"]; hasOwner {
			req.OwnerIDSet = true
		}
		updated, err := svc.Update(r.Context(), actor, teamID, req)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleArchiveTeam(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Archive(r.Context(), actor, teamID); err != nil {
			writeTeamError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleListTeamMembers(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := svc.ListMembers(r.Context(), teamID)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.TeamMemberListResponse{Items: items})
	}
}

func handleUpsertTeamMember(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		userID, err := parseUint64IDParam(chi.URLParam(r, "userId"), "user id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.UpsertTeamMemberRequest
		if err := decodeStrictUserAdminBody(r, true, upsertTeamMemberAllowedFields, &req,
			nullScalarField{"role", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		member, err := svc.UpsertMember(r.Context(), actor, teamID, userID, req)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, member)
	}
}

func handleRemoveTeamMember(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		userID, err := parseUint64IDParam(chi.URLParam(r, "userId"), "user id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.RemoveMember(r.Context(), actor, teamID, userID); err != nil {
			writeTeamError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleReplaceTeamScopes(svc teamAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		teamID, err := parseUint64IDParam(chi.URLParam(r, "id"), "team id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		body, err := readStrictBody(r, userAdminMaxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		fields, err := strictJSONObjectFields(body, replaceTeamScopesAllowedFields)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		rawScopes, ok := fields["scopes"]
		if !ok || string(bytes.TrimSpace(rawScopes)) == "null" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "scopes must be an array")
			return
		}
		var scopeItems []json.RawMessage
		if err := json.Unmarshal(rawScopes, &scopeItems); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "scopes must be an array")
			return
		}
		for _, item := range scopeItems {
			if _, err := strictJSONObjectFields(item, map[string][]string{
				"environmentId": nil,
				"ownerId":       nil,
			}); err != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
				return
			}
		}
		var req model.ReplaceTeamScopesRequest
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		resp, err := svc.ReplaceScopes(r.Context(), actor, teamID, req)
		if err != nil {
			writeTeamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseOptionalBoolQueryParam(r *http.Request, name string) (bool, error) {
	values, present := r.URL.Query()[name]
	if !present {
		return false, nil
	}
	if len(values) != 1 {
		return false, errors.New(name + " must be specified once")
	}
	switch strings.ToLower(strings.TrimSpace(values[0])) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New(name + " must be true or false")
	}
}

func writeTeamError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "admin role is required")
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrTeamMemberNotFound):
		writeJSONError(w, http.StatusNotFound, "team_member_not_found", err.Error())
	case errors.Is(err, service.ErrUserNotFound),
		errors.Is(err, service.ErrEnvironmentNotFound),
		errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrTeamSlugConflict):
		writeJSONError(w, http.StatusConflict, "team_slug_conflict", err.Error())
	case errors.Is(err, service.ErrTeamOwnerConflict):
		writeJSONError(w, http.StatusConflict, "team_owner_conflict", err.Error())
	case errors.Is(err, service.ErrTeamArchived):
		writeJSONError(w, http.StatusConflict, "team_archived", err.Error())
	case errors.Is(err, service.ErrConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
