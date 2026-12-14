package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type mcpGovernanceAPI interface {
	CreateSQLDraft(ctx context.Context, actor service.AuthenticatedUser, req model.ChangeSQLDraftCreateRequest) (model.ChangeSQLDraftCreateResponse, error)
	ExplainDisclosure(ctx context.Context, actor service.AuthenticatedUser, targetResourceID uint64, databaseName, schemaName, tableName string) (model.DisclosureExplainResponse, error)
}

var allPersonalMCPScopes = []model.MachineScope{
	model.MachineScopeInventoryRead,
	model.MachineScopeRelationsRead,
	model.MachineScopeGovernedSelect,
	model.MachineScopeInvestigationsRead,
	model.MachineScopeInvestigationsDraft,
	model.MachineScopeOpsRead,
	model.MachineScopePostmortemDraft,
	model.MachineScopeSQLChangeDraft,
	model.MachineScopeQueryAccessRequest,
}

func resolveHumanOrPersonalActor(ctx context.Context) (service.AuthenticatedUser, bool) {
	if machine, ok := machinePrincipalFromContext(ctx); ok {
		if machine.PersonalOwnerID == 0 || strings.EqualFold(strings.TrimSpace(machine.OwnerRole), "viewer") {
			return service.AuthenticatedUser{}, false
		}
		return service.AuthenticatedUser{
			ID:   machine.PersonalOwnerID,
			Role: "editor",
		}, true
	}
	return actorFromContext(ctx)
}

type mcpGovernedMetricsRecorder interface {
	RecordMCPGovernedAction(action, outcome string)
}

type mcpStatusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *mcpStatusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *mcpStatusCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// observePersonalMCPAction records zero-DB-scrape bounded counters on
// controlhub_mcp_governed_actions_total strictly when a request authenticates
// with a chmp_ machine token (human console traffic is excluded).
func observePersonalMCPAction(rec mcpGovernedMetricsRecorder, action string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if rec == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader, hasSingle := singleAuthorizationHeader(r)
			if !hasSingle || !strings.HasPrefix(authHeader, "Bearer chmp_") {
				next.ServeHTTP(w, r)
				return
			}
			cw := &mcpStatusCaptureWriter{ResponseWriter: w}
			next.ServeHTTP(cw, r)
			code := cw.status
			if code == 0 {
				code = http.StatusOK
			}
			switch {
			case code >= 200 && code < 300:
				rec.RecordMCPGovernedAction(action, "succeeded")
			case code == http.StatusTooManyRequests:
				rec.RecordMCPGovernedAction(action, "rate_limited")
			case code == http.StatusUnauthorized || code == http.StatusForbidden:
				rec.RecordMCPGovernedAction(action, "denied")
			default:
				rec.RecordMCPGovernedAction(action, "error")
			}
		})
	}
}

func handleMCPCapabilities(budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if machine, ok := machinePrincipalFromContext(r.Context()); ok {
			if machine.PersonalOwnerID == 0 {
				writeMachineCredentialError(w, service.ErrMachineScopeDenied)
				return
			}
			var resp model.MCPCapabilitiesResponse
			if err := runPersonalSRECall(r.Context(), budget, func(ctx context.Context) error {
				resp = model.BuildMCPCapabilities(machine.ID, machine.Name, machine.PersonalOwnerID, machine.Scopes)
				return nil
			}); err != nil {
				if writePersonalSREError(w, err) {
					return
				}
				writeJSONError(w, http.StatusInternalServerError, "internal_error", "unexpected server failure")
				return
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		actor, ok := actorFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "authenticated actor missing")
			return
		}
		resp := model.BuildMCPCapabilities(0, "", actor.ID, nil)
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleCreateChangeSQLDraft(svc mcpGovernanceAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := resolveHumanOrPersonalActor(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		var req model.ChangeSQLDraftCreateRequest
		if status, code, msg, ok := decodeGovernanceJSONBody(r, sqlPrecheckMaxBodyBytes, false, &req); !ok {
			writeJSONError(w, status, code, msg)
			return
		}
		var resp model.ChangeSQLDraftCreateResponse
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.CreateSQLDraft(ctx, actor, req)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeSQLPrecheckError(w, budgetErr)
			return
		} else if fnErr != nil {
			writeSQLPrecheckError(w, fnErr)
			return
		}
		writeJSON(w, http.StatusCreated, resp)
	}
}

func handleExplainQueryDisclosure(svc mcpGovernanceAPI, budget service.PersonalQueryBudget) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := resolveHumanOrPersonalActor(r.Context())
		if !ok {
			writeMachineCredentialError(w, service.ErrMachineScopeDenied)
			return
		}
		params, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "malformed query string")
			return
		}
		for k, vals := range params {
			if len(vals) != 1 {
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "repeated query parameter: "+k)
				return
			}
			switch k {
			case "targetResourceId", "databaseName", "schemaName", "tableName":
			default:
				writeJSONError(w, http.StatusBadRequest, "validation_failed", "unsupported query parameter: "+k)
				return
			}
		}
		rawTarget := strings.TrimSpace(params.Get("targetResourceId"))
		if rawTarget == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "targetResourceId is required")
			return
		}
		targetID, err := strconv.ParseUint(rawTarget, 10, 64)
		if err != nil || targetID == 0 {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "targetResourceId must be a positive integer")
			return
		}
		dbName := strings.TrimSpace(params.Get("databaseName"))
		schemaName := strings.TrimSpace(params.Get("schemaName"))
		tableName := strings.TrimSpace(params.Get("tableName"))
		if dbName == "" || tableName == "" {
			writeJSONError(w, http.StatusBadRequest, "validation_failed", "databaseName and tableName are required")
			return
		}

		var resp model.DisclosureExplainResponse
		if budgetErr, fnErr := runPersonalSRECallSplit(r.Context(), budget, func(ctx context.Context) error {
			var callErr error
			resp, callErr = svc.ExplainDisclosure(ctx, actor, targetID, dbName, schemaName, tableName)
			return callErr
		}); budgetErr != nil {
			if writePersonalSREError(w, budgetErr) {
				return
			}
			writeSchemaDiffError(w, budgetErr)
			return
		} else if fnErr != nil {
			writeSchemaDiffError(w, fnErr)
			return
		}
		if resp.Columns == nil {
			resp.Columns = []model.DisclosureExplainColumn{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}
