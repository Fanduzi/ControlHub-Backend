// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"encoding/json"
	"net/http"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// handleAuthAuditMetrics returns the auth audit persistence-failure and
// untrusted-Bearer suppression counters. Admin-only; returns a fixed JSON
// shape with no identity, request values, or internal details.
func handleAuthAuditMetrics() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			AuthAuditPersistenceFailures  int64 `json:"authAuditPersistenceFailures"`
			AuthAuditSuppressedRejections int64 `json:"authAuditSuppressedRejections"`
		}{
			AuthAuditPersistenceFailures:  service.AuthAuditPersistenceFailures.Value(),
			AuthAuditSuppressedRejections: service.AuthAuditSuppressedRejections.Value(),
		})
	}
}

// handleQueryEvidenceMetrics returns the query-evidence persistence-failure
// counter (Issue #34). Admin-only; the response contains exactly the one fixed
// field queryEvidencePersistenceFailures — no identity, target, statement,
// value, credential, DSN, request, or raw error data. The counter is read
// through the service layer; the api package never touches repository state.
func handleQueryEvidenceMetrics(q queryExecutionAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			QueryEvidencePersistenceFailures int64 `json:"queryEvidencePersistenceFailures"`
		}{
			QueryEvidencePersistenceFailures: q.QueryEvidencePersistenceFailures(),
		})
	}
}

// handleWorkbookEngines returns metadata-only runtime diagnostics for the three
// governed workbook engines (redis, mongodb, clickhouse) in deterministic order.
// Fresh admin operator-session-only; never leaks host paths, filenames, secrets,
// DSNs, credentials, or CA PEM certificates.
func handleWorkbookEngines(redis *service.RedisWorksheet, mongo *service.MongoWorksheet, ch *service.CHPreview) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, model.WorkbookEnginesResponse{
			Engines: []model.WorkbookEngineDiagnostic{
				redis.DiagnosticsContext(r.Context()),
				mongo.DiagnosticsContext(r.Context()),
				ch.DiagnosticsContext(r.Context()),
			},
		})
	}
}
