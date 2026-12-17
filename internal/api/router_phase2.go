package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

// registerPhase2Routes mounts v1.6.0 Phase 2 routes (built-in HA scheduler,
// unified expiry radar, and in Wave 2 the authenticated internal status page)
// strictly behind Operator Session authentication (ADR-4, ADR-6, ADR-8).
func registerPhase2Routes(
	router *chi.Mux,
	deps Dependencies,
	requireUser func(http.Handler) http.Handler,
	emitter service.AuthAuditEmitter,
) {
	if deps.ScheduledJobService != nil {
		router.With(requireUser).Get("/ops/schedules", handleListScheduledJobs(deps.ScheduledJobService))
		router.With(requireUser).Get("/ops/schedules/{id}", handleGetScheduledJob(deps.ScheduledJobService))
		router.With(requireUser).Get("/ops/schedules/{id}/runs", handleListScheduledJobRuns(deps.ScheduledJobService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/ops/schedules", handleCreateScheduledJob(deps.ScheduledJobService))
			r.Patch("/ops/schedules/{id}", handleUpdateScheduledJob(deps.ScheduledJobService))
			r.Delete("/ops/schedules/{id}", handleDeleteScheduledJob(deps.ScheduledJobService))
			r.Post("/ops/schedules/{id}/trigger", handleTriggerScheduledJob(deps.ScheduledJobService))
		})
	}
	if deps.ExpiryRadarService != nil {
		router.With(requireUser).Get("/ops/expiry-radar", handleListExpiryRadar(deps.ExpiryRadarService))
	}
	if deps.DBHealthDigestService != nil {
		router.With(requireUser).Get("/ops/db-health-digest/preview", handlePreviewDBHealthDigest(deps.DBHealthDigestService))
	}
	if deps.StatusPageService != nil {
		// Authenticated zero-trust company status page: accessible to ALL active
		// authenticated users (admin, editor, viewer, global, and scoped).
		router.With(requireUser).Get("/status/overview", handleGetStatusOverview(deps.StatusPageService))

		// Curated stakeholder incident updates (live AccessScope on parent incident).
		router.With(requireUser).Get("/incidents/{id}/status-updates", handleListIncidentStatusUpdates(deps.StatusPageService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/incidents/{id}/status-updates", handleCreateIncidentStatusUpdate(deps.StatusPageService))
			r.Patch("/incidents/{id}/status-updates/{updateId}", handleUpdateIncidentStatusUpdate(deps.StatusPageService))
		})

		// Global admin-only status page component curation (RouterAdmin).
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Use(requireGlobalAdminActor(emitter))
			r.Get("/admin/status-page/components", handleListStatusPageComponents(deps.StatusPageService))
			r.Post("/admin/status-page/components", handleCreateStatusPageComponent(deps.StatusPageService))
			r.Patch("/admin/status-page/components/{id}", handleUpdateStatusPageComponent(deps.StatusPageService))
			r.Delete("/admin/status-page/components/{id}", handleDeleteStatusPageComponent(deps.StatusPageService))
		})
	}
}
