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
	"reflect"
	"strconv"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// One receipt threads the whole M11 loop in a real browser: live Prometheus
// samples around the deployment and a real PostgreSQL lock wait, saved and
// reopened together, re-run, and refused to a second operator.
func TestServiceInvestigationBrowser(t *testing.T) {
	frontend := os.Getenv("CONTROLHUB_SERVICE_INVESTIGATION_BROWSER_CHECKOUT")
	if frontend == "" {
		t.Skip("requires the paired Chromium checkout and a running Console deployment")
	}
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("investigation_browser")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, editorEmail, otherEmail = "m11-browser-admin@example.invalid", "m11-browser-editor@example.invalid", "m11-browser-other@example.invalid"
	insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, editorEmail, "editor")
	insertAuthzTestUser(t, db, otherEmail, "editor")

	// The disposable PostgreSQL target is the service's one recorded dependency.
	f := setupPGHTTPFixtureInDB(t, db, "postgres:16-alpine")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	service, err := mysql.NewResourceRepository(db).CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "m11-browser-service",
		DisplayName: "m11-browser-service", EnvironmentID: envStaging, OwnerID: owner,
		LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`,
		service.ID, f.targetID, time.Now().UTC().Add(-time.Hour))

	prometheusURL, receipt, oldStoppedAt := deployInvestigationPrometheus(t, service.ID, envStaging)
	eventID, source, deployedAt := receipt.EventID, receipt.SourceURL, receipt.DeployedAt
	t.Setenv("JWT_SECRET", authzIntegrationSecret)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")
	t.Setenv("CONTROLHUB_DEPLOYMENT_INVESTIGATION", "on")
	t.Setenv("CONTROLHUB_PG_HTTP_ENTRIES", "on")
	t.Setenv("CONTROLHUB_PG_LOCK_EVIDENCE", "on")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_URL", prometheusURL)
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_TOKEN", "")
	t.Setenv("CONTROLHUB_INVESTIGATION_PROMETHEUS_METRIC", "prometheus_http_request_duration_seconds_bucket")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")

	// A governed SELECT against the locked table records a real observed wait.
	blocker := connectPG(t, f.pg.host, f.pg.port, f.pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	tx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "lock table app.orders in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	execute := fmt.Sprintf(`{"statement":"select id from app.orders order by id","database":%q,"clientExecutionId":"m11-browser-lock","maxRows":5}`, f.pg.db)
	// The operator who will save the run must own the execution evidence.
	mustPGError(t, doBearerWithBody(t, router, http.MethodPost, f.execute, editor, execute), http.StatusRequestTimeout, "query_timeout")
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	executionID := catalogCount(t, db, `select id from query_executions where target_resource_id=? and client_execution_id='m11-browser-lock'`, f.targetID)
	var sample model.PGLockEvidence
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/me/query-executions/%d/lock-evidence", executionID), editor), http.StatusOK, &sample)
	if sample.Wait == nil || sample.Status != model.PGLockWaitObserved {
		t.Fatalf("the browser drill needs a sampled wait, got %+v", sample)
	}

	body, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var recorded model.DeploymentReceipt
	mustPGBody(t, doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(body)), http.StatusOK, &recorded)
	if recorded.EventID != eventID || recorded.SourceURL != source || !recorded.DeployedAt.Equal(deployedAt) {
		t.Fatal("recorded deployment receipt disagrees with the rollout")
	}
	t.Logf("Deployment receipt %s posted for service %d in environment %d at %s from %s", eventID, service.ID, envStaging, deployedAt.Format(time.RFC3339Nano), source)
	// Wait for evaluation steps whose one-minute lookback lies entirely after readiness.
	driveTraffic(t.Context(), t, prometheusURL, 76*time.Second)

	consoleURL := startDeploymentConsole(t, frontend, server.URL)
	awaitDeploymentReady(t, consoleURL+"/login")
	payload, err := json.Marshal(map[string]any{
		"serviceId": service.ID, "eventId": eventID, "source": source, "dependencyId": f.targetID,
		"deployedAt":     deployedAt.Format(time.RFC3339Nano),
		"executionId":    strconv.FormatUint(executionID, 10),
		"waitObservedAt": sample.Wait.ObservedAt.Format(time.RFC3339Nano), "waitSessions": sample.Wait.BlockingSessions,
		"email": editorEmail, "password": "secret123",
		"otherEmail": otherEmail, "otherPassword": "secret123",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/e2e/service-investigation.mjs", consoleURL)
	cmd.Dir, cmd.Stdin = frontend, bytes.NewReader(payload)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("service investigation Chromium: %v", err)
	}

	stored := listRuns(t, router, editor)
	if len(stored) != 2 || stored[0].ParentRunID == nil || *stored[0].ParentRunID != stored[1].ID {
		t.Fatalf("owner runs = %d, want a saved run and its re-run", len(stored))
	}
	saved, rerun := stored[1], stored[0]
	// Lists stay light; the execution evidence is part of the run detail.
	var detail model.SavedInvestigationRun
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/me/investigations/%d", saved.ID), editor), http.StatusOK, &detail)
	saved = detail
	if saved.Evidence.Selected == nil || saved.Evidence.Selected.EventID != eventID || saved.Evidence.Selected.SourceURL != source || !saved.Evidence.Selected.DeployedAt.Equal(deployedAt) {
		t.Fatal("the saved run must pin the browser's receipt and its sampled source")
	}
	if saved.Evidence.Latency == nil || saved.Evidence.Latency.State != "available" || len(saved.Evidence.Latency.Points) == 0 {
		t.Fatal("the saved run must keep the samples the operator saw")
	}
	var before, after int
	for _, point := range saved.Evidence.Latency.Points {
		if point.At.Before(oldStoppedAt) {
			before++
		} else if point.At.After(deployedAt.Add(time.Minute)) {
			after++
		}
	}
	if before == 0 || after == 0 {
		t.Fatalf("samples must cover the old revision and a full new-revision lookback: before=%d after=%d", before, after)
	}
	if saved.Execution == nil || saved.Execution.ExecutionID != sample.ExecutionID || !reflect.DeepEqual(saved.Execution.LockEvidence, &sample) {
		t.Fatal("saved investigation lost the PostgreSQL execution or its observed wait")
	}
	if saved.Evidence.CaptureToken != "" || rerun.Evidence.CaptureToken != "" || countWhere(t, db, `select count(*) from service_investigation_runs
		where id in (?,?) and JSON_CONTAINS_PATH(evidence,'one','$.service.captureToken')`, saved.ID, rerun.ID) != 0 {
		t.Fatal("first capture and rerun must both omit the temporary token from storage and responses")
	}
	if got := listRuns(t, router, mustLogin(t, router, otherEmail, "secret123")); len(got) != 0 {
		t.Fatal("another operator must have no runs")
	}
	t.Logf("saved run %d and appended %d for %s; execution %d with %d blocking session(s); samples before shutdown/after a full new-revision lookback %d/%d",
		saved.ID, rerun.ID, eventID, executionID, sample.Wait.BlockingSessions, before, after)
}

// Replace the scraped service while keeping its TSDB so both revisions' samples
// remain queryable. The receipt uses the new container's successful HTTP probe.
func deployInvestigationPrometheus(t *testing.T, serviceID, environmentID uint64) (string, model.DeploymentReceipt, time.Time) {
	t.Helper()
	old, oldURL := startInvestigationPrometheusVersion(t, serviceID, environmentID, investigationPrometheusImage, "")
	oldSource := prometheusFixtureSource(t, oldURL, "3.5.0")
	driveTraffic(t.Context(), t, oldURL, 35*time.Second)
	stopTimeout := 10 * time.Second
	if err := old.Stop(t.Context(), &stopTimeout); err != nil {
		t.Fatal(err)
	}
	stopped, err := old.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stoppedAt, err := time.Parse(time.RFC3339Nano, stopped.State.FinishedAt)
	if err != nil || stopped.State.Running || stopped.State.ExitCode != 0 {
		t.Fatalf("previous revision did not finish cleanly: %v", err)
	}
	next, nextURL := startInvestigationPrometheusVersion(t, serviceID, environmentID, "prom/prometheus:v3.5.1", old.GetContainerID())
	deployed, err := next.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	source := prometheusFixtureSource(t, nextURL, "3.5.1")
	startedAt, err := time.Parse(time.RFC3339Nano, deployed.State.StartedAt)
	if err != nil || startedAt.Before(stoppedAt) || source == oldSource || deployed.Image == stopped.Image || !deployed.State.Running ||
		deployed.State.Health == nil || deployed.State.Health.Status != "healthy" || investigationTSDB(t, stopped) != investigationTSDB(t, deployed) {
		t.Fatalf("replacement must be a new healthy revision using the same TSDB: %v", err)
	}
	for _, probe := range deployed.State.Health.Log {
		if probe.ExitCode == 0 && !probe.End.Before(startedAt) {
			deployedAt := probe.End.UTC().Truncate(time.Microsecond)
			receipt := model.DeploymentReceipt{EventID: "release-1.2.3." + next.GetContainerID()[:12], ServiceID: serviceID,
				EnvironmentID: environmentID, DeployedAt: deployedAt, SourceURL: source}
			t.Logf("Local rollout %s: stopped %s (%s) at %s; started %s (%s) at %s; Docker HTTP readiness succeeded at %s; shared TSDB %s",
				receipt.EventID, old.GetContainerID(), oldSource, stoppedAt.Format(time.RFC3339Nano), next.GetContainerID(), source,
				startedAt.Format(time.RFC3339Nano), probe.End.UTC().Format(time.RFC3339Nano), investigationTSDB(t, deployed))
			return nextURL, receipt, stoppedAt
		}
	}
	t.Fatal("replacement has no successful HTTP readiness event")
	return "", model.DeploymentReceipt{}, time.Time{}
}

func investigationTSDB(t *testing.T, instance *containertypes.InspectResponse) string {
	t.Helper()
	for _, mount := range instance.Mounts {
		if mount.Destination == "/prometheus" && mount.Name != "" {
			return mount.Name
		}
	}
	t.Fatal("Prometheus fixture has no TSDB volume")
	return ""
}
