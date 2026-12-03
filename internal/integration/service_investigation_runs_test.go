//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// A saved run is immutable evidence: reopening shows what was captured, a rerun
// writes a new run, and neither a foreign run nor a foreign execution is readable.
func TestServiceInvestigationRunsHTTP(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("investigation_runs")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	const adminEmail, editorEmail, otherEmail = "m11-runs-admin@example.invalid", "m11-runs-editor@example.invalid", "m11-runs-other@example.invalid"
	insertAuthzTestUser(t, db, adminEmail, "admin")
	insertAuthzTestUser(t, db, editorEmail, "editor")
	insertAuthzTestUser(t, db, otherEmail, "editor")
	cfg := config.Config{JWTSecret: authzIntegrationSecret, DeploymentInvestigation: true}
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, adminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	other := mustLogin(t, router, otherEmail, "secret123")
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
	service := create("m11-runs-api", model.ResourceTypeService, "api")
	database := create("m11-runs-database", model.ResourceTypeDatabaseCluster, "mysql")
	mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`,
		service, database, time.Now().UTC().Add(-time.Hour))
	deployedAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	receipt, err := json.Marshal(model.DeploymentReceipt{EventID: "m11-runs-1", ServiceID: service, EnvironmentID: envStaging,
		DeployedAt: deployedAt, SourceURL: "https://github.com/Fanduzi/ControlHub-Backend/commit/428483b8c875bae9b0e7275943969331ce4c709a"})
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", admin, string(receipt)); rec.Code != http.StatusOK {
		t.Fatalf("recording the receipt returned %d", rec.Code)
	}
	save := func(t *testing.T, token string, id uint64, request model.SaveInvestigationRequest, status int) model.SavedInvestigationRun {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/investigations", id), token, string(body))
		if rec.Code != status {
			t.Fatalf("save returned %d, want %d: %s", rec.Code, status, rec.Body.String())
		}
		var run model.SavedInvestigationRun
		if status == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &run) != nil {
			t.Fatal("malformed saved run")
		}
		return run
	}
	get := func(t *testing.T, token string, runID uint64, status int) model.SavedInvestigationRun {
		t.Helper()
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/me/investigations/%d", runID), token)
		if rec.Code != status {
			t.Fatalf("read returned %d, want %d: %s", rec.Code, status, rec.Body.String())
		}
		var run model.SavedInvestigationRun
		if status == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &run) != nil {
			t.Fatal("malformed stored run")
		}
		return run
	}
	review := func(t *testing.T, token string, id uint64) model.ServiceInvestigation {
		t.Helper()
		var reviewed model.ServiceInvestigation
		rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/service-investigation?deployment=m11-runs-1", id), token)
		if rec.Code != http.StatusOK {
			t.Fatalf("review returned %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reviewed); err != nil || reviewed.CaptureToken == "" {
			t.Fatal("a review must return its capture token")
		}
		return reviewed
	}
	reviewedRequest := func(t *testing.T, token string, id uint64) model.SaveInvestigationRequest {
		t.Helper()
		reviewed := review(t, token, id)
		return model.SaveInvestigationRequest{Deployment: "m11-runs-1", Conclusion: "p95 rose after the staging deploy; causality unconfirmed",
			Evidence: &reviewed, CaptureToken: reviewed.CaptureToken}
	}

	t.Run("saves the evidence the operator saw", func(t *testing.T) {
		saved := save(t, editor, service, reviewedRequest(t, editor, service), http.StatusOK)
		if saved.ID == 0 || saved.ParentRunID != nil || saved.Conclusion != "p95 rose after the staging deploy; causality unconfirmed" {
			t.Fatalf("unexpected saved run: %+v", saved)
		}
		if saved.Evidence.Selected == nil || saved.Evidence.Selected.EventID != "m11-runs-1" || !saved.Evidence.Selected.DeployedAt.Equal(deployedAt) {
			t.Fatal("the saved run must pin the selected deployment")
		}
		if len(saved.Evidence.Dependencies) != 1 || saved.Evidence.Dependencies[0].ResourceID != database {
			t.Fatal("the saved run must pin the recorded dependency")
		}
		if saved.Evidence.Latency == nil || saved.Evidence.Latency.State != "disabled" || saved.Evidence.CaptureToken != "" {
			t.Fatal("an unconfigured source must still be captured as evidence state")
		}
		reopened := get(t, editor, saved.ID, http.StatusOK)
		if reopened.CapturedAt != saved.CapturedAt || reopened.Conclusion != saved.Conclusion {
			t.Fatal("reopening must return the same capture, not a fresh one")
		}
		base := reviewedRequest(t, editor, service)
		noConclusion := base
		noConclusion.Conclusion = "  "
		save(t, editor, service, noConclusion, http.StatusBadRequest)
		tooLong := base
		tooLong.Conclusion = strings.Repeat("x", 2001)
		save(t, editor, service, tooLong, http.StatusBadRequest)
		noEvidence := base
		noEvidence.Evidence = nil
		save(t, editor, service, noEvidence, http.StatusBadRequest)
		tampered := base
		tampered.CaptureToken = base.CaptureToken[:len(base.CaptureToken)-2] + "AA"
		save(t, editor, service, tampered, http.StatusBadRequest)
		otherService := review(t, editor, service)
		otherService.Selected.EventID = "not-recorded"
		save(t, editor, service, model.SaveInvestigationRequest{Deployment: "not-recorded", Conclusion: "x", Evidence: &otherService, CaptureToken: otherService.CaptureToken}, http.StatusBadRequest)
		unavailable := base
		unavailable.ExecutionID = "999"
		save(t, editor, service, unavailable, http.StatusBadRequest)
		zero := base
		zero.ExecutionID = "0"
		save(t, editor, service, zero, http.StatusBadRequest)
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/investigations", service), "", "{}")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous save returned %d", rec.Code)
		}
	})
	t.Run("keeps runs private and reruns append", func(t *testing.T) {
		saved := save(t, editor, service, reviewedRequest(t, editor, service), http.StatusOK)
		before := listRuns(t, router, editor)
		if got := get(t, other, saved.ID, http.StatusNotFound); got.ID != 0 {
			t.Fatal("another operator must not read the run")
		}
		for _, run := range listRuns(t, router, other) {
			if run.ID == saved.ID {
				t.Fatal("the list must not include another operator's run")
			}
		}
		body, err := json.Marshal(model.RerunInvestigationRequest{})
		if err != nil {
			t.Fatal(err)
		}
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/me/investigations/%d/rerun", saved.ID), editor, string(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("rerun returned %d: %s", rec.Code, rec.Body.String())
		}
		var rerun model.SavedInvestigationRun
		if err := json.Unmarshal(rec.Body.Bytes(), &rerun); err != nil {
			t.Fatal(err)
		}
		if rerun.ID == saved.ID || rerun.ParentRunID == nil || *rerun.ParentRunID != saved.ID || rerun.Conclusion != saved.Conclusion {
			t.Fatalf("rerun must append a new run citing the earlier one: %+v", rerun)
		}
		if rerun.CapturedAt.Before(saved.CapturedAt) || rerun.Evidence.Selected == nil || rerun.Evidence.Selected.EventID != "m11-runs-1" {
			t.Fatal("the rerun must sample the same anchored deployment later")
		}
		original := get(t, editor, saved.ID, http.StatusOK)
		if original.CapturedAt != saved.CapturedAt || original.Conclusion != saved.Conclusion || original.ParentRunID != nil {
			t.Fatal("the earlier run must stay immutable")
		}
		rec = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/me/investigations/%d/rerun", saved.ID), other, string(body))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("a foreign rerun returned %d", rec.Code)
		}
		after := listRuns(t, router, editor)
		if len(after) != len(before)+1 {
			t.Fatalf("owner list = %d runs, want one more than %d", len(after), len(before))
		}
		if after[0].ID != rerun.ID {
			t.Fatal("the newest run must lead the owner list")
		}
	})
}

func listRuns(t *testing.T, router http.Handler, token string) []model.SavedInvestigationRun {
	t.Helper()
	rec := doBearer(t, router, http.MethodGet, "/me/investigations", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list returned %d", rec.Code)
	}
	var page model.SavedInvestigationRunPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page.Items
}
