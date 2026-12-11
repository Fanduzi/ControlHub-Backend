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
	"github.com/fan/controlhub/internal/service"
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
	cfg.PersonalQueryTokens = true
	deps, parts := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	editorID := catalogCount(t, db, `select id from users where email=?`, editorEmail)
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
		SourceURL:  "https://github.com/Fanduzi/ControlHub-Backend/commit/46ac6c44a46e492f45964912fd5d3f16183f6092",
	}
	post := func(t *testing.T, server http.Handler, token string, receipt model.DeploymentReceipt, status int) model.DeploymentReceipt {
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
	post(t, api.NewRouter(disabled), admin, input, http.StatusNotFound)
	post(t, router, "", input, http.StatusUnauthorized)
	post(t, router, editor, input, http.StatusForbidden)
	wrongEnvironment := input
	wrongEnvironment.EnvironmentID = envProd
	post(t, router, admin, wrongEnvironment, http.StatusNotFound)
	prodReceipt := input
	prodReceipt.EventID = "production-release-1"
	prodReceipt.ServiceID = production
	prodReceipt.EnvironmentID = envProd
	if got := post(t, router, admin, prodReceipt, http.StatusOK); !reflect.DeepEqual(got, prodReceipt) {
		t.Fatalf("production deployment receipt mismatch: %+v", got)
	}
	invalid := input
	invalid.SourceURL += "?query=fixture"
	post(t, router, admin, invalid, http.StatusBadRequest)
	invalid.SourceURL = "https://github.com/Fanduzi/../commit/46ac6c44a46e492f45964912fd5d3f16183f6092"
	post(t, router, admin, invalid, http.StatusBadRequest)
	t.Run("concurrent first delivery", func(t *testing.T) {
		for range 3 {
			t.Run("same receipt", func(t *testing.T) {
				t.Parallel()
				if got := post(t, router, admin, input, http.StatusOK); !reflect.DeepEqual(got, input) {
					t.Fatal("concurrent delivery changed the receipt")
				}
			})
		}
	})
	conflict := input
	conflict.DeployedAt = conflict.DeployedAt.Add(-time.Minute)
	post(t, router, admin, conflict, http.StatusConflict)
	dev := catalogCount(t, db, `select id from environments where slug='dev'`)
	mustExec(t, db, "update resources set environment_id=? where id=?", dev, staging)
	if got := post(t, router, admin, input, http.StatusOK); !reflect.DeepEqual(got, input) {
		t.Fatal("moving the service changed the stored receipt")
	}
	mustExec(t, db, "update resources set environment_id=?, archived_at=now(6) where id=?", envStaging, staging)
	if got := post(t, router, admin, input, http.StatusOK); !reflect.DeepEqual(got, input) {
		t.Fatal("archiving the service changed the stored receipt")
	}
	conflict.ServiceID, conflict.EnvironmentID = production, envProd
	post(t, router, admin, conflict, http.StatusConflict)
	if got := countWhere(t, db, `select count(*) from service_deployments where service_resource_id=? and actor_user_id=?`, staging, adminID); got != 1 {
		t.Fatalf("expected one persisted receipt, got %d", got)
	}
	if got := countWhere(t, db, `select count(*) from audit_events where target_resource_id=? and actor_user_id=? and event_type='service.deployment.completed'`, staging, adminID); got != 1 {
		t.Fatalf("expected one deployment audit, got %d", got)
	}

	// Machine credential path: deployments:write service principal records and replays receipts;
	// wrong-scope principals and personal tokens are refused with 403.
	releaseMachine, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "ci-release-bot", Scopes: []model.MachineScope{model.MachineScopeDeploymentsWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	readOnlyMachine, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "ci-readonly", Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	personalToken, err := parts.MachinePrincipals.CreateOwn(t.Context(), service.AuthenticatedUser{ID: editorID, Role: "editor"}, model.PersonalMachinePrincipalCreateRequest{
		Name: "personal-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	ciService := create("m12-ci-service", envStaging)
	machineInput := model.DeploymentReceipt{
		EventID: "staging-ci-release-1", ServiceID: ciService, EnvironmentID: envStaging,
		DeployedAt: time.Now().UTC().Truncate(time.Second).Add(-30 * time.Second),
		SourceURL:  "https://github.com/Fanduzi/ControlHub-Backend/commit/46ac6c44a46e492f45964912fd5d3f16183f6092",
	}
	post(t, router, readOnlyMachine.Secret, machineInput, http.StatusForbidden)
	post(t, router, personalToken.Secret, machineInput, http.StatusForbidden)
	if got := post(t, router, releaseMachine.Secret, machineInput, http.StatusOK); !reflect.DeepEqual(got, machineInput) {
		t.Fatalf("machine receipt mismatch: %+v", got)
	}
	if got := post(t, router, releaseMachine.Secret, machineInput, http.StatusOK); !reflect.DeepEqual(got, machineInput) {
		t.Fatalf("machine replay mismatch: %+v", got)
	}
	if got := countWhere(t, db, `select count(*) from service_deployments where event_id=? and actor_user_id is null and actor_machine_principal_id=?`, machineInput.EventID, releaseMachine.Principal.ID); got != 1 {
		t.Fatalf("expected machine-attributed deployment row, got %d", got)
	}
	if got := countWhere(t, db, `select count(*) from audit_events where target_resource_id=? and actor_user_id is null and actor_machine_principal_id=? and event_type='service.deployment.completed'`, ciService, releaseMachine.Principal.ID); got != 1 {
		t.Fatalf("expected one machine-attributed deployment audit, got %d", got)
	}
}
