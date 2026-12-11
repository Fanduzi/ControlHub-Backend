package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const incidentPostmortemMaxBodyBytes = 64 * 1024

type incidentAPI interface {
	List(ctx context.Context, q model.IncidentListQuery) (model.IncidentListResponse, error)
	GetDetail(ctx context.Context, viewerUserID uint64, id uint64) (model.IncidentDetail, error)
	CreateManual(ctx context.Context, actor service.AuthenticatedUser, req model.CreateIncidentRequest) (model.Incident, error)
	Transition(ctx context.Context, actor service.AuthenticatedUser, id uint64, targetStatus string, req model.IncidentTransitionRequest) (model.Incident, error)
	AddNote(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.IncidentNoteRequest) (model.IncidentTimelineEvent, error)
	UpdatePostmortem(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.IncidentPostmortemRequest) (model.Incident, error)
	LinkInvestigation(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.IncidentLinkInvestigationRequest) (model.Incident, error)
}

var (
	createIncidentAllowedFields = map[string][]string{
		"title":          nil,
		"summary":        nil,
		"severity":       nil,
		"resourceId":     nil,
		"environmentId":  nil,
		"owningTeamId":   nil,
		"assigneeUserId": nil,
	}
	transitionIncidentAllowedFields = map[string][]string{
		"note": nil,
	}
	incidentNoteAllowedFields = map[string][]string{
		"message": nil,
	}
	incidentPostmortemAllowedFields = map[string][]string{
		"summary":     nil,
		"rootCause":   nil,
		"actionItems": nil,
	}
	incidentLinkInvestigationAllowedFields = map[string][]string{
		"investigationRunId": nil,
	}
)

func handleListIncidents(svc incidentAPI, sre personalSREDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := parseIncidentListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var resp model.IncidentListResponse
		if err := runPersonalSRECall(r.Context(), sre.budget, func(ctx context.Context) error {
			if mfaErr := enforcePersonalListProdMFA(ctx, sre.envs, q.EnvironmentID, ""); mfaErr != nil {
				return mfaErr
			}
			var callErr error
			resp, callErr = svc.List(ctx, q)
			return callErr
		}); err != nil {
			writeIncidentError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.Incident{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateIncident(svc incidentAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.CreateIncidentRequest
		if err := decodeStrictUserAdminBody(r, false, createIncidentAllowedFields, &req,
			nullScalarField{"title", "string"},
			nullScalarField{"summary", "string"},
			nullScalarField{"severity", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreateManual(r.Context(), actor, req)
		if err != nil {
			writeIncidentError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleGetIncident(svc incidentAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		viewerUserID, _, ok := callerUserIDFromContext(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var detail model.IncidentDetail
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			detail, callErr = svc.GetDetail(ctx, viewerUserID, id)
			return callErr
		}); err != nil {
			writeIncidentError(w, err)
			return
		}
		if detail.SuggestedRunbooks == nil {
			detail.SuggestedRunbooks = []model.SuggestedRunbookSummary{}
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

func handleTransitionIncident(svc incidentAPI, targetStatus string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentTransitionRequest
		if err := decodeStrictUserAdminBody(r, true, transitionIncidentAllowedFields, &req,
			nullScalarField{"note", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Transition(r.Context(), actor, id, targetStatus, req)
		if err != nil {
			writeIncidentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleAddIncidentNote(svc incidentAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentNoteRequest
		if err := decodeStrictUserAdminBody(r, false, incidentNoteAllowedFields, &req,
			nullScalarField{"message", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		ev, err := svc.AddNote(r.Context(), actor, id, req)
		if err != nil {
			writeIncidentError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, ev)
	}
}

func handleUpdateIncidentPostmortem(svc incidentAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentPostmortemRequest
		if err := decodeStrictPostmortemBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.UpdatePostmortem(r.Context(), actor, id, req)
		if err != nil {
			writeIncidentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleLinkIncidentInvestigation(svc incidentAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.IncidentLinkInvestigationRequest
		if err := decodeStrictUserAdminBody(r, false, incidentLinkInvestigationAllowedFields, &req,
			nullScalarField{"investigationRunId", "integer"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.LinkInvestigation(r.Context(), actor, id, req)
		if err != nil {
			writeIncidentError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func decodeStrictPostmortemBody(r *http.Request, target *model.IncidentPostmortemRequest) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, incidentPostmortemMaxBodyBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > incidentPostmortemMaxBodyBytes {
		return errors.New("request body too large")
	}
	if !utf8.Valid(body) {
		return errors.New("request body must be valid UTF-8")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return errors.New("request body is required")
	}
	if err := rejectDuplicateJSONFields(body); err != nil {
		return err
	}
	fields, err := strictJSONObjectFields(body, incidentPostmortemAllowedFields)
	if err != nil {
		return err
	}
	if err := rejectNullScalars(fields, "",
		nullScalarField{"summary", "string"},
		nullScalarField{"rootCause", "string"},
		nullScalarField{"actionItems", "string"},
	); err != nil {
		return err
	}
	if err := decodeJSON(bytes.NewReader(body), target); err != nil {
		return errors.New("invalid request payload")
	}
	return nil
}

func parseIncidentListQuery(rawQuery string) (model.IncidentListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.IncidentListQuery{}, errors.New("invalid query parameters")
	}
	q := model.IncidentListQuery{Page: 1, PageSize: 20}
	for key, vals := range values {
		switch key {
		case "status":
			for _, v := range vals {
				if v == "" {
					return q, errors.New("status filter cannot be empty")
				}
				q.Statuses = append(q.Statuses, v)
			}
		case "severity":
			for _, v := range vals {
				if v == "" {
					return q, errors.New("severity filter cannot be empty")
				}
				q.Severities = append(q.Severities, v)
			}
		case "teamId":
			id, err := parseSingleUint64QueryParam("teamId", vals)
			if err != nil {
				return q, err
			}
			q.TeamID = &id
		case "environmentId":
			id, err := parseSingleUint64QueryParam("environmentId", vals)
			if err != nil {
				return q, err
			}
			q.EnvironmentID = &id
		case "resourceId":
			id, err := parseSingleUint64QueryParam("resourceId", vals)
			if err != nil {
				return q, err
			}
			q.ResourceID = &id
		case "q":
			if len(vals) != 1 {
				return q, errors.New("q parameter must be a single value")
			}
			q.Query = vals[0]
		case "page":
			p, err := parseBoundedIntQueryParam("page", vals, 1, 10000)
			if err != nil {
				return q, err
			}
			q.Page = p
		case "pageSize":
			ps, err := parseBoundedIntQueryParam("pageSize", vals, 1, model.MaxIncidentListPageSize)
			if err != nil {
				return q, err
			}
			q.PageSize = ps
		default:
			return q, errors.New("unsupported query parameter: " + key)
		}
	}
	return q, nil
}

func parseSingleUint64QueryParam(name string, vals []string) (uint64, error) {
	if len(vals) != 1 || vals[0] == "" {
		return 0, errors.New(name + " must be a single positive integer")
	}
	v, err := strconv.ParseUint(vals[0], 10, 64)
	if err != nil || v == 0 {
		return 0, errors.New(name + " must be a positive integer")
	}
	return v, nil
}

func parseBoundedIntQueryParam(name string, vals []string, minVal, maxVal int) (int, error) {
	if len(vals) != 1 || vals[0] == "" {
		return 0, errors.New(name + " must be a single integer")
	}
	v, err := strconv.Atoi(vals[0])
	if err != nil || v < minVal || v > maxVal {
		return 0, errors.New(name + " out of allowed range")
	}
	return v, nil
}

func writeIncidentError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrIncidentNotFound):
		writeJSONError(w, http.StatusNotFound, "incident_not_found", "incident not found")
	case errors.Is(err, service.ErrIncidentInvalidTransition):
		writeJSONError(w, http.StatusConflict, "incident_invalid_transition", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", err.Error())
	case errors.Is(err, service.ErrResourceNotFound), errors.Is(err, service.ErrUserNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
