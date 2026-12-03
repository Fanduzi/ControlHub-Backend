//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// The whole M11 loop in a real browser: open the investigation from a service
// deployment, read live latency, save it, reopen it, re-run it, and have a
// second operator refused. Skips without the paired Console checkout.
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
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	repo := mysql.NewResourceRepository(db)
	create := func(name string, resourceType model.ResourceType, subtype string) uint64 {
		t.Helper()
		resource, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: resourceType, ResourceSubtype: subtype, Name: name, DisplayName: name,
			EnvironmentID: envStaging, OwnerID: owner, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource.ID
	}
	service := create("m11-browser-prometheus", model.ResourceTypeService, "api")
	database := create("m11-browser-database", model.ResourceTypeDatabaseCluster, "mysql")
	mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`,
		service, database, time.Now().UTC().Add(-time.Hour))

	prometheusURL := startInvestigationPrometheus(t, service, envStaging)
	driveTraffic(t.Context(), t, prometheusURL, 35*time.Second)

	parsed, err := url.Parse(prometheusURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{JWTSecret: authzIntegrationSecret, DeploymentInvestigation: true,
		InvestigationMetricsURL: parsed, InvestigationMetricsMetric: "prometheus_http_request_duration_seconds_bucket"}
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	const eventID = "m11-browser-1"
	source := prometheusFixtureSource(t, prometheusURL)
	deployedAt := time.Now().UTC().Truncate(time.Microsecond)
	receipt, err := json.Marshal(model.DeploymentReceipt{EventID: eventID, ServiceID: service, EnvironmentID: envStaging,
		DeployedAt: deployedAt, SourceURL: source})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(receipt)); rec.Code != http.StatusOK {
		t.Fatalf("recording the receipt returned %d", rec.Code)
	}
	driveTraffic(t.Context(), t, prometheusURL, 20*time.Second)

	consoleURL := startDeploymentConsole(t, frontend, server.URL)
	awaitDeploymentReady(t, consoleURL+"/login")

	payload, err := json.Marshal(map[string]any{
		"serviceId": service, "eventId": eventID, "source": source, "dependencyId": database,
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
	if len(stored) != 2 {
		t.Fatalf("owner runs = %d, want the saved run and its re-run", len(stored))
	}
	if stored[0].ParentRunID == nil || *stored[0].ParentRunID != stored[1].ID {
		t.Fatal("the browser re-run must cite the saved run it followed")
	}
	if stored[1].Evidence.Selected == nil || stored[1].Evidence.Selected.EventID != eventID {
		t.Fatal("the saved run must pin the deployment the browser selected")
	}
	if stored[1].Evidence.Latency == nil || stored[1].Evidence.Latency.State != "available" || len(stored[1].Evidence.Latency.Points) == 0 {
		t.Fatal("the saved run must keep the samples the operator saw")
	}
	if got := listRuns(t, router, mustLogin(t, router, otherEmail, "secret123")); len(got) != 0 {
		t.Fatal("another operator must have no runs")
	}
	var before, after int
	for _, point := range stored[1].Evidence.Latency.Points {
		if point.At.Before(deployedAt.Truncate(time.Second)) {
			before++
		} else {
			after++
		}
	}
	if before == 0 || after == 0 || stored[1].Evidence.Selected.SourceURL != source {
		t.Fatalf("capture must cite the sampled build and include samples before and after: %d/%d", before, after)
	}
	t.Logf("browser saved run %d and appended %d; source %s, samples before/after %d/%d", stored[1].ID, stored[0].ID, source, before, after)
}
