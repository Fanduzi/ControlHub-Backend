//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

// End-to-end M12 acceptance across real MySQL, PostgreSQL, live Prometheus
// rollout, Git multi-dependency catalog, deployments:write machine credential,
// dual-signal charts, M10->M11 deep link, and two-operator shared investigation handoff.
func TestM12TeamInvestigationBrowser(t *testing.T) {
	frontend := os.Getenv("CONTROLHUB_SERVICE_INVESTIGATION_BROWSER_CHECKOUT")
	if frontend == "" {
		t.Skip("requires the paired Chromium checkout and a running Console deployment")
	}
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m12_team_browser")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, aliceEmail, bobEmail = "m12-admin@example.invalid", "m12-alice@example.invalid", "m12-bob@example.invalid"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, aliceEmail, "editor")
	bobID := insertAuthzTestUser(t, db, bobEmail, "editor")

	// Provision two Staging dependencies: a live PostgreSQL query target and a secondary DB CI.
	f := setupPGHTTPFixtureInDB(t, db, "postgres:16-alpine")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	resourceRepo := mysql.NewResourceRepository(db)
	pgExternal := model.ResourceExternalIdentifier{System: "m12-staging", Value: "orders-pg"}
	mustExec(t, db, `insert into resource_external_identifiers (resource_id,external_system,external_value) values (?,?,?)`, f.targetID, pgExternal.System, pgExternal.Value)
	cacheExternal := model.ResourceExternalIdentifier{System: "m12-staging", Value: "orders-cache"}
	cacheDB, err := resourceRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis", Name: "m12-orders-redis",
		DisplayName: "m12-orders-redis", EnvironmentID: envStaging, OwnerID: owner,
		LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		ExternalIdentifiers: []model.ResourceExternalIdentifier{cacheExternal},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Issue dedicated collector (inventory:catalog-sync) and CI release bot (deployments:write).
	principals := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db))
	adminActor := service.AuthenticatedUser{ID: adminID, Role: "admin"}
	catalogCred, err := principals.Create(t.Context(), adminActor, model.MachinePrincipalCreateRequest{
		Name: "m12-catalog-sync", Scopes: []model.MachineScope{model.MachineScopeCatalogSync},
	})
	if err != nil {
		t.Fatal(err)
	}
	releaseCred, err := principals.Create(t.Context(), adminActor, model.MachinePrincipalCreateRequest{
		Name: "m12-ci-release", Scopes: []model.MachineScope{model.MachineScopeDeploymentsWrite},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Boot initial server to sync the Staging service via multi-dependency Git catalog first.
	t.Setenv("JWT_SECRET", authzIntegrationSecret)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")
	t.Setenv("CONTROLHUB_CATALOG_COLLECTOR_ID", strconv.FormatUint(catalogCred.Principal.ID, 10))
	t.Setenv("CONTROLHUB_DEPLOYMENT_INVESTIGATION", "on")
	t.Setenv("CONTROLHUB_PG_HTTP_ENTRIES", "on")
	t.Setenv("CONTROLHUB_PG_LOCK_EVIDENCE", "on")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", "")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN", "")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "prometheus_http_request_duration_seconds_bucket")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC", "")
	bootCfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	bootDeps, _ := serverboot.Build(db, bootCfg)
	bootRouter := api.NewRouter(bootDeps)
	scanBody, err := json.Marshal(model.GitServiceScan{
		ScanID:   "m12-initial-multi-dep",
		Revision: strings.Repeat("a", 40),
		Result:   model.CollectorScanResultComplete,
		Service: &model.GitServiceDeclaration{
			DeclaredTeam: "Checkout Team",
			Dependencies: []model.ResourceExternalIdentifier{pgExternal, cacheExternal},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, bootRouter, http.MethodPost, model.GitServiceCatalogScanPath, catalogCred.Secret, string(scanBody)); rec.Code != http.StatusOK {
		t.Fatalf("multi-dep catalog sync = %d %s", rec.Code, rec.Body.String())
	}
	serviceID := catalogCount(t, db, `select resource_id from resource_external_identifiers where external_value=?`, model.GitServiceCatalogIdentity)

	// Run real Prometheus v3.5.0 -> v3.5.1 rollout scraping both latency and request count metrics.
	prometheusURL, receipt, _ := deployInvestigationPrometheus(t, serviceID, envStaging)
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", prometheusURL)
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC", "prometheus_http_requests_total")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	alice := mustLogin(t, router, aliceEmail, "secret123")

	// Alice produces a real PostgreSQL lock-wait execution on the primary dependency.
	blocker := connectPG(t, f.pg.host, f.pg.port, f.pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	tx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "lock table app.orders in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	execute := fmt.Sprintf(`{"statement":"select id from app.orders order by id","database":%q,"clientExecutionId":"m12-browser-lock","maxRows":5}`, f.pg.db)
	mustPGError(t, doBearerWithBody(t, router, http.MethodPost, f.execute, alice, execute), http.StatusRequestTimeout, "query_timeout")
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	executionID := catalogCount(t, db, `select id from query_executions where target_resource_id=? and client_execution_id='m12-browser-lock'`, f.targetID)

	// Record deployment receipt using the deployments:write Machine Credential (not human admin!).
	receiptBody, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var recorded model.DeploymentReceipt
	mustPGBody(t, doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", releaseCred.Secret, string(receiptBody)), http.StatusOK, &recorded)
	if got := countWhere(t, db, `select count(*) from service_deployments where event_id=? and actor_machine_principal_id=? and actor_user_id is null`, receipt.EventID, releaseCred.Principal.ID); got != 1 {
		t.Fatalf("expected machine-recorded deployment receipt, got %d", got)
	}
	driveTraffic(t.Context(), t, prometheusURL, 76*time.Second)

	consoleURL := startDeploymentConsole(t, frontend, server.URL)
	awaitDeploymentReady(t, consoleURL+"/login")
	payload, err := json.Marshal(map[string]any{
		"serviceId": serviceID, "eventId": receipt.EventID, "source": receipt.SourceURL,
		"pgDependencyId": f.targetID, "cacheDependencyId": cacheDB.ID,
		"deployedAt":  receipt.DeployedAt.Format(time.RFC3339Nano),
		"executionId": strconv.FormatUint(executionID, 10),
		"aliceEmail":  aliceEmail, "alicePassword": "secret123",
		"bobEmail": bobEmail, "bobPassword": "secret123",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/e2e/m12-team-investigation.mjs", consoleURL)
	cmd.Dir, cmd.Stdin = frontend, bytes.NewReader(payload)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("M12 team investigation Chromium: %v", err)
	}

	// Verify persisted multi-operator handoff state, dual-signal evidence, redaction, and audit trail.
	bob := mustLogin(t, router, bobEmail, "secret123")
	var alicePage, bobSharedPage, bobPersonalPage struct {
		Items []model.SavedInvestigationRun `json:"items"`
	}
	mustPGBody(t, doBearer(t, router, http.MethodGet, "/investigations?scope=personal", alice), http.StatusOK, &alicePage)
	if len(alicePage.Items) != 2 {
		t.Fatalf("alice personal scope items = %d, want 2 (1 shared + 1 personal owned by alice)", len(alicePage.Items))
	}
	mustPGBody(t, doBearer(t, router, http.MethodGet, "/investigations?scope=shared", bob), http.StatusOK, &bobSharedPage)
	if len(bobSharedPage.Items) != 2 ||
		bobSharedPage.Items[0].Visibility != model.InvestigationVisibilityShared || !bobSharedPage.Items[0].OwnedByCaller ||
		bobSharedPage.Items[1].Visibility != model.InvestigationVisibilityShared || bobSharedPage.Items[1].OwnedByCaller {
		t.Fatalf("bob shared scope items = %+v, want bob's shared rerun and alice's shared run", bobSharedPage.Items)
	}
	sharedID := bobSharedPage.Items[1].ID

	var aliceSharedDetail, bobSharedDetail model.SavedInvestigationRun
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", sharedID), alice), http.StatusOK, &aliceSharedDetail)
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", sharedID), bob), http.StatusOK, &bobSharedDetail)
	if aliceSharedDetail.Evidence.Latency == nil || aliceSharedDetail.Evidence.Latency.State != "available" || len(aliceSharedDetail.Evidence.Latency.Points) < 2 {
		t.Fatalf("shared run missing available latency evidence: %+v", aliceSharedDetail.Evidence.Latency)
	}
	if aliceSharedDetail.Evidence.ErrorRate == nil || aliceSharedDetail.Evidence.ErrorRate.State != "available" || len(aliceSharedDetail.Evidence.ErrorRate.Points) < 2 {
		t.Fatalf("shared run missing available error-rate evidence: %+v", aliceSharedDetail.Evidence.ErrorRate)
	}
	if len(aliceSharedDetail.Evidence.Dependencies) != 2 {
		t.Fatalf("shared run dependencies = %+v, want 2 multi-dep catalog targets", aliceSharedDetail.Evidence.Dependencies)
	}
	if aliceSharedDetail.Execution == nil || aliceSharedDetail.Execution.ExecutionID != strconv.FormatUint(executionID, 10) || aliceSharedDetail.Execution.Summary == nil {
		t.Fatalf("owner detail missing full execution + summary: %+v", aliceSharedDetail.Execution)
	}
	if bobSharedDetail.Execution == nil || !bobSharedDetail.Execution.OwnerOnlyRedacted || bobSharedDetail.Execution.ExecutionID != "" || bobSharedDetail.Execution.LockEvidence != nil || bobSharedDetail.Execution.Summary == nil {
		t.Fatalf("teammate detail must redact private execution ID/lock while keeping safe summary: %+v", bobSharedDetail.Execution)
	}

	mustPGBody(t, doBearer(t, router, http.MethodGet, "/investigations?scope=personal", bob), http.StatusOK, &bobPersonalPage)
	if len(bobPersonalPage.Items) != 1 || bobPersonalPage.Items[0].ParentRunID == nil || *bobPersonalPage.Items[0].ParentRunID != sharedID {
		t.Fatalf("bob personal scope items = %+v, want 1 rerun citing #%d", bobPersonalPage.Items, sharedID)
	}
	var bobRerunDetail model.SavedInvestigationRun
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", bobPersonalPage.Items[0].ID), bob), http.StatusOK, &bobRerunDetail)
	if bobRerunDetail.Execution != nil {
		t.Fatalf("teammate rerun must not inherit original author's private execution: %+v", bobRerunDetail.Execution)
	}

	if got := countWhere(t, db, `select count(*) from audit_events where event_type='service.deployment.completed' and actor_machine_principal_id=?`, releaseCred.Principal.ID); got != 1 {
		t.Fatalf("expected 1 machine deployment audit event, got %d", got)
	}
	if got := countWhere(t, db, `select count(*) from audit_events where event_type='service.investigation.saved'`); got != 3 {
		t.Fatalf("expected 3 investigation save audit events (2 alice + 1 bob rerun), got %d", got)
	}
	if got := countWhere(t, db, `select count(*) from audit_events where event_type='service.investigation.saved' and actor_user_id=?`, bobID); got != 1 {
		t.Fatalf("expected 1 investigation rerun audit event attributed to bob, got %d", got)
	}
}
