package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type incidentForensicsAPI interface {
	GetIncidentForensics(ctx context.Context, actor *service.AuthenticatedUser, incidentID uint64, snapshotID *uint64) (model.IncidentForensicsResponse, error)
	CaptureManual(ctx context.Context, actor service.AuthenticatedUser, incidentID uint64) (model.IncidentForensicsCaptureResponse, error)
}

func handleGetDatabaseWorkload(svc dbDiagnosticsAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var actorPtr *service.AuthenticatedUser
		if actor, ok := actorFromContext(r.Context()); ok {
			actorPtr = &actor
		} else if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		resourceID, err := parseUint64IDParam(chi.URLParam(r, "id"), "database id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		query, err := parseDBWorkloadQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var resp model.DBWorkloadAttributionResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetWorkloadAttribution(ctx, actorPtr, resourceID, query)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeDBDiagnosticsError(w, fnErr)
			return
		}
		normalizeDBWorkloadResponse(&resp)
		writeJSON(w, http.StatusOK, resp)
	}
}

func parseDBWorkloadQuery(rawQuery string) (model.DBWorkloadQuery, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return model.DBWorkloadQuery{}, errors.New("invalid query parameters")
	}
	var q model.DBWorkloadQuery
	for key, vals := range values {
		if len(vals) != 1 {
			return q, errors.New(key + " must be a single value")
		}
		val := strings.TrimSpace(vals[0])
		switch key {
		case "window":
			q.Window = val
		case "from":
			if val == "" {
				return q, errors.New("from must be an RFC3339 timestamp")
			}
			ts, pErr := time.Parse(time.RFC3339, val)
			if pErr != nil {
				return q, errors.New("from must be an RFC3339 timestamp")
			}
			utc := ts.UTC()
			q.From = &utc
		case "to":
			if val == "" {
				return q, errors.New("to must be an RFC3339 timestamp")
			}
			ts, pErr := time.Parse(time.RFC3339, val)
			if pErr != nil {
				return q, errors.New("to must be an RFC3339 timestamp")
			}
			utc := ts.UTC()
			q.To = &utc
		case "op":
			q.Op = val
		case "metric":
			q.Metric = val
		case "table":
			q.Table = val
		case "limit":
			if val == "" {
				return q, errors.New("limit must be an integer between 1 and 50")
			}
			n, pErr := strconv.Atoi(val)
			if pErr != nil || n < 1 || n > model.MaxDBWorkloadLimit {
				return q, errors.New("limit must be an integer between 1 and 50")
			}
			q.Limit = n
		case "refresh":
			if val == "" {
				return q, errors.New("refresh must be a boolean")
			}
			b, pErr := strconv.ParseBool(val)
			if pErr != nil {
				return q, errors.New("refresh must be a boolean")
			}
			q.Refresh = b
		default:
			return q, errors.New("unsupported query parameter: " + key)
		}
	}
	return q, nil
}

func normalizeDBWorkloadResponse(resp *model.DBWorkloadAttributionResponse) {
	if resp.Series == nil {
		resp.Series = []model.DBWorkloadTableSeries{}
	}
	for i := range resp.Series {
		if resp.Series[i].Points == nil {
			resp.Series[i].Points = []model.DBWorkloadSeriesPoint{}
		}
	}
	if resp.ReplicationLagSeries == nil {
		resp.ReplicationLagSeries = []model.DBWorkloadReplicationLagPoint{}
	}
	if resp.TimelineMarkers == nil {
		resp.TimelineMarkers = []model.DBWorkloadTimelineMarker{}
	}
	if resp.Tables == nil {
		resp.Tables = []model.DBWorkloadTableSummary{}
	}
	for i := range resp.Tables {
		if resp.Tables[i].TopDigests == nil {
			resp.Tables[i].TopDigests = []model.DBWorkloadDigestItem{}
		}
		for j := range resp.Tables[i].TopDigests {
			if resp.Tables[i].TopDigests[j].ReadOnlyJoinedTables == nil {
				resp.Tables[i].TopDigests[j].ReadOnlyJoinedTables = []string{}
			}
		}
	}
	if resp.ReplicationLagCulprits == nil {
		resp.ReplicationLagCulprits = []model.DBWorkloadLagCulprit{}
	}
}

func handleGetIncidentForensics(svc incidentForensicsAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var actorPtr *service.AuthenticatedUser
		if actor, ok := actorFromContext(r.Context()); ok {
			actorPtr = &actor
		} else if _, _, ok := callerUserIDFromContext(r.Context()); !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		incidentID, err := parseUint64IDParam(chi.URLParam(r, "id"), "incident id")
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		snapshotID, err := parseIncidentForensicsQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		var resp model.IncidentForensicsResponse
		budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.GetIncidentForensics(ctx, actorPtr, incidentID, snapshotID)
			return callErr
		})
		if budgetErr != nil {
			writePersonalSREError(w, budgetErr)
			return
		}
		if fnErr != nil {
			writeIncidentForensicsError(w, fnErr)
			return
		}
		normalizeIncidentForensicsResponse(&resp)
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCaptureIncidentForensics(svc incidentForensicsAPI) http.HandlerFunc {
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
		var empty struct{}
		if err := decodeStrictUserAdminBody(r, true, emptyBodyAllowedFields, &empty); err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		resp, err := svc.CaptureManual(r.Context(), actor, incidentID)
		if err != nil {
			writeIncidentForensicsError(w, err)
			return
		}
		normalizeIncidentForensicsSnapshot(&resp.Snapshot)
		status := http.StatusCreated
		if resp.ReusedExisting {
			status = http.StatusOK
		}
		writeJSON(w, status, resp)
	}
}

func parseIncidentForensicsQuery(rawQuery string) (*uint64, error) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, errors.New("invalid query parameters")
	}
	var snapshotID *uint64
	for key, vals := range values {
		switch key {
		case "snapshotId":
			id, err := parseSingleUint64QueryParam("snapshotId", vals)
			if err != nil {
				return nil, err
			}
			snapshotID = &id
		default:
			return nil, errors.New("unsupported query parameter: " + key)
		}
	}
	return snapshotID, nil
}

func normalizeIncidentForensicsResponse(resp *model.IncidentForensicsResponse) {
	if resp.History == nil {
		resp.History = []model.IncidentForensicsHistoryItem{}
	}
	if resp.Latest != nil {
		normalizeIncidentForensicsSnapshot(resp.Latest)
	}
}

func normalizeIncidentForensicsSnapshot(s *model.IncidentForensicsSnapshot) {
	if s.RCAConclusions == nil {
		s.RCAConclusions = []model.ForensicsRCAConclusion{}
	}
	for i := range s.RCAConclusions {
		if s.RCAConclusions[i].Evidence == nil {
			s.RCAConclusions[i].Evidence = []model.ForensicsRCAEvidence{}
		}
	}
	if s.Snapshot.SessionStates == nil {
		s.Snapshot.SessionStates = []model.ForensicsSessionStateItem{}
	}
	if s.Snapshot.RootBlockers == nil {
		s.Snapshot.RootBlockers = []model.ForensicsRootBlocker{}
	}
	if s.Snapshot.LongTransactions == nil {
		s.Snapshot.LongTransactions = []model.ForensicsLongTransaction{}
	}
	if s.Snapshot.WriteStormTables == nil {
		s.Snapshot.WriteStormTables = []model.ForensicsWriteStormTable{}
	}
	if s.Snapshot.CorrelatedChanges == nil {
		s.Snapshot.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
	}
}

func writeIncidentForensicsError(w http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrForensicsSnapshotNotFound) {
		writeJSONError(w, http.StatusNotFound, "not_found", "forensics snapshot not found")
		return
	}
	writeIncidentError(w, err)
}
