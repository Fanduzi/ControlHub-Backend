//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestServiceDeploymentHTTP(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("deployment_receipt")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, editorEmail = "m10-receipt-admin@example.invalid", "m10-receipt-editor@example.invalid"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, editorEmail, "editor")
	cfg := config.Config{JWTSecret: authzIntegrationSecret}
	disabled, _ := serverboot.Build(db, cfg)
	cfg.DeploymentInvestigation = true
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	create := func(name string, environment uint64) uint64 {
		t.Helper()
		resource, err := mysql.NewResourceRepository(db).CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: name, DisplayName: name, EnvironmentID: environment,
			OwnerID: owner, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource.ID
	}
	staging := create("m10-staging-receipt", envStaging)
	production := create("m10-production-metadata-fixture", envProd)
	const path = "/admin/service-deployments"
	input := model.DeploymentReceipt{
		EventID: "staging-release-1", ServiceID: staging, EnvironmentID: envStaging,
		DeployedAt: time.Now().UTC().Truncate(time.Second).Add(-time.Minute),
		SourceURL:  "https://github.com/Fanduzi/ControlHub-Backend/commit/624ea1311add8731189baa61ec72fce747e39aea",
	}
	post := func(server http.Handler, token string, receipt model.DeploymentReceipt, status int) model.DeploymentReceipt {
		t.Helper()
		body, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		rec := doBearerWithBody(t, server, http.MethodPost, path, token, string(body))
		if rec.Code != status {
			t.Fatalf("deployment receipt returned %d, want %d", rec.Code, status)
		}
		var result model.DeploymentReceipt
		if status == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatal("malformed stored receipt")
		}
		return result
	}
	post(api.NewRouter(disabled), admin, input, http.StatusNotFound)
	post(router, "", input, http.StatusUnauthorized)
	post(router, editor, input, http.StatusForbidden)
	wrongEnvironment := input
	wrongEnvironment.EnvironmentID = envProd
	post(router, admin, wrongEnvironment, http.StatusNotFound)
	wrongEnvironment.ServiceID = production
	post(router, admin, wrongEnvironment, http.StatusNotFound)
	invalid := input
	invalid.SourceURL += "?query=fixture"
	post(router, admin, invalid, http.StatusBadRequest)
	invalid.SourceURL = "https://github.com/Fanduzi/../commit/624ea1311add8731189baa61ec72fce747e39aea"
	post(router, admin, invalid, http.StatusBadRequest)
	first := post(router, admin, input, http.StatusOK)
	replay := post(router, admin, input, http.StatusOK)
	if !reflect.DeepEqual(first, input) || !reflect.DeepEqual(first, replay) {
		t.Fatal("replay changed the deployed evidence")
	}
	conflict := input
	conflict.DeployedAt = conflict.DeployedAt.Add(-time.Minute)
	post(router, admin, conflict, http.StatusConflict)
	if got := countWhere(t, db, `select count(*) from service_deployments where service_resource_id=? and actor_user_id=?`, staging, adminID); got != 1 {
		t.Fatalf("expected one persisted receipt, got %d", got)
	}
	if got := countWhere(t, db, `select count(*) from audit_events where target_resource_id=? and actor_user_id=? and event_type='service.deployment.completed'`, staging, adminID); got != 1 {
		t.Fatalf("expected one deployment audit, got %d", got)
	}
}
