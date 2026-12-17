package serverboot

import (
	"database/sql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

type phase3Subsystems struct {
	sqlPrecheckSvc    *service.SQLPrecheckService
	sqlAuditRuleSvc   *service.SQLAuditRuleService
	teamSQLSnippetSvc *service.TeamSQLSnippetService
}

// buildPhase3Subsystems wires v1.7.0 Phase 3 SQL Change Precheck (with two-tier
// read-only impact inspector), v1.14.0 configurable per-environment SQL audit
// rule policies, and the Governed Team SQL Snippet Library (ADR-2, ADR-4, ADR-5,
// ADR-6).
func buildPhase3Subsystems(
	db *sql.DB,
	cfg config.Config,
	queryGuard *service.QueryGuard,
	accessResolver *service.TargetAccessResolver,
	targetPools *service.TargetPoolCache,
	activeQueries *service.ActiveQueryRegistry,
	metricsRegistry *metrics.Registry,
) phase3Subsystems {
	inspector := service.NewSQLPrecheckInspector(
		queryGuard,
		accessResolver,
		service.NewMySQLExplainExecutor().WithTargetPoolCache(targetPools),
		service.NewExplainNormalizer(),
		RealClock{},
	).WithTargetPoolCache(targetPools).
		WithActiveQueryRegistry(activeQueries).
		WithPGHTTPEntries(cfg.PGHTTPEntries)
	if cfg.PGHTTPEntries {
		inspector.WithPGExplain(
			service.NewPGExplainRunner().WithTargetPoolCache(targetPools),
			service.NewPGExplainNormalizer(),
		)
	}

	sqlAuditRuleSvc := service.NewSQLAuditRuleService(mysql.NewSQLAuditRuleRepository(db))
	sqlPrecheckSvc := service.NewSQLPrecheckService(
		mysql.NewSQLPrecheckRepository(db),
		inspector,
		RealClock{},
	).WithSQLAuditRuleService(sqlAuditRuleSvc)
	teamSnippetSvc := service.NewTeamSQLSnippetService(
		mysql.NewTeamSQLSnippetRepository(db),
		queryGuard,
	)
	wirePhase3Metrics(metricsRegistry, sqlPrecheckSvc, teamSnippetSvc)

	return phase3Subsystems{
		sqlPrecheckSvc:    sqlPrecheckSvc,
		sqlAuditRuleSvc:   sqlAuditRuleSvc,
		teamSQLSnippetSvc: teamSnippetSvc,
	}
}
