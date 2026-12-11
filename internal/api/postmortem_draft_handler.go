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

const postmortemDraftMaxBodyBytes = 80 * 1024

type postmortemDraftAPI interface {
	Get(ctx context.Context, ownerUserID, incidentID uint64) (model.PostmortemDraft, error)
	Upsert(ctx context.Context, ownerUserID uint64, machinePrincipalID *uint64, incidentID uint64, req model.PostmortemDraftUpsertRequest) (model.PostmortemDraft, error)
	Delete(ctx context.Context, ownerUserID uint64, machinePrincipalID *uint64, incidentID uint64) error
	Promote(ctx context.Context, actor service.AuthenticatedUser, incidentID uint64) (model.PostmortemDraftPromoteResponse, error)
}

var postmortemDraftAllowedFields = map[string][]string{
	"summary":     nil,
	"rootCause":   nil,
	"actionItems": nil,
	"evidence":    nil,
}

func handleGetPostmortemDraft(svc postmortemDraftAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ownerID, _, ok := callerUserIDFromContext(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var draft model.PostmortemDraft
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			draft, callErr = svc.Get(ctx, ownerID, incidentID)
			return callErr
		}); err != nil {
			writePostmortemDraftError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, draft)
	}
}

func handleUpsertPostmortemDraft(svc postmortemDraftAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ownerID, machine, ok := callerUserIDFromContext(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var req model.PostmortemDraftUpsertRequest
		if err := decodeStrictPostmortemDraftBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var machineID *uint64
		if machine != nil {
			id := machine.ID
			machineID = &id
		}
		var draft model.PostmortemDraft
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			draft, callErr = svc.Upsert(ctx, ownerID, machineID, incidentID, req)
			return callErr
		}); err != nil {
			writePostmortemDraftError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, draft)
	}
}

func handleDeletePostmortemDraft(svc postmortemDraftAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ownerID, machine, ok := callerUserIDFromContext(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		var machineID *uint64
		if machine != nil {
			id := machine.ID
			machineID = &id
		}
		if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
			return svc.Delete(ctx, ownerID, machineID, incidentID)
		}); err != nil {
			writePostmortemDraftError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handlePromotePostmortemDraft is exclusively a human operator action (ADR-3).
func handlePromotePostmortemDraft(svc postmortemDraftAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.Promote(r.Context(), actor, incidentID)
		if err != nil {
			writePostmortemDraftError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func decodeStrictPostmortemDraftBody(r *http.Request, target *model.PostmortemDraftUpsertRequest) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, postmortemDraftMaxBodyBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > postmortemDraftMaxBodyBytes {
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
	fields, err := strictJSONObjectFields(body, postmortemDraftAllowedFields)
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

func writePostmortemDraftError(w http.ResponseWriter, err error) {
	if writePersonalSREError(w, err) {
		return
	}
	switch {
	case errors.Is(err, service.ErrPostmortemDraftNotFound):
		writeJSONError(w, http.StatusNotFound, "postmortem_draft_not_found", "postmortem draft not found")
	case errors.Is(err, service.ErrPostmortemDraftAlreadyPromoted):
		writeJSONError(w, http.StatusConflict, "postmortem_draft_already_promoted", err.Error())
	default:
		writeIncidentError(w, err)
	}
}
