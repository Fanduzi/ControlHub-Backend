package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	dataExportCreateMaxBodyBytes   = 128 * 1024 // allows up to 64 KiB SQL + reason metadata
	dataExportDecisionMaxBodyBytes = 8 * 1024
)

type dataExportAPI interface {
	Submit(ctx context.Context, actor service.AuthenticatedUser, req model.DataExportCreateRequest) (model.DataExportTicket, error)
	List(ctx context.Context, actor service.AuthenticatedUser, q model.DataExportListQuery) (model.DataExportListResponse, error)
	GetByID(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportTicket, error)
	Approve(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportApproveRequest) (model.DataExportTicket, error)
	Reject(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error)
	Cancel(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error)
	Revoke(ctx context.Context, actor service.AuthenticatedUser, id uint64, req model.DataExportDecisionRequest) (model.DataExportTicket, error)
	Download(ctx context.Context, actor service.AuthenticatedUser, id uint64) (model.DataExportDownloadPayload, error)
}

var (
	createDataExportAllowedFields = map[string][]string{
		"targetResourceId": nil,
		"databaseName":     nil,
		"schemaName":       nil,
		"statement":        nil,
		"format":           nil,
		"maxRows":          nil,
		"ttlHours":         nil,
		"maxDownloads":     nil,
		"reason":           nil,
	}
	approveDataExportAllowedFields = map[string][]string{
		"expectedSpecSha256":    nil,
		"expectedStageOrder":    nil,
		"expectedWorkflowRound": nil,
		"note":                  nil,
		"totpCode":              nil,
	}
	decisionDataExportAllowedFields = map[string][]string{
		"expectedStageOrder":    nil,
		"expectedWorkflowRound": nil,
		"note":                  nil,
	}
)

func registerDataExportRoutes(router *chi.Mux, deps Dependencies, emitter service.AuthAuditEmitter) {
	if deps.DataExportService == nil {
		return
	}
	router.Group(func(r chi.Router) {
		r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
		r.Get("/data-exports", handleListDataExports(deps.DataExportService))
		r.Get("/data-exports/{id}", handleGetDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Post("/data-exports", handleCreateDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Post("/data-exports/{id}/cancel", handleCancelDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Post("/data-exports/{id}/revoke", handleRevokeDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Get("/data-exports/{id}/download", handleDownloadDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Post("/data-exports/{id}/approve", handleApproveDataExport(deps.DataExportService))
		r.With(requireNonViewerActor(emitter)).Post("/data-exports/{id}/reject", handleRejectDataExport(deps.DataExportService))
	})
}

func handleListDataExports(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		q, err := parseDataExportListQuery(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		res, err := svc.List(r.Context(), actor, q)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		if res.Items == nil {
			res.Items = []model.DataExportTicket{}
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func handleCreateDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.DataExportCreateRequest
		if err := decodeStrictDataExportBody(r, dataExportCreateMaxBodyBytes, false, createDataExportAllowedFields, &req,
			nullScalarField{"targetResourceId", "integer"},
			nullScalarField{"databaseName", "string"},
			nullScalarField{"schemaName", "string"},
			nullScalarField{"statement", "string"},
			nullScalarField{"format", "string"},
			nullScalarField{"maxRows", "integer"},
			nullScalarField{"ttlHours", "integer"},
			nullScalarField{"maxDownloads", "integer"},
			nullScalarField{"reason", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		created, err := svc.Submit(r.Context(), actor, req)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleGetDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		ticket, err := svc.GetByID(r.Context(), actor, id)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ticket)
	}
}

func handleApproveDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DataExportApproveRequest
		if err := decodeStrictDataExportBody(r, dataExportDecisionMaxBodyBytes, false, approveDataExportAllowedFields, &req,
			nullScalarField{"expectedSpecSha256", "string"},
			nullScalarField{"expectedStageOrder", "integer"},
			nullScalarField{"expectedWorkflowRound", "integer"},
			nullScalarField{"note", "string"},
			nullScalarField{"totpCode", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Approve(r.Context(), actor, id, req)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRejectDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DataExportDecisionRequest
		if err := decodeStrictDataExportBody(r, dataExportDecisionMaxBodyBytes, true, decisionDataExportAllowedFields, &req,
			nullScalarField{"expectedStageOrder", "integer"},
			nullScalarField{"expectedWorkflowRound", "integer"},
			nullScalarField{"note", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Reject(r.Context(), actor, id, req)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleCancelDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DataExportDecisionRequest
		if err := decodeStrictDataExportBody(r, dataExportDecisionMaxBodyBytes, true, decisionDataExportAllowedFields, &req,
			nullScalarField{"note", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Cancel(r.Context(), actor, id, req)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRevokeDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.DataExportDecisionRequest
		if err := decodeStrictDataExportBody(r, dataExportDecisionMaxBodyBytes, true, decisionDataExportAllowedFields, &req,
			nullScalarField{"note", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Revoke(r.Context(), actor, id, req)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleDownloadDataExport(svc dataExportAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parsePositiveDataExportID(chi.URLParam(r, "id"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		payload, err := svc.Download(r.Context(), actor, id)
		if err != nil {
			writeDataExportError(w, err)
			return
		}
		filename := payload.Filename
		if filename == "" {
			filename = fmt.Sprintf("controlhub-export-%d.zip", id)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		if payload.Ticket.ArtifactSHA256 != "" {
			w.Header().Set("X-ControlHub-Export-SHA256", payload.Ticket.ArtifactSHA256)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload.ZipBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload.ZipBytes)
	}
}

func parsePositiveDataExportID(raw string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("export id must be a positive integer")
	}
	return id, nil
}

func parseDataExportListQuery(r *http.Request) (model.DataExportListQuery, error) {
	q := r.URL.Query()
	out := model.DataExportListQuery{
		Page:     model.DefaultPage,
		PageSize: model.DefaultPageSize,
	}
	if vals, present := q["status"]; present {
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return model.DataExportListQuery{}, errors.New("status must be a valid data export status")
		}
		status := strings.TrimSpace(vals[0])
		if !model.IsValidDataExportStatus(status) {
			return model.DataExportListQuery{}, errors.New("status must be a valid data export status")
		}
		out.Status = status
	}
	if vals, present := q["targetResourceId"]; present {
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return model.DataExportListQuery{}, errors.New("targetResourceId must be a positive integer")
		}
		tid, err := strconv.ParseUint(strings.TrimSpace(vals[0]), 10, 64)
		if err != nil || tid == 0 {
			return model.DataExportListQuery{}, errors.New("targetResourceId must be a positive integer")
		}
		out.TargetResourceID = tid
	}
	if vals, present := q["mine"]; present {
		if len(vals) != 1 {
			return model.DataExportListQuery{}, errors.New("mine must be true or false")
		}
		switch strings.ToLower(strings.TrimSpace(vals[0])) {
		case "true", "1":
			out.MineOnly = true
		case "false", "0":
			out.MineOnly = false
		default:
			return model.DataExportListQuery{}, errors.New("mine must be true or false")
		}
	}
	if vals, present := q["page"]; present {
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return model.DataExportListQuery{}, errors.New("page must be between 1 and 100000")
		}
		p, err := strconv.Atoi(strings.TrimSpace(vals[0]))
		if err != nil || p < 1 || p > 100000 {
			return model.DataExportListQuery{}, errors.New("page must be between 1 and 100000")
		}
		out.Page = p
	}
	if vals, present := q["pageSize"]; present {
		if len(vals) != 1 || strings.TrimSpace(vals[0]) == "" {
			return model.DataExportListQuery{}, errors.New("pageSize must be between 1 and 100")
		}
		ps, err := strconv.Atoi(strings.TrimSpace(vals[0]))
		if err != nil || ps < 1 || ps > 100 {
			return model.DataExportListQuery{}, errors.New("pageSize must be between 1 and 100")
		}
		out.PageSize = ps
	}
	return out, nil
}

func decodeStrictDataExportBody(r *http.Request, maxBytes int64, allowEmpty bool, allowed map[string][]string, target any, scalars ...nullScalarField) error {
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

func writeDataExportError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed), errors.Is(err, service.ErrQueryValidationFailed), errors.Is(err, service.ErrQueryResultTooLarge):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrInvalidMFACode):
		writeJSONError(w, http.StatusUnauthorized, "invalid_mfa_code", "invalid or expired TOTP verification code")
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", "MFA enrollment is required to access production data exports")
	case errors.Is(err, service.ErrDataExportStepUpRequired):
		writeJSONError(w, http.StatusForbidden, "data_export_step_up_required", err.Error())
	case errors.Is(err, service.ErrDataExportSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "data_export_self_approval_forbidden", err.Error())
	case errors.Is(err, service.ErrQueryDisclosureBlocked):
		writeDisclosureBlockedError(w, err)
	case errors.Is(err, service.ErrQueryNotAllowed):
		writeJSONError(w, http.StatusForbidden, "query_not_allowed", err.Error())
	case errors.Is(err, service.ErrQueryCredentialForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", "insufficient permissions for this data export operation")
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrDataExportNotFound):
		writeJSONError(w, http.StatusNotFound, "data_export_not_found", err.Error())
	case errors.Is(err, service.ErrDataExportConflict):
		writeJSONError(w, http.StatusConflict, "data_export_conflict", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	case errors.Is(err, service.ErrDataExportTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "data_export_too_large", err.Error())
	case errors.Is(err, service.ErrQueryTimeout):
		writeJSONError(w, http.StatusGatewayTimeout, "query_timeout", err.Error())
	case errors.Is(err, service.ErrQueryBackendFailure), errors.Is(err, service.ErrQueryDisclosureBackendFailure):
		writeJSONError(w, http.StatusBadGateway, "query_backend_error", "target database or governance check failed")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
