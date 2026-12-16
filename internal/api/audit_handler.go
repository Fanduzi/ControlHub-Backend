// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func isAdminHumanAuditReader(ctx context.Context) bool {
	if _, isMachine := machinePrincipalFromContext(ctx); isMachine {
		return false
	}
	actor, ok := actorUserFromContext(ctx)
	return ok && actor.ID > 0 && actor.Role == "admin"
}

func projectAuditEventsForCaller(ctx context.Context, items []model.AuditEvent) []model.AuditEvent {
	if len(items) == 0 || isAdminHumanAuditReader(ctx) {
		return items
	}
	out := make([]model.AuditEvent, len(items))
	for i := range items {
		out[i] = items[i]
		out[i].ActorEmail = nil
	}
	return out
}

func handleListAuditEvents(auditService *service.AuditService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query, err := parseAuditListQuery(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, pageInfo, err := auditService.List(r.Context(), query)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items    []model.AuditEvent `json:"items"`
			PageInfo *model.PageInfo    `json:"pageInfo"`
		}{Items: projectAuditEventsForCaller(r.Context(), items), PageInfo: pageInfo})
	}
}

func handleListResourceAuditEvents(auditService *service.AuditService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "resource id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		items, err := auditService.ListByResourceIDContext(r.Context(), id)
		if err != nil {
			if errors.Is(err, service.ErrResourceNotFound) {
				writeServiceError(w, err)
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		writeJSON(w, http.StatusOK, struct {
			Items []model.AuditEvent `json:"items"`
		}{Items: projectAuditEventsForCaller(r.Context(), items)})
	}
}

func handleExportAuditEvents(auditService *service.AuditService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actorID, ok := actorUserIDFromContext(r.Context())
		if !ok || actorID == 0 {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", controlledUnauthorizedMessage)
			return
		}
		query, err := parseAuditExportQuery(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		result, err := auditService.Export(r.Context(), actorID, query)
		if err != nil {
			if errors.Is(err, service.ErrValidationFailed) {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
				return
			}
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}

		dateTag := result.ExportedAt.UTC().Format("20060102")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-ControlHub-Audit-Export-Count", strconv.Itoa(result.ExportedCount))
		w.Header().Set("X-ControlHub-Audit-Export-Total", strconv.Itoa(result.TotalMatched))
		w.Header().Set("X-ControlHub-Audit-Export-Truncated", strconv.FormatBool(result.Truncated))

		if result.Format == model.AuditExportFormatJSON {
			payload, err := json.Marshal(result)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="controlhub-audit-events-%s.json"`, dateTag))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}

		csvBytes, err := service.RenderAuditExportCSV(result.Items)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="controlhub-audit-events-%s.csv"`, dateTag))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(csvBytes)
	}
}

func parseAuditExportQuery(r *http.Request) (model.AuditExportQuery, error) {
	q := r.URL.Query()
	base, err := parseAuditFilterQuery(r)
	if err != nil {
		return model.AuditExportQuery{}, err
	}

	format := model.AuditExportFormatCSV
	if values, ok := q["format"]; ok {
		if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
			return model.AuditExportQuery{}, fmt.Errorf("format must be csv or json")
		}
		switch strings.ToLower(strings.TrimSpace(values[0])) {
		case string(model.AuditExportFormatCSV):
			format = model.AuditExportFormatCSV
		case string(model.AuditExportFormatJSON):
			format = model.AuditExportFormatJSON
		default:
			return model.AuditExportQuery{}, fmt.Errorf("format must be csv or json")
		}
	}

	limit := model.DefaultAuditExportLimit
	if values, ok := q["limit"]; ok {
		if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
			return model.AuditExportQuery{}, fmt.Errorf("limit must be between 1 and %d", model.MaxAuditExportLimit)
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(values[0]))
		if err != nil || parsed < 1 || parsed > model.MaxAuditExportLimit {
			return model.AuditExportQuery{}, fmt.Errorf("limit must be between 1 and %d", model.MaxAuditExportLimit)
		}
		limit = parsed
	}

	return model.AuditExportQuery{
		TargetResourceID: base.TargetResourceID,
		EnvironmentID:    base.EnvironmentID,
		EventTypes:       base.EventTypes,
		Results:          base.Results,
		Query:            base.Query,
		Format:           format,
		Limit:            limit,
	}, nil
}

func parseAuditListQuery(r *http.Request) (model.AuditListQuery, error) {
	query, err := parseAuditFilterQuery(r)
	if err != nil {
		return model.AuditListQuery{}, err
	}
	q := r.URL.Query()
	query.Page, query.PageSize = model.NormalizePagination(
		parseIntDefault(q.Get("page"), model.DefaultPage),
		parseIntDefault(q.Get("pageSize"), model.DefaultPageSize),
	)
	return query, nil
}

func parseAuditFilterQuery(r *http.Request) (model.AuditListQuery, error) {
	q := r.URL.Query()
	query := model.AuditListQuery{
		EventTypes: model.DedupStrings(q["eventType"]),
		Results:    model.DedupStrings(q["result"]),
		Query:      strings.TrimSpace(q.Get("q")),
	}
	if values, ok := q["targetResourceId"]; ok {
		if len(values) == 0 {
			return model.AuditListQuery{}, fmt.Errorf("targetResourceId must be a positive integer")
		}
		var err error
		query.TargetResourceID, err = parseOptionalUint64QueryValue(values[0], "targetResourceId")
		if err != nil {
			return model.AuditListQuery{}, err
		}
	}
	if values, ok := q["environmentId"]; ok {
		if len(values) == 0 {
			return model.AuditListQuery{}, fmt.Errorf("environmentId must be a positive integer")
		}
		var err error
		query.EnvironmentID, err = parseOptionalUint64QueryValue(values[0], "environmentId")
		if err != nil {
			return model.AuditListQuery{}, err
		}
	}
	return query, nil
}

func parseOptionalUint64QueryValue(raw, name string) (*uint64, error) {
	if raw == "" {
		return nil, fmt.Errorf("%s must be a positive integer", name)
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return nil, fmt.Errorf("%s must be a positive integer", name)
	}
	return &id, nil
}
