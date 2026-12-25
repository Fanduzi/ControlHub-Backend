// Package api provides HTTP handlers for controlled query access and export approval workflows.
package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const queryAccessRequestMaxBodyBytes = 8192

type queryAccessRequestAPI interface {
	Submit(ctx context.Context, caller service.AuthenticatedUser, input model.QueryAccessRequestCreateInput) (model.QueryAccessRequest, error)
	List(ctx context.Context, caller service.AuthenticatedUser, filter model.QueryAccessRequestListFilter) ([]model.QueryAccessRequest, error)
	Get(ctx context.Context, caller service.AuthenticatedUser, id uint64) (model.QueryAccessRequest, error)
	Cancel(ctx context.Context, caller service.AuthenticatedUser, id uint64) (model.QueryAccessRequest, error)
	Approve(ctx context.Context, caller service.AuthenticatedUser, id uint64, input model.QueryAccessRequestApproveInput) (model.QueryAccessRequest, error)
	Reject(ctx context.Context, caller service.AuthenticatedUser, id uint64, input model.QueryAccessRequestRejectInput) (model.QueryAccessRequest, error)
	Revoke(ctx context.Context, caller service.AuthenticatedUser, id uint64, input model.QueryAccessRequestRevokeInput) (model.QueryAccessRequest, error)
	ApplyActiveGrants(ctx context.Context, items []model.QueryTarget, callerUserID uint64)
}

var (
	createQueryAccessAllowedFields = map[string][]string{
		"kind":                     nil,
		"targetResourceId":         nil,
		"databaseName":             nil,
		"schemaName":               nil,
		"objectName":               nil,
		"columnName":               nil,
		"reason":                   nil,
		"requestedDurationMinutes": nil,
	}
	cancelQueryAccessAllowedFields  = map[string][]string{}
	approveQueryAccessAllowedFields = map[string][]string{
		"approvedDurationMinutes": nil,
		"decisionNote":            nil,
		"expectedStageOrder":      nil,
		"expectedWorkflowRound":   nil,
	}
	rejectQueryAccessAllowedFields = map[string][]string{
		"decisionNote":          nil,
		"expectedStageOrder":    nil,
		"expectedWorkflowRound": nil,
	}
	revokeQueryAccessAllowedFields = map[string][]string{
		"decisionNote": nil,
	}
)

func handleCreateQueryAccessRequest(svc queryAccessRequestAPI, budget ...service.PersonalQueryBudget) http.HandlerFunc {
	var personalBudget service.PersonalQueryBudget
	if len(budget) > 0 {
		personalBudget = budget[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var caller service.AuthenticatedUser
		var ok bool
		if machine, isMachine := machinePrincipalFromContext(r.Context()); isMachine {
			if machine.PersonalOwnerID == 0 {
				writeMachineCredentialError(w, service.ErrMachineScopeDenied)
				return
			}
			caller = service.AuthenticatedUser{ID: machine.PersonalOwnerID, Role: "editor"}
			ok = true
		} else {
			caller, ok = activeQueryCallerFromContext(r.Context())
		}
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		var req model.QueryAccessRequestCreateInput
		if err := decodeStrictQueryAccessBody(r, false, createQueryAccessAllowedFields, &req,
			nullScalarField{"kind", "string"},
			nullScalarField{"targetResourceId", "integer"},
			nullScalarField{"databaseName", "string"},
			nullScalarField{"schemaName", "string"},
			nullScalarField{"objectName", "string"},
			nullScalarField{"columnName", "string"},
			nullScalarField{"reason", "string"},
			nullScalarField{"requestedDurationMinutes", "integer"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var created model.QueryAccessRequest
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), personalBudget, func(ctx context.Context) error {
			var callErr error
			created, callErr = svc.Submit(ctx, caller, req)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeQueryAccessRequestError(w, budgetErr)
			return
		} else if fnErr != nil {
			if errors.Is(fnErr, service.ErrMachineScopeDenied) || errors.Is(fnErr, service.ErrMFAEnrollmentRequired) {
				writePersonalSREError(w, fnErr)
				return
			}
			writeQueryAccessRequestError(w, fnErr)
			return
		}
		writeJSON(w, http.StatusCreated, created)
	}
}

func handleListQueryAccessRequests(svc queryAccessRequestAPI, budget ...service.PersonalQueryBudget) http.HandlerFunc {
	var personalBudget service.PersonalQueryBudget
	if len(budget) > 0 {
		personalBudget = budget[0]
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var caller service.AuthenticatedUser
		var ok bool
		if machine, isMachine := machinePrincipalFromContext(r.Context()); isMachine {
			if machine.PersonalOwnerID == 0 {
				writeMachineCredentialError(w, service.ErrMachineScopeDenied)
				return
			}
			caller = service.AuthenticatedUser{ID: machine.PersonalOwnerID, Role: "editor"}
			ok = true
		} else {
			caller, ok = activeQueryCallerFromContext(r.Context())
		}
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		filter, err := parseQueryAccessRequestListFilter(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var items []model.QueryAccessRequest
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), personalBudget, func(ctx context.Context) error {
			var callErr error
			items, callErr = svc.List(ctx, caller, filter)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeQueryAccessRequestError(w, budgetErr)
			return
		} else if fnErr != nil {
			if errors.Is(fnErr, service.ErrMachineScopeDenied) || errors.Is(fnErr, service.ErrMFAEnrollmentRequired) {
				writePersonalSREError(w, fnErr)
				return
			}
			writeQueryAccessRequestError(w, fnErr)
			return
		}
		if items == nil {
			items = []model.QueryAccessRequest{}
		}
		writeJSON(w, http.StatusOK, model.QueryAccessRequestListResponse{Items: items})
	}
}

func handleGetQueryAccessRequest(svc queryAccessRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "request id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		item, err := svc.Get(r.Context(), caller, id)
		if err != nil {
			writeQueryAccessRequestError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
	}
}

func handleCancelQueryAccessRequest(svc queryAccessRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "request id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var empty struct{}
		if err := decodeStrictQueryAccessBody(r, true, cancelQueryAccessAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Cancel(r.Context(), caller, id)
		if err != nil {
			writeQueryAccessRequestError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleApproveQueryAccessRequest(svc queryAccessRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "request id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.QueryAccessRequestApproveInput
		if err := decodeStrictQueryAccessBody(r, true, approveQueryAccessAllowedFields, &req,
			nullScalarField{"approvedDurationMinutes", "integer"},
			nullScalarField{"decisionNote", "string"},
			nullScalarField{"expectedStageOrder", "integer"},
			nullScalarField{"expectedWorkflowRound", "integer"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Approve(r.Context(), caller, id, req)
		if err != nil {
			writeQueryAccessRequestError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRejectQueryAccessRequest(svc queryAccessRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "request id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.QueryAccessRequestRejectInput
		if err := decodeStrictQueryAccessBody(r, false, rejectQueryAccessAllowedFields, &req,
			nullScalarField{"decisionNote", "string"},
			nullScalarField{"expectedStageOrder", "integer"},
			nullScalarField{"expectedWorkflowRound", "integer"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Reject(r.Context(), caller, id, req)
		if err != nil {
			writeQueryAccessRequestError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func handleRevokeQueryAccessRequest(svc queryAccessRequestAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller, ok := activeQueryCallerFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		id, err := parseUint64IDParam(chi.URLParam(r, "id"), "request id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.QueryAccessRequestRevokeInput
		if err := decodeStrictQueryAccessBody(r, true, revokeQueryAccessAllowedFields, &req,
			nullScalarField{"decisionNote", "string"},
		); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		updated, err := svc.Revoke(r.Context(), caller, id, req)
		if err != nil {
			writeQueryAccessRequestError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func parseQueryAccessRequestListFilter(r *http.Request) (model.QueryAccessRequestListFilter, error) {
	q := r.URL.Query()
	var filter model.QueryAccessRequestListFilter

	if raw, present := q["scope"]; present {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("scope parameter must be a single non-empty value")
		}
		filter.Scope = raw[0]
	}
	if raw, present := q["status"]; present {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("status parameter must be a single non-empty value")
		}
		filter.Status = raw[0]
	}
	if raw, present := q["kind"]; present {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("kind parameter must be a single non-empty value")
		}
		filter.Kind = model.QueryAccessRequestKind(raw[0])
	}
	if raw, present := q["targetResourceId"]; present {
		if len(raw) != 1 || raw[0] == "" {
			return filter, errors.New("targetResourceId parameter must be a single non-empty value")
		}
		id, err := strconv.ParseUint(raw[0], 10, 64)
		if err != nil || id == 0 {
			return filter, fmt.Errorf("targetResourceId must be a positive integer")
		}
		filter.TargetResourceID = &id
	}
	return filter, nil
}

func decodeStrictQueryAccessBody(r *http.Request, allowEmpty bool, allowed map[string][]string, target any, scalars ...nullScalarField) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return errors.New("request body is required")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, queryAccessRequestMaxBodyBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > queryAccessRequestMaxBodyBytes {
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

func writeQueryAccessRequestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrValidationFailed):
		writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
	case errors.Is(err, service.ErrQueryAccessSelfApprovalForbidden):
		writeJSONError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, service.ErrMFAEnrollmentRequired):
		writeJSONError(w, http.StatusForbidden, "mfa_enrollment_required", service.ErrMFAEnrollmentRequired.Error())
	case errors.Is(err, service.ErrMachineScopeDenied):
		writeJSONError(w, http.StatusForbidden, "machine_scope_denied", err.Error())
	case errors.Is(err, service.ErrQueryAccessForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, service.ErrQueryTargetNotFound):
		writeJSONError(w, http.StatusNotFound, "query_target_not_found", err.Error())
	case errors.Is(err, service.ErrQueryAccessRequestNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, service.ErrQueryAccessRequestConflict):
		writeJSONError(w, http.StatusConflict, "resource_conflict", err.Error())
	case errors.Is(err, service.ErrChangeSpecChanged):
		writeJSONError(w, http.StatusConflict, "change_spec_changed", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
	}
}
