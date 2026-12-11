package api

import (
	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

// registerComplianceAndKMSSecurityRoutes mounts all v1.5.0 Wave 1 External KMS
// security management and SOC2/ISO27001 Compliance Audit Center endpoints
// strictly behind fresh global admin operator sessions (RouterAdmin, zero
// machine credentials allowed).
func registerComplianceAndKMSSecurityRoutes(
	router *chi.Mux,
	deps Dependencies,
	emitter service.AuthAuditEmitter,
) {
	if deps.KMSSecurityService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/security/kms-status", handleGetKMSStatus(deps.KMSSecurityService))
			r.Post("/admin/security/kms-test", handleTestKMS(deps.KMSSecurityService))
			r.Post("/admin/security/vault/rewrap", handleUnifiedVaultRewrap(deps.KMSSecurityService))
		})
	}
	if deps.ComplianceService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/compliance/posture", handleGetCompliancePosture(deps.ComplianceService))
			r.Get("/admin/compliance/evidence-packs", handleListComplianceEvidencePacks(deps.ComplianceService))
			r.Post("/admin/compliance/evidence-packs", handleExportComplianceEvidencePack(deps.ComplianceService))
		})
	}
}
