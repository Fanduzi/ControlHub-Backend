package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type personalTableSchemaAPI interface {
	DescribePersonalTable(context.Context, model.QueryExecutionIdentity, uint64, model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error)
	BrowseDisclosureCatalog(context.Context, service.AuthenticatedUser, uint64, model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error)
}

func handlePersonalTableSchema(svc personalTableSchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		identity, ok := queryExecutionIdentityFromContext(r.Context())
		if !ok || identity.Kind != model.QueryExecutionActorMachine || identity.PersonalOwnerID == 0 {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		target, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		q, err := parsePersonalSchemaParams(r.URL.RawQuery)
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		data, err := svc.DescribePersonalTable(r.Context(), identity, target, q)
		if err != nil {
			if errors.Is(err, service.ErrQueryObjectNotFound) {
				writeQuerySchemaError(w, err)
			} else {
				writeQueryExecutionError(w, err)
			}
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, data)
	}
}

func handleDisclosureCatalog(svc personalTableSchemaAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeQueryExecutionError(w, service.ErrQueryNotAllowed)
			return
		}
		target, err := parseUint64IDParam(chi.URLParam(r, "id"), "target id")
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		q, err := parsePersonalSchemaParams(r.URL.RawQuery)
		if err != nil {
			writeQueryExecutionError(w, service.ErrQueryValidationFailed)
			return
		}
		data, err := svc.BrowseDisclosureCatalog(r.Context(), actor, target, q)
		if errors.Is(err, service.ErrQueryObjectNotFound) {
			writeQuerySchemaError(w, err)
			return
		}
		if err != nil {
			writeQueryExecutionError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, data)
	}
}

func parsePersonalSchemaParams(raw string) (model.PersonalTableSchemaQuery, error) {
	var q model.PersonalTableSchemaQuery
	params, err := url.ParseQuery(raw)
	if err != nil {
		return q, err
	}
	for key, vals := range params {
		if len(vals) != 1 || vals[0] == "" {
			return q, service.ErrQueryValidationFailed
		}
		switch key {
		case "database":
			q.Database = vals[0]
		case "table":
			q.Table = vals[0]
		case "page":
			q.Page, err = strconv.Atoi(vals[0])
			if err != nil || q.Page < 1 {
				return q, service.ErrQueryValidationFailed
			}
		default:
			return q, service.ErrQueryValidationFailed
		}
	}
	return q, q.Validate()
}
