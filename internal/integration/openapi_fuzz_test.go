//go:build integration

// Package integration provides MySQL-backed integration tests.
package integration

import (
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/version"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

// TestOpenAPIFuzz starts a real ControlHub HTTP server backed by the
// disposable Testcontainers MySQL database, then invokes the
// scripts/openapi-fuzz.sh Schemathesis wrapper against it.
//
// This test validates that:
//   - no endpoint returns unexpected 5xx responses
//   - responses match declared OpenAPI schemas
//   - declared status codes and content types are respected
//   - query/path parameter edge cases do not crash handlers
//
// The database is disposable — write endpoints are exercised freely.
// The daily local controlhub database is never touched.
func TestOpenAPIFuzz(t *testing.T) {
	// Isolate the fuzz database from the shared globalEnv seed DB.
	// Schemathesis exercises write endpoints (PUT/POST/DELETE on resources,
	// profiles, relations, query credentials) freely; if those writes landed on
	// globalEnv they would corrupt the seed rows that later read-only assertions
	// (e.g. TestResourceRepository_DatabaseClusterOperationalSummary) depend on,
	// producing order-dependent flakes like ReplicaMemberCount dropping from 2 to
	// 1. The fuzz server therefore runs against a dedicated, fully-migrated
	// database that is dropped on cleanup.
	db := setupFuzzDB(t)

	// Pick a random available port.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find available port: %v", err)
	}
	addr := listener.Addr().String()
	baseURL := fmt.Sprintf("http://%s", addr)

	// Wire real dependencies (same as cmd/server/main.go but with test DB).
	dictRepo := mysql.NewDictionaryRepository(db)
	relationRepo := mysql.NewRelationRepository(db)

	resourceRepo := mysql.NewResourceRepository(db)
	profileSvc := service.NewProfileService(resourceRepo, resourceRepo)

	queryTargetRepo := mysql.NewQueryTargetRepository(db)
	queryExecutionRepo := mysql.NewQueryExecutionRepository(db)
	queryAccessRepo := mysql.NewQueryAccessRequestRepository(db)
	queryDisclosureRepo := mysql.NewQueryDisclosureRepository(db)
	queryAccessSvc := service.NewQueryAccessRequestService(queryAccessRepo, queryAccessRepo, wallClock{}).
		WithDisclosurePolicyReader(queryDisclosureRepo)
	queryWorkspaceSvc := service.NewQueryWorkspaceService(mysql.NewQueryWorkspaceRepository(db))
	envResolver := service.NewEnvCredentialResolver()
	credSecretRepo := mysql.NewQueryCredentialSecretRepository(db)
	credKeyring, err := credvault.NewDerivedKeyring("fuzz-test-jwt-secret", nil)
	if err != nil {
		t.Fatalf("credential vault keyring: %v", err)
	}
	targetPools := service.NewTargetPoolCache(service.TargetPoolCacheConfig{Clock: wallClock{}})
	t.Cleanup(targetPools.Close)
	credentialResolver := service.NewCompositeCredentialResolver(credSecretRepo, credKeyring, envResolver)
	queryCredentialSecretSvc := service.NewQueryCredentialSecretService(credSecretRepo, credKeyring, envResolver, targetPools, wallClock{})
	workbookEngineRepo := mysql.NewWorkbookEngineConfigRepository(db)
	workbookEngineConfigSvc := service.NewWorkbookEngineConfigService(workbookEngineRepo, resourceRepo, credentialResolver, targetPools)
	queryExecutionSvc := service.NewQueryExecutionService(
		queryTargetRepo,
		queryExecutionRepo,
		credentialResolver,
		service.NewMySQLQueryExecutor(service.QueryExecutorCaps{}),
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		wallClock{},
		service.NewMySQLSchemaInspector(),
		service.NewQueryDisclosureService(
			queryDisclosureRepo,
			queryDisclosureRepo,
			service.NewMySQLSchemaInspector(),
			queryTargetRepo,
		).WithRevealGrants(queryAccessRepo, wallClock{}),
	).WithDisclosureRevealGrants(queryAccessRepo)
	chPreview := service.NewCHPreview("", queryExecutionSvc, queryDisclosureRepo).WithTargetPoolCache(targetPools).WithManagedConfigStore(workbookEngineRepo)
	t.Cleanup(func() { _ = chPreview.Close() })
	redisWorksheet := service.NewRedisWorksheet("", queryExecutionSvc).WithTargetPoolCache(targetPools).WithManagedConfigStore(workbookEngineRepo)
	mongoWorksheet := service.NewMongoWorksheet("", queryExecutionSvc, "fuzz-test-jwt-secret").WithTargetPoolCache(targetPools).WithManagedConfigStore(workbookEngineRepo)
	queryCredentialSvc := service.NewQueryCredentialService(queryTargetRepo, queryExecutionRepo, credentialResolver)
	machinePrincipalSvc := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db))

	accessResolver := service.NewTargetAccessResolver(queryTargetRepo, queryExecutionRepo, credentialResolver)
	dataDictRepo := mysql.NewDataDictionaryRepository(db)
	dataDictionarySvc := service.NewDataDictionaryService(
		dataDictRepo,
		accessResolver,
		queryExecutionRepo,
	).WithTargetPoolCache(targetPools).
		WithConnectionLister(queryExecutionRepo)
	queryExplainSvc := service.NewQueryExplainService(
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		accessResolver,
		service.NewMySQLExplainExecutor(),
		service.NewExplainNormalizer(),
		wallClock{},
		service.NewExplainAuditRecorder(queryExecutionRepo),
	)

	userRepo := mysql.NewUserRepository(db)
	userMFARepo := mysql.NewUserMFARepository(db)
	teamRepo := mysql.NewTeamRepository(db)
	teamService := service.NewTeamService(teamRepo)
	securityPolicyRepo := mysql.NewSecurityPolicyRepository(db)
	securityPolicyService := service.NewSecurityPolicyService(securityPolicyRepo)
	authService := service.NewAuthService(userRepo, "fuzz-test-jwt-secret").WithMFATOTP(userMFARepo, credKeyring)
	userAdminService := service.NewUserAdminService(userRepo, authService)
	userMFAService := service.NewUserMFAService(userMFARepo, userRepo, authService, credKeyring, wallClock{}).WithSecurityPolicyReader(securityPolicyRepo)
	webhookRepo := mysql.NewWebhookRepository(db)
	webhookCipher, err := webhook.NewSecretCipher("fuzz-test-jwt-secret")
	if err != nil {
		t.Fatalf("webhook cipher: %v", err)
	}
	webhookDispatcher := webhook.NewDispatcher(webhookRepo, webhookCipher, webhook.DispatcherOptions{
		AllowPrivate: false,
		AttemptTime:  250 * time.Millisecond,
	})
	t.Cleanup(webhookDispatcher.Close)
	webhookService := service.NewWebhookService(webhookRepo, webhookCipher, webhookDispatcher, false)
	queryCredentialSecretSvc.WithWebhookEmitter(webhookDispatcher)
	teamService.WithWebhookEmitter(webhookDispatcher)
	securityPolicyService.WithWebhookEmitter(webhookDispatcher)
	workbookEngineConfigSvc.WithWebhookEmitter(webhookDispatcher)
	expectedMigrationVersion, err := migrations.LatestVersion()
	if err != nil {
		t.Fatalf("latest migration version: %v", err)
	}
	readinessChecker := mysql.NewReadinessChecker(db, expectedMigrationVersion)
	fuzzTopology := service.NewTopologyService(relationRepo)
	fuzzDeploymentRepo := mysql.NewDeploymentRepository(db)
	alertIntegrationRepo := mysql.NewAlertIntegrationRepository(db)
	alertRateLimitRepo := mysql.NewAlertIngestRateLimitRepository(db)
	incidentRepo := mysql.NewIncidentRepository(db)
	alertIntegrationSvc := service.NewAlertIntegrationService(alertIntegrationRepo, credKeyring, wallClock{})
	alertIntakeSvc := service.NewAlertIntakeService(alertIntegrationSvc, alertIntegrationRepo, alertRateLimitRepo, wallClock{})
	incidentSvc := service.NewIncidentService(incidentRepo, fuzzTopology, fuzzDeploymentRepo, wallClock{})
	postmortemDraftSvc := service.NewPostmortemDraftService(mysql.NewPostmortemDraftRepository(db), wallClock{})
	oncallSvc := service.NewOncallService(mysql.NewOncallRepository(db), wallClock{})
	escalationPolicySvc := service.NewEscalationPolicyService(mysql.NewEscalationRepository(db), wallClock{})
	blastRadiusSvc := service.NewBlastRadiusService(mysql.NewBlastRadiusRepository(db, relationRepo), wallClock{})
	probeConfigSvc := service.NewProbeConfigService(mysql.NewProbeConfigRepository(db))
	govWindowRepo := mysql.NewGovernanceWindowRepository(db)
	govWindowSvc := service.NewGovernanceWindowService(govWindowRepo, wallClock{})
	changeReqSvc := service.NewChangeRequestService(mysql.NewChangeRequestRepository(db), wallClock{})
	runbookTargetRepo := mysql.NewRunbookTargetRepository(db)
	runbookTargetSvc := service.NewRunbookTargetService(runbookTargetRepo, credKeyring, false, wallClock{})
	runbookRepo := mysql.NewRunbookRepository(db)
	runbookSvc := service.NewRunbookService(runbookRepo, runbookTargetRepo, govWindowRepo, incidentRepo, blastRadiusSvc, wallClock{})
	runbookExecSvc := service.NewRunbookExecutionService(mysql.NewRunbookExecutionRepository(db), runbookRepo, service.NewRunbookExecutor(credKeyring, false, wallClock{}), wallClock{})
	discoveryRunSvc := service.NewDiscoveryRunService(mysql.NewDiscoveryRunRepository(db))
	sreMetricsSvc := service.NewSREMetricsService(mysql.NewSREMetricsRepository(db, nil), wallClock{})
	serviceSLOSvc := service.NewServiceSLOService(mysql.NewServiceSLORepository(db), wallClock{})
	imCallbackRepo := mysql.NewIMCallbackRepository(db)
	imApprovalRepo := mysql.NewIMApprovalRepository(db)
	imCallbackSvc := service.NewIMCallbackService(imCallbackRepo, imApprovalRepo, userRepo, alertRateLimitRepo, credKeyring, wallClock{})
	ciIntegrationRepo := mysql.NewCIIntegrationRepository(db)
	ciIntegrationSvc := service.NewCIIntegrationService(ciIntegrationRepo, alertRateLimitRepo, credKeyring, wallClock{})
	kmsSecuritySvc := service.NewKMSSecurityService(mysql.NewVaultSecurityRepository(db), credKeyring, "fuzz-test-jwt-secret", wallClock{})
	complianceSvc := service.NewComplianceService(
		mysql.NewComplianceRepository(db),
		credKeyring,
		service.AuthAuditPersistenceFailures.Value,
		queryExecutionSvc.QueryEvidencePersistenceFailures,
		wallClock{},
	)
	scheduledJobSvc := service.NewScheduledJobService(mysql.NewScheduledJobRepository(db), wallClock{})
	expiryRadarSvc := service.NewExpiryRadarService(mysql.NewExpiryRadarRepository(db), wallClock{})
	dbHealthDigestSvc := service.NewDBHealthDigestService(mysql.NewDBHealthDigestRepository(db), wallClock{})
	statusPageSvc := service.NewStatusPageService(mysql.NewStatusPageRepository(db))
	phase3Guard := service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500})
	sqlPrecheckInspector := service.NewSQLPrecheckInspector(
		phase3Guard,
		accessResolver,
		service.NewMySQLExplainExecutor(),
		service.NewExplainNormalizer(),
		wallClock{},
	)
	sqlAuditRuleSvc := service.NewSQLAuditRuleService(mysql.NewSQLAuditRuleRepository(db))
	sqlPrecheckSvc := service.NewSQLPrecheckService(mysql.NewSQLPrecheckRepository(db), sqlPrecheckInspector, wallClock{}).
		WithSQLAuditRuleService(sqlAuditRuleSvc)
	changeReqSvc.WithSQLPrecheckPreparer(sqlPrecheckSvc)
	teamSnippetSvc := service.NewTeamSQLSnippetService(mysql.NewTeamSQLSnippetRepository(db), phase3Guard)
	dbDiagRepo := mysql.NewDBDiagnosticsRepository(db)
	dbDiagnosticsSvc := service.NewDBDiagnosticsService(
		dbDiagRepo,
		credKeyring,
		nil,
		config.DBDiagnosticsConfig{IsProduction: true, AllowPrivate: false},
		wallClock{},
	).WithStepUpVerifier(userMFAService).
		WithRemediationRepo(dbDiagRepo).
		WithSweepRepo(dbDiagRepo).
		WithSlowQueryRepo(dbDiagRepo).
		WithTableWorkloadRepo(dbDiagRepo).
		WithHealthProfileRepo(dbDiagRepo).
		WithTableLifecycleDeps(dbDiagRepo, blastRadiusSvc).
		WithDraftStore(mysql.NewChangeRequestRepository(db)).
		WithSQLAuditRuleService(sqlAuditRuleSvc)
	sqlExecCredRepo := mysql.NewDBExecCredentialRepository(db)
	sqlExecRunnerRepo := mysql.NewDBDDLRunnerRepository(db)
	sqlExecPlanRepo := mysql.NewSQLExecPlanRepository(db)
	sqlExecRepo := mysql.NewSQLExecRepository(db)
	sqlExecCfg := config.SQLExecConfig{IsProduction: true, AllowPrivate: false}
	dbExecCredSvc := service.NewDBExecCredentialService(sqlExecCredRepo, credKeyring, sqlExecCfg, wallClock{})
	dbDDLRunnerSvc := service.NewDBDDLRunnerService(sqlExecRunnerRepo, credKeyring, wallClock{})
	sqlExecPlanSvc := service.NewSQLExecPlanService(sqlExecPlanRepo, sqlExecCredRepo, credKeyring, sqlExecCfg, nil, wallClock{}).
		WithSQLAuditRuleService(sqlAuditRuleSvc)
	maintRepo := mysql.NewDBMaintenanceRepository(db)
	sqlExecPlanSvc.WithMaintenanceRepo(maintRepo)
	dbMaintenanceSvc := service.NewDBMaintenanceService(
		maintRepo,
		sqlExecCredRepo,
		dbDiagRepo,
		credKeyring,
		sqlExecCfg,
		config.DBDiagnosticsConfig{IsProduction: true, AllowPrivate: false},
		wallClock{},
	)
	sqlExecSvc := service.NewSQLExecService(sqlExecRepo, userMFAService, wallClock{}).WithRollbackSupport(credKeyring, sqlExecCfg)
	gitopsSQLSvc := service.NewGitOpsSQLService(mysql.NewGitOpsSQLRepository(db), alertRateLimitRepo, credKeyring, nil, wallClock{}).
		WithSSRFPolicy(sqlExecCfg.SSRFPolicy(), false).
		WithSQLAuditRuleService(sqlAuditRuleSvc)
	sqlRolloutSvc := service.NewSQLRolloutService(mysql.NewSQLRolloutRepository(db, 0), sqlExecPlanSvc, sqlExecSvc, wallClock{})
	personalBudget := mysql.NewPersonalQueryBudget(db, 30, 1000)
	presenceSvc := service.NewPresenceService(mysql.NewPresenceRepository(db), wallClock{})
	aiProxySvc := service.NewAIProxyService(nil).WithTransport(fuzzAIProxyTransport{})
	alertIntakeSvc.WithMaintenanceWindowReader(govWindowRepo)
	incidentSvc.WithRunbookSuggester(runbookRepo)
	deps := api.Dependencies{
		CHPreview:               chPreview,
		RedisWorksheet:          redisWorksheet,
		MongoWorksheet:          mongoWorksheet,
		ResourceService:         service.NewResourceService(resourceRepo, relationRepo),
		RelationService:         service.NewRelationService(relationRepo),
		TopologyService:         fuzzTopology,
		DeploymentService:       service.NewDeploymentService(fuzzDeploymentRepo, fuzzTopology, wallClock{}).WithInvestigationRuns(mysql.NewInvestigationRunRepository(db)),
		AuditService:            service.NewAuditService(mysql.NewAuditRepository(db)),
		AuthService:             authService,
		UserAdminService:        userAdminService,
		UserMFAService:          userMFAService,
		TeamService:             teamService,
		SecurityPolicyService:   securityPolicyService,
		WebhookService:          webhookService,
		AlertIntegrationService: alertIntegrationSvc,
		AlertIntakeService:      alertIntakeSvc,
		IncidentService:         incidentSvc,
		PostmortemDraftService:  postmortemDraftSvc,
		OncallService:           oncallSvc,
		EscalationPolicyService: escalationPolicySvc,
		BlastRadiusService:      blastRadiusSvc,
		ProbeConfigService:      probeConfigSvc,
		GovernanceWindowService: govWindowSvc,
		ChangeRequestService:    changeReqSvc,
		ChangePreflightService:  service.NewChangePreflightService(mysql.NewChangePreflightRepository(db), blastRadiusSvc, wallClock{}),
		ApprovalWorkflowService: service.NewApprovalWorkflowService(mysql.NewApprovalWorkflowRepository(db), wallClock{}),
		RunbookTargetService:    runbookTargetSvc,
		RunbookService:          runbookSvc,
		RunbookExecutionService: runbookExecSvc,
		DiscoveryRunService:     discoveryRunSvc,
		SREMetricsService:       sreMetricsSvc,
		ServiceSLOService:       serviceSLOSvc,
		IMCallbackService:       imCallbackSvc,
		CIIntegrationService:    ciIntegrationSvc,
		KMSSecurityService:      kmsSecuritySvc,
		ComplianceService:       complianceSvc,
		ScheduledJobService:     scheduledJobSvc,
		ExpiryRadarService:      expiryRadarSvc,
		DBHealthDigestService:   dbHealthDigestSvc,
		StatusPageService:       statusPageSvc,
		SQLPrecheckService:      sqlPrecheckSvc,
		SQLAuditRuleService:     sqlAuditRuleSvc,
		DataDictionaryService:   dataDictionarySvc,
		TeamSQLSnippetService:   teamSnippetSvc,
		DBDiagnosticsService:    dbDiagnosticsSvc,
		DBMaintenanceService:    dbMaintenanceSvc,
		IncidentForensicsService: service.NewIncidentForensicsService(
			mysql.NewIncidentForensicsRepository(db),
			dbDiagRepo,
			dbDiagRepo,
			credKeyring,
			nil,
			config.DBDiagnosticsConfig{IsProduction: true, AllowPrivate: false},
			wallClock{},
		),
		DBExecCredentialService:      dbExecCredSvc,
		DBDDLRunnerService:           dbDDLRunnerSvc,
		SQLExecPlanService:           sqlExecPlanSvc,
		SQLExecService:               sqlExecSvc,
		GitOpsSQLService:             gitopsSQLSvc,
		SQLRolloutService:            sqlRolloutSvc,
		PersonalQueryBudget:          personalBudget,
		ReadinessChecker:             readinessChecker,
		ProfileService:               profileSvc,
		EnvironmentService:           service.NewEnvironmentService(dictRepo),
		OwnerService:                 service.NewOwnerService(dictRepo),
		RoleService:                  service.NewRoleService(dictRepo),
		ResourceTypeService:          service.NewResourceTypeService(dictRepo),
		RelationTypeService:          service.NewRelationTypeService(dictRepo),
		LifecycleStatusService:       service.NewLifecycleStatusService(dictRepo),
		HealthStatusService:          service.NewHealthStatusService(dictRepo),
		ResourceSubtypeService:       service.NewResourceSubtypeService(),
		QueryTargetService:           service.NewQueryTargetService(queryTargetRepo).WithCredentialReader(queryExecutionRepo).WithCredentialResolver(credentialResolver),
		QueryCredentialService:       queryCredentialSvc,
		QueryCredentialSecretService: queryCredentialSecretSvc,
		WorkbookEngineConfigService:  workbookEngineConfigSvc,
		OnboardingSummaryService: service.NewOnboardingSummaryService(
			mysql.NewOnboardingSummaryRepository(db),
			service.OnboardingSummaryConfig{
				ServerVersion:   version.Tag(),
				EnvironmentMode: model.EnvironmentModeNonProduction,
			},
			wallClock{},
		).WithCredentialResolver(credentialResolver),
		PersonalTableSchemaService:     queryExecutionSvc,
		PGLockEvidenceService:          queryExecutionSvc,
		QueryExecutionService:          queryExecutionSvc,
		QueryExecutionStatementService: queryExecutionSvc,
		QueryWorkspaceService:          queryWorkspaceSvc,
		QueryExplainService:            queryExplainSvc,
		QuerySchemaService:             service.NewQuerySchemaService(accessResolver, service.NewMySQLSchemaInspector(), service.NewQuerySchemaCache(256, wallClock{}), queryExecutionRepo, wallClock{}).WithDataDictionaryReader(dataDictRepo),
		QuerySavedStatementService: service.NewQuerySavedStatementService(
			mysql.NewQuerySavedStatementRepository(db),
			mysql.NewQuerySavedStatementRepository(db),
			queryTargetRepo,
			service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		),
		QueryAccessRequestService: queryAccessSvc,
		QueryDisclosureService: service.NewQueryDisclosureService(
			mysql.NewQueryDisclosureRepository(db),
			mysql.NewQueryDisclosureRepository(db),
			service.NewMySQLSchemaInspector(),
			queryTargetRepo,
		),
		SchemaDiffService: service.NewSchemaDiffService(
			accessResolver,
			mysql.NewChangeRequestRepository(db),
			queryExecutionRepo,
			wallClock{},
		).WithTargetPoolCache(targetPools).WithActiveQueryRegistry(queryExecutionSvc.ActiveQueryRegistry()).WithDisclosurePolicyReader(queryDisclosureRepo).WithSQLAuditRuleService(sqlAuditRuleSvc),
		DisclosureDiscoveryService: service.NewDisclosureDiscoveryService(
			accessResolver,
			queryDisclosureRepo,
			wallClock{},
		).WithTargetPoolCache(targetPools).WithCatalogNotesReader(dataDictRepo),
		MCPGovernanceService: service.NewMCPGovernanceService(
			accessResolver,
			mysql.NewChangeRequestRepository(db),
			queryDisclosureRepo,
			wallClock{},
		).WithTargetPoolCache(targetPools).WithSQLAuditRuleService(sqlAuditRuleSvc),
		DataExportService: service.NewDataExportService(
			mysql.NewDataExportRepository(db),
			service.NewDefaultDataExportRunner(
				accessResolver,
				service.NewQueryDisclosureService(
					queryDisclosureRepo,
					queryDisclosureRepo,
					service.NewMySQLSchemaInspector(),
					queryTargetRepo,
				),
				queryDisclosureRepo,
				targetPools,
			),
			credKeyring,
			userMFAService,
			wallClock{},
		),
		NamedInventoryViewService: service.NewNamedInventoryViewService(mysql.NewNamedInventoryViewRepository(db)),
		MachinePrincipalService:   machinePrincipalSvc,
		MachineCredentialService:  machinePrincipalSvc,
		GitServiceCatalogService:  service.NewGitServiceCatalogService(resourceRepo, 1),
		PresenceService:           presenceSvc,
		AIProxyService:            aiProxySvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: time.Now,
		},
	}
	router := api.NewRouter(deps)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		path := "/inventory/views"
		if method == http.MethodPut || method == http.MethodDelete {
			path += "/1"
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		if recorder.Code == http.StatusNotFound {
			t.Fatalf("fuzz router omitted %s %s", method, path)
		}
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, model.GitServiceCatalogScanPath},
		{http.MethodPost, "/admin/service-deployments"},
		{http.MethodGet, "/resources/1/deployment-investigation"},
		{http.MethodGet, "/resources/1/service-investigation"},
		{http.MethodPost, "/resources/1/investigations"},
		{http.MethodGet, "/me/investigations"},
		{http.MethodGet, "/me/investigations/1"},
		{http.MethodPost, "/me/investigations/1/rerun"},
		{http.MethodGet, "/investigations"},
		{http.MethodGet, "/investigations/1"},
		{http.MethodPost, "/investigations/1/rerun"},
		{http.MethodGet, "/query-targets/1/personal-table-schema"},
		{http.MethodGet, "/query-executions/active"},
		{http.MethodPost, "/query-executions/active/aq_0123456789abcdef0123456789abcdef/kill"},
		{http.MethodPost, "/query-access-requests"},
		{http.MethodGet, "/query-access-requests"},
		{http.MethodPost, "/query-access-requests/1/cancel"},
		{http.MethodPost, "/query-access-requests/1/approve"},
		{http.MethodPost, "/query-access-requests/1/reject"},
		{http.MethodPost, "/query-access-requests/1/revoke"},
		{http.MethodGet, "/admin/machine-principals"},
		{http.MethodPost, "/admin/machine-principals"},
		{http.MethodPost, "/admin/machine-credentials/1/rotate"},
		{http.MethodPost, "/admin/machine-credentials/1/revoke"},
		{http.MethodGet, "/admin/query-credential-secrets"},
		{http.MethodPost, "/admin/query-credential-secrets/rewrap"},
		{http.MethodPut, "/admin/query-credential-secrets/ORDER_MYSQL_RO"},
		{http.MethodDelete, "/admin/query-credential-secrets/ORDER_MYSQL_RO"},
		{http.MethodGet, "/admin/workbook-engines"},
		{http.MethodGet, "/admin/workbook-engines/1"},
		{http.MethodPut, "/admin/workbook-engines/1"},
		{http.MethodDelete, "/admin/workbook-engines/1"},
		{http.MethodGet, "/me/mfa/totp"},
		{http.MethodPost, "/me/mfa/totp/enroll"},
		{http.MethodPost, "/me/mfa/totp/verify"},
		{http.MethodPost, "/me/mfa/totp/recovery-codes/regenerate"},
		{http.MethodPost, "/me/mfa/totp/disable"},
		{http.MethodPost, "/admin/users/1/reset-mfa"},
		{http.MethodGet, "/security-policy/me"},
		{http.MethodGet, "/admin/security-policy"},
		{http.MethodPut, "/admin/security-policy"},
		{http.MethodGet, "/teams"},
		{http.MethodGet, "/admin/teams"},
		{http.MethodPost, "/admin/teams"},
		{http.MethodPatch, "/admin/teams/1"},
		{http.MethodDelete, "/admin/teams/1"},
		{http.MethodGet, "/admin/teams/1/members"},
		{http.MethodPut, "/admin/teams/1/members/1"},
		{http.MethodDelete, "/admin/teams/1/members/1"},
		{http.MethodPut, "/admin/teams/1/scopes"},
		{http.MethodGet, "/admin/webhooks/1/deliveries"},
		{http.MethodPost, "/admin/webhooks/1/deliveries/1/replay"},
		{http.MethodPost, "/admin/webhooks/rewrap"},
		{http.MethodPost, "/api/v1/alert-webhooks/test-integration-key"},
		{http.MethodGet, "/admin/alert-integrations"},
		{http.MethodPost, "/admin/alert-integrations"},
		{http.MethodPatch, "/admin/alert-integrations/1"},
		{http.MethodDelete, "/admin/alert-integrations/1"},
		{http.MethodPost, "/admin/alert-integrations/1/rotate-secret"},
		{http.MethodGet, "/alert-silences"},
		{http.MethodPost, "/alert-silences"},
		{http.MethodDelete, "/alert-silences/1"},
		{http.MethodGet, "/incidents"},
		{http.MethodPost, "/incidents"},
		{http.MethodGet, "/incidents/1"},
		{http.MethodPost, "/incidents/1/acknowledge"},
		{http.MethodPost, "/incidents/1/mitigate"},
		{http.MethodPost, "/incidents/1/resolve"},
		{http.MethodPost, "/incidents/1/reopen"},
		{http.MethodPost, "/incidents/1/notes"},
		{http.MethodPut, "/incidents/1/postmortem"},
		{http.MethodPost, "/incidents/1/link-investigation"},
		{http.MethodGet, "/governance-windows"},
		{http.MethodPost, "/governance-windows"},
		{http.MethodGet, "/governance-windows/1"},
		{http.MethodPost, "/governance-windows/1/cancel"},
		{http.MethodGet, "/changes"},
		{http.MethodPost, "/changes"},
		{http.MethodGet, "/changes/1"},
		{http.MethodPatch, "/changes/1"},
		{http.MethodPost, "/changes/1/submit"},
		{http.MethodPost, "/changes/1/approve"},
		{http.MethodPost, "/changes/1/reject"},
		{http.MethodPost, "/changes/1/start"},
		{http.MethodPost, "/changes/1/complete"},
		{http.MethodPost, "/changes/1/cancel"},
		{http.MethodGet, "/admin/runbook-targets"},
		{http.MethodPost, "/admin/runbook-targets"},
		{http.MethodGet, "/admin/runbook-targets/1"},
		{http.MethodPatch, "/admin/runbook-targets/1"},
		{http.MethodDelete, "/admin/runbook-targets/1"},
		{http.MethodGet, "/runbooks"},
		{http.MethodPost, "/runbooks"},
		{http.MethodGet, "/runbooks/1"},
		{http.MethodPost, "/runbooks/1/versions"},
		{http.MethodPost, "/runbooks/1/publish"},
		{http.MethodPost, "/runbooks/1/archive"},
		{http.MethodPost, "/runbooks/1/dry-run"},
		{http.MethodPost, "/runbooks/1/executions"},
		{http.MethodGet, "/runbook-executions"},
		{http.MethodGet, "/runbook-executions/1"},
		{http.MethodPost, "/runbook-executions/1/approve"},
		{http.MethodPost, "/runbook-executions/1/reject"},
		{http.MethodPost, "/runbook-executions/1/execute"},
		{http.MethodPost, "/runbook-executions/1/cancel"},
		{http.MethodPost, "/admin/runbook-targets/rewrap"},
		{http.MethodGet, "/ops/discovery-runs"},
		{http.MethodGet, "/ops/metrics/sre"},
		{http.MethodGet, "/ops/metrics/sre/trends"},
		{http.MethodPost, "/api/v1/im-callbacks/test-callback-key"},
		{http.MethodGet, "/admin/im-callbacks"},
		{http.MethodPost, "/admin/im-callbacks"},
		{http.MethodGet, "/admin/im-callbacks/1"},
		{http.MethodPatch, "/admin/im-callbacks/1"},
		{http.MethodDelete, "/admin/im-callbacks/1"},
		{http.MethodPost, "/admin/im-callbacks/rewrap"},
		{http.MethodGet, "/admin/im-identities"},
		{http.MethodPost, "/admin/im-identities"},
		{http.MethodDelete, "/admin/im-identities/1"},
		{http.MethodPost, "/api/v1/ci-webhooks/test-ci-key"},
		{http.MethodGet, "/admin/ci-integrations"},
		{http.MethodPost, "/admin/ci-integrations"},
		{http.MethodGet, "/admin/ci-integrations/1"},
		{http.MethodPatch, "/admin/ci-integrations/1"},
		{http.MethodDelete, "/admin/ci-integrations/1"},
		{http.MethodPost, "/admin/ci-integrations/rewrap"},
		{http.MethodGet, "/admin/security/kms-status"},
		{http.MethodPost, "/admin/security/kms-test"},
		{http.MethodPost, "/admin/security/vault/rewrap"},
		{http.MethodGet, "/admin/compliance/posture"},
		{http.MethodGet, "/admin/compliance/evidence-packs"},
		{http.MethodPost, "/admin/compliance/evidence-packs"},
		{http.MethodPost, "/changes/sql-lint"},
		{http.MethodGet, "/changes/1/sql-prechecks"},
		{http.MethodPost, "/changes/1/sql-prechecks"},
		{http.MethodGet, "/changes/1/sql-prechecks/1"},
		{http.MethodGet, "/sql-audit-rules"},
		{http.MethodPut, "/admin/sql-audit-rules"},
		{http.MethodPost, "/admin/sql-audit-rules/reset"},
		{http.MethodGet, "/query/team-snippets"},
		{http.MethodPost, "/query/team-snippets"},
		{http.MethodGet, "/query/team-snippets/1"},
		{http.MethodPatch, "/query/team-snippets/1"},
		{http.MethodDelete, "/query/team-snippets/1"},
		{http.MethodGet, "/admin/db-diagnostic-credentials"},
		{http.MethodPost, "/admin/db-diagnostic-credentials"},
		{http.MethodPut, "/admin/db-diagnostic-credentials/1"},
		{http.MethodDelete, "/admin/db-diagnostic-credentials/1"},
		{http.MethodPost, "/admin/db-diagnostic-credentials/1/test"},
		{http.MethodGet, "/admin/db-diagnostic-targets"},
		{http.MethodPost, "/admin/db-diagnostic-targets"},
		{http.MethodPut, "/admin/db-diagnostic-targets/1"},
		{http.MethodDelete, "/admin/db-diagnostic-targets/1"},
		{http.MethodGet, "/admin/db-health-scoring-policies"},
		{http.MethodPut, "/admin/db-health-scoring-policies/default"},
		{http.MethodDelete, "/admin/db-health-scoring-policies/engine:mysql"},
		{http.MethodGet, "/databases/health-summary"},
		{http.MethodGet, "/databases/1/health-profile"},
		{http.MethodGet, "/databases/1/tables/lifecycle"},
		{http.MethodGet, "/databases/1/diagnostics/overview"},
		{http.MethodGet, "/databases/1/diagnostics/history"},
		{http.MethodGet, "/databases/1/pg-maintenance-advisor"},
		{http.MethodGet, "/databases/1/remediations"},
		{http.MethodPost, "/databases/1/remediations"},
		{http.MethodGet, "/databases/1/maintenance-lock"},
		{http.MethodPost, "/databases/1/maintenance/archive-estimate"},
		{http.MethodGet, "/databases/1/maintenance/ghost-orphans"},
		{http.MethodGet, "/db-execution-credentials"},
		{http.MethodPut, "/query-disclosure-policies/bulk"},
		{http.MethodGet, "/admin/db-execution-credentials"},
		{http.MethodPost, "/admin/db-execution-credentials"},
		{http.MethodPut, "/admin/db-execution-credentials/1"},
		{http.MethodDelete, "/admin/db-execution-credentials/1"},
		{http.MethodPost, "/admin/db-execution-credentials/1/test"},
		{http.MethodGet, "/changes/1/execution-plans"},
		{http.MethodPost, "/changes/1/execution-plans"},
		{http.MethodGet, "/changes/1/execution"},
		{http.MethodPost, "/changes/1/execution"},
		{http.MethodPost, "/changes/1/execution/control"},
		{http.MethodPost, "/changes/1/execution/rollback"},
		{http.MethodPost, "/changes/1/execution/reconcile"},
		{http.MethodPost, "/changes/1/execution/schedule"},
		{http.MethodPost, "/changes/1/execution/schedule/cancel"},
		{http.MethodGet, "/changes/1/preflight"},
		{http.MethodPost, "/changes/1/preflight"},
		{http.MethodGet, "/changes/1/preflight/history"},
		{http.MethodGet, "/sql-rollouts/1/stages/1/preflight"},
		{http.MethodGet, "/admin/approval-workflows"},
		{http.MethodPost, "/admin/approval-workflows"},
		{http.MethodPut, "/admin/approval-workflows/1"},
		{http.MethodDelete, "/admin/approval-workflows/1"},
		{http.MethodGet, "/me/profile"},
		{http.MethodPatch, "/me/profile"},
		{http.MethodPost, "/presence/heartbeat"},
		{http.MethodGet, "/presence"},
		{http.MethodGet, "/agent-bridge/install-info"},
		{http.MethodGet, "/agent-bridge/install.sh"},
		{http.MethodGet, "/agent-bridge/install.ps1"},
		{http.MethodPost, "/ai-assistant/proxy/chat"},
		{http.MethodGet, "/schema-catalog/search"},
		{http.MethodGet, "/schema-catalog/notes"},
		{http.MethodPut, "/schema-catalog/notes"},
		{http.MethodDelete, "/schema-catalog/notes/1"},
		{http.MethodGet, "/me/favorite-tables"},
		{http.MethodPut, "/me/favorite-tables"},
		{http.MethodDelete, "/me/favorite-tables"},
		{http.MethodGet, "/query-targets/1/er-graph"},
	} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(route.method, route.path, nil))
		if recorder.Code == http.StatusNotFound {
			t.Fatalf("fuzz router omitted %s %s", route.method, route.path)
		}
	}

	server := &http.Server{Handler: router}
	// Start server in background.
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			t.Errorf("server error: %v", err)
		}
	}()
	t.Cleanup(func() {
		server.Close()
	})

	// Wait for server to be ready.
	if !waitForServer(t, baseURL, 10*time.Second) {
		t.Fatal("server did not become ready within timeout")
	}

	// Locate the openapi-fuzz.sh script.
	scriptPath := resolveScript(t, "openapi-fuzz.sh")

	// Run Schemathesis via the shell wrapper.
	t.Logf("Invoking Schemathesis against %s", baseURL)
	cmd := exec.Command("/bin/bash", scriptPath, baseURL)
	// Provision this test's own admin actor on the dedicated disposable fuzz DB
	// (dropped in setupFuzzDB cleanup; RESTRICT FKs on incident/alert evidence
	// prevent deleting the actor row independently of dropping the fuzz schema).
	_ = insertAuthzTestUser(t, db, "fuzz-admin@example.com", "admin")
	login, err := authService.Login("fuzz-admin@example.com", "secret123")
	if err != nil {
		t.Fatalf("login fuzz admin: %v", err)
	}
	cmd.Env = append(os.Environ(), "CONTROLHUB_FUZZ_BEARER_TOKEN="+login.Token)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		// Schemathesis exits non-zero when it finds violations.
		// Report them as test failures.
		t.Errorf("Schemathesis found contract violations: %v", err)
	}
}

// waitForServer polls the /health endpoint until the server responds.
func waitForServer(t *testing.T, baseURL string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 1 * time.Second}

	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// resolveScript finds a script in the project's scripts/ directory.
func resolveScript(t *testing.T, name string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine test file path")
	}
	dir := filepath.Join(filepath.Dir(thisFile), "..", "..", "scripts", name)
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("script not found at %s: %v", abs, err)
	}
	return abs
}

// wallClock implements service.Clock with the wall clock for integration tests.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// fuzzAIProxyTransport prevents OpenAPI fuzzing from dialing arbitrary
// generated public hostnames (e.g. https://A.COM) on the live internet after
// AIProxyService validation and SSRF policy checks have passed.
type fuzzAIProxyTransport struct{}

func (fuzzAIProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := `{"model":"gpt-fuzz","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	if req.Header.Get("x-api-key") != "" {
		body = `{"type":"message","model":"claude-fuzz","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// setupFuzzDB provisions a dedicated, fully-migrated database on the shared
// Testcontainers MySQL instance for the OpenAPI fuzz server. It mirrors the
// shared globalEnv schema+seed without sharing globalEnv's tables, so the free
// writes Schemathesis performs can never contaminate the seed rows other
// integration tests assert against. The database is dropped on cleanup.
func setupFuzzDB(t *testing.T) *sql.DB {
	t.Helper()
	dbName := uniqueImportDBName("fuzz")
	adminDB := setupTestDB(t)
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })

	fuzzDB := openNamedTestDB(t, dbName)
	applyMigrations(t, fuzzDB)
	return fuzzDB
}
