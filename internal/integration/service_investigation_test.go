//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// A service investigation must be seeded by that service's own deployment and
// describe its recorded dependencies without claiming causality.
func TestServiceInvestigationHTTP(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("service_investigation")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, editorEmail = "m11-operator@example.invalid", "m11-investigator@example.invalid"
	insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, editorEmail, "editor")
	disabled, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret})
	cfg := config.Config{JWTSecret: authzIntegrationSecret, DeploymentInvestigation: true}
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	repo := mysql.NewResourceRepository(db)
	create := func(name string, resourceType model.ResourceType, subtype string, environment uint64) uint64 {
		t.Helper()
		resource, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: resourceType, ResourceSubtype: subtype, Name: name, DisplayName: name, EnvironmentID: environment,
			OwnerID: owner, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource.ID
	}
	service := create("m11-orders-api", model.ResourceTypeService, "api", envStaging)
	otherService := create("m11-billing-api", model.ResourceTypeService, "api", envStaging)
	database := create("m11-orders-database", model.ResourceTypeDatabaseCluster, "mysql", envStaging)
	recent := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`, service, database, recent)
	deployedAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	source := "https://github.com/Fanduzi/ControlHub-Backend/commit/428483b8c875bae9b0e7275943969331ce4c709a"
	body, err := json.Marshal(model.DeploymentReceipt{EventID: "m11-orders-1", ServiceID: service, EnvironmentID: envStaging, DeployedAt: deployedAt, SourceURL: source})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(body)); rec.Code != http.StatusOK {
		t.Fatalf("recording the receipts returned %d", rec.Code)
	}
	path := func(id uint64, event string) string {
		if event == "" {
			return fmt.Sprintf("/resources/%d/service-investigation", id)
		}
		return fmt.Sprintf("/resources/%d/service-investigation?deployment=%s", id, event)
	}
	read := func(t *testing.T, server http.Handler, target, token string, status int) model.ServiceInvestigation {
		t.Helper()
		rec := doBearer(t, server, http.MethodGet, target, token)
		if rec.Code != status {
			t.Fatalf("%s returned %d, want %d", target, rec.Code, status)
		}
		var result model.ServiceInvestigation
		if status == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatalf("malformed investigation: %v", err)
			}
		}
		return result
	}

	t.Run("service seeds its own deployment", func(t *testing.T) {
		result := read(t, router, path(service, "m11-orders-1"), editor, http.StatusOK)
		if result.Service.ServiceID != service || result.Selected == nil || result.Selected.EventID != "m11-orders-1" || result.Selected.SourceURL != source {
			t.Fatal("the selected receipt must be the service's own recorded deployment")
		}
		if !result.Selected.DeployedAt.Equal(deployedAt) || len(result.Deployments) != 1 {
			t.Fatal("the investigation must carry the recorded deployment time as evidence")
		}
		if result.WindowEnd.Sub(result.WindowStart) != 24*time.Hour || result.Selected.DeployedAt.After(result.WindowEnd) {
			t.Fatal("the deployment must fall inside the recorded evidence window")
		}
		if result.Service.Owner == "" {
			t.Fatal("the surviving inventory owner must be reported")
		}
	})
	t.Run("dependencies follow recorded direction", func(t *testing.T) {
		result := read(t, router, path(service, ""), editor, http.StatusOK)
		if result.Selected != nil || len(result.Deployments) != 1 {
			t.Fatal("omitting the event must list receipts without selecting one")
		}
		if len(result.Dependencies) != 1 || result.Dependencies[0].ResourceID != database || result.Dependencies[0].Type != string(model.ResourceTypeDatabaseCluster) {
			t.Fatalf("expected the recorded database dependency, got %+v", result.Dependencies)
		}
		if result.Dependencies[0].Freshness != "current" {
			t.Fatalf("dependency recorded inside the window is current, got %s", result.Dependencies[0].Freshness)
		}
		reversed := read(t, router, path(database, ""), editor, http.StatusNotFound)
		if reversed.Service.ServiceID != 0 {
			t.Fatal("a database must not open a service investigation")
		}
	})
	t.Run("refuses evidence it cannot attribute", func(t *testing.T) {
		read(t, router, path(otherService, "m11-orders-1"), editor, http.StatusBadRequest)
		read(t, router, path(service, "not-recorded"), editor, http.StatusBadRequest)
		read(t, router, fmt.Sprintf("%s&at=2026-12-02T00:00:00Z", path(service, "m11-orders-1")), editor, http.StatusBadRequest)
		read(t, router, path(service, "m11-orders-1"), "", http.StatusUnauthorized)
		read(t, api.NewRouter(disabled), path(service, "m11-orders-1"), editor, http.StatusNotFound)
	})
}
