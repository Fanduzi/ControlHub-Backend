// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import "github.com/go-chi/chi/v5"

// registerPublicIntakeRoutes mounts hardened public secret/HMAC-authenticated
// intake endpoints strictly outside operator JWT middleware (verifyBearer).
func registerPublicIntakeRoutes(router *chi.Mux, deps Dependencies) {
	if deps.AlertIntakeService != nil {
		router.Post("/api/v1/alert-webhooks/{integrationKey}", handleIngestAlerts(deps.AlertIntakeService))
	}
	if deps.IMCallbackService != nil {
		router.Post("/api/v1/im-callbacks/{callbackKey}", handleIMCallback(deps.IMCallbackService))
	}
	if deps.CIIntegrationService != nil {
		router.Post("/api/v1/ci-webhooks/{integrationKey}", handleCIWebhook(deps.CIIntegrationService))
	}
	if deps.GitOpsSQLService != nil {
		router.Post("/api/v1/gitops-sql-webhooks/{integrationKey}", handleGitOpsSQLWebhook(deps.GitOpsSQLService))
	}
}
