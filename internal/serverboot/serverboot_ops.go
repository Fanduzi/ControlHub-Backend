package serverboot

import (
	"database/sql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

type opsSubsystems struct {
	alertIntegrationSvc  *service.AlertIntegrationService
	alertIntakeSvc       *service.AlertIntakeService
	incidentSvc          *service.IncidentService
	incidentForensicsSvc *service.IncidentForensicsService
	postmortemDraftSvc   *service.PostmortemDraftService
	oncallSvc            *service.OncallService
	escalationPolicySvc  *service.EscalationPolicyService
	blastRadiusSvc       *service.BlastRadiusService
	probeConfigSvc       *service.ProbeConfigService
	govWindowSvc         *service.GovernanceWindowService
	changeReqSvc         *service.ChangeRequestService
	changePreflightSvc   *service.ChangePreflightService
	approvalWorkflowSvc  *service.ApprovalWorkflowService
	runbookTargetSvc     *service.RunbookTargetService
	runbookSvc           *service.RunbookService
	runbookExecSvc       *service.RunbookExecutionService
	discoveryRunSvc      *service.DiscoveryRunService
	sreMetricsSvc        *service.SREMetricsService
	serviceSLOSvc        *service.ServiceSLOService
	imCallbackSvc        *service.IMCallbackService
	ciIntegrationSvc     *service.CIIntegrationService
	scheduledJobSvc      *service.ScheduledJobService
	expiryRadarSvc       *service.ExpiryRadarService
	dbHealthDigestSvc    *service.DBHealthDigestService
	statusPageSvc        *service.StatusPageService
	builtinScheduler     *service.BuiltinScheduler
	escalationTicker     *service.EscalationTicker
	outboxWorker         *outbox.Worker
}

func buildOpsSubsystems(
	db *sql.DB,
	cfg config.Config,
	replicaID string,
	cpStore *readmodel.Store,
	resourceRepo *mysql.ResourceRepository,
	relationRepo *mysql.RelationRepository,
	topology *service.TopologyService,
	deploymentRepo *mysql.DeploymentRepository,
	userRepo *mysql.UserRepository,
	credKeyring *credvault.Keyring,
	webhookRepo *mysql.WebhookRepository,
	webhookDispatcher *webhook.Dispatcher,
	dbDiagRepo *mysql.DBDiagnosticsRepository,
	dbDiagnosticsSvc *service.DBDiagnosticsService,
	metricsRegistry *metrics.Registry,
) opsSubsystems {
	alertIntegrationRepo := mysql.NewAlertIntegrationRepository(db).WithReadModel(cpStore)
	var alertRateLimitRepo *mysql.AlertIngestRateLimitRepository
	var alertRateLimitStore service.AlertIngestRateLimitStore
	if db != nil {
		alertRateLimitRepo = mysql.NewAlertIngestRateLimitRepository(db)
		alertRateLimitStore = alertRateLimitRepo
	}
	incidentRepo := mysql.NewIncidentRepository(db)
	incidentForensicsRepo := mysql.NewIncidentForensicsRepository(db)
	postmortemDraftRepo := mysql.NewPostmortemDraftRepository(db)
	alertIntegrationSvc := service.NewAlertIntegrationService(alertIntegrationRepo, credKeyring, RealClock{})
	alertIntakeSvc := service.NewAlertIntakeService(alertIntegrationSvc, alertIntegrationRepo, alertRateLimitStore, RealClock{})
	incidentSvc := service.NewIncidentService(incidentRepo, topology, deploymentRepo, RealClock{})
	incidentForensicsSvc := service.NewIncidentForensicsService(
		incidentForensicsRepo,
		dbDiagRepo,
		dbDiagRepo,
		credKeyring,
		nil,
		cfg.DBDiagnostics,
		RealClock{},
	)
	if db != nil {
		incidentForensicsSvc.Start()
		alertIntakeSvc.WithForensicsTrigger(func(job service.ForensicsCaptureJob) {
			incidentForensicsSvc.EnqueueAutoCapture(job)
		})
		if dbDiagnosticsSvc != nil {
			dbDiagnosticsSvc.WithForensicsTrigger(func(job service.ForensicsCaptureJob) {
				incidentForensicsSvc.EnqueueAutoCapture(job)
			})
		}
	}
	postmortemDraftSvc := service.NewPostmortemDraftService(postmortemDraftRepo, RealClock{})

	oncallRepo := mysql.NewOncallRepository(db)
	escalationRepo := mysql.NewEscalationRepository(db)
	blastRadiusRepo := mysql.NewBlastRadiusRepository(db, relationRepo)
	probeConfigRepo := mysql.NewProbeConfigRepository(db)
	oncallSvc := service.NewOncallService(oncallRepo, RealClock{})
	escalationPolicySvc := service.NewEscalationPolicyService(escalationRepo, RealClock{})
	blastRadiusSvc := service.NewBlastRadiusService(blastRadiusRepo, RealClock{})
	if dbDiagnosticsSvc != nil {
		dbDiagnosticsSvc.WithTableLifecycleDeps(dbDiagRepo, blastRadiusSvc)
	}
	probeConfigSvc := service.NewProbeConfigService(probeConfigRepo)

	govWindowRepo := mysql.NewGovernanceWindowRepository(db)
	govWindowSvc := service.NewGovernanceWindowService(govWindowRepo, RealClock{})
	changeReqRepo := mysql.NewChangeRequestRepository(db)
	changeReqSvc := service.NewChangeRequestService(changeReqRepo, RealClock{})
	changePreflightSvc := service.NewChangePreflightService(mysql.NewChangePreflightRepository(db), blastRadiusSvc, RealClock{})
	approvalWorkflowSvc := service.NewApprovalWorkflowService(mysql.NewApprovalWorkflowRepository(db), RealClock{})
	runbookTargetRepo := mysql.NewRunbookTargetRepository(db)
	runbookTargetSvc := service.NewRunbookTargetService(runbookTargetRepo, credKeyring, cfg.WebhookAllowPrivateURLs, RealClock{})
	runbookRepo := mysql.NewRunbookRepository(db)
	runbookSvc := service.NewRunbookService(runbookRepo, runbookTargetRepo, govWindowRepo, incidentRepo, blastRadiusSvc, RealClock{})
	runbookExecRepo := mysql.NewRunbookExecutionRepository(db)
	runbookExecutor := service.NewRunbookExecutor(credKeyring, cfg.WebhookAllowPrivateURLs, RealClock{})
	runbookExecSvc := service.NewRunbookExecutionService(runbookExecRepo, runbookRepo, runbookExecutor, RealClock{})
	discoveryRunSvc := service.NewDiscoveryRunService(mysql.NewDiscoveryRunRepository(db))
	sreMetricsSvc := service.NewSREMetricsService(mysql.NewSREMetricsRepository(db, nil), RealClock{})
	serviceSLOSvc := service.NewServiceSLOService(mysql.NewServiceSLORepository(db), RealClock{})
	imCallbackRepo := mysql.NewIMCallbackRepository(db)
	imApprovalRepo := mysql.NewIMApprovalRepository(db)
	imCallbackSvc := service.NewIMCallbackService(imCallbackRepo, imApprovalRepo, userRepo, alertRateLimitStore, credKeyring, RealClock{})
	ciIntegrationRepo := mysql.NewCIIntegrationRepository(db)
	ciIntegrationSvc := service.NewCIIntegrationService(ciIntegrationRepo, alertRateLimitStore, credKeyring, RealClock{})

	alertIntakeSvc.WithMaintenanceWindowReader(govWindowRepo)
	incidentSvc.WithRunbookSuggester(runbookRepo)

	sched := buildSchedulerSubsystems(db, cfg, replicaID, resourceRepo, runbookSvc, dbDiagnosticsSvc, metricsRegistry)

	var escalationTicker *service.EscalationTicker
	if db != nil {
		var onEscalation func(string)
		if metricsRegistry != nil {
			onEscalation = metricsRegistry.RecordEscalation
			escalationRepo.WithMetricsObserver(onEscalation)
		}
		escalationTicker = service.NewEscalationTicker(escalationRepo, service.EscalationTickerOptions{
			OnOutcome: onEscalation,
		})
		escalationTicker.Start()
	}

	var outboxWorker *outbox.Worker
	if db != nil && webhookDispatcher != nil && webhookRepo != nil {
		outboxRepo := mysql.NewOutboxRepository(db)
		var onOutboxEvent func(string, string)
		if metricsRegistry != nil {
			onOutboxEvent = metricsRegistry.RecordOutboxEvent
		}
		outboxWorker = outbox.NewWorker(outboxRepo, webhookRepo, webhookDispatcher, outbox.WorkerOptions{
			ReplicaID:            replicaID,
			RateLimitPruner:      alertRateLimitRepo.PruneExpired,
			ProbeBucketPruner:    resourceRepo.PruneProbeBuckets,
			IMNoncePruner:        imCallbackRepo.PruneExpiredIMCallbackNonces,
			ScheduledRunPruner:   sched.scheduledRunPruner,
			ExpiryDispatchPruner: sched.expiryDispatchPruner,
			OnEvent:              onOutboxEvent,
		})
		outboxWorker.Start()
	}

	return opsSubsystems{
		alertIntegrationSvc:  alertIntegrationSvc,
		alertIntakeSvc:       alertIntakeSvc,
		incidentSvc:          incidentSvc,
		incidentForensicsSvc: incidentForensicsSvc,
		postmortemDraftSvc:   postmortemDraftSvc,
		oncallSvc:            oncallSvc,
		escalationPolicySvc:  escalationPolicySvc,
		blastRadiusSvc:       blastRadiusSvc,
		probeConfigSvc:       probeConfigSvc,
		govWindowSvc:         govWindowSvc,
		changeReqSvc:         changeReqSvc,
		changePreflightSvc:   changePreflightSvc,
		approvalWorkflowSvc:  approvalWorkflowSvc,
		runbookTargetSvc:     runbookTargetSvc,
		runbookSvc:           runbookSvc,
		runbookExecSvc:       runbookExecSvc,
		discoveryRunSvc:      discoveryRunSvc,
		sreMetricsSvc:        sreMetricsSvc,
		serviceSLOSvc:        serviceSLOSvc,
		imCallbackSvc:        imCallbackSvc,
		ciIntegrationSvc:     ciIntegrationSvc,
		scheduledJobSvc:      sched.scheduledJobSvc,
		expiryRadarSvc:       sched.expiryRadarSvc,
		dbHealthDigestSvc:    sched.dbHealthDigestSvc,
		statusPageSvc:        sched.statusPageSvc,
		builtinScheduler:     sched.builtinScheduler,
		escalationTicker:     escalationTicker,
		outboxWorker:         outboxWorker,
	}
}
