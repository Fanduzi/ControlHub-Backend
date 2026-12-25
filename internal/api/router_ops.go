// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func registerOpsRoutes(
	router *chi.Mux,
	deps Dependencies,
	requireUser func(http.Handler) http.Handler,
	emitter service.AuthAuditEmitter,
) {
	sre := personalSREDeps{
		budget: deps.PersonalQueryBudget,
		envs:   deps.EnvironmentService,
	}
	opsRead := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeOpsRead, requireUser)
	postmortemRead := requireUserOrPersonalAnyCredential(
		deps.MachineCredentialService,
		[]model.MachineScope{model.MachineScopePostmortemDraft, model.MachineScopeOpsRead},
		requireUser,
	)
	postmortemDraft := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopePostmortemDraft, requireUser)

	if deps.AlertIntegrationService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/alert-integrations", handleListAlertIntegrations(deps.AlertIntegrationService))
			r.Post("/admin/alert-integrations", handleCreateAlertIntegration(deps.AlertIntegrationService))
			r.Patch("/admin/alert-integrations/{id}", handleUpdateAlertIntegration(deps.AlertIntegrationService))
			r.Delete("/admin/alert-integrations/{id}", handleDeleteAlertIntegration(deps.AlertIntegrationService))
			r.Post("/admin/alert-integrations/{id}/rotate-secret", handleRotateAlertIntegrationSecret(deps.AlertIntegrationService))
		})
	}
	if deps.AlertIntakeService != nil {
		router.With(requireUser).Get("/alert-silences", handleListAlertSilences(deps.AlertIntakeService))
		router.With(requireUser, requireNonViewerActor(emitter)).Post("/alert-silences", handleCreateAlertSilence(deps.AlertIntakeService))
		router.With(requireUser, requireNonViewerActor(emitter)).Delete("/alert-silences/{id}", handleExpireAlertSilence(deps.AlertIntakeService))
	}
	if deps.IncidentService != nil {
		router.With(opsRead).Get("/incidents", handleListIncidents(deps.IncidentService, sre))
		router.With(opsRead).Get("/incidents/{id}", handleGetIncident(deps.IncidentService, deps.PersonalQueryBudget))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/incidents", handleCreateIncident(deps.IncidentService))
			r.Post("/incidents/{id}/acknowledge", handleTransitionIncident(deps.IncidentService, model.IncidentStatusAcknowledged))
			r.Post("/incidents/{id}/mitigate", handleTransitionIncident(deps.IncidentService, model.IncidentStatusMitigated))
			r.Post("/incidents/{id}/resolve", handleTransitionIncident(deps.IncidentService, model.IncidentStatusResolved))
			r.Post("/incidents/{id}/reopen", handleTransitionIncident(deps.IncidentService, model.IncidentStatusTriggered))
			r.Post("/incidents/{id}/notes", handleAddIncidentNote(deps.IncidentService))
			r.Put("/incidents/{id}/postmortem", handleUpdateIncidentPostmortem(deps.IncidentService))
			r.Post("/incidents/{id}/link-investigation", handleLinkIncidentInvestigation(deps.IncidentService))
		})
	}
	if deps.IncidentForensicsService != nil {
		fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)
		forensicsRead := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeOpsRead, fresh)
		router.With(forensicsRead).Get("/incidents/{id}/forensics", handleGetIncidentForensics(deps.IncidentForensicsService, deps.PersonalQueryBudget))
		router.With(fresh, requireNonViewerActor(emitter)).Post("/incidents/{id}/forensics/capture", handleCaptureIncidentForensics(deps.IncidentForensicsService))
	}
	if deps.PostmortemDraftService != nil {
		router.With(postmortemRead).Get("/incidents/{id}/postmortem-draft", handleGetPostmortemDraft(deps.PostmortemDraftService, deps.PersonalQueryBudget))
		router.With(postmortemDraft, requireNonViewerActor(emitter)).Put("/incidents/{id}/postmortem-draft", handleUpsertPostmortemDraft(deps.PostmortemDraftService, deps.PersonalQueryBudget))
		router.With(postmortemDraft, requireNonViewerActor(emitter)).Delete("/incidents/{id}/postmortem-draft", handleDeletePostmortemDraft(deps.PostmortemDraftService, deps.PersonalQueryBudget))
		// Promotion to shared incidents.postmortem_* is STRICTLY human-session only (ADR-3).
		router.With(requireUser, requireNonViewerActor(emitter)).Post("/incidents/{id}/postmortem-draft/promote", handlePromotePostmortemDraft(deps.PostmortemDraftService))
	}
	if deps.OncallService != nil {
		router.With(requireUser).Get("/oncall/schedules", handleListOncallSchedules(deps.OncallService))
		router.With(requireUser).Get("/oncall/schedules/{id}", handleGetOncallSchedule(deps.OncallService))
		router.With(requireUser).Get("/oncall/schedules/{id}/current", handleGetOncallCurrent(deps.OncallService))
		router.With(requireUser).Get("/oncall/schedules/{id}/timeline", handleGetOncallTimeline(deps.OncallService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/oncall/schedules", handleCreateOncallSchedule(deps.OncallService))
			r.Patch("/oncall/schedules/{id}", handleUpdateOncallSchedule(deps.OncallService))
			r.Delete("/oncall/schedules/{id}", handleDeleteOncallSchedule(deps.OncallService))
			r.Post("/oncall/schedules/{id}/overrides", handleCreateOncallOverride(deps.OncallService))
			r.Delete("/oncall/schedules/{id}/overrides/{overrideId}", handleDeleteOncallOverride(deps.OncallService))
		})
	}
	if deps.EscalationPolicyService != nil {
		router.With(requireUser).Get("/escalation-policies", handleListEscalationPolicies(deps.EscalationPolicyService))
		router.With(requireUser).Get("/escalation-policies/{id}", handleGetEscalationPolicy(deps.EscalationPolicyService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/escalation-policies", handleCreateEscalationPolicy(deps.EscalationPolicyService))
			r.Patch("/escalation-policies/{id}", handleUpdateEscalationPolicy(deps.EscalationPolicyService))
			r.Delete("/escalation-policies/{id}", handleDeleteEscalationPolicy(deps.EscalationPolicyService))
		})
	}
	if deps.ProbeConfigService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Put("/resources/{id}/probe-config", handleUpsertResourceProbeConfig(deps.ProbeConfigService))
			r.Delete("/resources/{id}/probe-config", handleDeleteResourceProbeConfig(deps.ProbeConfigService))
		})
	}
	if deps.GovernanceWindowService != nil {
		router.With(opsRead).Get("/governance-windows", handleListGovernanceWindows(deps.GovernanceWindowService, sre))
		router.With(opsRead).Get("/governance-windows/{id}", handleGetGovernanceWindow(deps.GovernanceWindowService, deps.PersonalQueryBudget))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/governance-windows", handleCreateGovernanceWindow(deps.GovernanceWindowService))
			r.Post("/governance-windows/{id}/cancel", handleCancelGovernanceWindow(deps.GovernanceWindowService))
		})
	}
	if deps.ChangeRequestService != nil {
		router.With(opsRead).Get("/changes", handleListChanges(deps.ChangeRequestService, sre))
		router.With(opsRead).Get("/changes/{id}", handleGetChange(deps.ChangeRequestService, deps.PersonalQueryBudget))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/changes", handleCreateChange(deps.ChangeRequestService))
			r.Patch("/changes/{id}", handlePatchChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/submit", handleSubmitChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/withdraw", handleWithdrawChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/approve", handleApproveChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/reject", handleRejectChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/start", handleStartChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/complete", handleCompleteChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/cancel", handleCancelChange(deps.ChangeRequestService))
		})
	}
	if deps.ChangePreflightService != nil {
		fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)
		router.With(opsRead).Get("/changes/{id}/preflight", handleGetChangePreflight(deps.ChangePreflightService, deps.PersonalQueryBudget))
		router.With(opsRead).Get("/changes/{id}/preflight/history", handleListChangePreflightHistory(deps.ChangePreflightService, deps.PersonalQueryBudget))
		router.With(fresh, requireNonViewerActor(emitter)).Post("/changes/{id}/preflight", handleCreateChangePreflight(deps.ChangePreflightService))
	}
	if deps.ApprovalWorkflowService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/approval-workflows", handleListApprovalWorkflows(deps.ApprovalWorkflowService))
			r.Post("/admin/approval-workflows", handleCreateApprovalWorkflow(deps.ApprovalWorkflowService))
			r.Put("/admin/approval-workflows/{id}", handleUpdateApprovalWorkflow(deps.ApprovalWorkflowService))
			r.Delete("/admin/approval-workflows/{id}", handleDeleteApprovalWorkflow(deps.ApprovalWorkflowService))
		})
	}
	if deps.RunbookTargetService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/runbook-targets", handleListRunbookTargets(deps.RunbookTargetService))
			r.Post("/admin/runbook-targets", handleCreateRunbookTarget(deps.RunbookTargetService))
			r.Post("/admin/runbook-targets/rewrap", handleRewrapRunbookTargets(deps.RunbookTargetService))
			r.Get("/admin/runbook-targets/{id}", handleGetRunbookTarget(deps.RunbookTargetService))
			r.Patch("/admin/runbook-targets/{id}", handleUpdateRunbookTarget(deps.RunbookTargetService))
			r.Delete("/admin/runbook-targets/{id}", handleDeleteRunbookTarget(deps.RunbookTargetService))
		})
	}
	if deps.RunbookService != nil {
		router.With(opsRead).Get("/runbooks", handleListRunbooks(deps.RunbookService, sre))
		router.With(opsRead).Get("/runbooks/{id}", handleGetRunbook(deps.RunbookService, deps.PersonalQueryBudget))
		router.With(opsRead).Post("/runbooks/{id}/dry-run", handleDryRunRunbook(deps.RunbookService, deps.PersonalQueryBudget))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/runbooks", handleCreateRunbook(deps.RunbookService))
			r.Post("/runbooks/{id}/versions", handleCreateRunbookVersion(deps.RunbookService))
			r.Post("/runbooks/{id}/publish", handlePublishRunbook(deps.RunbookService))
			r.Post("/runbooks/{id}/archive", handleArchiveRunbook(deps.RunbookService))
		})
	}
	if deps.RunbookExecutionService != nil {
		router.With(requireUser).Get("/runbook-executions", handleListRunbookExecutions(deps.RunbookExecutionService))
		router.With(requireUser).Get("/runbook-executions/{id}", handleGetRunbookExecution(deps.RunbookExecutionService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/runbooks/{id}/executions", handleCreateRunbookExecution(deps.RunbookExecutionService))
			r.Post("/runbook-executions/{id}/approve", handleApproveRunbookExecution(deps.RunbookExecutionService))
			r.Post("/runbook-executions/{id}/reject", handleRejectRunbookExecution(deps.RunbookExecutionService))
			r.Post("/runbook-executions/{id}/execute", handleExecuteRunbookExecution(deps.RunbookExecutionService))
			r.Post("/runbook-executions/{id}/cancel", handleCancelRunbookExecution(deps.RunbookExecutionService))
		})
	}
	if deps.DiscoveryRunService != nil {
		router.With(opsRead).Get("/ops/discovery-runs", handleListDiscoveryRuns(deps.DiscoveryRunService, sre))
	}
	if deps.SREMetricsService != nil {
		router.With(opsRead).Get("/ops/metrics/sre", handleGetSREMetrics(deps.SREMetricsService, sre))
		router.With(opsRead).Get("/ops/metrics/sre/trends", handleGetSRETrends(deps.SREMetricsService, sre))
	}
	if deps.ServiceSLOService != nil {
		router.With(opsRead).Get("/ops/slos", handleListServiceSLOs(deps.ServiceSLOService, sre))
		router.With(opsRead).Get("/ops/slos/{id}", handleGetServiceSLO(deps.ServiceSLOService, deps.PersonalQueryBudget))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/ops/slos", handleCreateServiceSLO(deps.ServiceSLOService))
			r.Patch("/ops/slos/{id}", handleUpdateServiceSLO(deps.ServiceSLOService))
			r.Delete("/ops/slos/{id}", handleDeleteServiceSLO(deps.ServiceSLOService))
		})
	}
	if deps.IMCallbackService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/im-callbacks", handleListIMCallbacks(deps.IMCallbackService))
			r.Post("/admin/im-callbacks", handleCreateIMCallback(deps.IMCallbackService))
			r.Post("/admin/im-callbacks/rewrap", handleRewrapIMCallbacks(deps.IMCallbackService))
			r.Get("/admin/im-callbacks/{id}", handleGetIMCallback(deps.IMCallbackService))
			r.Patch("/admin/im-callbacks/{id}", handleUpdateIMCallback(deps.IMCallbackService))
			r.Delete("/admin/im-callbacks/{id}", handleDeleteIMCallback(deps.IMCallbackService))
			r.Get("/admin/im-identities", handleListIMIdentities(deps.IMCallbackService))
			r.Post("/admin/im-identities", handleCreateIMIdentity(deps.IMCallbackService))
			r.Delete("/admin/im-identities/{id}", handleDeleteIMIdentity(deps.IMCallbackService))
		})
	}
	if deps.CIIntegrationService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/ci-integrations", handleListCIIntegrations(deps.CIIntegrationService))
			r.Post("/admin/ci-integrations", handleCreateCIIntegration(deps.CIIntegrationService))
			r.Post("/admin/ci-integrations/rewrap", handleRewrapCIIntegrations(deps.CIIntegrationService))
			r.Get("/admin/ci-integrations/{id}", handleGetCIIntegration(deps.CIIntegrationService))
			r.Patch("/admin/ci-integrations/{id}", handleUpdateCIIntegration(deps.CIIntegrationService))
			r.Delete("/admin/ci-integrations/{id}", handleDeleteCIIntegration(deps.CIIntegrationService))
		})
	}
}
