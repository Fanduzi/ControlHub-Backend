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

type teamSnippetAPI interface {
	List(ctx context.Context, q model.TeamSQLSnippetListQuery) (model.TeamSQLSnippetListResponse, error)
	Get(ctx context.Context, id uint64) (model.TeamSQLSnippet, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.TeamSQLSnippetPatchRequest) (model.TeamSQLSnippet, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
}

func handleListTeamSnippets(svc teamSnippetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseTeamSnippetListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), q)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.TeamSQLSnippet{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetTeamSnippet(svc teamSnippetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "snippet id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), id)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateTeamSnippet(svc teamSnippetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.TeamSQLSnippetCreateRequest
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

func handleUpdateTeamSnippet(svc teamSnippetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "snippet id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.TeamSQLSnippetPatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeGovernanceError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteTeamSnippet(svc teamSnippetAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "snippet id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeGovernanceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func parseTeamSnippetListQuery(rawQuery string) (model.TeamSQLSnippetListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.TeamSQLSnippetListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"engine":   {},
		"teamId":   {},
		"tag":      {},
		"q":        {},
		"page":     {},
		"pageSize": {},
	}
	for k := range values {
		if _, ok := allowed[k]; !ok {
			return model.TeamSQLSnippetListQuery{}, errors.New("unsupported query parameter: " + k)
		}
	}
	var q model.TeamSQLSnippetListQuery
	q.EngineType = strings.TrimSpace(values.Get("engine"))
	q.Tag = strings.TrimSpace(values.Get("tag"))
	q.Query = strings.TrimSpace(values.Get("q"))
	if raw := strings.TrimSpace(values.Get("teamId")); raw != "" {
		v, pErr := parseUint64IDParam(raw, "teamId")
		if pErr != nil {
			return model.TeamSQLSnippetListQuery{}, pErr
		}
		q.TeamID = &v
	}
	if raw := strings.TrimSpace(values.Get("page")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.TeamSQLSnippetListQuery{}, errors.New("page must be a positive integer")
		}
		q.Page = v
	}
	if raw := strings.TrimSpace(values.Get("pageSize")); raw != "" {
		v, pErr := strconv.Atoi(raw)
		if pErr != nil || v < 1 {
			return model.TeamSQLSnippetListQuery{}, errors.New("pageSize must be a positive integer")
		}
		q.PageSize = v
	}
	return q, nil
}
