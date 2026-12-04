//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
		t.Fatalf("first service evidence = %+v / %+v", firstResource, firstView)
	}
	firstAudit := catalogAuditChanges(t, db, collector.Principal.ID, serviceID)
	for _, field := range []string{"identity.resourceType", "identity.resourceSubtype", "identity.name", "identity.displayName", "environmentId", "identity.externalIdentifiers", "profile.systemName", "profile.repositoryUrl", "profile.runtimeEnv", "lifecycleStatus", "origin", "relationships.depends_on"} {
		change, ok := firstAudit[field]
		if !ok || change.Operation != model.AuditChangeAdd || change.After == nil {
			t.Fatalf("first discovery lacks add evidence for %s: %+v", field, firstAudit)
		}
	}
	for _, field := range []string{"gitCatalog.declaredTeam", "gitCatalog.revision", "gitCatalog.databaseResourceId"} {
		if firstAudit[field].After == nil {
			t.Fatalf("first discovery lacks declaration evidence for %s", field)
		}
	}
	if firstAudit["identity.resourceSubtype"].After != "api" || firstAudit["identity.name"].After != "controlhub-backend-staging" {
		t.Fatalf("creation evidence does not match the persisted service: %+v", firstAudit)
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

	// M12 multi-dependency sync: declare multiple dependencies (PostgreSQL + Redis/MySQL),
	// retract only collector-managed edges when dropped, and preserve manual edges.
	multiScan := model.GitServiceScan{
		ScanID:   "multi-dep-1",
		Revision: strings.Repeat("1", 40),
		Result:   model.CollectorScanResultComplete,
		Service: &model.GitServiceDeclaration{
			DeclaredTeam: "Backend team",
			Dependencies: []model.ResourceExternalIdentifier{nextExternal, initialExternal, manualExternal},
		},
	}
	send(multiScan, model.CollectorScanResultComplete)
	multiView := read().GitServiceCatalog
	if len(multiView.DependencyResourceIDs) != 3 || !slices.Contains(multiView.DependencyResourceIDs, initialDB) || !slices.Contains(multiView.DependencyResourceIDs, manualDB) || !slices.Contains(multiView.DependencyResourceIDs, nextDB) {
		t.Fatalf("multi-dependency view = %+v", multiView)
	}
	if edge(initialDB) == 0 || edge(manualDB) != manualEdge || edge(nextDB) == 0 {
		t.Fatal("multi-dependency sync did not create missing edges while preserving manual edge")
	}
	// Dropping initialDB and manualDB from manifest retracts collector-managed initialDB edge
	// but preserves pre-existing manualDB edge.
	shrinkScan := model.GitServiceScan{
		ScanID:   "multi-dep-shrink",
		Revision: strings.Repeat("2", 40),
		Result:   model.CollectorScanResultComplete,
		Service: &model.GitServiceDeclaration{
			DeclaredTeam: "Backend team",
			Dependencies: []model.ResourceExternalIdentifier{nextExternal},
		},
	}
	send(shrinkScan, model.CollectorScanResultComplete)
	if edge(initialDB) != 0 || edge(manualDB) != manualEdge || edge(nextDB) == 0 {
		t.Fatal("shrinking dependencies must retract only collector-managed edges and preserve manual edges")
	}
	t.Logf("service %d retained owner %d and manual edge %d through replay, two changes, failed/incomplete scans, three omissions, rediscovery, and multi-dependency reconciliation", serviceID, manualOwner, manualEdge)
}

func catalogAuditChanges(t *testing.T, db *sql.DB, principalID, resourceID uint64) map[string]model.AuditChange {
	t.Helper()
	var raw string
	if err := db.QueryRowContext(t.Context(), `select changes from audit_events where actor_machine_principal_id=? and target_resource_id=? order by id limit 1`, principalID, resourceID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var changes []model.AuditChange
	if err := json.Unmarshal([]byte(raw), &changes); err != nil {
		t.Fatal(err)
	}
	byField := make(map[string]model.AuditChange, len(changes))
	for _, change := range changes {
		byField[change.Field] = change
	}
	return byField
}

func catalogCount(t *testing.T, db *sql.DB, query string, args ...any) uint64 {
	t.Helper()
	var value uint64
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestGitServiceCatalogScopeStaysOnOnePrincipal(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("git_catalog_scope")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail = "catalog-scope@example.invalid"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	principals := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db))
	admin := service.AuthenticatedUser{ID: adminID, Role: "admin"}
	issue := func(scope model.MachineScope) model.MachineCredentialIssue {
		t.Helper()
		credential, err := principals.Create(t.Context(), admin, model.MachinePrincipalCreateRequest{Name: "catalog-scope-test", Scopes: []model.MachineScope{scope}})
		if err != nil {
			t.Fatal(err)
		}
		return credential
	}
	catalog := issue(model.MachineScopeCatalogSync)
	generic := issue(model.MachineScopeInventoryIngest)
	if _, err := principals.Rotate(t.Context(), admin, catalog.Credential.ID, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{model.MachineScopeInventoryIngest}}); !errors.Is(err, service.ErrMachinePrincipalValidation) {
		t.Fatalf("catalog credential rotated into generic ingestion: %v", err)
	}
	if _, err := principals.Rotate(t.Context(), admin, generic.Credential.ID, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{model.MachineScopeCatalogSync}}); !errors.Is(err, service.ErrMachinePrincipalValidation) {
		t.Fatalf("generic credential rotated into catalog sync: %v", err)
	}
	rotated, err := principals.Rotate(t.Context(), admin, catalog.Credential.ID, model.MachineCredentialRotateRequest{Scopes: []model.MachineScope{model.MachineScopeCatalogSync}})
	if err != nil || rotated.Principal.ID != catalog.Principal.ID || !slices.Equal(rotated.Credential.Scopes, []model.MachineScope{model.MachineScopeCatalogSync}) {
		t.Fatalf("catalog credential rotation failed to preserve principal or scope: %v", err)
	}
	if count := catalogCount(t, db, `select count(*) from machine_principal_credentials`); count != 3 {
		t.Fatalf("credential count = %d, want 3 (only the preserved rotation was issued)", count)
	}
}

func TestGitServiceCatalogAuditFailureRollsBack(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("git_catalog_audit")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	adminID := insertAuthzTestUser(t, db, "catalog-audit@example.invalid", "admin")
	issue, err := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db)).Create(t.Context(),
		service.AuthenticatedUser{ID: adminID, Role: "admin"},
		model.MachinePrincipalCreateRequest{Name: "catalog-audit", Scopes: []model.MachineScope{model.MachineScopeCatalogSync}})
	if err != nil {
		t.Fatal(err)
	}
	stagingID := catalogCount(t, db, `select id from environments where slug='staging'`)
	ownerID := catalogCount(t, db, `select id from owners where name='DBA Team'`)
	repo := mysql.NewResourceRepository(db)
	initialExternal := model.ResourceExternalIdentifier{System: "catalog-audit", Value: "initial"}
	nextExternal := model.ResourceExternalIdentifier{System: "catalog-audit", Value: "next"}
	createDB := func(external model.ResourceExternalIdentifier) uint64 {
		t.Helper()
		database, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "catalog-audit-" + external.Value,
			EnvironmentID: stagingID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning,
			Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{external},
		})
		if err != nil {
			t.Fatal(err)
		}
		return database.ID
	}
	initialDB, nextDB := createDB(initialExternal), createDB(nextExternal)
	scan := model.GitServiceScan{ScanID: "created", Revision: strings.Repeat("a", 40), Result: model.CollectorScanResultComplete,
		Service: &model.GitServiceDeclaration{DeclaredTeam: "Catalog team", Database: initialExternal}}
	if _, err := repo.SyncGitServiceCatalog(t.Context(), issue.Principal.ID, scan); err != nil {
		t.Fatal(err)
	}
	serviceID := catalogCount(t, db, `select resource_id from resource_external_identifiers where external_value=?`, model.GitServiceCatalogIdentity)
	// MySQL cannot prepare trigger DDL, so the two numeric identities are
	// inlined; both come from this test's own rows.
	ddl := fmt.Sprintf(`create trigger catalog_audit_failure before insert on audit_events for each row begin
		if new.target_resource_id = %d and new.actor_machine_principal_id = %d then
			signal sqlstate '45000' set message_text = 'audit failure';
		end if;
	end`, serviceID, issue.Principal.ID)
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`drop trigger if exists catalog_audit_failure`) })
	edgeID := func(databaseID uint64) uint64 {
		return catalogCount(t, db, `select coalesce(max(id),0) from resource_relations where from_resource_id=? and to_resource_id=?`, serviceID, databaseID)
	}
	before := edgeID(initialDB)
	if before == 0 {
		t.Fatal("first discovery did not write its dependency")
	}
	scan.ScanID, scan.Revision = "rejected", strings.Repeat("b", 40)
	scan.Service = &model.GitServiceDeclaration{DeclaredTeam: "Rejected team", Database: nextExternal}
	if _, err := repo.SyncGitServiceCatalog(t.Context(), issue.Principal.ID, scan); err == nil {
		t.Fatal("audit failure did not fail the scan")
	}
	view, err := repo.GetResource(serviceID)
	if err != nil {
		t.Fatal(err)
	}
	if view.GitServiceCatalog.DeclaredTeam != "Catalog team" || view.GitServiceCatalog.Revision != strings.Repeat("a", 40) || view.GitServiceCatalog.DatabaseResourceID != initialDB {
		t.Fatalf("failed audit left a partial declaration: %+v", view.GitServiceCatalog)
	}
	if edgeID(initialDB) != before || edgeID(nextDB) != 0 {
		t.Fatal("failed audit changed the persisted dependency edges")
	}
	if ledger := catalogCount(t, db, `select count(*) from collector_scan_ledger where machine_principal_id=? and collector_scan_id=?`, issue.Principal.ID, "git-catalog:rejected"); ledger != 0 {
		t.Fatal("failed audit left a committed ledger entry")
	}
}

func TestGitServiceCatalogMultiDependencyRejections(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("git_catalog_multi_reject")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	adminID := insertAuthzTestUser(t, db, "catalog-reject@example.invalid", "admin")
	issue, err := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db)).Create(t.Context(),
		service.AuthenticatedUser{ID: adminID, Role: "admin"},
		model.MachinePrincipalCreateRequest{Name: "catalog-reject", Scopes: []model.MachineScope{model.MachineScopeCatalogSync}})
	if err != nil {
		t.Fatal(err)
	}
	stagingID := catalogCount(t, db, `select id from environments where slug='staging'`)
	devID := catalogCount(t, db, `select id from environments where slug='dev'`)
	ownerID := catalogCount(t, db, `select id from owners where name='DBA Team'`)
	repo := mysql.NewResourceRepository(db)

	validExt := model.ResourceExternalIdentifier{System: "m12-neg", Value: "valid-db"}
	aliasExt := model.ResourceExternalIdentifier{System: "m12-neg", Value: "valid-db-alias"}
	if _, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "neg-valid-db",
		EnvironmentID: stagingID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning,
		Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{validExt, aliasExt},
	}); err != nil {
		t.Fatal(err)
	}
	archivedExt := model.ResourceExternalIdentifier{System: "m12-neg", Value: "archived-db"}
	archivedRes, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "neg-archived-db",
		EnvironmentID: stagingID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning,
		Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{archivedExt},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `update resources set archived_at=UTC_TIMESTAMP(6) where id=?`, archivedRes.ID)

	wrongEnvExt := model.ResourceExternalIdentifier{System: "m12-neg", Value: "dev-db"}
	if _, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "neg-dev-db",
		EnvironmentID: devID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning,
		Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{wrongEnvExt},
	}); err != nil {
		t.Fatal(err)
	}
	hostExt := model.ResourceExternalIdentifier{System: "m12-neg", Value: "staging-host"}
	if _, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeHost, ResourceSubtype: "vm", Name: "neg-staging-host",
		EnvironmentID: stagingID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning,
		Origin: model.ResourceOriginManual, ExternalIdentifiers: []model.ResourceExternalIdentifier{hostExt},
	}); err != nil {
		t.Fatal(err)
	}

	// First create the service so we can also test self-dependency & negative updates.
	seedScan := model.GitServiceScan{
		ScanID: "seed-valid", Revision: strings.Repeat("a", 40), Result: model.CollectorScanResultComplete,
		Service: &model.GitServiceDeclaration{DeclaredTeam: "Platform", Dependencies: []model.ResourceExternalIdentifier{validExt}},
	}
	if res, err := repo.SyncGitServiceCatalog(t.Context(), issue.Principal.ID, seedScan); err != nil || res != model.CollectorScanResultComplete {
		t.Fatalf("seed scan = %s, err=%v", res, err)
	}

	selfExt := model.ResourceExternalIdentifier{System: "controlhub-git", Value: model.GitServiceCatalogIdentity}
	cases := []struct {
		name string
		deps []model.ResourceExternalIdentifier
	}{
		{"archived", []model.ResourceExternalIdentifier{validExt, archivedExt}},
		{"wrong-env", []model.ResourceExternalIdentifier{validExt, wrongEnvExt}},
		{"disallowed-host", []model.ResourceExternalIdentifier{validExt, hostExt}},
		{"self-dependency", []model.ResourceExternalIdentifier{validExt, selfExt}},
		{"aliased-same-resource", []model.ResourceExternalIdentifier{validExt, aliasExt}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scan := model.GitServiceScan{
				ScanID: fmt.Sprintf("neg-%d-%s", i, tc.name), Revision: strings.Repeat("b", 40),
				Result:  model.CollectorScanResultComplete,
				Service: &model.GitServiceDeclaration{DeclaredTeam: "Platform", Dependencies: tc.deps},
			}
			got, err := repo.SyncGitServiceCatalog(t.Context(), issue.Principal.ID, scan)
			if err != nil {
				t.Fatalf("unexpected repo error: %v", err)
			}
			if got != model.CollectorScanResultIncomplete {
				t.Fatalf("scan %s returned %s, want incomplete", tc.name, got)
			}
		})
	}
	// >16 dependencies is rejected at model validation before reaching the repo.
	tooMany := make([]model.ResourceExternalIdentifier, model.MaxGitServiceCatalogDependencies+1)
	for i := range tooMany {
		tooMany[i] = model.ResourceExternalIdentifier{System: "m12-neg", Value: fmt.Sprintf("dep-%d", i)}
	}
	if err := (model.GitServiceDeclaration{DeclaredTeam: "Platform", Dependencies: tooMany}).Validate(); err == nil {
		t.Fatal("more than 16 dependencies must fail validation")
	}
}
