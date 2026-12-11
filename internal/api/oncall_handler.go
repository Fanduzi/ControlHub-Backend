package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type oncallAPI interface {
	ListSchedules(ctx context.Context, teamID *uint64) ([]model.OncallSchedule, error)
	GetSchedule(ctx context.Context, id uint64) (model.OncallSchedule, error)
	CreateSchedule(ctx context.Context, actor service.AuthenticatedUser, req model.OncallScheduleCreateRequest) (model.OncallSchedule, error)
	UpdateSchedule(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.OncallScheduleUpdateRequest) (model.OncallSchedule, error)
	DeleteSchedule(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
	GetCurrent(ctx context.Context, id uint64, at *time.Time) (model.OncallCurrentResponse, error)
	GetTimeline(ctx context.Context, id uint64, from, to *time.Time) (model.OncallTimelineResponse, error)
	CreateOverride(ctx context.Context, actor service.AuthenticatedUser, scheduleID uint64, req model.OncallOverrideCreateRequest) (model.OncallOverride, error)
	DeleteOverride(ctx context.Context, actor service.AuthenticatedUser, scheduleID, overrideID uint64) error
}

type escalationPolicyAPI interface {
	ListPolicies(ctx context.Context, teamID *uint64) ([]model.EscalationPolicy, error)
	GetPolicy(ctx context.Context, id uint64) (model.EscalationPolicy, error)
	CreatePolicy(ctx context.Context, actor service.AuthenticatedUser, req model.EscalationPolicyCreateRequest) (model.EscalationPolicy, error)
	UpdatePolicy(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.EscalationPolicyUpdateRequest) (model.EscalationPolicy, error)
	DeletePolicy(ctx context.Context, actor service.AuthenticatedUser, id uint64) error
}

var (
	createOncallScheduleAllowedFields = map[string][]string{
		"teamId":            nil,
		"name":              nil,
		"timezone":          nil,
		"rotationStartDate": nil,
		"handoffTime":       nil,
		"shiftLengthDays":   nil,
		"active":            nil,
		"memberUserIds":     nil,
	}
	updateOncallScheduleAllowedFields = map[string][]string{
		"name":              nil,
		"timezone":          nil,
		"rotationStartDate": nil,
		"handoffTime":       nil,
		"shiftLengthDays":   nil,
		"active":            nil,
		"memberUserIds":     nil,
	}
	createOncallOverrideAllowedFields = map[string][]string{
		"userId":   nil,
		"startsAt": nil,
		"endsAt":   nil,
		"reason":   nil,
	}
	createEscalationPolicyAllowedFields = map[string][]string{
		"teamId":            nil,
		"name":              nil,
		"repeatCount":       nil,
		"isDefault":         nil,
		"active":            nil,
		"fallbackWebhookId": nil,
		"steps":             nil,
	}
	updateEscalationPolicyAllowedFields = map[string][]string{
		"name":              nil,
		"repeatCount":       nil,
		"isDefault":         nil,
		"active":            nil,
		"fallbackWebhookId": nil,
		"steps":             nil,
	}
)

func handleListOncallSchedules(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		teamID, err := parseOptionalTeamIDQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := svc.ListSchedules(r.Context(), teamID)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.OncallScheduleListResponse{Items: items})
	}
}

func handleGetOncallSchedule(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetSchedule(r.Context(), id)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateOncallSchedule(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.OncallScheduleCreateRequest
		if err := decodeStrictUserAdminBody(r, false, createOncallScheduleAllowedFields, &req,
			nullScalarField{"teamId", "integer"},
			nullScalarField{"name", "string"},
			nullScalarField{"timezone", "string"},
			nullScalarField{"rotationStartDate", "string"},
			nullScalarField{"handoffTime", "string"},
			nullScalarField{"shiftLengthDays", "integer"},
			nullScalarField{"active", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreateSchedule(r.Context(), actor, req)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateOncallSchedule(svc oncallAPI) http.HandlerFunc {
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
		var req model.OncallScheduleUpdateRequest
		if err := decodeStrictUserAdminBody(r, false, updateOncallScheduleAllowedFields, &req,
			nullScalarField{"name", "string"},
			nullScalarField{"timezone", "string"},
			nullScalarField{"rotationStartDate", "string"},
			nullScalarField{"handoffTime", "string"},
			nullScalarField{"shiftLengthDays", "integer"},
			nullScalarField{"active", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.UpdateSchedule(r.Context(), actor, id, req)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteOncallSchedule(svc oncallAPI) http.HandlerFunc {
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
		if err := svc.DeleteSchedule(r.Context(), actor, id); err != nil {
			writeOncallError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleGetOncallCurrent(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		var at *time.Time
		for key, vals := range values {
			if key != "at" {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
			parsed, pErr := parseSingleRFC3339Param("at", vals)
			if pErr != nil {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", pErr.Error())
				return
			}
			at = &parsed
		}
		resp, err := svc.GetCurrent(r.Context(), id, at)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetOncallTimeline(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid query parameters")
			return
		}
		var from, to *time.Time
		for key, vals := range values {
			switch key {
			case "from":
				parsed, pErr := parseSingleRFC3339Param("from", vals)
				if pErr != nil {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", pErr.Error())
					return
				}
				from = &parsed
			case "to":
				parsed, pErr := parseSingleRFC3339Param("to", vals)
				if pErr != nil {
					writeJSONError(w, http.StatusBadRequest, "validation_failed", pErr.Error())
					return
				}
				to = &parsed
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+key)
				return
			}
		}
		resp, err := svc.GetTimeline(r.Context(), id, from, to)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateOncallOverride(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		scheduleID, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.OncallOverrideCreateRequest
		if err := decodeStrictUserAdminBody(r, false, createOncallOverrideAllowedFields, &req,
			nullScalarField{"userId", "integer"},
			nullScalarField{"startsAt", "string"},
			nullScalarField{"endsAt", "string"},
			nullScalarField{"reason", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreateOverride(r.Context(), actor, scheduleID, req)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleDeleteOncallOverride(svc oncallAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		scheduleID, err := parseUint64IDParam(chi.URLParam(r, "id"), "schedule id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		overrideID, err := parseUint64IDParam(chi.URLParam(r, "overrideId"), "override id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeleteOverride(r.Context(), actor, scheduleID, overrideID); err != nil {
			writeOncallError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func handleListEscalationPolicies(svc escalationPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		teamID, err := parseOptionalTeamIDQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := svc.ListPolicies(r.Context(), teamID)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, model.EscalationPolicyListResponse{Items: items})
	}
}

func handleGetEscalationPolicy(svc escalationPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "policy id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.GetPolicy(r.Context(), id)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCreateEscalationPolicy(svc escalationPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.EscalationPolicyCreateRequest
		if err := decodeStrictUserAdminBody(r, false, createEscalationPolicyAllowedFields, &req,
			nullScalarField{"teamId", "integer"},
			nullScalarField{"name", "string"},
			nullScalarField{"repeatCount", "integer"},
			nullScalarField{"isDefault", "boolean"},
			nullScalarField{"active", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.CreatePolicy(r.Context(), actor, req)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleUpdateEscalationPolicy(svc escalationPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "policy id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		body, err := readStrictBody(r, userAdminMaxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectDuplicateJSONFields(body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		fields, err := strictJSONObjectFields(body, updateEscalationPolicyAllowedFields)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := rejectNullScalars(fields, "",
			nullScalarField{"name", "string"},
			nullScalarField{"repeatCount", "integer"},
			nullScalarField{"isDefault", "boolean"},
			nullScalarField{"active", "boolean"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.EscalationPolicyUpdateRequest
		if err := decodeJSON(bytes.NewReader(body), &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "invalid request payload")
			return
		}
		if _, ok := fields["fallbackWebhookId"]; ok {
			req.FallbackWebhookIDSet = true
		}
		updated, err := svc.UpdatePolicy(r.Context(), actor, id, req)
		if err != nil {
			writeOncallError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDeleteEscalationPolicy(svc escalationPolicyAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "policy id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if err := svc.DeletePolicy(r.Context(), actor, id); err != nil {
			writeOncallError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func parseOptionalTeamIDQuery(rawQuery string) (*uint64, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, errors.New("invalid query parameters")
	}
	var teamID *uint64
	for key, vals := range values {
		if key != "teamId" {
			return nil, errors.New("unsupported query parameter: " + key)
		}
		id, err := parseSingleUint64QueryParam("teamId", vals)
		if err != nil {
			return nil, err
		}
		teamID = &id
	}
	return teamID, nil
}

func parseSingleRFC3339Param(name string, vals []string) (time.Time, error) {
	if len(vals) != 1 || vals[0] == "" {
		return time.Time{}, errors.New(name + " must be a single RFC3339 timestamp")
	}
	t, err := time.Parse(time.RFC3339, vals[0])
	if err != nil {
		return time.Time{}, errors.New(name + " must be a valid RFC3339 timestamp with timezone")
	}
	return t.UTC(), nil
}

func writeOncallError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "operation not permitted for caller role or scope")
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrOncallScheduleNotFound):
		writeJSONError(w, http.StatusNotFound, "oncall_schedule_not_found", err.Error())
	case errors.Is(err, service.ErrOncallScheduleConflict):
		writeJSONError(w, http.StatusConflict, "oncall_schedule_conflict", err.Error())
	case errors.Is(err, service.ErrOncallScheduleInUse):
		writeJSONError(w, http.StatusConflict, "oncall_schedule_in_use", err.Error())
	case errors.Is(err, service.ErrOncallOverrideConflict):
		writeJSONError(w, http.StatusConflict, "oncall_override_conflict", err.Error())
	case errors.Is(err, service.ErrOncallOverrideNotFound):
		writeJSONError(w, http.StatusNotFound, "oncall_override_not_found", err.Error())
	case errors.Is(err, service.ErrEscalationPolicyNotFound):
		writeJSONError(w, http.StatusNotFound, "escalation_policy_not_found", err.Error())
	case errors.Is(err, service.ErrEscalationPolicyConflict):
		writeJSONError(w, http.StatusConflict, "escalation_policy_conflict", err.Error())
	case errors.Is(err, service.ErrEscalationPolicyInUse):
		writeJSONError(w, http.StatusConflict, "escalation_policy_in_use", err.Error())
	case errors.Is(err, service.ErrTeamNotFound):
		writeJSONError(w, http.StatusNotFound, "team_not_found", err.Error())
	case errors.Is(err, service.ErrTeamArchived):
		writeJSONError(w, http.StatusConflict, "team_archived", err.Error())
	case errors.Is(err, service.ErrWebhookNotFound):
		writeJSONError(w, http.StatusNotFound, "webhook_not_found", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
