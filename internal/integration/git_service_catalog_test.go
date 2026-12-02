//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func TestGitServiceCatalogSync(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("git_catalog")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const adminEmail = "catalog-admin@example.invalid"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	cfg := config.Config{JWTSecret: authzIntegrationSecret}
	deps, parts := serverboot.Build(db, cfg)
	disabled := api.NewRouter(deps)
	admin := mustLogin(t, disabled, adminEmail, "secret123")
	issue := func(scope model.MachineScope) model.MachineCredentialIssue {
		t.Helper()
		credential, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
			Name: "catalog-test", Scopes: []model.MachineScope{scope},
		})
		if err != nil {
			t.Fatal(err)
		}
		return credential
	}
	collector := issue(model.MachineScopeCatalogSync)
	other := issue(model.MachineScopeCatalogSync)
	generic := issue(model.MachineScopeInventoryIngest)
	const path = model.GitServiceCatalogScanPath
	if rec := doBearerWithBody(t, disabled, http.MethodPost, path, collector.Secret, `{}`); rec.Code != 404 {
		t.Fatalf("disabled catalog returned %d", rec.Code)
	}
	cfg.CatalogCollectorID = collector.Principal.ID
	deps, _ = serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	for _, tc := range []struct {
		token, body string
		want        int
	}{
		{admin, `{"scanId":"auth","result":"failed","service":null}`, 401},
		{other.Secret, `{"scanId":"auth","result":"failed","service":null}`, 403},
		{generic.Secret, `{"scanId":"auth","result":"failed","service":null}`, 403},
		{collector.Secret, `{"scanId":"omitted","result":"complete","revision":"` + strings.Repeat("a", 40) + `"}`, 400},
		{collector.Secret, `{"scanId":"duplicate","result":"complete","service":{},"service":null,"revision":"` + strings.Repeat("a", 40) + `"}`, 400},
	} {
		if rec := doBearerWithBody(t, router, http.MethodPost, path, tc.token, tc.body); rec.Code != tc.want {
			t.Fatalf("catalog authorization or shape check = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
		}
	}
	if rec := doBearer(t, router, http.MethodPost, "/admin/ingestions/confirm", collector.Secret); rec.Code != 403 {
		t.Fatalf("dedicated collector can call generic ingestion: %d", rec.Code)
	}

	stagingID := catalogCount(t, db, `select id from environments where slug='staging'`)
	databaseOwner := catalogCount(t, db, `select id from owners where name='DBA Team'`)
	resourceRepo := mysql.NewResourceRepository(db)
	createDB := func(name string) (uint64, model.ResourceExternalIdentifier) {
		t.Helper()
		external := model.ResourceExternalIdentifier{System: "catalog-test", Value: name}
		ci, err := resourceRepo.CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: name,
			EnvironmentID: stagingID, OwnerID: databaseOwner, LifecycleStatus: model.LifecycleStatusRunning,
			Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{external},
		})
		if err != nil {
			t.Fatal(err)
		}
		return ci.ID, external
	}
	initialDB, initialExternal := createDB("catalog-initial")
	manualDB, manualExternal := createDB("catalog-manual")
	nextDB, nextExternal := createDB("catalog-next")
	send := func(scan model.GitServiceScan, want model.CollectorScanResult) {
		t.Helper()
		body, err := json.Marshal(scan)
		if err != nil {
			t.Fatal(err)
		}
		rec := doBearerWithBody(t, router, http.MethodPost, path, collector.Secret, string(body))
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != fmt.Sprintf(`{"result":"%s"}`, want) {
			t.Fatalf("scan %s = %d %s, want %s", scan.ScanID, rec.Code, rec.Body.String(), want)
		}
	}
	present := func(id, rev, team string, database model.ResourceExternalIdentifier) model.GitServiceScan {
		return model.GitServiceScan{ScanID: id, Revision: strings.Repeat(rev, 40), Result: model.CollectorScanResultComplete,
			Service: &model.GitServiceDeclaration{DeclaredTeam: team, Database: database}}
	}
	first := present("first", "a", "ControlHub maintainers", initialExternal)
	send(first, model.CollectorScanResultComplete)
	serviceID := catalogCount(t, db, `select resource_id from resource_external_identifiers where external_value=?`, model.GitServiceCatalogIdentity)
	resourcePath := fmt.Sprintf("/resources/%d", serviceID)
	read := func() model.Resource {
		t.Helper()
		var detail struct{ Resource model.Resource }
		rec := doBearer(t, router, http.MethodGet, resourcePath, admin)
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); rec.Code != 200 || err != nil || detail.Resource.GitServiceCatalog == nil {
			t.Fatalf("service detail = %d %s, decode error %v", rec.Code, rec.Body.String(), err)
		}
		return detail.Resource
	}
	firstResource := read()
	firstView := firstResource.GitServiceCatalog
	if firstResource.ResourceSubtype != "api" || firstView.Revision != first.Revision || firstView.DatabaseResourceID != initialDB || firstView.DeclaredTeam != first.Service.DeclaredTeam {
		t.Fatalf("first service evidence = %+v", firstView)
	}
	auditCount := func() uint64 {
		return catalogCount(t, db, `select count(*) from audit_events where actor_machine_principal_id=? and target_resource_id=?`, collector.Principal.ID, serviceID)
	}
	edge := func(databaseID uint64) uint64 {
		return catalogCount(t, db, `select coalesce(max(id),0) from resource_relations where from_resource_id=? and to_resource_id=? and relation_type='depends_on'`, serviceID, databaseID)
	}
	firstEdge := edge(initialDB)
	if firstEdge == 0 || auditCount() != 1 {
		t.Fatal("first complete scan must write one edge and one service audit")
	}
	send(first, model.CollectorScanResultComplete)
	conflict := first
	conflict.Revision = strings.Repeat("f", 40)
	conflictBody, err := json.Marshal(conflict)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, path, collector.Secret, string(conflictBody)); rec.Code != 409 {
		t.Fatalf("same scan ID with a different revision = %d, want 409", rec.Code)
	}
	if got := read().GitServiceCatalog; !got.LastAttemptAt.Equal(firstView.LastAttemptAt) || got.Revision != firstView.Revision {
		t.Fatal("retry manufactured a new attempt or changed the recorded revision")
	}
	first.ScanID = "same-commit-new-scan"
	send(first, model.CollectorScanResultComplete)
	if edge(initialDB) != firstEdge || auditCount() != 1 {
		t.Fatal("same revision duplicated edge or audit")
	}

	manualOwner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	if rec := doBearerWithBody(t, router, http.MethodPatch, resourcePath, admin, fmt.Sprintf(`{"ownerId":%d}`, manualOwner)); rec.Code != 200 {
		t.Fatalf("assign manual owner: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, resourcePath+"/relations", admin, fmt.Sprintf(`{"toResourceId":%d,"relationType":"depends_on"}`, manualDB)); rec.Code != 201 {
		t.Fatalf("add manual relation: %d %s", rec.Code, rec.Body.String())
	}
	manualEdge := edge(manualDB)
	send(present("switch-to-manual", "b", "Platform team", manualExternal), model.CollectorScanResultComplete)
	if edge(initialDB) != 0 || edge(manualDB) != manualEdge {
		t.Fatal("source change must remove its old edge and use the existing manual edge")
	}
	latest := present("switch-to-new", "c", "Backend team", nextExternal)
	send(latest, model.CollectorScanResultComplete)
	updated := read()
	success := updated.GitServiceCatalog
	if updated.ID != serviceID || updated.OwnerID != manualOwner || success.DeclaredTeam != latest.Service.DeclaredTeam || success.Revision != latest.Revision || success.DatabaseResourceID != nextDB || edge(manualDB) != manualEdge || edge(nextDB) == 0 || auditCount() != 3 {
		t.Fatal("source update did not preserve CI identity, owner, manual edge, and change evidence")
	}
	unchanged := func(result model.CollectorScanResult, missing bool) {
		t.Helper()
		got := read().GitServiceCatalog
		if got.LastAttemptResult != result || !got.LastSuccessAt.Equal(success.LastSuccessAt) || got.Revision != success.Revision || got.DatabaseResourceID != nextDB || (got.MissingSince != nil) != missing || auditCount() != 3 {
			t.Fatalf("unexpected evidence after scan: %+v", got)
		}
	}
	failed := model.GitServiceScan{ScanID: "read-failed", Result: model.CollectorScanResultFailed}
	send(failed, model.CollectorScanResultFailed)
	unchanged(model.CollectorScanResultFailed, false)
	unknown := present("unresolved", "d", "Future team", model.ResourceExternalIdentifier{System: "catalog-test", Value: "unregistered"})
	send(unknown, model.CollectorScanResultIncomplete)
	send(unknown, model.CollectorScanResultIncomplete)
	unchanged(model.CollectorScanResultIncomplete, false)
	for i := 1; i <= 3; i++ {
		omission := model.GitServiceScan{ScanID: fmt.Sprintf("omission-%d", i), Result: model.CollectorScanResultComplete, Revision: strings.Repeat("e", 40)}
		send(omission, model.CollectorScanResultComplete)
		send(omission, model.CollectorScanResultComplete)
		unchanged(model.CollectorScanResultComplete, i == 3)
	}
	latest.ScanID = "rediscovered"
	send(latest, model.CollectorScanResultComplete)
	rediscovered := read()
	if rediscovered.GitServiceCatalog.MissingSince != nil || rediscovered.OwnerID != manualOwner || edge(manualDB) != manualEdge || auditCount() != 3 {
		t.Fatal("rediscovery should clear Missing and retain the same service, manual edge, and audit count")
	}
	if count := catalogCount(t, db, `select count(*) from resources where resource_type='service' and name='controlhub-backend-staging'`); count != 1 {
		t.Fatalf("service resource count = %d", count)
	}
	t.Logf("service %d retained owner %d and manual edge %d through replay, two changes, failed/incomplete scans, three omissions and rediscovery", serviceID, manualOwner, manualEdge)
}

func catalogCount(t *testing.T, db *sql.DB, query string, args ...any) uint64 {
	t.Helper()
	var value uint64
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}
