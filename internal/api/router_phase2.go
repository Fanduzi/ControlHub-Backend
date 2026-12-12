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
}
