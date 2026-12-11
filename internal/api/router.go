// Package api provides HTTP handlers and routing for the ControlHub REST API.
package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type Dependencies struct {
	CHPreview               *service.CHPreview
	RedisWorksheet          *service.RedisWorksheet
	MongoWorksheet          *service.MongoWorksheet
	ResourceService         *service.ResourceService
	RelationService         *service.RelationService
	TopologyService         *service.TopologyService
	AuditService            *service.AuditService
	AuthService             *service.AuthService
	UserAdminService        userAdminAPI
	UserMFAService          userMFAAPI
	TeamService             teamAPI
	SecurityPolicyService   securityPolicyAPI
	WebhookService          webhookAPI
	AlertIntegrationService alertIntegrationAPI
	AlertIntakeService      alertIntakeAPI
	IncidentService         incidentAPI
	OncallService           oncallAPI
	EscalationPolicyService escalationPolicyAPI
	BlastRadiusService      blastRadiusAPI
	ProbeConfigService      probeConfigAPI
	GovernanceWindowService governanceWindowAPI
	ChangeRequestService    changeRequestAPI
	RunbookTargetService    runbookTargetAPI
	RunbookService          runbookAPI
	RunbookExecutionService runbookExecutionAPI
	DiscoveryRunService     discoveryRunAPI
	SREMetricsService       sreMetricsAPI
	ReadinessChecker        readinessChecker
	MetricsRegistry         *metrics.Registry
	MetricsEnabled          bool
	MetricsToken            string
	EnvironmentService      *service.EnvironmentService
	OwnerService            *service.OwnerService
	RoleService             *service.RoleService
	ResourceTypeService     *service.ResourceTypeService
	RelationTypeService     *service.RelationTypeService
	LifecycleStatusService  *service.LifecycleStatusService
	HealthStatusService     *service.HealthStatusService
	ResourceSubtypeService  *service.ResourceSubtypeService
	ProfileService          *service.ProfileService
	QueryTargetService      *service.QueryTargetService
	// Query execution (Phase 37). QueryExecutionService is the thin interface
	// the handlers depend on; the concrete *service.QueryExecutionService
	// satisfies it. QueryExecutionAuth carries the bounded token-freshness TTL.
	PersonalTableSchemaService     personalTableSchemaAPI
	PGLockEvidenceService          pgLockEvidenceAPI
	QueryExecutionService          queryExecutionAPI
	QueryExecutionStatementService queryExecutionStatementAPI
	QueryExecutionAuth             QueryExecutionAuthConfig
	// Query credential metadata (Phase 38A). queryCredentialAPI is the thin
	// interface the handlers depend on; the concrete *service.QueryCredentialService
	// satisfies it. All three routes require a fresh bearer token; PUT/DELETE
	// additionally require the admin role (enforced in the handler).
	QueryCredentialService       queryCredentialAPI
	QueryCredentialSecretService queryCredentialSecretAPI
	WorkbookEngineConfigService  workbookEngineConfigAPI
	// Query schema metadata (Phase 38I). querySchemaAPI is the thin interface
	// the handlers depend on; the concrete *service.QuerySchemaService satisfies
	// it. All three routes require a fresh bearer token.
	QuerySchemaService querySchemaAPI
	// Query explain (Phase 38N). queryExplainAPI is the thin interface the
	// handlers depend on; the concrete *service.QueryExplainService satisfies
	// it. The route requires a fresh bearer token (same freshness policy as
	// query execution). Explain is a distinct governed operation: it never
	// executes the bare SELECT and never creates a query_executions row.
	QueryExplainService queryExplainAPI
	// Query disclosure policies (Phase 38Q). queryDisclosureAPI is the thin
	// interface the handlers depend on; the concrete
	// *service.QueryDisclosureService satisfies it. All four routes require a
	// fresh bearer token; POST/PUT/DELETE additionally require the admin role
	// (enforced in the handler).
	QueryDisclosureService queryDisclosureAPI
	// Query saved statements (Phase 38R). querySavedStatementAPI is the thin
	// interface the handlers depend on; the concrete
	// *service.QuerySavedStatementService satisfies it. All four routes require
	// a fresh bearer token (same freshness policy as query execution).
	QuerySavedStatementService querySavedStatementAPI
	QueryAccessRequestService  queryAccessRequestAPI
	QueryWorkspaceService      queryWorkspaceAPI
	NamedInventoryViewService  namedInventoryViewAPI
	MachinePrincipalService    machinePrincipalAPI
	MachineCredentialService   machineCredentialAPI
	GitServiceCatalogService   *service.GitServiceCatalogService
	DeploymentService          *service.DeploymentService
	// AuthAuditEmitter records authentication and authorization outcomes.
	// Nil is treated as NoopEmitter; fail-open semantics apply.
	AuthAuditEmitter service.AuthAuditEmitter
	// Optional construction-time login rate-limit overrides for test-only
	// harnesses (cmd/e2e-pg-server). Zero preserves the production defaults
	// (120/IP and 30/account per 60s).
	LoginRateLimitPerIP      int
	LoginRateLimitPerAccount int
	// Optional pre-built shared LoginRateLimiter (wired by serverboot.Build
	// with a MySQL store when db != nil). When nil, NewRouter constructs an
	// in-memory limiter (attaching LoginRateLimitStore if provided).
	LoginRateLimiter    *LoginRateLimiter
	LoginRateLimitStore LoginRateLimitStore
}

func NewRouter(deps Dependencies) *chi.Mux {
	emitter := deps.AuthAuditEmitter
	if emitter == nil {
		emitter = service.NoopEmitter{}
	}
	// Bound untrusted Bearer rejection persistence at 60/min per process
	// (ADR 2026-08-15): the decorator caps only auth.bearer/rejected events
	// with no verified actor; logins, verified-actor rejections, and role
	// denials pass through unbounded. Missing Authorization emits no event at
	// all (handled in verifyBearer). All routers in the process share one
	// budget, so the bound holds per server process.
	emitter = service.NewBoundedAuthAuditEmitter(emitter, service.ProcessBearerRejectBudget)

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	})
	router.Use(gzipMiddleware)
	if deps.MetricsRegistry != nil {
		router.Use(deps.MetricsRegistry.Middleware)
	}
	router.Get("/health", handleHealth)
	router.Get("/readyz", handleReadiness(deps.ReadinessChecker))
	if deps.MetricsEnabled && deps.MetricsRegistry != nil {
		router.Get("/metrics", deps.MetricsRegistry.Handler(deps.MetricsToken))
	}
	limiter := deps.LoginRateLimiter
	if limiter != nil {
		if deps.LoginRateLimitPerIP > 0 || deps.LoginRateLimitPerAccount > 0 {
			limiter.SetLimits(deps.LoginRateLimitPerIP, deps.LoginRateLimitPerAccount)
		}
	} else {
		limiter = NewLoginRateLimiterWithLimits(time.Now, deps.LoginRateLimitPerIP, deps.LoginRateLimitPerAccount)
		if deps.LoginRateLimitStore != nil {
			limiter.WithStore(deps.LoginRateLimitStore)
		}
	}
	router.Post("/auth/login", handleLogin(
		deps.AuthService,
		emitter,
		limiter,
	))
	// Public secret-authenticated inbound alert webhook intake ([W1-P0-2]).
	// Mounted strictly outside operator JWT middleware (verifyBearer).
	if deps.AlertIntakeService != nil {
		router.Post("/api/v1/alert-webhooks/{integrationKey}", handleIngestAlerts(deps.AlertIntakeService))
	}
	router.Get("/openapi.yaml", handleOpenAPIYAML)
	router.Get("/docs", handleDocs)
	requireUser := requireAuthenticatedActor(deps.AuthService, deps.QueryExecutionAuth, emitter)
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(requireAdminActor(emitter)(next))
	}
	router.Group(func(r chi.Router) {
		r.Use(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeInventoryRead, requireUser))
		r.Get("/overview/summary", handleGetOverviewSummary(deps.ResourceService, deps.EnvironmentService, deps.OwnerService))
		r.Get("/resources", handleListResources(deps.ResourceService))
		r.Get("/resources/{id}", handleGetResource(deps.ResourceService))
		r.Get("/resources/{id}/profile", handleGetResourceProfile(deps.ResourceService))
		r.Get("/resources/{id}/effective-values", handleGetResourceEffectiveValues(deps.ResourceService))
		r.Get("/environments", handleListEnvironments(deps.EnvironmentService))
		r.Get("/owners", handleListOwners(deps.OwnerService))
		r.Get("/roles", handleListRoles(deps.RoleService))
		r.Get("/resource-types", handleListResourceTypes(deps.ResourceTypeService))
		r.Get("/relation-types", handleListRelationTypes(deps.RelationTypeService))
		r.Get("/lifecycle-statuses", handleListLifecycleStatuses(deps.LifecycleStatusService))
		r.Get("/health-statuses", handleListHealthStatuses(deps.HealthStatusService))
		r.Get("/resource-subtypes", handleListResourceSubtypes(deps.ResourceSubtypeService))
		if deps.ProbeConfigService != nil {
			r.Get("/resource-probe-configs", handleListResourceProbeConfigs(deps.ProbeConfigService))
			r.Get("/resources/{id}/probe-config", handleGetResourceProbeConfig(deps.ProbeConfigService))
		}
	})
	router.Group(func(r chi.Router) {
		r.Use(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeRelationsRead, requireUser))
		r.Get("/resources/{id}/relations", handleListResourceRelations(deps.RelationService))
		r.Get("/resources/{id}/relation-rules", handleGetResourceRelationRules(deps.RelationService))
		r.Get("/resources/{id}/members", handleGetResourceMembers(deps.RelationService))
		r.Get("/resources/{id}/topology", handleGetTopology(deps.TopologyService))
		if deps.BlastRadiusService != nil {
			r.Get("/resources/{id}/blast-radius", handleGetBlastRadius(deps.BlastRadiusService))
		}
		r.Get("/environments/{id}/topology", handleGetEnvironmentTopology(deps.TopologyService))
	})
	router.Group(func(r chi.Router) {
		r.Use(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeGovernedSelect, requireUser))
		r.Get("/query-targets", handleListQueryTargets(deps.QueryTargetService, deps.CHPreview, deps.RedisWorksheet, deps.MongoWorksheet, deps.QueryAccessRequestService))
	})
	if deps.PGLockEvidenceService != nil && deps.MachineCredentialService != nil {
		router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeGovernedSelect,
			requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))).
			Get("/me/query-executions/{executionId}/lock-evidence", handlePGLockEvidence(deps.PGLockEvidenceService))
	}
	if deps.PersonalTableSchemaService != nil && deps.MachineCredentialService != nil {
		router.With(requireMachineCredential(deps.MachineCredentialService, model.MachineScopeGovernedSelect)).
			Get("/query-targets/{id}/personal-table-schema", handlePersonalTableSchema(deps.PersonalTableSchemaService))
	}
	if deps.PersonalTableSchemaService != nil {
		router.With(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter), requireAdminActor(emitter)).
			Get("/query-targets/{id}/disclosure-catalog", handleDisclosureCatalog(deps.PersonalTableSchemaService))
	}
	if deps.NamedInventoryViewService != nil {
		router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeNamedViewsRead, requireUser)).
			Get("/inventory/views", handleListNamedInventoryViews(deps.NamedInventoryViewService))
		router.With(requireUser, requireNonViewerActor(emitter)).Post("/inventory/views", handleCreateNamedInventoryView(deps.NamedInventoryViewService))
		router.With(requireUser, requireNonViewerActor(emitter)).Put("/inventory/views/{viewId}", handleUpdateNamedInventoryView(deps.NamedInventoryViewService))
		router.With(requireUser, requireNonViewerActor(emitter)).Delete("/inventory/views/{viewId}", handleDeleteNamedInventoryView(deps.NamedInventoryViewService))
	}

	// Personal AI tokens: editors and admins may issue their own governed-select
	// credential; read-only viewers cannot mint machine credentials. Administration
	// of shared principals stays under /admin.
	if deps.MachinePrincipalService != nil {
		router.With(requireUser).Get("/me/machine-principals", handleListOwnMachinePrincipals(deps.MachinePrincipalService))
		router.With(requireUser, requireNonViewerActor(emitter)).Post("/me/machine-principals", handleCreateOwnMachinePrincipal(deps.MachinePrincipalService))
		router.With(requireUser).Post("/me/machine-credentials/{credentialId}/revoke", handleRevokeOwnMachineCredential(deps.MachinePrincipalService))
	}
	router.Group(func(r chi.Router) {
		r.Use(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeAuditRead, requireAdmin))
		r.Get("/resources/{id}/audit-events", handleListResourceAuditEvents(deps.AuditService))
		r.Get("/audit-events", handleListAuditEvents(deps.AuditService))
	})
	if deps.AuditService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/audit-events/export", handleExportAuditEvents(deps.AuditService))
		})
	}
	if deps.DeploymentService != nil {
		fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)
		freshAdmin := func(next http.Handler) http.Handler {
			return fresh(requireAdminActor(emitter)(next))
		}
		invRead := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeInvestigationsRead, fresh)
		invDraft := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeInvestigationsDraft, fresh)
		router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeDeploymentsWrite, freshAdmin)).
			Post("/admin/service-deployments", handleRecordDeployment(deps.DeploymentService))
		router.With(invRead).Get("/resources/{id}/deployment-investigation", handleDeploymentInvestigation(deps.DeploymentService))
		router.With(invRead).Get("/resources/{id}/service-investigation", handleServiceInvestigation(deps.DeploymentService))
		router.With(invDraft, requireNonViewerActor(emitter)).Post("/resources/{id}/investigations", handleSaveInvestigation(deps.DeploymentService))
		router.With(invRead).Get("/me/investigations", handleListInvestigations(deps.DeploymentService))
		router.With(invRead).Get("/me/investigations/{runId}", handleGetInvestigation(deps.DeploymentService))
		router.With(fresh, requireNonViewerActor(emitter)).Post("/me/investigations/{runId}/rerun", handleRerunInvestigation(deps.DeploymentService))
		router.With(invRead).Get("/investigations", handleListVisibleInvestigations(deps.DeploymentService))
		router.With(invRead).Get("/investigations/{runId}", handleGetVisibleInvestigation(deps.DeploymentService))
		router.With(fresh, requireNonViewerActor(emitter)).Post("/investigations/{runId}/rerun", handleRerunVisibleInvestigation(deps.DeploymentService))
	}
	if deps.GitServiceCatalogService != nil && deps.MachineCredentialService != nil {
		router.With(requireMachineCredential(deps.MachineCredentialService, model.MachineScopeCatalogSync)).
			Post(model.GitServiceCatalogScanPath, handleGitServiceCatalogScan(deps.GitServiceCatalogService))
	}
	router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeInventoryIngest, requireAdmin)).
		Post("/admin/ingestions/preview", handlePreviewIngestion(deps.ResourceService))
	router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeInventoryIngest, requireAdmin)).
		Post("/admin/ingestions/confirm", handleConfirmIngestion(deps.ResourceService))
	router.With(requireUserOrMachineCredential(deps.MachineCredentialService, model.MachineScopeHealthWrite, requireAdmin)).
		Post("/resources/{id}/health-observations", handleRecordHealthObservation(deps.ResourceService))
	router.Group(func(r chi.Router) {
		r.Use(requireUser)
		if deps.QueryWorkspaceService != nil {
			r.Get("/query-workspace", handleGetQueryWorkspace(deps.QueryWorkspaceService))
			r.Put("/query-workspace", handlePutQueryWorkspace(deps.QueryWorkspaceService))
		}
		r.Group(func(r chi.Router) {
			r.Use(requireAdminActor(emitter))
			r.Post("/resources", handleCreateResource(deps.ResourceService))
			r.Patch("/resources/{id}", handlePatchResource(deps.ResourceService))
			r.Put("/resources/{id}/overrides/{field}", handleSetResourceOverride(deps.ResourceService))
			r.Delete("/resources/{id}/overrides/{field}", handleClearResourceOverride(deps.ResourceService))
			r.Post("/resources/bulk-mutations/preview", handlePreviewBulkResourceMutation(deps.ResourceService))
			r.Post("/resources/bulk-mutations/confirm", handleConfirmBulkResourceMutation(deps.ResourceService))
			r.Post("/resources/{id}/archive", handleArchiveResource(deps.ResourceService))
			r.Post("/resources/{id}/unarchive", handleUnarchiveResource(deps.ResourceService))
			r.Put("/resources/{id}/profile", handlePutResourceProfile(deps.ProfileService))
			r.Patch("/resources/{id}/profile", handlePatchResourceProfile(deps.ProfileService))
			r.Delete("/resources/{id}/profile", handleDeleteResourceProfile(deps.ProfileService))
			r.Post("/resources/{id}/relations", handleCreateResourceRelation(deps.RelationService))
			r.Delete("/resource-relations/{id}", handleDeleteResourceRelation(deps.RelationService))
			r.Get("/admin/legacy-hash-count", handleGetLegacyHashCount(deps.AuthService))
			r.Get("/ops/auth-audit-metrics", handleAuthAuditMetrics())
			if deps.QueryExecutionService != nil {
				r.Get("/ops/query-evidence-metrics", handleQueryEvidenceMetrics(deps.QueryExecutionService))
			}
			if deps.MachinePrincipalService != nil {
				r.Get("/admin/machine-principals", handleListMachinePrincipals(deps.MachinePrincipalService))
				r.Post("/admin/machine-principals", handleCreateMachinePrincipal(deps.MachinePrincipalService))
				r.Post("/admin/machine-credentials/{credentialId}/rotate", handleRotateMachineCredential(deps.MachinePrincipalService))
				r.Post("/admin/machine-credentials/{credentialId}/revoke", handleRevokeMachineCredential(deps.MachinePrincipalService))
			}
		})
	})

	router.Group(func(r chi.Router) {
		r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
		r.Use(requireAdminActor(emitter))
		r.Get("/ops/workbook-engines", handleWorkbookEngines(deps.RedisWorksheet, deps.MongoWorksheet, deps.CHPreview))
	})

	preview := router.With(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
	catalog := router.With(requireUserOrMachineCredential(
		deps.MachineCredentialService,
		model.MachineScopeGovernedSelect,
		requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter),
	))
	catalog.Get("/query-targets/{id}/redis/keys", handleSearchRedisKeys(deps.RedisWorksheet))
	catalog.Get("/query-targets/{id}/clickhouse-preview", handleCHPreview(deps.CHPreview))
	preview.Post("/query-targets/{id}/clickhouse-preview", handleCHPreview(deps.CHPreview))

	// Ordinary governed SELECT accepts either a scoped Machine Credential or a
	// fresh current User bearer. Machine evidence uses the principal ID, never
	// the credential ID or a fabricated User.
	if deps.QueryExecutionService != nil {
		router.With(requireUserOrMachineCredential(
			deps.MachineCredentialService,
			model.MachineScopeGovernedSelect,
			requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter),
		)).Post("/query-targets/{id}/execute", handleExecuteQuery(deps.QueryExecutionService))
	}

	// Governed Explain accepts either a fresh human session or a personally
	// owned governed-select token (service machine principals are rejected).
	// Mounted whenever QueryExplainService is wired; personal tokens fail closed
	// when MachineCredentialService is nil.
	if deps.QueryExplainService != nil {
		router.With(requireUserOrPersonalCredential(
			deps.MachineCredentialService,
			model.MachineScopeGovernedSelect,
			requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter),
		)).Post("/query-targets/{id}/explain", handleExplainQuery(deps.QueryExplainService))
	}

	// Sibling query routes remain fresh-User-only via requireFreshQueryActor
	// (base signature/current Authorization Version check + bounded TTL).
	// All protected routes, including inventory and dictionary reads above,
	// enforce the fixed MaxQueryTokenAge freshness bound (Issue #21).
	if deps.QueryExecutionService != nil || deps.QueryExecutionStatementService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			if deps.QueryExecutionService != nil {
				r.Get("/me/ai-query-executions", handleOwnAIExecutions(deps.QueryExecutionService))
				r.Get("/query-targets/{id}/executions", handleListQueryExecutions(deps.QueryExecutionService))
				r.Post("/query-targets/{id}/related-records", handleNavigateRelatedRecords(deps.QueryExecutionService))
				r.Get("/query-executions/active", handleListActiveQueries(deps.QueryExecutionService))
				r.Post("/query-executions/active/{activeId}/kill", handleKillActiveQuery(deps.QueryExecutionService))
			}
			if deps.QueryExecutionStatementService != nil {
				r.Get("/query-targets/{id}/executions/{executionId}/statement", handleGetQueryExecutionStatement(deps.QueryExecutionStatementService))
			}
		})
	}
	// Query credential metadata routes (Phase 38A). All three require a fresh
	// bearer token (same freshness policy as query execution). PUT/DELETE enforce
	// the admin role inside the handler; GET is available to any authenticated
	// actor. The response/contract carries metadata only — never a DSN.
	if deps.QueryCredentialService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Get("/query-targets/credentials", handleGetQueryCredentialsBatch(deps.QueryCredentialService))
			r.Get("/query-targets/{id}/credential", handleGetQueryCredential(deps.QueryCredentialService))
			r.Group(func(r chi.Router) {
				r.Use(requireAdminActor(emitter))
				r.Post("/query-targets/{id}/credential/test", handleTestQueryConnection(deps.QueryCredentialService))
				r.Put("/query-targets/{id}/credential", handlePutQueryCredential(deps.QueryCredentialService))
				r.Delete("/query-targets/{id}/credential", handleDeleteQueryCredential(deps.QueryCredentialService))
			})
		})
	}
	// Query schema metadata routes (Phase 38I). All three require a fresh
	// bearer token (same freshness policy as query execution).
	if deps.QuerySchemaService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Get("/query-schema-search", handleSearchSchemaCatalog(deps.QuerySchemaService, deps.QueryTargetService))
			r.Get("/query-targets/{id}/schema/databases", handleListSchemaDatabases(deps.QuerySchemaService))
			r.Get("/query-targets/{id}/schema/schemas", handleListSchemaSchemas(deps.QuerySchemaService))
			r.Get("/query-targets/{id}/schema/objects", handleListSchemaObjects(deps.QuerySchemaService))
			r.Get("/query-targets/{id}/schema/object-details", handleGetObjectDetails(deps.QuerySchemaService))
			r.Get("/query-targets/{id}/schema/table-definition", handleGetTableDefinition(deps.QuerySchemaService))
			r.Get("/query-targets/{id}/schema/relationship-map", handleGetRelationshipMap(deps.QuerySchemaService))
		})
	}
	// Query disclosure policy routes (Phase 38Q). All four require a fresh
	// bearer token and the admin role (emitting unified authz.denied audits).
	if deps.QueryDisclosureService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/query-disclosure-policies", handleListPolicies(deps.QueryDisclosureService))
			r.Post("/query-disclosure-policies", handleCreatePolicy(deps.QueryDisclosureService))
			r.Put("/query-disclosure-policies", handleUpdatePolicy(deps.QueryDisclosureService))
			r.Delete("/query-disclosure-policies", handleDeletePolicy(deps.QueryDisclosureService))
		})
	}
	// Query saved statement routes (Phase 38R). All require a fresh
	// bearer token (same freshness policy as query execution). The
	// template-execution route (Phase 38W) lives in this group and is
	// registered only when the execution service is wired.
	if deps.QuerySavedStatementService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Get("/query-targets/{id}/saved-statements", handleListSavedStatements(deps.QuerySavedStatementService))
			r.With(requireNonViewerActor(emitter)).Post("/query-targets/{id}/saved-statements", handleCreateSavedStatement(deps.QuerySavedStatementService))
			r.Put("/query-targets/{id}/saved-statements/{statementId}", handleUpdateSavedStatement(deps.QuerySavedStatementService))
			r.Delete("/query-targets/{id}/saved-statements/{statementId}", handleDeleteSavedStatement(deps.QuerySavedStatementService))
			if deps.QueryExecutionService != nil {
				r.Post("/query-targets/{id}/saved-statements/{statementId}/execute", handleExecuteSavedStatement(deps.QueryExecutionService))
			}
		})
	}
	if deps.QueryAccessRequestService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Post("/query-access-requests", handleCreateQueryAccessRequest(deps.QueryAccessRequestService))
			r.Get("/query-access-requests", handleListQueryAccessRequests(deps.QueryAccessRequestService))
			r.Post("/query-access-requests/{id}/cancel", handleCancelQueryAccessRequest(deps.QueryAccessRequestService))
			r.Group(func(r chi.Router) {
				r.Use(requireAdminActor(emitter))
				r.Post("/query-access-requests/{id}/approve", handleApproveQueryAccessRequest(deps.QueryAccessRequestService))
				r.Post("/query-access-requests/{id}/reject", handleRejectQueryAccessRequest(deps.QueryAccessRequestService))
				r.Post("/query-access-requests/{id}/revoke", handleRevokeQueryAccessRequest(deps.QueryAccessRequestService))
			})
		})
	}
	if deps.UserAdminService != nil {
		// M3: Self-service password rotation and session revocation stay
		// accessible when MFA enrollment is pending so operators can remediate
		// compromised credentials without bypassing MFA on general routes.
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActorAllowMFAPending(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Post("/me/password", handleChangeOwnPassword(deps.UserAdminService))
			r.Post("/me/sessions/revoke-all", handleRevokeOwnSessions(deps.UserAdminService))
		})
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/users", handleListManagedUsers(deps.UserAdminService))
			r.Post("/admin/users", handleCreateManagedUser(deps.UserAdminService))
			r.Patch("/admin/users/{id}", handleUpdateManagedUser(deps.UserAdminService))
			r.Post("/admin/users/{id}/revoke-sessions", handleRevokeManagedUserSessions(deps.UserAdminService))
		})
	}
	if deps.UserMFAService != nil {
		// M3: Status, enrollment, and verification routes are explicitly
		// mounted with allowMFAPending (never via path-prefix string matching).
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActorAllowMFAPending(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Get("/me/mfa/totp", handleGetOwnMFATOTP(deps.UserMFAService))
			r.Post("/me/mfa/totp/enroll", handleEnrollOwnMFATOTP(deps.UserMFAService))
			r.Post("/me/mfa/totp/verify", handleVerifyOwnMFATOTP(deps.UserMFAService))
		})
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Post("/me/mfa/totp/recovery-codes/regenerate", handleRegenerateOwnMFARecoveryCodes(deps.UserMFAService))
			r.Post("/me/mfa/totp/disable", handleDisableOwnMFATOTP(deps.UserMFAService))
			r.Group(func(r chi.Router) {
				r.Use(requireAdminActor(emitter))
				r.Post("/admin/users/{id}/reset-mfa", handleAdminResetUserMFA(deps.UserMFAService))
			})
		})
	}
	if deps.SecurityPolicyService != nil {
		router.With(requireFreshQueryActorAllowMFAPending(deps.AuthService, deps.QueryExecutionAuth, emitter)).
			Get("/security-policy/me", handleGetMySecurityPolicy(deps.SecurityPolicyService))
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/security-policy", handleGetAdminSecurityPolicy(deps.SecurityPolicyService))
			r.Put("/admin/security-policy", handleUpdateAdminSecurityPolicy(deps.SecurityPolicyService))
		})
	}
	if deps.TeamService != nil {
		router.With(requireUser).Get("/teams", handleListPublicTeams(deps.TeamService))
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/teams", handleListAdminTeams(deps.TeamService))
			r.Post("/admin/teams", handleCreateTeam(deps.TeamService))
			r.Patch("/admin/teams/{id}", handleUpdateTeam(deps.TeamService))
			r.Delete("/admin/teams/{id}", handleArchiveTeam(deps.TeamService))
			r.Get("/admin/teams/{id}/members", handleListTeamMembers(deps.TeamService))
			r.Put("/admin/teams/{id}/members/{userId}", handleUpsertTeamMember(deps.TeamService))
			r.Delete("/admin/teams/{id}/members/{userId}", handleRemoveTeamMember(deps.TeamService))
			r.Put("/admin/teams/{id}/scopes", handleReplaceTeamScopes(deps.TeamService))
		})
	}
	if deps.WebhookService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/webhooks", handleListWebhooks(deps.WebhookService))
			r.Post("/admin/webhooks", handleCreateWebhook(deps.WebhookService))
			r.Post("/admin/webhooks/rewrap", handleRewrapWebhooks(deps.WebhookService))
			r.Patch("/admin/webhooks/{id}", handleUpdateWebhook(deps.WebhookService))
			r.Delete("/admin/webhooks/{id}", handleDeleteWebhook(deps.WebhookService))
			r.Post("/admin/webhooks/{id}/test", handleTestWebhook(deps.WebhookService))
			r.Get("/admin/webhooks/{id}/deliveries", handleListWebhookDeliveries(deps.WebhookService))
			r.Post("/admin/webhooks/{id}/deliveries/{deliveryId}/replay", handleReplayWebhookDelivery(deps.WebhookService))
		})
	}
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
		router.With(requireUser).Get("/incidents", handleListIncidents(deps.IncidentService))
		router.With(requireUser).Get("/incidents/{id}", handleGetIncident(deps.IncidentService))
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
		router.With(requireUser).Get("/governance-windows", handleListGovernanceWindows(deps.GovernanceWindowService))
		router.With(requireUser).Get("/governance-windows/{id}", handleGetGovernanceWindow(deps.GovernanceWindowService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/governance-windows", handleCreateGovernanceWindow(deps.GovernanceWindowService))
			r.Post("/governance-windows/{id}/cancel", handleCancelGovernanceWindow(deps.GovernanceWindowService))
		})
	}
	if deps.ChangeRequestService != nil {
		router.With(requireUser).Get("/changes", handleListChanges(deps.ChangeRequestService))
		router.With(requireUser).Get("/changes/{id}", handleGetChange(deps.ChangeRequestService))
		router.Group(func(r chi.Router) {
			r.Use(requireUser)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/changes", handleCreateChange(deps.ChangeRequestService))
			r.Patch("/changes/{id}", handlePatchChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/submit", handleSubmitChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/approve", handleApproveChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/reject", handleRejectChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/start", handleStartChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/complete", handleCompleteChange(deps.ChangeRequestService))
			r.Post("/changes/{id}/cancel", handleCancelChange(deps.ChangeRequestService))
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
		router.With(requireUser).Get("/runbooks", handleListRunbooks(deps.RunbookService))
		router.With(requireUser).Get("/runbooks/{id}", handleGetRunbook(deps.RunbookService))
		router.With(requireUser).Post("/runbooks/{id}/dry-run", handleDryRunRunbook(deps.RunbookService))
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
		router.With(requireUser).Get("/ops/discovery-runs", handleListDiscoveryRuns(deps.DiscoveryRunService))
	}
	if deps.SREMetricsService != nil {
		router.With(requireUser).Get("/ops/metrics/sre", handleGetSREMetrics(deps.SREMetricsService))
		router.With(requireUser).Get("/ops/metrics/sre/trends", handleGetSRETrends(deps.SREMetricsService))
	}
	if deps.QueryCredentialSecretService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/query-credential-secrets", handleListQueryCredentialSecrets(deps.QueryCredentialSecretService))
			r.Post("/admin/query-credential-secrets/rewrap", handleRewrapQueryCredentialSecrets(deps.QueryCredentialSecretService))
			r.Put("/admin/query-credential-secrets/{credentialRef}", handleUpsertQueryCredentialSecret(deps.QueryCredentialSecretService))
			r.Delete("/admin/query-credential-secrets/{credentialRef}", handleDeleteQueryCredentialSecret(deps.QueryCredentialSecretService))
		})
	}
	if deps.WorkbookEngineConfigService != nil {
		router.Group(func(r chi.Router) {
			r.Use(requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter))
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/workbook-engines", handleListWorkbookEngineConfigs(deps.WorkbookEngineConfigService))
			r.Get("/admin/workbook-engines/{resourceId}", handleGetWorkbookEngineConfig(deps.WorkbookEngineConfigService))
			r.Put("/admin/workbook-engines/{resourceId}", handleUpsertWorkbookEngineConfig(deps.WorkbookEngineConfigService))
			r.Delete("/admin/workbook-engines/{resourceId}", handleDeleteWorkbookEngineConfig(deps.WorkbookEngineConfigService))
		})
	}
	return router
}
