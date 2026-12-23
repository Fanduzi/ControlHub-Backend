//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestV130Wave2Migration00056GuardedDown(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m56_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 56); err != nil {
		t.Fatalf("goose UpTo(56): %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO discovery_runs (
			batch_scan_id, source, status, discovered_count, created_count, updated_count, omitted_count, skipped_count,
			started_at, completed_at
		) VALUES ('k8s:guard:1', 'k8s', 'completed', 1, 1, 0, 0, 0, ?, ?)
	`, now, now); err != nil {
		t.Fatalf("insert discovery_runs: %v", err)
	}

	downErr := goose.DownTo(db, ".", 55)
	if downErr == nil || !strings.Contains(downErr.Error(), "cannot drop discovery_runs") {
		t.Fatalf("expected guarded DownTo(55) refusal on live discovery_runs, got %v", downErr)
	}

	if _, err := db.Exec(`DELETE FROM discovery_runs`); err != nil {
		t.Fatalf("clear discovery_runs: %v", err)
	}
	if err := goose.DownTo(db, ".", 55); err != nil {
		t.Fatalf("expected clean DownTo(55): %v", err)
	}
	if tableExists(t, db, "discovery_runs") || tableExists(t, db, "discovery_run_resources") {
		t.Fatal("discovery_runs tables must be dropped after DownTo(55)")
	}
	if indexExists(t, db, "incidents", "idx_incidents_triggered_scope") ||
		indexExists(t, db, "service_deployments", "idx_service_deployments_deployed_env") {
		t.Fatal("00056 indexes must be dropped after DownTo(55)")
	}
	if err := goose.UpTo(db, ".", 56); err != nil {
		t.Fatalf("re-up 55 -> 56 failed: %v", err)
	}
}

func TestV130Wave2CollectK8sAndHostLiveIngestionOverridePreservationAndDiscoveryRuns(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_collect", false)
	chSrv := httptest.NewServer(router)
	defer chSrv.Close()

	var prodEnvID, stgEnvID uint64
	var stgSlug string
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id, slug FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID, &stgSlug); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	// Provision a service Machine Principal with inventory:ingest + inventory:read.
	mpRec := doBearerWithBody(t, router, http.MethodPost, "/admin/machine-principals", adminToken,
		`{"name":"w2-k8s-host-collector","scopes":["inventory:ingest","inventory:read"]}`)
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create machine principal = %d body=%s", mpRec.Code, mpRec.Body.String())
	}
	var mpResp struct {
		Principal struct {
			ID uint64 `json:"id"`
		} `json:"principal"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpResp); err != nil || mpResp.Secret == "" {
		t.Fatalf("decode machine principal response: %v body=%s", err, mpRec.Body.String())
	}

	// Spin up a TLS-pinned mock K8s API server verifying GET-only non-secret access.
	var forbiddenCalls atomic.Int32
	k8sSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "secret") || strings.Contains(r.URL.Path, "pod") {
			forbiddenCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer k8s-readonly-sa-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/nodes":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"stg-node-01","uid":"u-node-1"},"status":{"addresses":[{"type":"InternalIP","address":"10.50.1.10"},{"type":"Hostname","address":"stg-node-01.k8s.local"}],"nodeInfo":{"osImage":"Debian 12"},"conditions":[{"type":"Ready","status":"True"}]}}]}`)
		case "/apis/apps/v1/namespaces/orders/deployments":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"order-api","namespace":"orders","uid":"u-dep-1"},"spec":{"replicas":2},"status":{"readyReplicas":2}}]}`)
		case "/apis/apps/v1/namespaces/orders/statefulsets":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[]}`)
		case "/api/v1/namespaces/orders/services":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"order-api-svc","namespace":"orders"},"spec":{"clusterIP":"10.96.22.10"}}]}`)
		case "/apis/networking.k8s.io/v1/namespaces/orders/ingresses":
			_, _ = io.WriteString(w, `{"metadata":{},"items":[{"metadata":{"name":"order-ing","namespace":"orders"},"spec":{"rules":[{"host":"orders-stg.example.com"}]}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer k8sSrv.Close()

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k8sSrv.Certificate().Raw})
	kcPath := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	kcYAML := fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: stg
clusters:
  - name: stg-cluster
    cluster:
      server: %s
      certificate-authority-data: %s
contexts:
  - name: stg
    context:
      cluster: stg-cluster
      user: stg-reader
users:
  - name: stg-reader
    user:
      token: k8s-readonly-sa-token
`, k8sSrv.URL, base64.StdEncoding.EncodeToString(caPEM))
	if err := os.WriteFile(kcPath, []byte(kcYAML), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	// 1. Run real `collect k8s` with --auto-confirm against live ControlHub server + MySQL.
	k8sCfg := opscli.CollectK8sConfig{
		ServerURL:      chSrv.URL,
		Token:          mpResp.Secret,
		Environment:    stgSlug,
		ClusterName:    "stg-us",
		Namespaces:     []string{"orders"},
		KubeconfigPath: kcPath,
		MaxItems:       500,
		AutoConfirm:    true,
	}
	opscli.AllowLoopbackK8sForIntegrationTest(&k8sCfg)
	k8sSum, err := opscli.RunCollectK8s(context.Background(), k8sCfg, io.Discard)
	if err != nil {
		t.Fatalf("RunCollectK8s live failed: %v", err)
	}
	if forbiddenCalls.Load() != 0 {
		t.Fatalf("K8s collector issued %d forbidden calls", forbiddenCalls.Load())
	}
	if !k8sSum.Confirmed || k8sSum.Discovered != 4 || k8sSum.CreatedCount != 4 || k8sSum.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("unexpected k8s summary: %+v", k8sSum)
	}

	// Verify discovered node CI exists and set a manual override on displayName.
	var nodeResID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE name = 'k8s-node-stg-us-stg-node-01' AND environment_id = ?`, stgEnvID).Scan(&nodeResID); err != nil {
		t.Fatalf("lookup discovered k8s node CI: %v", err)
	}
	ovRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/overrides/displayName", nodeResID), adminToken,
		`{"value":"Pinned Staging Node Override"}`)
	if ovRec.Code != http.StatusOK {
		t.Fatalf("set manual override = %d body=%s", ovRec.Code, ovRec.Body.String())
	}

	// Re-run `collect k8s`: manual override must be preserved!
	k8sCfg.ScanID = "k8s:stg-us:second-run"
	k8sSum2, err := opscli.RunCollectK8s(context.Background(), k8sCfg, io.Discard)
	if err != nil {
		t.Fatalf("second RunCollectK8s failed: %v", err)
	}
	if !k8sSum2.Confirmed || k8sSum2.CreatedCount != 0 {
		t.Fatalf("second run should not recreate CIs: %+v", k8sSum2)
	}
	getEffRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/effective-values", nodeResID), adminToken)
	if getEffRec.Code != http.StatusOK || !strings.Contains(getEffRec.Body.String(), "Pinned Staging Node Override") || !strings.Contains(getEffRec.Body.String(), "manual_override") {
		t.Fatalf("manual override was not preserved after re-discovery: status=%d body=%s", getEffRec.Code, getEffRec.Body.String())
	}

	// 2. Run real `collect host` sharing the same machine principal (default incomplete -> 0 omissions on K8s CIs!).
	hostSum, err := opscli.RunCollectHost(context.Background(), opscli.CollectHostConfig{
		ServerURL:   chSrv.URL,
		Token:       mpResp.Secret,
		Environment: stgSlug,
		AutoConfirm: true,
	}, io.Discard)
	if err != nil {
		t.Fatalf("RunCollectHost live failed: %v", err)
	}
	if !hostSum.Confirmed || hostSum.ScanResult != model.CollectorScanResultIncomplete || hostSum.Discovered != 1 {
		t.Fatalf("unexpected host summary: %+v", hostSum)
	}
	var maxOmissions int
	if err := db.QueryRow(`SELECT COALESCE(MAX(consecutive_complete_scan_omissions), 0) FROM collector_ci_scan_states WHERE machine_principal_id = ?`, mpResp.Principal.ID).Scan(&maxOmissions); err != nil {
		t.Fatalf("check omissions: %v", err)
	}
	if maxOmissions != 0 {
		t.Fatalf("incomplete host scan must NEVER increment peer CI omissions, got max=%d", maxOmissions)
	}

	// 3. Verify GET /ops/discovery-runs (admin sees runs, chmp_ rejected, scoped user strictly isolated).
	if rec := doBearer(t, router, http.MethodGet, "/ops/discovery-runs", mpResp.Secret); rec.Code != http.StatusForbidden {
		t.Fatalf("machine credential on /ops/discovery-runs = %d, want 403", rec.Code)
	}
	adminRunsRec := doBearer(t, router, http.MethodGet, "/ops/discovery-runs", adminToken)
	if adminRunsRec.Code != http.StatusOK {
		t.Fatalf("admin GET /ops/discovery-runs = %d body=%s", adminRunsRec.Code, adminRunsRec.Body.String())
	}
	var adminRuns model.DiscoveryRunListResponse
	if err := json.Unmarshal(adminRunsRec.Body.Bytes(), &adminRuns); err != nil {
		t.Fatalf("decode discovery runs: %v", err)
	}
	if adminRuns.PageInfo.TotalItems < 3 {
		t.Fatalf("expected >= 3 confirmed discovery runs, got %d", adminRuns.PageInfo.TotalItems)
	}
	var sawK8s, sawHost bool
	for _, r := range adminRuns.Items {
		if r.Source == model.DiscoveryRunSourceK8s && r.DiscoveredCount == 4 && r.PrincipalName == "w2-k8s-host-collector" {
			sawK8s = true
		}
		if r.Source == model.DiscoveryRunSourceHost && r.DiscoveredCount == 1 && r.Status == model.DiscoveryRunStatusPartial {
			sawHost = true
		}
	}
	if !sawK8s || !sawHost {
		t.Fatalf("expected both k8s and host runs in projection: %+v", adminRuns.Items)
	}

	// Create a scoped user restricted strictly to production env -> sees ZERO staging runs and 404 on ?environmentId=stgEnvID!
	prodTeamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"w2-prod-only","name":"Prod Only"}`)
	var prodTeam model.AdminTeam
	_ = json.Unmarshal(prodTeamRec.Body.Bytes(), &prodTeam)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", prodTeam.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d}]}`, prodEnvID))
	scopedProdID := insertAuthzTestUser(t, db, "w2-scoped-prod@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedProdID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", prodTeam.ID, scopedProdID), adminToken, `{"role":"member"}`)
	scopedProdToken := mustLogin(t, router, "w2-scoped-prod@example.com", "secret123")

	prodRunsRec := doBearer(t, router, http.MethodGet, "/ops/discovery-runs", scopedProdToken)
	if prodRunsRec.Code != http.StatusOK {
		t.Fatalf("scoped prod GET /ops/discovery-runs = %d body=%s", prodRunsRec.Code, prodRunsRec.Body.String())
	}
	var prodRuns model.DiscoveryRunListResponse
	_ = json.Unmarshal(prodRunsRec.Body.Bytes(), &prodRuns)
	if prodRuns.PageInfo.TotalItems != 0 {
		t.Fatalf("prod-only scoped user must see 0 staging discovery runs, got %d", prodRuns.PageInfo.TotalItems)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/discovery-runs?environmentId=%d", stgEnvID), scopedProdToken); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped prod user requesting staging environmentId = %d, want 404", rec.Code)
	}
}

func TestV130Wave2SREDashboardScopeIsolationMathAndTrends(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_sre", false)

	var prodEnvID, stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	// Create two distinct owners & teams: Team A (prod) and Team B (staging).
	resOwnerA, _ := db.Exec(`INSERT INTO owners (name, email) VALUES ('W2 Owner A', 'w2-owner-a@example.com')`)
	ownerAID64, _ := resOwnerA.LastInsertId()
	ownerAID := uint64(ownerAID64)
	resOwnerB, _ := db.Exec(`INSERT INTO owners (name, email) VALUES ('W2 Owner B', 'w2-owner-b@example.com')`)
	ownerBID64, _ := resOwnerB.LastInsertId()
	ownerBID := uint64(ownerBID64)

	var teamA, teamB model.AdminTeam
	recA := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"w2-team-a","name":"W2 Team A","ownerId":%d}`, ownerAID))
	_ = json.Unmarshal(recA.Body.Bytes(), &teamA)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, prodEnvID, ownerAID))

	recB := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"w2-team-b","name":"W2 Team B","ownerId":%d}`, ownerBID))
	_ = json.Unmarshal(recB.Body.Bytes(), &teamB)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownerBID))

	scopedBID := insertAuthzTestUser(t, db, "w2-sre-b@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedBID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, scopedBID), adminToken, `{"role":"member"}`)
	scopedBToken := mustLogin(t, router, "w2-sre-b@example.com", "secret123")

	var adminID uint64
	_ = db.QueryRow(`SELECT id FROM users WHERE role_id = (SELECT id FROM roles WHERE name = 'admin' LIMIT 1) ORDER BY id ASC LIMIT 1`).Scan(&adminID)

	now := time.Now().UTC().Truncate(time.Second)

	// Seed resources: 1 Team A prod service, 1 Team B staging service (with profile, fresh health, probe config), and 1 owner_id=0 discovered CI.
	resAInsert, err := db.Exec(`INSERT INTO resources (resource_type, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels) VALUES ('service', 'w2-svc-a', 'W2 Svc A', ?, ?, 'running', 'healthy', 'manual', '{}')`, prodEnvID, ownerAID)
	if err != nil {
		t.Fatalf("insert resA: %v", err)
	}
	resAID64, _ := resAInsert.LastInsertId()
	resAID := uint64(resAID64)

	resBInsert, err := db.Exec(`INSERT INTO resources (resource_type, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels) VALUES ('service', 'w2-svc-b', 'W2 Svc B', ?, ?, 'running', 'healthy', 'manual', '{}')`, stgEnvID, ownerBID)
	if err != nil {
		t.Fatalf("insert resB: %v", err)
	}
	resBID64, _ := resBInsert.LastInsertId()
	resBID := uint64(resBID64)
	if _, err := db.Exec(`INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec) VALUES (?, 'orders', '', 'kubernetes', '{}')`, resBID); err != nil {
		t.Fatalf("insert resB service profile: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO resource_health_observations (resource_id, observer, health_status, observed_at) VALUES (?, 'probe', 'healthy', ?)`, resBID, now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("insert resB health observation: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, enabled, updated_by, created_at, updated_at) VALUES (?, 'tcp', 8080, 1, ?, ?, ?)`, resBID, adminID, now, now); err != nil {
		t.Fatalf("insert resB probe config: %v", err)
	}

	// Discovered CI with owner_id = 0 (proves LEFT JOIN owners doesn't hide it from admins).
	_, err = db.Exec(`INSERT INTO resources (resource_type, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels) VALUES ('host', 'w2-discovered-host-0', 'Discovered Host 0', ?, 0, 'running', 'unknown', 'discovered', '{}')`, prodEnvID)
	if err != nil {
		t.Fatalf("insert discovered owner-0 CI: %v", err)
	}

	// Seed incidents:
	// - Team A: 2 P1 incidents (1 resolved with 120s MTTA / 600s MTTR + postmortem; 1 open triggered)
	// - Team B: 1 P2 resolved incident (60s MTTA / 300s MTTR, NO postmortem)
	_, err = db.Exec(`
		INSERT INTO incidents (incident_key, title, summary, severity, status, source, scope_environment_id, scope_owner_id, owning_team_id, postmortem_summary, postmortem_updated_at, triggered_at, acknowledged_at, resolved_at, created_at, updated_at)
		VALUES
		('INC-W2A-1', 'Prod Outage 1', '', 'p1', 'resolved', 'manual', ?, ?, ?, 'Root cause fixed', ?, ?, ?, ?, ?, ?),
		('INC-W2A-2', 'Prod Outage 2', '', 'p1', 'triggered', 'manual', ?, ?, ?, NULL, NULL, ?, NULL, NULL, ?, ?),
		('INC-W2B-1', 'Stg Issue 1', '', 'p2', 'resolved', 'manual', ?, ?, ?, NULL, NULL, ?, ?, ?, ?, ?)
	`,
		prodEnvID, ownerAID, teamA.ID, now.Add(-1*time.Hour), now.Add(-2*time.Hour), now.Add(-2*time.Hour+120*time.Second), now.Add(-2*time.Hour+600*time.Second), now.Add(-2*time.Hour), now,
		prodEnvID, ownerAID, teamA.ID, now.Add(-1*time.Hour), now.Add(-1*time.Hour), now,
		stgEnvID, ownerBID, teamB.ID, now.Add(-3*time.Hour), now.Add(-3*time.Hour+60*time.Second), now.Add(-3*time.Hour+300*time.Second), now.Add(-3*time.Hour), now,
	)
	if err != nil {
		t.Fatalf("insert incidents: %v", err)
	}
	var incA1ID, incA2ID uint64
	_ = db.QueryRow(`SELECT id FROM incidents WHERE incident_key = 'INC-W2A-1'`).Scan(&incA1ID)
	_ = db.QueryRow(`SELECT id FROM incidents WHERE incident_key = 'INC-W2A-2'`).Scan(&incA2ID)

	// Seed changes:
	// - Team A: 1 completed change linked to TWO incidents via incident_links (must count ONCE in CFR!) + 1 completed clean change -> Team A CFR = 1/2 = 0.5
	// - Team B: 1 completed clean change + 1 failed change -> Team B CFR = 1/2 = 0.5
	zeroHash := make([]byte, 32)
	_, err = db.Exec(`
		INSERT INTO change_requests (change_key, title, description, change_type, risk_level, status, scope_environment_id, scope_owner_id, owning_team_id, spec_sha256, requester_user_id, completed_at, created_at, updated_at)
		VALUES
		('CHG-W2A-1', 'Prod Change Linked', 'd', 'deployment', 'high', 'completed', ?, ?, ?, ?, ?, ?, ?, ?),
		('CHG-W2A-2', 'Prod Change Clean', 'd', 'deployment', 'medium', 'completed', ?, ?, ?, ?, ?, ?, ?, ?),
		('CHG-W2B-1', 'Stg Change Clean', 'd', 'deployment', 'low', 'completed', ?, ?, ?, ?, ?, ?, ?, ?),
		('CHG-W2B-2', 'Stg Change Failed', 'd', 'deployment', 'low', 'failed', ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		prodEnvID, ownerAID, teamA.ID, zeroHash, adminID, now.Add(-2*time.Hour), now.Add(-3*time.Hour), now,
		prodEnvID, ownerAID, teamA.ID, zeroHash, adminID, now.Add(-1*time.Hour), now.Add(-2*time.Hour), now,
		stgEnvID, ownerBID, teamB.ID, zeroHash, adminID, now.Add(-2*time.Hour), now.Add(-3*time.Hour), now,
		stgEnvID, ownerBID, teamB.ID, zeroHash, adminID, now.Add(-1*time.Hour), now.Add(-2*time.Hour), now,
	)
	if err != nil {
		t.Fatalf("insert change_requests: %v", err)
	}
	var chgA1ID uint64
	_ = db.QueryRow(`SELECT id FROM change_requests WHERE change_key = 'CHG-W2A-1'`).Scan(&chgA1ID)
	_, _ = db.Exec(`INSERT INTO incident_links (incident_id, link_type, target_id, created_by_user_id, created_at) VALUES (?, 'change', ?, ?, ?), (?, 'change', ?, ?, ?)`,
		incA1ID, chgA1ID, adminID, now, incA2ID, chgA1ID, adminID, now)

	// Seed deployments: 1 for Team A, 2 for Team B.
	_, err = db.Exec(`
		INSERT INTO service_deployments (event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, recorded_at)
		VALUES
		('evt-w2-a-1', ?, ?, ?, 'https://github.com/example/a/commit/1111111', ?, ?),
		('evt-w2-b-1', ?, ?, ?, 'https://github.com/example/b/commit/2222222', ?, ?),
		('evt-w2-b-2', ?, ?, ?, 'https://github.com/example/b/commit/3333333', ?, ?)
	`, resAID, prodEnvID, now.Add(-2*time.Hour), adminID, now,
		resBID, stgEnvID, now.Add(-2*time.Hour), adminID, now,
		resBID, stgEnvID, now.Add(-1*time.Hour), adminID, now)
	if err != nil {
		t.Fatalf("insert service_deployments: %v", err)
	}

	// Seed active governance windows: 1 Team A private freeze, 1 global freeze, 1 Team B maintenance window.
	_, err = db.Exec(`
		INSERT INTO governance_windows (window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override, scope_environment_id, scope_owner_id, team_id, starts_at, ends_at, created_by_user_id, created_at, updated_at)
		VALUES
		('change_freeze', 'Team A Private Freeze', 'r', 0, 1, 1, ?, ?, ?, ?, ?, ?, ?, ?),
		('change_freeze', 'Global Freeze', 'r', 0, 1, 1, NULL, NULL, NULL, ?, ?, ?, ?, ?),
		('maintenance_window', 'Team B Maint', 'r', 0, 0, 1, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		prodEnvID, ownerAID, teamA.ID, now.Add(-1*time.Hour), now.Add(2*time.Hour), adminID, now, now,
		now.Add(-1*time.Hour), now.Add(2*time.Hour), adminID, now, now,
		stgEnvID, ownerBID, teamB.ID, now.Add(-1*time.Hour), now.Add(2*time.Hour), adminID, now, now)
	if err != nil {
		t.Fatalf("insert governance_windows: %v", err)
	}

	// 1. Validate error responses: invalid window -> 400; unknown query param -> 400; out-of-scope teamId/environmentId -> 404.
	if rec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?window=14d", adminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid window status = %d, want 400", rec.Code)
	}
	if rec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?from=2026-01-01", adminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("arbitrary from param status = %d, want 400", rec.Code)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/metrics/sre?teamId=%d", teamA.ID), scopedBToken); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped B requesting Team A teamId = %d, want 404", rec.Code)
	}
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/metrics/sre?environmentId=%d", prodEnvID), scopedBToken); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped B requesting prod environmentId = %d, want 404", rec.Code)
	}

	// 2. Admin sees full company metrics (scopeRestricted=false), including Team A + Team B + owner-0 discovered CI.
	adminRec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?window=7d", adminToken)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin GET /ops/metrics/sre = %d body=%s", adminRec.Code, adminRec.Body.String())
	}
	var adminMetrics model.SREMetricsResponse
	if err := json.Unmarshal(adminRec.Body.Bytes(), &adminMetrics); err != nil {
		t.Fatalf("decode admin SRE metrics: %v", err)
	}
	if adminMetrics.ScopeRestricted {
		t.Fatal("admin scopeRestricted must be false")
	}
	if adminMetrics.Incidents.Total != 3 || adminMetrics.Incidents.Open != 1 || adminMetrics.Incidents.Resolved != 2 ||
		adminMetrics.Incidents.BySeverity.P1 != 2 || adminMetrics.Incidents.BySeverity.P2 != 1 {
		t.Fatalf("unexpected admin incidents: %+v", adminMetrics.Incidents)
	}
	if adminMetrics.Incidents.P1P2PostmortemCompletionRate == nil || *adminMetrics.Incidents.P1P2PostmortemCompletionRate != 0.5 {
		t.Fatalf("expected P1/P2 postmortem completion rate 0.5, got %v", adminMetrics.Incidents.P1P2PostmortemCompletionRate)
	}
	if adminMetrics.Changes.Total != 4 || adminMetrics.Changes.Completed != 3 || adminMetrics.Changes.FailedOrRolledBack != 1 ||
		adminMetrics.Changes.DeploymentsTotal != 3 {
		t.Fatalf("unexpected admin changes: %+v", adminMetrics.Changes)
	}
	// Deduplicated CFR: CHG-W2A-1 (linked to 2 incidents -> counted ONCE) + CHG-W2B-2 (failed) = 2 / 4 = 0.5!
	if adminMetrics.Changes.ChangeFailureRate == nil || *adminMetrics.Changes.ChangeFailureRate != 0.5 {
		t.Fatalf("expected deduplicated changeFailureRate 0.5, got %v", adminMetrics.Changes.ChangeFailureRate)
	}
	if adminMetrics.Changes.ActiveChangeFreezes != 2 || adminMetrics.Changes.ActiveMaintenanceWindows != 1 {
		t.Fatalf("unexpected admin active windows: freezes=%d maint=%d", adminMetrics.Changes.ActiveChangeFreezes, adminMetrics.Changes.ActiveMaintenanceWindows)
	}
	if adminMetrics.Runbooks.SuccessRate != nil {
		t.Fatalf("expected nil runbook successRate on 0 executions, got %v", *adminMetrics.Runbooks.SuccessRate)
	}

	// 3. Scoped Team B user sees ONLY Team B data (zero Team A leakage!), plus global freeze.
	scopedBRec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?window=7d", scopedBToken)
	if scopedBRec.Code != http.StatusOK {
		t.Fatalf("scoped B GET /ops/metrics/sre = %d body=%s", scopedBRec.Code, scopedBRec.Body.String())
	}
	var bMetrics model.SREMetricsResponse
	if err := json.Unmarshal(scopedBRec.Body.Bytes(), &bMetrics); err != nil {
		t.Fatalf("decode scoped B SRE metrics: %v", err)
	}
	if !bMetrics.ScopeRestricted {
		t.Fatal("scoped B scopeRestricted must be true")
	}
	if bMetrics.Incidents.Total != 1 || bMetrics.Incidents.Open != 0 || bMetrics.Incidents.Resolved != 1 ||
		bMetrics.Incidents.BySeverity.P1 != 0 || bMetrics.Incidents.BySeverity.P2 != 1 {
		t.Fatalf("scoped B leaked out-of-scope incidents: %+v", bMetrics.Incidents)
	}
	if bMetrics.Incidents.MTTAMedianSeconds == nil || *bMetrics.Incidents.MTTAMedianSeconds != 60 ||
		bMetrics.Incidents.MTTRMedianSeconds == nil || *bMetrics.Incidents.MTTRMedianSeconds != 300 {
		t.Fatalf("unexpected scoped B MTTA/MTTR: %+v", bMetrics.Incidents)
	}
	if bMetrics.Changes.Total != 2 || bMetrics.Changes.Completed != 1 || bMetrics.Changes.FailedOrRolledBack != 1 ||
		bMetrics.Changes.DeploymentsTotal != 2 {
		t.Fatalf("scoped B leaked out-of-scope changes/deployments: %+v", bMetrics.Changes)
	}
	// Team B sees global freeze (1) and Team B maintenance (1), NEVER Team A's private freeze!
	if bMetrics.Changes.ActiveChangeFreezes != 1 || bMetrics.Changes.ActiveMaintenanceWindows != 1 {
		t.Fatalf("scoped B windows = freezes:%d maint:%d, want 1/1 (global freeze + own maint)", bMetrics.Changes.ActiveChangeFreezes, bMetrics.Changes.ActiveMaintenanceWindows)
	}
	if bMetrics.Fleet.ActiveResourcesTotal != 1 || bMetrics.Fleet.ProbeConfiguredCount != 1 ||
		bMetrics.Fleet.HealthBreakdown.Healthy != 1 || bMetrics.Fleet.CICompletenessRate == nil || *bMetrics.Fleet.CICompletenessRate != 0.71 {
		t.Fatalf("unexpected scoped B fleet metrics: %+v", bMetrics.Fleet)
	}

	// 4. Verify zero-denominator null JSON on an empty filter (development tier has 0 incidents/changes/runbooks).
	devRec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?window=7d&tier=development", adminToken)
	if devRec.Code != http.StatusOK {
		t.Fatalf("dev tier SRE metrics = %d body=%s", devRec.Code, devRec.Body.String())
	}
	if !strings.Contains(devRec.Body.String(), `"mttaMedianSeconds":null`) ||
		!strings.Contains(devRec.Body.String(), `"changeFailureRate":null`) ||
		!strings.Contains(devRec.Body.String(), `"successRate":null`) {
		t.Fatalf("expected explicit null denominators in JSON, got %s", devRec.Body.String())
	}

	// 5. Verify GET /ops/metrics/sre/trends returns dense zero-filled UTC daily buckets strictly scoped!
	trendsRec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre/trends?window=7d", scopedBToken)
	if trendsRec.Code != http.StatusOK {
		t.Fatalf("scoped B trends = %d body=%s", trendsRec.Code, trendsRec.Body.String())
	}
	var bTrends model.SRETrendsResponse
	if err := json.Unmarshal(trendsRec.Body.Bytes(), &bTrends); err != nil {
		t.Fatalf("decode trends: %v", err)
	}
	if len(bTrends.Points) < 7 {
		t.Fatalf("expected >= 7 zero-filled UTC daily buckets, got %d", len(bTrends.Points))
	}
	var sumOpened, sumResolved, sumDeploys, sumChgComp, sumChgFail int
	for _, pt := range bTrends.Points {
		sumOpened += pt.IncidentsOpened
		sumResolved += pt.IncidentsResolved
		sumDeploys += pt.DeploymentsCount
		sumChgComp += pt.ChangesCompleted
		sumChgFail += pt.ChangesFailed
	}
	if sumOpened != 1 || sumResolved != 1 || sumDeploys != 2 || sumChgComp != 1 || sumChgFail != 1 {
		t.Fatalf("scoped B trends sums mismatch: opened=%d resolved=%d deploys=%d chgComp=%d chgFail=%d",
			sumOpened, sumResolved, sumDeploys, sumChgComp, sumChgFail)
	}

	// 6. Team-only scoped user (member of Team C with zero team_scopes rules -> DenyAll=true, TeamIDs=[TeamC])
	// MUST still see Team C's own governance window + global change freeze, NEVER Team A's private freeze.
	recC := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"w2-team-c-only","name":"W2 Team C Only"}`)
	var teamC model.AdminTeam
	_ = json.Unmarshal(recC.Body.Bytes(), &teamC)
	if _, err := db.Exec(`
		INSERT INTO governance_windows (window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override, scope_environment_id, scope_owner_id, team_id, starts_at, ends_at, created_by_user_id, created_at, updated_at)
		VALUES ('maintenance_window', 'Team C Maint', 'r', 0, 0, 1, NULL, NULL, ?, ?, ?, ?, ?, ?)
	`, teamC.ID, now.Add(-1*time.Hour), now.Add(2*time.Hour), adminID, now, now); err != nil {
		t.Fatalf("insert Team C maintenance window: %v", err)
	}
	scopedCID := insertAuthzTestUser(t, db, "w2-sre-teamc-only@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedCID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamC.ID, scopedCID), adminToken, `{"role":"member"}`)
	scopedCToken := mustLogin(t, router, "w2-sre-teamc-only@example.com", "secret123")

	cRec := doBearer(t, router, http.MethodGet, "/ops/metrics/sre?window=7d", scopedCToken)
	if cRec.Code != http.StatusOK {
		t.Fatalf("team-only scoped C GET /ops/metrics/sre = %d body=%s", cRec.Code, cRec.Body.String())
	}
	var cMetrics model.SREMetricsResponse
	if err := json.Unmarshal(cRec.Body.Bytes(), &cMetrics); err != nil {
		t.Fatalf("decode team-only C metrics: %v", err)
	}
	if cMetrics.Changes.ActiveChangeFreezes != 1 || cMetrics.Changes.ActiveMaintenanceWindows != 1 {
		t.Fatalf("team-only C windows = freezes:%d maint:%d, want 1/1 (global freeze + Team C maint)",
			cMetrics.Changes.ActiveChangeFreezes, cMetrics.Changes.ActiveMaintenanceWindows)
	}
}

func TestV130Wave2AuditFollowUps_RewrapDBClockAndDelegatedScope(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_followups", false)

	var stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	// --- W2-8: POST /admin/runbook-targets/rewrap ---
	t.Run("W2-8 POST /admin/runbook-targets/rewrap re-encrypts legacy target without bumping version", func(t *testing.T) {
		keyV1 := []byte("0123456789abcdef0123456789abcdef")
		keyV2 := []byte("fedcba9876543210fedcba9876543210")
		krV1, err := credvault.NewKeyring("k-v1", keyV1, nil)
		if err != nil {
			t.Fatalf("keyring v1: %v", err)
		}
		krV2, err := credvault.NewKeyring("k-v2", keyV2, map[string][]byte{"k-v1": keyV1})
		if err != nil {
			t.Fatalf("keyring v2: %v", err)
		}
		var adminID uint64
		_ = db.QueryRow(`SELECT id FROM users WHERE role_id = (SELECT id FROM roles WHERE name = 'admin' LIMIT 1) ORDER BY id ASC LIMIT 1`).Scan(&adminID)

		targetRepo := mysql.NewRunbookTargetRepository(db)
		svcV1 := service.NewRunbookTargetService(targetRepo, krV1, true, wallClock{})
		created, err := svcV1.Create(context.Background(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.RunbookTargetCreateRequest{
			Name:               "W2 Rewrap Webhook Target",
			TargetType:         model.RunbookTargetTypeWebhook,
			ScopeEnvironmentID: &stgEnvID,
			Config: model.RunbookTargetConfig{
				Webhook: &model.WebhookTargetConfig{
					URL:            "https://hooks.example.com/rewrap",
					Method:         http.MethodPost,
					AuthMode:       model.RunbookWebhookAuthBearer,
					TimeoutSeconds: 10,
				},
			},
			AuthSecret: "super-secret-bearer-v1",
		})
		if err != nil {
			t.Fatalf("create target under v1: %v", err)
		}

		// Boot a live HTTP router configured with the rotated v2 primary key + v1 legacy key and invoke POST /admin/runbook-targets/rewrap.
		depsV2, partsV2 := serverboot.Build(db, config.Config{
			JWTSecret:                      authzIntegrationSecret,
			CredentialEncryptionKeyID:      "k-v2",
			CredentialEncryptionKey:        keyV2,
			CredentialEncryptionLegacyKeys: map[string][]byte{"k-v1": keyV1},
			WebhookAllowPrivateURLs:        true,
		})
		t.Cleanup(partsV2.Close)
		routerV2 := api.NewRouter(depsV2)

		editorID := insertAuthzTestUser(t, db, "w2-rewrap-editor@example.com", "editor")
		_ = editorID
		editorToken := mustLogin(t, routerV2, "w2-rewrap-editor@example.com", "secret123")
		if rec := doBearerWithBody(t, routerV2, http.MethodPost, "/admin/runbook-targets/rewrap", editorToken, `{}`); rec.Code != http.StatusForbidden {
			t.Fatalf("editor POST /admin/runbook-targets/rewrap = %d, want 403", rec.Code)
		}
		rewrapRec := doBearerWithBody(t, routerV2, http.MethodPost, "/admin/runbook-targets/rewrap", adminToken, `{}`)
		if rewrapRec.Code != http.StatusOK {
			t.Fatalf("admin POST /admin/runbook-targets/rewrap = %d body=%s", rewrapRec.Code, rewrapRec.Body.String())
		}
		var res model.QueryCredentialSecretRewrapResult
		if err := json.Unmarshal(rewrapRec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode rewrap response: %v", err)
		}
		if res.PrimaryKeyID != "k-v2" || res.RewrappedCount != 1 || res.TotalCount != 1 || res.SkippedCount != 0 {
			t.Fatalf("unexpected HTTP rewrap result: %+v", res)
		}
		after, err := targetRepo.GetRunbookTargetByID(context.Background(), created.ID)
		if err != nil {
			t.Fatalf("reload target: %v", err)
		}
		if after.Version != created.Version {
			t.Fatalf("rewrap must NOT bump target.version: got %d want %d", after.Version, created.Version)
		}
		if after.SecretKeyID != "k-v2" {
			t.Fatalf("secret_key_id = %q, want k-v2", after.SecretKeyID)
		}
		plain, err := krV2.Decrypt("runbook-target-auth:"+after.SecretRef, after.SecretCiphertext)
		if err != nil || plain != "super-secret-bearer-v1" {
			t.Fatalf("decrypted secret mismatch after rewrap: err=%v", err)
		}
		var auditCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'runbook.target.vault_rewrapped'`).Scan(&auditCount); err != nil || auditCount < 1 {
			t.Fatalf("expected runbook.target.vault_rewrapped audit event, count=%d err=%v", auditCount, err)
		}
	})

	// --- W2-9: DB-clock approval_expires_at resists API/DB clock skew ---
	t.Run("W2-9 DB-clock approval_expires_at prevents API clock skew false expiry", func(t *testing.T) {
		reqUserID := insertAuthzTestUser(t, db, "w2-clock-req@example.com", "editor")
		appUserID := insertAuthzTestUser(t, db, "w2-clock-app@example.com", "editor")
		crRepo := mysql.NewChangeRequestRepository(db)
		skewedPast := time.Now().UTC().Add(-2 * time.Hour)

		created, err := crRepo.CreateChangeRequestWithAudit(
			model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()),
			service.AuthenticatedUser{ID: reqUserID, Role: "editor"},
			model.ChangeRequestCreateRequest{
				Title:              "Clock skew change",
				Description:        "desc",
				ChangeType:         model.ChangeTypeDeployment,
				RiskLevel:          model.ChangeRiskLow,
				ScopeEnvironmentID: &stgEnvID,
			},
			skewedPast,
		)
		if err != nil {
			t.Fatalf("create change: %v", err)
		}
		if _, err := crRepo.SubmitChangeRequestWithAudit(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), service.AuthenticatedUser{ID: reqUserID, Role: "editor"}, created.ID, skewedPast); err != nil {
			t.Fatalf("submit change: %v", err)
		}
		// Approve with skewedPast (-2h) and 1h TTL: if Go clock had been used, approval_expires_at would ALREADY be expired (-1h)!
		approved, err := crRepo.ApproveChangeRequestWithAudit(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), service.AuthenticatedUser{ID: appUserID, Role: "editor"}, created.ID, 1*time.Hour, model.ChangeRequestApproveRequest{}, skewedPast)
		if err != nil {
			t.Fatalf("approve change: %v", err)
		}
		if approved.ApprovalExpiresAt == nil || !approved.ApprovalExpiresAt.After(time.Now().UTC().Add(30*time.Minute)) {
			t.Fatalf("expected DB-clock approval_expires_at ~+1h from DB NOW(6), got %v", approved.ApprovalExpiresAt)
		}
		// Start uses DB NOW(6) and must succeed!
		if _, err := crRepo.StartChangeRequestWithAudit(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), service.AuthenticatedUser{ID: reqUserID, Role: "editor"}, created.ID, model.ChangeRequestStartRequest{}); err != nil {
			t.Fatalf("start change with DB-clock approval should succeed: %v", err)
		}
	})

	// --- W2-10: Delegated cross-team resource scope derivation ---
	t.Run("W2-10 delegated cross-team resource does not fail closed on unowned derived team", func(t *testing.T) {
		resOwnA, _ := db.Exec(`INSERT INTO owners (name, email) VALUES ('Delegated Owner A', 'deleg-owner-a@example.com')`)
		ownAID64, _ := resOwnA.LastInsertId()
		ownAID := uint64(ownAID64)

		// Team A owns ownAID.
		recTA := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"deleg-team-a","name":"Deleg Team A","ownerId":%d}`, ownAID))
		if recTA.Code != http.StatusCreated {
			t.Fatalf("create team A = %d body=%s", recTA.Code, recTA.Body.String())
		}
		// Team B has an explicit delegated team_scopes rule for (stgEnvID, ownAID) without owning ownAID!
		recTB := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"deleg-team-b","name":"Deleg Team B"}`)
		var teamB model.AdminTeam
		_ = json.Unmarshal(recTB.Body.Bytes(), &teamB)
		if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken,
			fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownAID)); rec.Code != http.StatusOK {
			t.Fatalf("set team B delegated scope = %d body=%s", rec.Code, rec.Body.String())
		}

		// Create staging resource owned by ownAID.
		resRow, err := db.Exec(`INSERT INTO resources (resource_type, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels) VALUES ('service', 'deleg-svc-a', 'Deleg Svc A', ?, ?, 'running', 'healthy', 'manual', '{}')`, stgEnvID, ownAID)
		if err != nil {
			t.Fatalf("insert delegated resource: %v", err)
		}
		resID64, _ := resRow.LastInsertId()
		resID := uint64(resID64)

		// Scoped editor in Team B (NOT a member of Team A) creates a change targeting resID without passing owningTeamId -> MUST succeed (201)!
		editorBID := insertAuthzTestUser(t, db, "w2-deleg-editor-b@example.com", "editor")
		_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, editorBID)
		_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, editorBID), adminToken, `{"role":"member"}`)
		editorBToken := mustLogin(t, router, "w2-deleg-editor-b@example.com", "secret123")

		createRec := doBearerWithBody(t, router, http.MethodPost, "/changes", editorBToken,
			fmt.Sprintf(`{"title":"Delegated Staging Change","description":"desc","changeType":"deployment","riskLevel":"low","resourceId":%d}`, resID))
		if createRec.Code != http.StatusCreated {
			t.Fatalf("delegated cross-team resource change create = %d, want 201; body=%s", createRec.Code, createRec.Body.String())
		}
		var created model.ChangeRequest
		_ = json.Unmarshal(createRec.Body.Bytes(), &created)
		if created.OwningTeamID != nil {
			t.Fatalf("expected owningTeamId to remain nil (not forced to foreign Team A), got %v", *created.OwningTeamID)
		}
	})
}

func TestV130Wave2DiscoveryRunsUniversalContainment(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_dr_contain", false)

	var prodEnvID, stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	// Provision a collector Machine Principal with inventory:ingest + inventory:read.
	mpRec := doBearerWithBody(t, router, http.MethodPost, "/admin/machine-principals", adminToken,
		`{"name":"w2-contain-collector","scopes":["inventory:ingest","inventory:read"]}`)
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create machine principal = %d body=%s", mpRec.Code, mpRec.Body.String())
	}
	var mpResp struct {
		Principal struct {
			ID uint64 `json:"id"`
		} `json:"principal"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpResp); err != nil || mpResp.Secret == "" {
		t.Fatalf("decode machine principal: %v body=%s", err, mpRec.Body.String())
	}

	// Helper to preview + confirm a collector ingestion payload via live HTTP multipart endpoints.
	confirmCollectorRows := func(t *testing.T, scanID string, rows []service.IngestionRow) {
		t.Helper()
		payloadBytes, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("marshal ingestion rows: %v", err)
		}
		prevRec := collectorIngestionMultipart(t, router, "/admin/ingestions/preview", mpResp.Secret, string(payloadBytes), map[string]string{
			"format": "json",
		})
		if prevRec.Code != http.StatusOK {
			t.Fatalf("preview %s = %d body=%s", scanID, prevRec.Code, prevRec.Body.String())
		}
		var prev service.IngestionPreview
		if err := json.Unmarshal(prevRec.Body.Bytes(), &prev); err != nil || prev.Fingerprint == "" {
			t.Fatalf("decode preview %s: %v body=%s", scanID, err, prevRec.Body.String())
		}
		confRec := collectorIngestionMultipart(t, router, "/admin/ingestions/confirm", mpResp.Secret, string(payloadBytes), map[string]string{
			"format":              "json",
			"fingerprint":         prev.Fingerprint,
			"collectorScanId":     scanID,
			"collectorScanResult": "incomplete",
		})
		if confRec.Code != http.StatusOK {
			t.Fatalf("confirm %s = %d body=%s", scanID, confRec.Code, confRec.Body.String())
		}
	}

	// Create two distinct owners for mixed-owner containment testing.
	resOwnA, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Contain Owner A', 'contain-owner-a@example.com')`)
	if err != nil {
		t.Fatalf("insert owner A: %v", err)
	}
	ownAID64, _ := resOwnA.LastInsertId()
	ownAID := uint64(ownAID64)
	resOwnB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Contain Owner B', 'contain-owner-b@example.com')`)
	if err != nil {
		t.Fatalf("insert owner B: %v", err)
	}
	ownBID64, _ := resOwnB.LastInsertId()
	ownBID := uint64(ownBID64)

	// Scoped user 1: staging-only (env-only rule: {environmentId: stgEnvID}).
	stgTeamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"w2-contain-stg","name":"Contain Stg"}`)
	var stgTeam model.AdminTeam
	_ = json.Unmarshal(stgTeamRec.Body.Bytes(), &stgTeam)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", stgTeam.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d}]}`, stgEnvID)); rec.Code != http.StatusOK {
		t.Fatalf("set stg team scope = %d body=%s", rec.Code, rec.Body.String())
	}
	stgUserID := insertAuthzTestUser(t, db, "w2-contain-stg-user@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, stgUserID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", stgTeam.ID, stgUserID), adminToken, `{"role":"member"}`)
	stgUserToken := mustLogin(t, router, "w2-contain-stg-user@example.com", "secret123")

	// Scoped user 2: {environmentId: stgEnvID, ownerId: ownAID}.
	ownATeamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"w2-contain-own-a","name":"Contain Own A","ownerId":%d}`, ownAID))
	var ownATeam model.AdminTeam
	_ = json.Unmarshal(ownATeamRec.Body.Bytes(), &ownATeam)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", ownATeam.ID), adminToken,
		fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, stgEnvID, ownAID)); rec.Code != http.StatusOK {
		t.Fatalf("set ownA team scope = %d body=%s", rec.Code, rec.Body.String())
	}
	ownAUserID := insertAuthzTestUser(t, db, "w2-contain-owna-user@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, ownAUserID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", ownATeam.ID, ownAUserID), adminToken, `{"role":"member"}`)
	ownAUserToken := mustLogin(t, router, "w2-contain-owna-user@example.com", "secret123")

	listScanIDs := func(t *testing.T, token string) map[string]bool {
		t.Helper()
		rec := doBearer(t, router, http.MethodGet, "/ops/discovery-runs?pageSize=100", token)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /ops/discovery-runs = %d body=%s", rec.Code, rec.Body.String())
		}
		var resp model.DiscoveryRunListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode discovery runs: %v", err)
		}
		out := make(map[string]bool, len(resp.Items))
		for _, item := range resp.Items {
			out[item.BatchScanID] = true
		}
		return out
	}

	// Regression 1: Multi-env batch (staging + prod CIs -> dr.environment_id IS NULL) MUST be hidden from staging-only user while visible to Admin.
	confirmCollectorRows(t, "k8s:contain:multi-env", []service.IngestionRow{
		{EnvironmentID: stgEnvID, CIType: model.ResourceTypeHost, Name: "contain-multi-stg-host", DisplayName: "Multi Stg"},
		{EnvironmentID: prodEnvID, CIType: model.ResourceTypeHost, Name: "contain-multi-prod-host", DisplayName: "Multi Prod"},
	})
	if adminIDs := listScanIDs(t, adminToken); !adminIDs["k8s:contain:multi-env"] {
		t.Fatalf("admin must see multi-env run, got %v", adminIDs)
	}
	if stgIDs := listScanIDs(t, stgUserToken); stgIDs["k8s:contain:multi-env"] {
		t.Fatalf("staging-only scoped user MUST NOT see multi-env (stg+prod) discovery run: %v", stgIDs)
	}

	// Regression 2: Single-env prod batch where 1 CI is later moved (PATCH /resources/{id}) to staging MUST stay hidden from staging-only user.
	confirmCollectorRows(t, "k8s:contain:prod-moved", []service.IngestionRow{
		{EnvironmentID: prodEnvID, CIType: model.ResourceTypeHost, Name: "contain-prod-move-host", DisplayName: "Prod Move Host"},
	})
	var movedResID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE name = 'contain-prod-move-host' AND environment_id = ?`, prodEnvID).Scan(&movedResID); err != nil {
		t.Fatalf("lookup prod move host: %v", err)
	}
	if patchRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/resources/%d", movedResID), adminToken,
		fmt.Sprintf(`{"environmentId":%d,"ownerId":%d}`, stgEnvID, ownAID)); patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH move resource prod->stg = %d body=%s", patchRec.Code, patchRec.Body.String())
	}
	if adminIDs := listScanIDs(t, adminToken); !adminIDs["k8s:contain:prod-moved"] {
		t.Fatalf("admin must see prod-moved run, got %v", adminIDs)
	}
	if stgIDs := listScanIDs(t, stgUserToken); stgIDs["k8s:contain:prod-moved"] {
		t.Fatalf("staging-only scoped user MUST NOT see historical prod run after CI moved to staging: %v", stgIDs)
	}
	if ownAMovedIDs := listScanIDs(t, ownAUserToken); ownAMovedIDs["k8s:contain:prod-moved"] {
		t.Fatalf("{stg, Owner A} scoped user MUST NOT see historical prod run after CI moved to staging/Owner A: %v", ownAMovedIDs)
	}

	// Regression 3: Mixed-owner batch (Owner A + Owner B in staging) MUST be hidden from {stg, Owner A} user while visible to Admin;
	// a pure Owner A batch in staging MUST remain visible to {stg, Owner A}.
	if _, err := db.Exec(`INSERT INTO resources (resource_type, name, display_name, environment_id, owner_id, lifecycle_status, health_status, origin, labels) VALUES ('host', 'contain-owner-a-host', 'Owner A Host', ?, ?, 'running', 'healthy', 'manual', '{}'), ('host', 'contain-owner-b-host', 'Owner B Host', ?, ?, 'running', 'healthy', 'manual', '{}')`,
		stgEnvID, ownAID, stgEnvID, ownBID); err != nil {
		t.Fatalf("seed owner A/B resources: %v", err)
	}
	confirmCollectorRows(t, "k8s:contain:mixed-owner", []service.IngestionRow{
		{EnvironmentID: stgEnvID, CIType: model.ResourceTypeHost, Name: "contain-owner-a-host", DisplayName: "Owner A Host"},
		{EnvironmentID: stgEnvID, CIType: model.ResourceTypeHost, Name: "contain-owner-b-host", DisplayName: "Owner B Host"},
	})
	confirmCollectorRows(t, "k8s:contain:pure-owner-a", []service.IngestionRow{
		{EnvironmentID: stgEnvID, CIType: model.ResourceTypeHost, Name: "contain-owner-a-host", DisplayName: "Owner A Host"},
	})
	if adminIDs := listScanIDs(t, adminToken); !adminIDs["k8s:contain:mixed-owner"] || !adminIDs["k8s:contain:pure-owner-a"] {
		t.Fatalf("admin must see both mixed-owner and pure-owner-a runs, got %v", adminIDs)
	}
	ownAIDs := listScanIDs(t, ownAUserToken)
	if ownAIDs["k8s:contain:mixed-owner"] {
		t.Fatalf("{stg, Owner A} scoped user MUST NOT see mixed-owner (A+B) discovery run: %v", ownAIDs)
	}
	if !ownAIDs["k8s:contain:pure-owner-a"] {
		t.Fatalf("{stg, Owner A} scoped user MUST still see pure Owner A discovery run, got %v", ownAIDs)
	}
}
