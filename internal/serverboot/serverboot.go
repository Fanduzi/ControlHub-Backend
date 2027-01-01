// Package serverboot assembles the production HTTP dependency graph once for
// both entry points that must serve the identical governed surface.
package serverboot

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"log"
	"os"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/pgsql"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

// Parts exposes the concrete services an explicit test-only assembly may
// additionally gate (e.g. the E2E fixture listener calls
// QueryExecutionService.WithPGHTTPEntries and
// QueryTargetService.WithConnectionLister). cmd/server discards it; the
// production binary can open the PostgreSQL HTTP gate only through the
// cfg.PGHTTPEntries deployment flag, never through Parts.
type Parts struct {
	MachinePrincipals *service.MachinePrincipalService
	// QueryExecutionService is the concrete execution service; its
	// WithPGHTTPEntries capability is enabled by Build only when
	// cfg.PGHTTPEntries is on.
	QueryExecutionService *service.QueryExecutionService
	// QueryTargetService is the concrete target read model; its
	// WithConnectionLister connections[] projection is wired by Build only
	// when cfg.PGHTTPEntries is on, in the same branch as the HTTP entries.
	QueryTargetService *service.QueryTargetService
	// QueryExecutions is the shared execution repository, also the
	// QueryConnectionLister a fixture assembly may wire onto the target read
	// model.
	QueryExecutions *mysql.QueryExecutionRepository
	// TargetPools owns bounded read-only target connection pools shared across
	// query execution, explain, and schema services. Callers should call Close
	// on graceful shutdown after HTTP draining finishes.
	TargetPools *service.TargetPoolCache
	// ControlPlaneStore owns the lock-free RCU control-plane snapshot and its
	// background epoch poller. Stopped cleanly by Close().
	ControlPlaneStore *readmodel.Store
	// AuditGroupCommitter owns the synchronous execution+audit batch committer.
	// Drained and stopped cleanly by Close().
	AuditGroupCommitter *mysql.AuditGroupCommitter
	// BuiltinScheduler runs multi-replica HA scheduled jobs (active probes, TLS scans,
	// expiry radar sweeps, read-only runbook dry-runs). Closed STRICTLY BEFORE
	// OutboxWorker, WebhookDispatcher, ControlPlaneStore, and DB (ADR-3 / W1-P0-6).
	BuiltinScheduler *service.BuiltinScheduler
	// EscalationTicker polls triggered incidents for multi-tier HA escalations.
	// Closed strictly BEFORE OutboxWorker, WebhookDispatcher, and DB ([W2-P0-5]).
	EscalationTicker *service.EscalationTicker
	// OutboxWorker drains durable ops_event_outbox rows through WebhookDispatcher.
	// Closed BEFORE WebhookDispatcher and DB ([W1-P0-19]).
	OutboxWorker *outbox.Worker
	// WebhookDispatcher owns the bounded async outbound webhook worker pool.
	// Drained cleanly by Close().
	WebhookDispatcher *webhook.Dispatcher
	// ActiveQueryRegistry owns the multi-replica active-query lease heartbeat
	// and cancel-poll loop. Stopped cleanly by Close().
	ActiveQueryRegistry *service.ActiveQueryRegistry
	// LoginRateLimiter owns the multi-replica login rate-limit stale-row prune
	// loop. Stopped cleanly by Close().
	LoginRateLimiter *api.LoginRateLimiter
	// UserMFAService exposes the concrete MFA service for deterministic test clock wiring.
	UserMFAService *service.UserMFAService
	// DBDiagnosticsService exposes the concrete database diagnostics & remediation service.
	DBDiagnosticsService *service.DBDiagnosticsService
	// DBMaintenanceService exposes v1.24.0 cluster lock, archive estimate, and gh-ost orphan services.
	DBMaintenanceService *service.DBMaintenanceService
	// IncidentForensicsService owns the bounded async alert auto-forensics worker pool.
	// Drained cleanly by Close() before OutboxWorker, WebhookDispatcher, TargetPools, and VaultKeyring.
	IncidentForensicsService *service.IncidentForensicsService
	// SQLExecService exposes the concrete managed SQL execution & rollback service.
	SQLExecService *service.SQLExecService
	// DBDDLRunnerService exposes the concrete pull-mode DDL runner management & protocol service.
	DBDDLRunnerService *service.DBDDLRunnerService
	// ScheduledChangeExecWorker runs the HA scheduled maintenance-window auto-execution
	// dispatcher. Closed STRICTLY FIRST before SQLExecWorker, OutboxWorker,
	// WebhookDispatcher, and ControlPlaneStore.
	ScheduledChangeExecWorker *service.ScheduledChangeExecWorker
	// SQLExecWorker runs the background HA managed SQL change execution loop.
	// Closed STRICTLY BEFORE ActiveQueryRegistry, OutboxWorker,
	// WebhookDispatcher, AuditGroupCommitter, ControlPlaneStore, TargetPools,
	// and VaultKeyring.
	SQLExecWorker *service.SQLExecWorker
	// DataExportWorker runs the background HA governed asynchronous data export loop.
	// Closed STRICTLY BEFORE TargetPools and VaultKeyring.
	DataExportWorker *service.DataExportWorker
	// CHPreview tracks active ClickHouse lease locks across single or multi-target
	// directories; released cleanly by Close().
	CHPreview *service.CHPreview
	// AIProxyService owns the shared SSRF-isolated upstream HTTP transports;
	// Close() releases idle upstream connections on shutdown.
	AIProxyService *service.AIProxyService
	// VaultKeyring holds the unified AES-256-GCM / external KMS keyring; Close()
	// scrubs any cached unwrapped DEKs and closes idle KMS HTTP connections.
	VaultKeyring *credvault.Keyring
}

// Close releases process-level resources owned by the assembled services.
func (p Parts) Close() {
	if p.ScheduledChangeExecWorker != nil {
		_ = p.ScheduledChangeExecWorker.Close()
	}
	if p.SQLExecWorker != nil {
		_ = p.SQLExecWorker.Close()
	}
	if p.DataExportWorker != nil {
		_ = p.DataExportWorker.Close()
	}
	if p.CHPreview != nil {
		_ = p.CHPreview.Close()
	}
	if p.ActiveQueryRegistry != nil {
		p.ActiveQueryRegistry.Close()
	}
	if p.LoginRateLimiter != nil {
		p.LoginRateLimiter.Close()
	}
	if p.BuiltinScheduler != nil {
		p.BuiltinScheduler.Close()
	}
	if p.EscalationTicker != nil {
		p.EscalationTicker.Close()
	}
	if p.IncidentForensicsService != nil {
		// Provide an explicit shutdown timeout exceeding the 5s capture budget
		// so in-flight forensics workers drain cleanly before DB pools close.
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = p.IncidentForensicsService.Stop(stopCtx)
		cancel()
	}
	if p.OutboxWorker != nil {
		p.OutboxWorker.Close()
	}
	if p.WebhookDispatcher != nil {
		p.WebhookDispatcher.Close()
	}
	if p.AuditGroupCommitter != nil {
		p.AuditGroupCommitter.Close()
	}
	if p.ControlPlaneStore != nil {
		p.ControlPlaneStore.Close()
	}
	if p.TargetPools != nil {
		p.TargetPools.Close()
	}
	if p.AIProxyService != nil {
		p.AIProxyService.Close()
	}
	if p.VaultKeyring != nil {
		p.VaultKeyring.Close()
	}
}

// RealClock implements service.Clock with the wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }

// Build wires the full production dependency graph from the repository layer
// to api.Dependencies. It is the exact assembly cmd/server serves. The
// PostgreSQL HTTP gate stays closed unless cfg.PGHTTPEntries is on — the
// explicit deployment configuration (CONTROLHUB_PG_HTTP_ENTRIES=on) — in
// which case Build opens both construction-time capabilities in one branch;
// a test-only assembly may instead flip them itself through Parts.
func Build(db *sql.DB, cfg config.Config) (api.Dependencies, Parts) {
	cpStore := readmodel.NewStore(db, readmodel.WithClock(RealClock{}.Now))
	auditCommitter := mysql.NewAuditGroupCommitter(db)

	dictRepo := mysql.NewDictionaryRepository(db).WithReadModel(cpStore)
	relationRepo := mysql.NewRelationRepository(db).WithReadModel(cpStore)
	resourceRepo := mysql.NewResourceRepository(db).WithReadModel(cpStore)
	profileSvc := service.NewProfileService(resourceRepo, resourceRepo)

	queryTargetRepo := mysql.NewQueryTargetRepository(db)
	queryExecutionRepo := mysql.NewQueryExecutionRepository(db).
		WithReadModel(cpStore).
		WithAuditGroupCommitter(auditCommitter)
	queryAccessRepo := mysql.NewQueryAccessRequestRepository(db)
	queryDisclosureRepo := mysql.NewQueryDisclosureRepository(db)
	queryAccessSvc := service.NewQueryAccessRequestService(queryAccessRepo, queryAccessRepo, RealClock{}).
		WithDisclosurePolicyReader(queryDisclosureRepo)
	queryWorkspaceSvc := service.NewQueryWorkspaceService(mysql.NewQueryWorkspaceRepository(db))
	// Bounded read-only target connection pool cache shared across MySQL/TiDB,
	// PostgreSQL, ClickHouse, Redis, and MongoDB query, explain, and schema services.
	targetPools := service.NewTargetPoolCache(service.TargetPoolCacheConfig{Clock: RealClock{}})

	envResolver := service.NewEnvCredentialResolver()
	credSecretRepo := mysql.NewQueryCredentialSecretRepository(db)
	credKeyring := buildVaultKeyring(cfg)
	var credentialResolver service.QueryCredentialResolver = envResolver
	var queryCredentialSecretSvc *service.QueryCredentialSecretService
	if credKeyring != nil {
		credentialResolver = service.NewCompositeCredentialResolver(credSecretRepo, credKeyring, envResolver)
		queryCredentialSecretSvc = service.NewQueryCredentialSecretService(credSecretRepo, credKeyring, envResolver, targetPools, RealClock{})
	}

	// The query target service derives readiness from credential metadata and,
	// as of Phase 38A, the resolver-gated runtime status: a target is ready only
	// when its credential resolves and binds — never on metadata alone.
	queryTargetSvc := service.NewQueryTargetService(queryTargetRepo).
		WithCredentialReader(queryExecutionRepo).
		WithCredentialResolver(credentialResolver)

	// Query credential metadata service (Phase 38A) manages credential metadata
	// for query targets — metadata only, never a DSN.
	queryCredentialSvc := service.NewQueryCredentialService(queryTargetRepo, queryExecutionRepo, credentialResolver)

	mysqlSchemaInspector := service.NewMySQLSchemaInspector().WithTargetPoolCache(targetPools)

	// Shared bounded schema cache for both schema browsing and disclosure
	// preflight metadata inspection (fail-closed drift invalidation refreshes
	// target entries immediately on any column-count/type mismatch).
	schemaCache := service.NewQuerySchemaCache(1024, RealClock{})

	// Query disclosure policy service (Phase 38Q) manages per-column result
	// disclosure policies for query targets. Policies intentionally read live
	// indexed MySQL rows (batched via uq_disclosure_policy_scope) rather than
	// cpStore so fail-closed tightening takes effect with 0 ms lag across
	// replicas and emergency SQL updates.
	queryDisclosureSvc := service.NewQueryDisclosureService(
		queryDisclosureRepo,
		queryDisclosureRepo,
		mysqlSchemaInspector,
		queryTargetRepo,
	).WithSchemaCache(schemaCache).
		WithRevealGrants(queryAccessRepo, RealClock{})

	queryGuard := service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500})

	// The saved-statement repository also backs the template-execution route:
	// the execution service re-reads the latest authorized statement per run.
	querySavedStatementRepo := mysql.NewQuerySavedStatementRepository(db)

	queryExecutionSvc := service.NewQueryExecutionService(
		queryTargetRepo,
		queryExecutionRepo,
		credentialResolver,
		service.NewMySQLQueryExecutor(service.QueryExecutorCaps{}).WithTargetPoolCache(targetPools),
		queryGuard,
		RealClock{},
		mysqlSchemaInspector,
		queryDisclosureSvc,
	).WithTemplateExecution(querySavedStatementRepo, service.NewTemplateStatementCompiler()).
		// T10-C: the internal keyed PG entry shares the same five-part
		// disclosure policy store its provenance preflight consults. No HTTP
		// route exposes it — PG POST execution stays closed.
		WithPGClaimOrchestration(queryDisclosureRepo).
		WithDisclosureRevealGrants(queryAccessRepo).
		WithPersonalTableSchema(queryDisclosureRepo).
		WithTargetPoolCache(targetPools)
	replicaID := buildReplicaID()
	if db != nil {
		queryExecutionSvc.WithActiveQueryLeaseStore(mysql.NewActiveQueryLeaseRepository(db), replicaID)
	}

	accessResolver := service.NewTargetAccessResolver(queryTargetRepo, queryExecutionRepo, credentialResolver)
	dataDictRepo := mysql.NewDataDictionaryRepository(db)
	querySchemaSvc := service.NewQuerySchemaService(
		accessResolver,
		mysqlSchemaInspector,
		schemaCache,
		queryExecutionRepo,
		RealClock{},
	).WithTargetPoolCache(targetPools).
		WithDataDictionaryReader(dataDictRepo)
	dataDictionarySvc := service.NewDataDictionaryService(
		dataDictRepo,
		accessResolver,
		queryExecutionRepo,
	).WithTargetPoolCache(targetPools).
		WithConnectionLister(queryExecutionRepo)

	// Query saved statement service (Phase 38R) manages governed saved statements
	// with personal and shared_template scopes. The PG context wiring (T11)
	// enables (target, database, schema) persistence checks and the G12
	// restore revalidation for PostgreSQL targets.
	querySavedStatementSvc := service.NewQuerySavedStatementService(
		querySavedStatementRepo,
		querySavedStatementRepo,
		queryTargetRepo,
		queryGuard, // reuse the shared guard
	).WithPGContext(queryExecutionRepo, accessResolver).
		WithTargetPoolCache(targetPools)
	namedInventoryViewSvc := service.NewNamedInventoryViewService(mysql.NewNamedInventoryViewRepository(db))
	machineRepo := mysql.NewMachinePrincipalRepository(db).WithReadModel(cpStore)
	machinePrincipalSvc := service.NewMachinePrincipalService(machineRepo)
	personalBudget := mysql.NewPersonalQueryBudget(db, 30, 1000)
	queryExecutionSvc.WithPersonalQueryBudget(personalBudget)
	if cfg.PersonalQueryTokens {
		machinePrincipalSvc.WithPersonalQueries()
	}

	// Query explain service (Phase 38N) — a distinct governed operation that
	// never executes the bare SELECT and never creates a query_executions
	// row. It reuses the shared guard, access resolver, and audit repo.
	queryExplainSvc := service.NewQueryExplainService(
		queryGuard,
		accessResolver,
		service.NewMySQLExplainExecutor().WithTargetPoolCache(targetPools),
		service.NewExplainNormalizer(),
		RealClock{},
		service.NewExplainAuditRecorder(queryExecutionRepo),
	).WithPersonalExplain(personalBudget, queryDisclosureRepo)

	// Release assembly gate: CONTROLHUB_PG_HTTP_ENTRIES=on opens the
	// construction-time capabilities atomically in this single branch —
	// the PG HTTP execution entries, the connections[] read model, and the
	// PG Explain dispatch. One flag flips all, so no deployment can reach a
	// half-enabled state (entries without the read model, or vice versa).
	// With the flag off the graph stays exactly the default-closed
	// production shape. Opening here grants no connection any privilege:
	// enabled, environment_policy, and credential binding still govern
	// every request.
	if cfg.PGHTTPEntries {
		queryExecutionSvc.WithPGHTTPEntries()
		if cfg.PGLockEvidence {
			queryExecutionSvc.WithPGLockEvidence()
		}
		queryTargetSvc = queryTargetSvc.WithConnectionLister(queryExecutionRepo)
		queryExplainSvc.WithPGExplain(service.NewPGExplainRunner().WithTargetPoolCache(targetPools), service.NewPGExplainNormalizer())
		// Prewarm the shared wazero pg_query module and a small worker pool
		// only when PostgreSQL HTTP entries are enabled, so the first governed
		// PG attempt never pays cold compilation inside its statement budget
		// while default-closed deployments boot immediately with minimal RSS.
		if err := pgsql.Prewarm(4); err != nil {
			log.Fatalf("pg guard warm-up: %v", err)
		}
	}

	workbookEngineRepo := mysql.NewWorkbookEngineConfigRepository(db)
	workbookEngineConfigSvc := service.NewWorkbookEngineConfigService(
		workbookEngineRepo,
		resourceRepo,
		credentialResolver,
		targetPools,
	)

	preview := service.NewCHPreview(cfg.CHPreviewDir, queryExecutionSvc, queryDisclosureRepo).
		WithTargetPoolCache(targetPools).
		WithManagedConfigStore(workbookEngineRepo)
	queryExplainSvc.WithCHExplain(preview)
	querySavedStatementSvc.WithCHContext(preview)
	if cfg.CHPreviewDir != "" {
		queryCredentialSvc.EnableCHPreviewCredentials()
	}
	redisWorksheet := service.NewRedisWorksheet(cfg.RedisWorksheetPath, queryExecutionSvc).
		WithTargetPoolCache(targetPools).
		WithManagedConfigStore(workbookEngineRepo)
	if cfg.RedisWorksheetPath != "" {
		queryCredentialSvc.EnableRedisWorksheetCredentials()
	}
	mongoWorksheet := service.NewMongoWorksheet(cfg.MongoWorksheetPath, queryExecutionSvc, cfg.JWTSecret).
		WithTargetPoolCache(targetPools).
		WithManagedConfigStore(workbookEngineRepo)
	if cfg.MongoWorksheetPath != "" {
		queryCredentialSvc.EnableMongoWorksheetCredentials()
	}
	// Personal tokens discover only the names their owner's approval already
	// grants, so the three workbook engines feed the same personal projection.
	queryTargetSvc = queryTargetSvc.WithWorkbookDiscovery(preview, redisWorksheet, mongoWorksheet)
	topology := service.NewTopologyService(relationRepo)
	deploymentRepo := mysql.NewDeploymentRepository(db)
	var deployments *service.DeploymentService
	if cfg.DeploymentInvestigation {
		deployments = service.NewDeploymentService(deploymentRepo, topology, RealClock{}).
			WithInvestigationRuns(mysql.NewInvestigationRunRepository(db)).
			WithCaptureKey([]byte(cfg.JWTSecret)).
			WithPersonalQueryBudget(personalBudget)
		if queryExecutionSvc != nil {
			deployments = deployments.WithExecutionEvidence(queryExecutionSvc)
		}
		if cfg.InvestigationMetricsURL != nil {
			metrics := service.NewInvestigationMetrics(*cfg.InvestigationMetricsURL, cfg.InvestigationMetricsToken, cfg.InvestigationMetricsMetric).
				WithErrorMetric(cfg.InvestigationMetricsErrorMetric)
			deployments.SetInvestigationMetrics(metrics)
		}
	}
	var gitServiceCatalog *service.GitServiceCatalogService
	if cfg.CatalogCollectorID != 0 {
		gitServiceCatalog = service.NewGitServiceCatalogService(resourceRepo, cfg.CatalogCollectorID)
	}
	userRepo := mysql.NewUserRepository(db).WithReadModel(cpStore)
	authSvc := service.NewAuthService(userRepo, cfg.JWTSecret)
	userAdminSvc := service.NewUserAdminService(userRepo, authSvc)
	teamRepo := mysql.NewTeamRepository(db)
	teamSvc := service.NewTeamService(teamRepo)
	securityPolicyRepo := mysql.NewSecurityPolicyRepository(db)
	securityPolicySvc := service.NewSecurityPolicyService(securityPolicyRepo)
	var userMFASvc *service.UserMFAService
	if credKeyring != nil {
		userMFARepo := mysql.NewUserMFARepository(db).WithReadModel(cpStore)
		authSvc.WithMFATOTP(userMFARepo, credKeyring)
		userMFASvc = service.NewUserMFAService(userMFARepo, userRepo, authSvc, credKeyring, RealClock{}).
			WithSecurityPolicyReader(securityPolicyRepo)
	}

	var webhookSvc *service.WebhookService
	var webhookDispatcher *webhook.Dispatcher
	var webhookRepo *mysql.WebhookRepository
	if webhookCipher, err := webhook.NewSecretCipher(cfg.JWTSecret); err == nil {
		if credKeyring != nil {
			webhookCipher = webhookCipher.WithKeyring(credKeyring)
		}
		webhookRepo = mysql.NewWebhookRepository(db)
		webhookDispatcher = webhook.NewDispatcher(webhookRepo, webhookCipher, webhook.DispatcherOptions{
			AllowPrivate:  cfg.WebhookAllowPrivateURLs,
			ConsoleOrigin: cfg.ConsoleOrigin,
		})
		webhookSvc = service.NewWebhookService(webhookRepo, webhookCipher, webhookDispatcher, cfg.WebhookAllowPrivateURLs)
		queryAccessSvc.WithWebhookEmitter(webhookDispatcher)
		userAdminSvc.WithWebhookEmitter(webhookDispatcher)
		teamSvc.WithWebhookEmitter(webhookDispatcher)
		securityPolicySvc.WithWebhookEmitter(webhookDispatcher)
		workbookEngineConfigSvc.WithWebhookEmitter(webhookDispatcher)
		if queryExecutionSvc != nil {
			queryExecutionSvc.WithWebhookEmitter(webhookDispatcher)
		}
		if queryCredentialSecretSvc != nil {
			queryCredentialSecretSvc.WithWebhookEmitter(webhookDispatcher)
		}
	}

	metricsRegistry := buildMetricsRegistry(cfg, db, queryExecutionSvc, webhookDispatcher)
	if metricsRegistry != nil {
		if credKeyring != nil {
			credKeyring.WithObserver(metricsRegistry.RecordKMSOperation)
		}
		resourceRepo.WithDiscoveryRunObserver(metricsRegistry.RecordDiscoveryRun)
	}

	dbDiagRepo := mysql.NewDBDiagnosticsRepository(db)
	var dbDiagnosticsSvc *service.DBDiagnosticsService
	if credKeyring != nil {
		dbDiagnosticsSvc = service.NewDBDiagnosticsService(
			dbDiagRepo,
			credKeyring,
			nil,
			cfg.DBDiagnostics,
			RealClock{},
		).WithRemediationRepo(dbDiagRepo).
			WithSweepRepo(dbDiagRepo).
			WithSlowQueryRepo(dbDiagRepo).
			WithTableWorkloadRepo(dbDiagRepo).
			WithHealthProfileRepo(dbDiagRepo).
			WithDraftStore(mysql.NewChangeRequestRepository(db))
		if userMFASvc != nil {
			dbDiagnosticsSvc.WithStepUpVerifier(userMFASvc)
		}
		if metricsRegistry != nil {
			dbDiagnosticsSvc.WithMetricsObserver(metricsRegistry)
		}
	}

	ops := buildOpsSubsystems(
		db, cfg, replicaID, cpStore, resourceRepo, relationRepo, topology,
		deploymentRepo, userRepo, credKeyring, webhookRepo, webhookDispatcher,
		dbDiagRepo, dbDiagnosticsSvc, metricsRegistry,
	)

	var kmsSecuritySvc *service.KMSSecurityService
	if credKeyring != nil {
		kmsSecuritySvc = service.NewKMSSecurityService(mysql.NewVaultSecurityRepository(db), credKeyring, cfg.JWTSecret, RealClock{})
	}
	complianceSvc := service.NewComplianceService(
		mysql.NewComplianceRepository(db),
		credKeyring,
		service.AuthAuditPersistenceFailures.Value,
		queryExecutionSvc.QueryEvidencePersistenceFailures,
		RealClock{},
	)
	wireOpsMetrics(metricsRegistry, complianceSvc, ops)
	phase3 := buildPhase3Subsystems(
		db, cfg, queryGuard, accessResolver, targetPools,
		queryExecutionSvc.ActiveQueryRegistry(), metricsRegistry,
	)
	if ops.changeReqSvc != nil {
		ops.changeReqSvc.WithSQLPrecheckPreparer(phase3.sqlPrecheckSvc)
	}
	if dbDiagnosticsSvc != nil {
		dbDiagnosticsSvc.WithSQLAuditRuleService(phase3.sqlAuditRuleSvc)
	}
	sqlExec := buildSQLExecSubsystems(db, cfg, credKeyring, userMFASvc, phase3.sqlAuditRuleSvc, dbDiagRepo, replicaID, metricsRegistry)

	expectedSchemaVersion, _ := migrations.LatestVersion()
	readinessChecker := mysql.NewReadinessChecker(db, expectedSchemaVersion)

	schemaDiffSvc := service.NewSchemaDiffService(
		accessResolver,
		mysql.NewChangeRequestRepository(db),
		queryExecutionRepo,
		RealClock{},
	).WithTargetPoolCache(targetPools).
		WithActiveQueryRegistry(queryExecutionSvc.ActiveQueryRegistry()).
		WithDisclosurePolicyReader(queryDisclosureRepo).
		WithSQLAuditRuleService(phase3.sqlAuditRuleSvc).
		WithPGHTTPEntries(cfg.PGHTTPEntries)
	disclosureDiscoverySvc := service.NewDisclosureDiscoveryService(
		accessResolver,
		queryDisclosureRepo,
		RealClock{},
	).WithTargetPoolCache(targetPools).
		WithCatalogNotesReader(dataDictRepo)
	if metricsRegistry != nil {
		schemaDiffSvc.WithMetricsObserver(metricsRegistry.RecordSchemaDiff)
		disclosureDiscoverySvc.WithMetricsObserver(metricsRegistry.RecordDisclosureDiscovery)
	}
	mcpGovernanceSvc := service.NewMCPGovernanceService(
		accessResolver,
		mysql.NewChangeRequestRepository(db),
		queryDisclosureRepo,
		RealClock{},
	).WithTargetPoolCache(targetPools).
		WithSQLAuditRuleService(phase3.sqlAuditRuleSvc).
		WithPGHTTPEntries(cfg.PGHTTPEntries)

	dataExportRepo := mysql.NewDataExportRepository(db)
	dataExportRunner := service.NewDefaultDataExportRunner(accessResolver, queryDisclosureSvc, queryDisclosureRepo, targetPools)
	dataExportSvc := service.NewDataExportService(dataExportRepo, dataExportRunner, credKeyring, userMFASvc, RealClock{})
	var dataExportWorker *service.DataExportWorker
	if db != nil && credKeyring != nil {
		dataExportWorker = service.NewDataExportWorker(dataExportRepo, dataExportRunner, credKeyring, RealClock{}, service.DataExportWorkerOptions{
			WorkerID: "exp-" + replicaID,
		})
		if metricsRegistry != nil {
			dataExportSvc.WithMetricsObserver(metricsRegistry)
			dataExportWorker.WithMetricsObserver(metricsRegistry)
		}
		dataExportWorker.Start()
	} else if metricsRegistry != nil {
		dataExportSvc.WithMetricsObserver(metricsRegistry)
	}

	loginRateLimiter := api.NewLoginRateLimiter(time.Now)
	if db != nil {
		loginRateLimiter.WithStore(mysql.NewLoginRateLimitRepository(db))
	}

	presenceSvc := service.NewPresenceService(mysql.NewPresenceRepository(db), RealClock{})
	aiProxySvc := service.NewAIProxyService(cfg.AIProxyAllowlist)
	agentBridgeInstall := api.AgentBridgeInstallConfig{
		Version: cfg.AgentBridgeReleaseVersion,
		BinDir:  cfg.AgentBridgeBinDir,
	}
	onboardingSummarySvc := service.NewOnboardingSummaryService(
		mysql.NewOnboardingSummaryRepository(db),
		service.OnboardingSummaryConfig{
			ServerVersion:   cfg.BuildVersion,
			EnvironmentMode: cfg.EnvironmentMode,
			RuntimeFlags: model.OnboardingRuntimeFlags{
				PGHTTPEntries:              cfg.PGHTTPEntries,
				MetricsEnabled:             cfg.MetricsEnabled,
				DeploymentInvestigation:    cfg.DeploymentInvestigation,
				BuiltinScheduler:           cfg.Scheduler.Enabled,
				PersonalQueryTokens:        cfg.PersonalQueryTokens,
				CatalogCollectorConfigured: cfg.CatalogCollectorID > 0,
				OIDCConfigured:             cfg.OIDCConfigured,
			},
		},
		RealClock{},
	).WithCredentialResolver(credentialResolver)

	return api.Dependencies{
			RedisWorksheet:                 redisWorksheet,
			MongoWorksheet:                 mongoWorksheet,
			CHPreview:                      preview,
			ResourceService:                service.NewResourceService(resourceRepo, relationRepo).WithReadModelVersion(cpStore.Version),
			RelationService:                service.NewRelationService(relationRepo),
			TopologyService:                topology,
			DeploymentService:              deployments,
			AuditService:                   service.NewAuditService(mysql.NewAuditRepository(db)),
			AuthService:                    authSvc,
			UserAdminService:               userAdminSvc,
			UserMFAService:                 userMFASvc,
			TeamService:                    teamSvc,
			SecurityPolicyService:          securityPolicySvc,
			WebhookService:                 webhookSvc,
			AlertIntegrationService:        ops.alertIntegrationSvc,
			AlertIntakeService:             ops.alertIntakeSvc,
			IncidentService:                ops.incidentSvc,
			IncidentForensicsService:       ops.incidentForensicsSvc,
			PostmortemDraftService:         ops.postmortemDraftSvc,
			OncallService:                  ops.oncallSvc,
			EscalationPolicyService:        ops.escalationPolicySvc,
			BlastRadiusService:             ops.blastRadiusSvc,
			ProbeConfigService:             ops.probeConfigSvc,
			GovernanceWindowService:        ops.govWindowSvc,
			ChangeRequestService:           ops.changeReqSvc,
			ChangePreflightService:         ops.changePreflightSvc,
			ApprovalWorkflowService:        ops.approvalWorkflowSvc,
			RunbookTargetService:           ops.runbookTargetSvc,
			RunbookService:                 ops.runbookSvc,
			RunbookExecutionService:        ops.runbookExecSvc,
			DiscoveryRunService:            ops.discoveryRunSvc,
			SREMetricsService:              ops.sreMetricsSvc,
			ServiceSLOService:              ops.serviceSLOSvc,
			IMCallbackService:              ops.imCallbackSvc,
			CIIntegrationService:           ops.ciIntegrationSvc,
			KMSSecurityService:             kmsSecuritySvc,
			ComplianceService:              complianceSvc,
			ScheduledJobService:            ops.scheduledJobSvc,
			ExpiryRadarService:             ops.expiryRadarSvc,
			DBHealthDigestService:          ops.dbHealthDigestSvc,
			StatusPageService:              ops.statusPageSvc,
			SQLPrecheckService:             phase3.sqlPrecheckSvc,
			SQLAuditRuleService:            phase3.sqlAuditRuleSvc,
			DataDictionaryService:          dataDictionarySvc,
			TeamSQLSnippetService:          phase3.teamSQLSnippetSvc,
			SchemaDiffService:              schemaDiffSvc,
			DisclosureDiscoveryService:     disclosureDiscoverySvc,
			DBDiagnosticsService:           dbDiagnosticsSvc,
			DBMaintenanceService:           sqlExec.maintSvc,
			DBExecCredentialService:        sqlExec.credSvc,
			DBDDLRunnerService:             sqlExec.runnerSvc,
			SQLExecPlanService:             sqlExec.planSvc,
			SQLExecService:                 sqlExec.execSvc,
			GitOpsSQLService:               sqlExec.gitopsSvc,
			SQLRolloutService:              sqlExec.rolloutSvc,
			MCPGovernanceService:           mcpGovernanceSvc,
			DataExportService:              dataExportSvc,
			PresenceService:                presenceSvc,
			AgentBridgeInstall:             agentBridgeInstall,
			AIProxyService:                 aiProxySvc,
			PersonalQueryBudget:            personalBudget,
			ReadinessChecker:               readinessChecker,
			MetricsRegistry:                metricsRegistry,
			MetricsEnabled:                 cfg.MetricsEnabled,
			MetricsToken:                   cfg.MetricsToken,
			AuthAuditEmitter:               mysql.NewAuthAuditEmitter(db),
			LoginRateLimiter:               loginRateLimiter,
			EnvironmentService:             service.NewEnvironmentService(dictRepo),
			OwnerService:                   service.NewOwnerService(dictRepo),
			RoleService:                    service.NewRoleService(dictRepo),
			ResourceTypeService:            service.NewResourceTypeService(dictRepo),
			RelationTypeService:            service.NewRelationTypeService(dictRepo),
			LifecycleStatusService:         service.NewLifecycleStatusService(dictRepo),
			HealthStatusService:            service.NewHealthStatusService(dictRepo),
			ResourceSubtypeService:         service.NewResourceSubtypeService(),
			ProfileService:                 profileSvc,
			QueryTargetService:             queryTargetSvc,
			QueryCredentialService:         queryCredentialSvc,
			QueryCredentialSecretService:   queryCredentialSecretSvc,
			WorkbookEngineConfigService:    workbookEngineConfigSvc,
			OnboardingSummaryService:       onboardingSummarySvc,
			PersonalTableSchemaService:     queryExecutionSvc,
			PGLockEvidenceService:          queryExecutionSvc,
			QueryExecutionService:          queryExecutionSvc,
			QueryExecutionStatementService: queryExecutionSvc,
			QueryWorkspaceService:          queryWorkspaceSvc,
			QuerySchemaService:             querySchemaSvc,
			QueryExplainService:            queryExplainSvc,
			QueryDisclosureService:         queryDisclosureSvc,
			QuerySavedStatementService:     querySavedStatementSvc,
			QueryAccessRequestService:      queryAccessSvc,
			NamedInventoryViewService:      namedInventoryViewSvc,
			MachinePrincipalService:        machinePrincipalSvc,
			MachineCredentialService:       machinePrincipalSvc,
			GitServiceCatalogService:       gitServiceCatalog,
			QueryExecutionAuth: api.QueryExecutionAuthConfig{
				Clock: time.Now,
			},
		}, Parts{
			MachinePrincipals:         machinePrincipalSvc,
			QueryExecutionService:     queryExecutionSvc,
			QueryTargetService:        queryTargetSvc,
			QueryExecutions:           queryExecutionRepo,
			TargetPools:               targetPools,
			ControlPlaneStore:         cpStore,
			AuditGroupCommitter:       auditCommitter,
			BuiltinScheduler:          ops.builtinScheduler,
			EscalationTicker:          ops.escalationTicker,
			OutboxWorker:              ops.outboxWorker,
			WebhookDispatcher:         webhookDispatcher,
			ActiveQueryRegistry:       queryExecutionSvc.ActiveQueryRegistry(),
			LoginRateLimiter:          loginRateLimiter,
			UserMFAService:            userMFASvc,
			DBDiagnosticsService:      dbDiagnosticsSvc,
			DBMaintenanceService:      sqlExec.maintSvc,
			IncidentForensicsService:  ops.incidentForensicsSvc,
			SQLExecService:            sqlExec.execSvc,
			DBDDLRunnerService:        sqlExec.runnerSvc,
			ScheduledChangeExecWorker: sqlExec.scheduledWorker,
			SQLExecWorker:             sqlExec.worker,
			DataExportWorker:          dataExportWorker,
			CHPreview:                 preview,
			AIProxyService:            aiProxySvc,
			VaultKeyring:              credKeyring,
		}
}

func buildReplicaID() string {
	if explicit := strings.TrimSpace(os.Getenv("CONTROLHUB_REPLICA_ID")); explicit != "" {
		if len(explicit) > 64 {
			explicit = explicit[:64]
		}
		return explicit
	}
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	suffix := hex.EncodeToString(raw[:])
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		return "rep_" + suffix
	}
	if len(host) > 48 {
		host = host[:48]
	}
	return host + "-" + suffix
}
