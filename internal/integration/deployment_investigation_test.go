//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func TestDeploymentInvestigationHTTP(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("deployment_investigation")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)
	f := setupPGHTTPFixtureInDB(t, db, "postgres:16-alpine")
	const editorEmail = "m10-investigator@example.invalid"
	insertAuthzTestUser(t, db, editorEmail, "editor")
	backendRevision := deploymentFixtureRevision(t, ".")
	frontend := os.Getenv("CONTROLHUB_DEPLOYMENT_BROWSER_CHECKOUT")
	frontendRevision := "ba204b7676356811a9bbd49f8600a017777ea716" // metadata-only replay on the standalone backend suite
	if frontend != "" {
		frontendRevision = deploymentFixtureRevision(t, frontend)
	}

	cfg := config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true, PGLockEvidence: true, DeploymentInvestigation: true}
	_, parts := serverboot.Build(db, cfg)
	collector, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: f.userID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "m10-catalog", Scopes: []model.MachineScope{model.MachineScopeCatalogSync},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.CatalogCollectorID = collector.Principal.ID
	deps, _ := serverboot.Build(db, cfg)
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	defer server.Close()
	awaitDeploymentReady(t, server.URL+"/health")
	backendDeployedAt := time.Now().UTC().Truncate(time.Microsecond)
	editor := mustLogin(t, router, editorEmail, "secret123")
	owner := catalogCount(t, db, `select id from owners where name='Platform Team'`)
	mustExec(t, db, `insert into resource_external_identifiers (resource_id,external_system,external_value) values (?,'m10-fixture','database')`, f.targetID)
	scan := fmt.Sprintf(`{"scanId":"m10-staging-inventory","revision":%q,"result":"complete","service":{"declaredTeam":"ControlHub maintainers","database":{"system":"m10-fixture","value":"database"}}}`, backendRevision)
	if rec := doBearerWithBody(t, router, http.MethodPost, model.GitServiceCatalogScanPath, collector.Secret, scan); rec.Code != http.StatusOK {
		t.Fatalf("staging catalog intake returned %d", rec.Code)
	}
	backendID := catalogCount(t, db, `select resource_id from git_service_catalog where database_resource_id=?`, f.targetID)
	mustExec(t, db, `update resources set owner_id=? where id=?`, owner, backendID)
	dev := catalogCount(t, db, `select id from environments where slug='dev'`)
	create := func(name string, environment uint64) uint64 {
		t.Helper()
		resource, err := mysql.NewResourceRepository(db).CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeService, ResourceSubtype: "web", Name: strings.ToLower(strings.ReplaceAll(name, " ", "-")), DisplayName: name,
			EnvironmentID: environment,
			OwnerID:       owner, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resource.ID
	}
	consoleID := create("ControlHub Console", envStaging)
	unrelatedID := create("Unrelated downstream service", envStaging)
	otherEnvironmentID := create("Other environment service", dev)
	link := func(from, to uint64, recordedAt time.Time) {
		mustExec(t, db, `insert into resource_relations (from_resource_id,to_resource_id,relation_type,created_at) values (?,?,'depends_on',?)`, from, to, recordedAt)
	}
	link(consoleID, backendID, time.Now().UTC().Add(-48*time.Hour))
	link(f.targetID, unrelatedID, time.Now().UTC())
	link(otherEnvironmentID, f.targetID, time.Now().UTC())

	var consoleURL string
	if frontend != "" {
		consoleURL = startDeploymentConsole(t, frontend, server.URL)
		awaitDeploymentReady(t, consoleURL+"/login")
	}
	consoleDeployedAt := time.Now().UTC().Truncate(time.Microsecond)
	backendSource := model.GitServiceCatalogRepository + "/commit/" + backendRevision
	consoleSource := "https://github.com/Fanduzi/ControlHub-Frontend/commit/" + frontendRevision
	record := func(eventID string, id, environment uint64, at time.Time, source string) model.DeploymentReceipt {
		t.Helper()
		input := model.DeploymentReceipt{EventID: eventID, ServiceID: id, EnvironmentID: environment, DeployedAt: at, SourceURL: source}
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var receipt model.DeploymentReceipt
		mustPGBody(t, doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", f.token, string(body)), http.StatusOK, &receipt)
		return receipt
	}
	backendReceipt := record("m10-backend-completed", backendID, envStaging, backendDeployedAt, backendSource)
	consoleReceipt := record("m10-console-completed", consoleID, envStaging, consoleDeployedAt, consoleSource)
	record("m10-downstream-unrelated", unrelatedID, envStaging, consoleDeployedAt, backendSource)
	record("m10-cross-environment", otherEnvironmentID, dev, consoleDeployedAt, backendSource)
	record("m10-outside-window", backendID, envStaging, backendDeployedAt.Add(-48*time.Hour), backendSource)

	// Hold the lock in the disposable target before running its governed SELECT.
	blocker := connectPG(t, f.pg.host, f.pg.port, f.pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	tx, err := blocker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "lock table app.orders in access exclusive mode"); err != nil {
		t.Fatal(err)
	}
	const statement = "select id from app.orders order by id"
	query := fmt.Sprintf(`{"statement":%q,"database":%q,"clientExecutionId":"m10-lock-symptom","maxRows":5}`, statement, f.pg.db)
	mustPGError(t, doBearerWithBody(t, router, http.MethodPost, f.execute, editor, query), http.StatusRequestTimeout, "query_timeout")
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := catalogCount(t, db, `select id from query_executions where target_resource_id=? and client_execution_id='m10-lock-symptom'`, f.targetID)
	var sample model.PGLockEvidence
	mustPGBody(t, doBearer(t, router, http.MethodGet, fmt.Sprintf("/me/query-executions/%d/lock-evidence", id), editor), http.StatusOK, &sample)
	if sample.Status != model.PGLockWaitObserved || sample.Wait == nil || sample.Wait.BlockingSessions != 1 {
		t.Fatal("a real PostgreSQL lock symptom is required")
	}
	record("m10-after-symptom", consoleID, envStaging, time.Now().UTC(), consoleSource)
	at := sample.Wait.ObservedAt.Format(time.RFC3339Nano)
	path := fmt.Sprintf("/resources/%d/deployment-investigation?%s", f.targetID, url.Values{"at": {at}}.Encode())
	read := func() model.DeploymentInvestigation {
		var result model.DeploymentInvestigation
		mustPGBody(t, doBearer(t, router, http.MethodGet, path, editor), http.StatusOK, &result)
		return result
	}
	result := read()
	if !result.SymptomAt.Equal(sample.Wait.ObservedAt) || result.EnvironmentID != envStaging || result.TopologyTruncated || len(result.Services) != 2 {
		t.Fatalf("expected the sampled symptom and two same-environment services, got %+v", result)
	}
	for i, want := range []model.DeploymentReceipt{backendReceipt, consoleReceipt} {
		s := result.Services[i]
		if s.ServiceID != want.ServiceID || len(s.Deployments) != 1 || s.Deployments[0] != want || s.Owner != "Platform Team" {
			t.Fatalf("wrong dependency or filtered deployment evidence: %+v", s)
		}
	}
	if result.Services[0].DeclaredTeam != "ControlHub maintainers" || result.Services[0].Freshness != "current" || result.Services[1].Freshness != "stale" {
		t.Fatal("responsibility and dependency freshness did not follow the recorded paths")
	}
	t.Logf("PG lock %d at %s filters deployment receipts to %d same-environment services", id, at, len(result.Services))

	t.Run("chromium", func(t *testing.T) {
		if frontend == "" {
			t.Skip("requires the paired Chromium checkout and a running Console deployment")
		}
		payload, err := json.Marshal(struct {
			TargetID  uint64                        `json:"targetId"`
			Database  string                        `json:"database"`
			Statement string                        `json:"statement"`
			Evidence  model.DeploymentInvestigation `json:"investigation"`
		}{f.targetID, f.pg.db, statement, result})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", "scripts/e2e/deployment-investigation.mjs", consoleURL)
		cmd.Dir, cmd.Stdin = frontend, bytes.NewReader(payload)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("deployment investigation Chromium: %v", err)
		}
	})

	failedScan := `{"scanId":"m10-post-symptom-scan","result":"failed","service":null}`
	if rec := doBearerWithBody(t, router, http.MethodPost, model.GitServiceCatalogScanPath, collector.Secret, failedScan); rec.Code != http.StatusOK {
		t.Fatalf("post-symptom catalog scan returned %d", rec.Code)
	}
	if later := read(); len(later.Services) != 2 || later.Services[0].Freshness != "unknown" {
		t.Fatal("a catalog failure after the symptom must leave historical freshness unknown")
	}

	for i := 0; i < 20; i++ {
		link(create("Coverage fixture "+strconv.Itoa(i), envStaging), f.targetID, time.Now().UTC())
	}
	if bounded := read(); !bounded.TopologyTruncated || len(bounded.Services) != 20 {
		t.Fatal("bounded investigation hid truncated topology coverage")
	}
}

func deploymentFixtureRevision(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal("fixture revision unavailable")
	}
	return strings.TrimSpace(string(out))
}

func startDeploymentConsole(t *testing.T, frontend, backendURL string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	origin := fmt.Sprintf("http://127.0.0.1:%d", port)
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", "node_modules/next/dist/bin/next", "dev", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd.Dir = frontend
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "NODE_ENV=development",
		"CONTROLHUB_API_BASE_URL=" + backendURL, "CONTROLHUB_BFF_CONSOLE_ORIGIN=" + origin,
		"CONTROLHUB_BFF_SESSION_KEY=" + base64.StdEncoding.EncodeToString(key[:]), "CONTROLHUB_BFF_SECURE_COOKIES=false",
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return origin
}

func awaitDeploymentReady(t *testing.T, endpoint string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := client.Do(req); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(150 * time.Millisecond):
		}
	}
	t.Fatal("isolated deployment never became ready")
}
