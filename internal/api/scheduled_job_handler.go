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

type scheduledJobAPI interface {
	List(ctx context.Context, actor service.AuthenticatedUser, q model.ScheduledJobListQuery) (model.ScheduledJobListResponse, error)
	Get(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.ScheduledJob, error)
	ListRuns(ctx context.Context, actor service.AuthenticatedUser, jobID uint64, q model.ScheduledJobRunListQuery) (model.ScheduledJobRunListResponse, error)
	Create(ctx context.Context, actor service.AuthenticatedUser, req model.ScheduledJobCreateRequest) (model.ScheduledJob, error)
	Update(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.ScheduledJobPatchRequest) (model.ScheduledJob, error)
	Delete(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	Trigger(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.ScheduledJobTriggerResponse, error)
}

func handleListScheduledJobs(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		q, err := parseScheduledJobListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.List(r.Context(), actor, q)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ScheduledJob{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetScheduledJob(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		job, err := svc.Get(r.Context(), actor, id)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, job)
	}
}

func handleListScheduledJobRuns(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		q, err := parseScheduledJobRunListQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.ListRuns(r.Context(), actor, id, q)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		if resp.Items == nil {
			resp.Items = []model.ScheduledJobRun{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateScheduledJob(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.ScheduledJobCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		created, err := svc.Create(r.Context(), actor, req)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateScheduledJob(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.ScheduledJobPatchRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, governanceMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		updated, err := svc.Update(r.Context(), actor, id, req)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteScheduledJob(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.Delete(r.Context(), actor, id); err != nil {
			writeScheduledJobError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleTriggerScheduledJob(svc scheduledJobAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Trigger(r.Context(), actor, id)
		if err != nil {
			writeScheduledJobError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, resp)
	}
}

func parseScheduledJobListQuery(rawQuery string) (model.ScheduledJobListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.ScheduledJobListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"jobKind":  {},
		"enabled":  {},
		"page":     {},
		"pageSize": {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.ScheduledJobListQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.ScheduledJobListQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	q := model.ScheduledJobListQuery{
		Page:     model.DefaultPage,
		PageSize: model.DefaultScheduledJobListPageSize,
	}
	if raw, ok := values["jobKind"]; ok {
		v := strings.TrimSpace(raw[0])
		if v == "" {
			return q, errors.New("jobKind must not be empty")
		}
		q.JobKind = v
	}
	if raw, ok := values["enabled"]; ok {
		v := strings.TrimSpace(raw[0])
		parsed, pErr := strconv.ParseBool(v)
		if pErr != nil {
			return q, errors.New("enabled must be true or false")
		}
		q.Enabled = &parsed
	}
	if raw, ok := values["page"]; ok {
		p, pErr := parseBoundedIntQueryParam("page", raw, 1, model.MaxPage)
		if pErr != nil {
			return q, pErr
		}
		q.Page = p
	}
	if raw, ok := values["pageSize"]; ok {
		ps, pErr := parseBoundedIntQueryParam("pageSize", raw, 1, model.MaxScheduledJobListPageSize)
		if pErr != nil {
			return q, pErr
		}
		q.PageSize = ps
	}
	return q, nil
}

func parseScheduledJobRunListQuery(rawQuery string) (model.ScheduledJobRunListQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.ScheduledJobRunListQuery{}, errors.New("malformed query string")
	}
	allowed := map[string]struct{}{
		"page":     {},
		"pageSize": {},
	}
	for k, vals := range values {
		if _, ok := allowed[k]; !ok {
			return model.ScheduledJobRunListQuery{}, errors.New("unsupported query parameter: " + k)
		}
		if len(vals) > 1 {
			return model.ScheduledJobRunListQuery{}, errors.New("query parameter must not be repeated: " + k)
		}
	}
	q := model.ScheduledJobRunListQuery{
		Page:     model.DefaultPage,
		PageSize: model.DefaultScheduledJobRunListPageSize,
	}
	if raw, ok := values["page"]; ok {
		p, pErr := parseBoundedIntQueryParam("page", raw, 1, model.MaxPage)
		if pErr != nil {
			return q, pErr
		}
		q.Page = p
	}
	if raw, ok := values["pageSize"]; ok {
		ps, pErr := parseBoundedIntQueryParam("pageSize", raw, 1, model.MaxScheduledJobRunListPageSize)
		if pErr != nil {
			return q, pErr
		}
		q.PageSize = ps
	}
	return q, nil
}

func writeScheduledJobError(w http.ResponseWriter, err error) {
	switch {
	case errors.As(err, new(*service.ValidationError)):
		var ve *service.ValidationError
		errors.As(err, &ve)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "validation_failed",
			"message": ve.Message,
			"details": ve.Fields,
		})
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrScheduledJobNotFound):
		writeJSONError(w, http.StatusNotFound, "scheduled_job_not_found", "scheduled job not found")
	case errors.Is(err, service.ErrResourceNotFound):
		writeJSONError(w, http.StatusNotFound, "resource_not_found", "resource not found")
	case errors.Is(err, service.ErrRunbookNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_not_found", "runbook not found")
	case errors.Is(err, service.ErrRunbookTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "runbook_target_not_found", "runbook target not found")
	case errors.Is(err, service.ErrEnvironmentNotFound):
		writeJSONError(w, http.StatusNotFound, "environment_not_found", "environment not found")
	case errors.Is(err, service.ErrOwnerNotFound):
		writeJSONError(w, http.StatusNotFound, "owner_not_found", "owner not found")
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", "team not found")
	case errors.Is(err, service.ErrRunbookNotPublished):
		writeJSONError(w, http.StatusConflict, "runbook_not_published", "runbook must be published before scheduling dry-run checks")
	case errors.Is(err, service.ErrRunbookTargetDisabled):
		writeJSONError(w, http.StatusConflict, "runbook_target_disabled", "runbook target is disabled")
	case errors.Is(err, service.ErrScheduledJobAlreadyRunning):
		writeJSONError(w, http.StatusConflict, "scheduled_job_already_running", service.ErrScheduledJobAlreadyRunning.Error())
	case errors.Is(err, service.ErrScheduledJobConflict):
		writeJSONError(w, http.StatusConflict, "scheduled_job_conflict", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
