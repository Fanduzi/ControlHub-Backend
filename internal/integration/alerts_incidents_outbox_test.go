//go:build integration

package integration

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func setupAlertsIncidentsTestServer(t *testing.T, prefix string, allowPrivateWebhooks bool) (*sql.DB, http.Handler, serverboot.Parts, string) {
	t.Helper()
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName(prefix)
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const adminEmail = "v120-admin@example.com"
	insertAuthzTestUser(t, db, adminEmail, "admin")

	cfg := config.Config{
		JWTSecret:               authzIntegrationSecret,
		DeploymentInvestigation: true,
		WebhookAllowPrivateURLs: allowPrivateWebhooks,
	}
	deps, parts := serverboot.Build(db, cfg)
	// Stop background outbox polling in tests that drive ProcessOnce deterministically
	// only if caller chooses; default cleanup always closes cleanly.
	t.Cleanup(parts.Close)

	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	return db, router, parts, adminToken
}

func doAlertWebhookPost(t *testing.T, router http.Handler, path, bearerSecret, tsHeader, sigHeader, contentEncoding, remoteAddr string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearerSecret != "" {
		req.Header.Set("Authorization", "Bearer "+bearerSecret)
	}
	if tsHeader != "" {
		req.Header.Set("X-ControlHub-Timestamp", tsHeader)
	}
	if sigHeader != "" {
		req.Header.Set("X-ControlHub-Signature-256", sigHeader)
	}
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func signAlertBody(secret string, ts int64, body []byte) (string, string) {
	tsStr := strconv.FormatInt(ts, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(tsStr))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	return tsStr, "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestAlertsMigration00053GuardedDown(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m53_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 53); err != nil {
		t.Fatalf("goose UpTo(53): %v", err)
	}

	// Insert one incident row; guarded Down MUST refuse with SQLSTATE 45000.
	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, summary, severity, status, source, triggered_at, created_at, updated_at)
		VALUES ('INC-000001', 'Guarded rollback test', '', 'p2', 'triggered', 'manual', ?, ?, ?)
	`, now, now, now); err != nil {
		t.Fatalf("insert test incident: %v", err)
	}

	downErr := goose.DownTo(db, ".", 52)
	if downErr == nil {
		t.Fatal("expected guarded DownTo(52) to refuse rollback while incident evidence exists")
	}
	if !strings.Contains(downErr.Error(), "cannot drop incidents table") {
		t.Fatalf("unexpected guarded Down error: %v", downErr)
	}

	// Empty the evidence table; DownTo(52) MUST now succeed cleanly and re-Up to 53 cleanly.
	if _, err := db.Exec(`DELETE FROM incidents`); err != nil {
		t.Fatalf("delete test incident: %v", err)
	}
	if err := goose.DownTo(db, ".", 52); err != nil {
		t.Fatalf("expected DownTo(52) to succeed when evidence tables are empty: %v", err)
	}
	if tableExists(t, db, "incidents") || tableExists(t, db, "ops_event_outbox") {
		t.Fatal("v1.2.0 tables must be dropped after clean DownTo(52)")
	}
	if err := goose.UpTo(db, ".", 53); err != nil {
		t.Fatalf("expected re-Up to 53 to succeed: %v", err)
	}
}

func TestAlertIntegrationsCRUDAuthHardeningAndDoS(t *testing.T) {
	_, router, _, adminToken := setupAlertsIncidentsTestServer(t, "alert_auth", false)

	// 1. Create HMAC-enabled integration (Cache-Control: no-store, 43-char key, chai_ secret).
	createRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"Prod Alertmanager","provider":"alertmanager","hmacEnabled":true}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create alert integration = %d body=%s", createRec.Code, createRec.Body.String())
	}
	if cc := createRec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("create Cache-Control = %q, want no-store", cc)
	}
	var created model.AlertIntegrationWithSecret
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created integration: %v", err)
	}
	if len(created.Integration.IntegrationKey) != 43 {
		t.Fatalf("integrationKey len = %d, want 43", len(created.Integration.IntegrationKey))
	}
	if !strings.HasPrefix(created.Secret, "chai_") {
		t.Fatalf("secret = %q, want chai_ prefix", created.Secret)
	}
	if created.Integration.IntakePath != "/api/v1/alert-webhooks/"+created.Integration.IntegrationKey {
		t.Fatalf("intakePath = %q", created.Integration.IntakePath)
	}

	// 2. GET list never returns plaintext secret.
	listRec := doBearerWithBody(t, router, http.MethodGet, "/admin/alert-integrations", adminToken, "")
	if listRec.Code != http.StatusOK || strings.Contains(listRec.Body.String(), created.Secret) {
		t.Fatalf("list integrations leaked secret or failed: code=%d", listRec.Code)
	}

	// 3. Reject compressed body (415) and >256KiB body (413) and >100 alerts batch (413).
	validBody := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"DiskFull","severity":"warning"}}]}`)
	ts, sig := signAlertBody(created.Secret, time.Now().Unix(), validBody)

	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, ts, sig, "gzip", "10.0.0.1:1234", validBody); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("gzip body status = %d, want 415; body=%s", rec.Code, rec.Body.String())
	}
	oversized := bytes.Repeat([]byte("a"), model.MaxAlertIngestBodyBytes+64)
	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, ts, sig, "", "10.0.0.1:1234", oversized); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf(">256KiB body status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}

	// 4. Uniform 401 on unknown key, malformed key, wrong secret, chmp_ token, stale HMAC, tampered body.
	for _, tc := range []struct {
		name   string
		path   string
		secret string
		ts     string
		sig    string
		body   []byte
	}{
		{"unknown key", "/api/v1/alert-webhooks/" + strings.Repeat("A", 43), created.Secret, ts, sig, validBody},
		{"malformed key", "/api/v1/alert-webhooks/short-key", created.Secret, ts, sig, validBody},
		{"wrong secret", created.Integration.IntakePath, "chai_wrong_secret", ts, sig, validBody},
		{"chmp machine token", created.Integration.IntakePath, "chmp_not_allowed.secret", ts, sig, validBody},
		{"tampered body", created.Integration.IntakePath, created.Secret, ts, sig, []byte(`{"alerts":[]}`)},
	} {
		rec := doAlertWebhookPost(t, router, tc.path, tc.secret, tc.ts, tc.sig, "", "10.0.0.2:1234", tc.body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want uniform 401; body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	staleTS, staleSig := signAlertBody(created.Secret, time.Now().Unix()-305, validBody)
	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, staleTS, staleSig, "", "10.0.0.2:1234", validBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale HMAC status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}

	// 5. >100 alerts batch returns 413 payload_too_large after valid auth.
	tooMany := make([]map[string]any, 101)
	for i := range tooMany {
		tooMany[i] = map[string]any{"status": "firing", "labels": map[string]string{"alertname": fmt.Sprintf("A%d", i)}}
	}
	tooManyBytes, _ := json.Marshal(map[string]any{"alerts": tooMany})
	tmTS, tmSig := signAlertBody(created.Secret, time.Now().Unix(), tooManyBytes)
	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, tmTS, tmSig, "", "10.0.0.3:1234", tooManyBytes); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf(">100 alerts status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}

	// 6. Valid HMAC ingest succeeds (200), then secret rotation invalidates old secret.
	okRec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, ts, sig, "", "10.0.0.3:1234", validBody)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid HMAC ingest = %d body=%s", okRec.Code, okRec.Body.String())
	}
	rotRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/admin/alert-integrations/%d/rotate-secret", created.Integration.ID), adminToken, "")
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate secret = %d body=%s", rotRec.Code, rotRec.Body.String())
	}
	var rotated model.AlertIntegrationWithSecret
	if err := json.Unmarshal(rotRec.Body.Bytes(), &rotated); err != nil {
		t.Fatalf("decode rotated: %v", err)
	}
	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, created.Secret, ts, sig, "", "10.0.0.4:1234", validBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old secret post-rotate status = %d, want 401", rec.Code)
	}
	newTS, newSig := signAlertBody(rotated.Secret, time.Now().Unix(), validBody)
	if rec := doAlertWebhookPost(t, router, created.Integration.IntakePath, rotated.Secret, newTS, newSig, "", "10.0.0.4:1234", validBody); rec.Code != http.StatusOK {
		t.Fatalf("new secret post-rotate status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// 7. Integration with recorded alerts returns 409 on DELETE; unused integration deletes cleanly (204).
	if delRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/admin/alert-integrations/%d", created.Integration.ID), adminToken, ""); delRec.Code != http.StatusConflict {
		t.Fatalf("delete in-use integration = %d, want 409; body=%s", delRec.Code, delRec.Body.String())
	}
	unusedRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"Unused Generic","provider":"generic"}`)
	var unused model.AlertIntegrationWithSecret
	_ = json.Unmarshal(unusedRec.Body.Bytes(), &unused)
	if delRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/admin/alert-integrations/%d", unused.Integration.ID), adminToken, ""); delRec.Code != http.StatusNoContent {
		t.Fatalf("delete unused integration = %d, want 204; body=%s", delRec.Code, delRec.Body.String())
	}

	// 8. Failed-auth rate limit (>30/min on same ip+key) returns 429 alert_ingest_rate_limited.
	var hit429 bool
	for i := 0; i < 35; i++ {
		rec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+strings.Repeat("B", 43), "chai_bad", "", "", "", "10.9.9.9:5555", validBody)
		if rec.Code == http.StatusTooManyRequests {
			hit429 = true
			if rec.Header().Get("Retry-After") != "60" {
				t.Fatalf("Retry-After = %q, want 60", rec.Header().Get("Retry-After"))
			}
			break
		}
	}
	if !hit429 {
		t.Fatal("expected 429 alert_ingest_rate_limited after >30 failed auth attempts on same ip+key")
	}
}

func TestAlertIntakeAllProvidersCMDBCorrelationProdDeploymentsAndStorm(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "alert_corr", false)

	// Seed two owners, two teams, a production service CI + dependency, and a staging service CI.
	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	resOwnerB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Billing Team', 'billing@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := resOwnerB.LastInsertId()
	ownerB := uint64(ownerB64)

	teamARec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"platform-ops","name":"Platform Ops","ownerId":%d}`, ownerA))
	if teamARec.Code != http.StatusCreated {
		t.Fatalf("create teamA = %d body=%s", teamARec.Code, teamARec.Body.String())
	}
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamARec.Body.Bytes(), &teamA)

	teamBRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"billing-ops","name":"Billing Ops","ownerId":%d}`, ownerB))
	if teamBRec.Code != http.StatusCreated {
		t.Fatalf("create teamB = %d body=%s", teamBRec.Code, teamBRec.Body.String())
	}
	var teamB model.AdminTeam
	_ = json.Unmarshal(teamBRec.Body.Bytes(), &teamB)

	resRepo := mysql.NewResourceRepository(db)
	prodSvc, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "orders-api-prod", DisplayName: "Orders API Prod",
		EnvironmentID: envProd, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatalf("create prodSvc: %v", err)
	}
	prodDB, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "orders-db-prod", DisplayName: "Orders DB Prod",
		EnvironmentID: envProd, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatalf("create prodDB: %v", err)
	}
	stagingSvc, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "billing-api-stg", DisplayName: "Billing API Staging",
		EnvironmentID: envStaging, OwnerID: ownerB, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatalf("create stagingSvc: %v", err)
	}

	// Add exact external identifier, alias, and 1-hop depends_on relation.
	mustExec(t, db, `INSERT INTO resource_external_identifiers (resource_id, external_system, external_value) VALUES (?, 'prometheus', 'i-prod-orders-01')`, prodSvc.ID)
	mustExec(t, db, `INSERT INTO resource_aliases (resource_id, environment_id, alias) VALUES (?, ?, 'orders-alias-prod')`, prodSvc.ID, envProd)
	relRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/relations", prodSvc.ID), adminToken, fmt.Sprintf(`{"toResourceId":%d,"relationType":"depends_on"}`, prodDB.ID))
	if relRec.Code != http.StatusCreated {
		t.Fatalf("create relation = %d body=%s", relRec.Code, relRec.Body.String())
	}

	// ADR-1: Record a PRODUCTION deployment receipt within 24h for prodSvc!
	deployAt := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	deployBody, _ := json.Marshal(model.DeploymentReceipt{
		EventID:       "prod-deploy-v120-1",
		ServiceID:     prodSvc.ID,
		EnvironmentID: envProd,
		DeployedAt:    deployAt,
		SourceURL:     "https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("b", 40),
	})
	depRec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", adminToken, string(deployBody))
	if depRec.Code != http.StatusOK {
		t.Fatalf("record production deployment receipt = %d body=%s", depRec.Code, depRec.Body.String())
	}

	// Create 4 integrations: Alertmanager (external_system=prometheus, allowed_env=prod), Grafana (maxPriority=P2), CloudMonitor, Generic.
	createInt := func(body string) model.AlertIntegrationWithSecret {
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create integration %s = %d body=%s", body, rec.Code, rec.Body.String())
		}
		var out model.AlertIntegrationWithSecret
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	amInt := createInt(fmt.Sprintf(`{"name":"AM Prod","provider":"alertmanager","externalSystem":"prometheus","allowedEnvironmentId":%d}`, envProd))
	gfInt := createInt(`{"name":"Grafana Capped","provider":"grafana","maxPriority":"P2"}`)
	cmInt := createInt(`{"name":"CloudMonitor","provider":"cloudmonitor"}`)
	genInt := createInt(`{"name":"Generic","provider":"generic"}`)

	// 1. Alertmanager: correlates via external_id, ignores spoofed team="billing-ops", strips javascript: generatorURL, preserves https:// runbook_url, normalizes 0001-01-01 endsAt!
	amPayload := []byte(`{
		"status":"firing",
		"groupKey":"am-group-orders-cpu",
		"alerts":[{
			"status":"firing",
			"endsAt":"0001-01-01T00:00:00Z",
			"generatorURL":"javascript:alert(1)",
			"labels":{
				"alertname":"HighCPU",
				"severity":"critical",
				"instance_id":"i-prod-orders-01",
				"team":"billing-ops"
			},
			"annotations":{
				"summary":"CPU > 95% on orders-api",
				"runbook_url":"https://runbooks.example.com/high-cpu"
			}
		}]
	}`)
	rec := doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.1.0.1:1000", amPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("alertmanager ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	var amRes model.AlertIngestResult
	_ = json.Unmarshal(rec.Body.Bytes(), &amRes)
	if amRes.IncidentsCreated != 1 || len(amRes.IncidentKeys) != 1 {
		t.Fatalf("alertmanager ingest result = %+v", amRes)
	}

	// Fetch incident detail and verify CI correlation, team anti-spoofing, P1 severity, 1-hop topology, prod 24h deployment receipt, and XSS URL stripping!
	listRec := doBearerWithBody(t, router, http.MethodGet, "/incidents?severity=p1", adminToken, "")
	var listResp model.IncidentListResponse
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if len(listResp.Items) != 1 {
		t.Fatalf("expected 1 p1 incident, got %d", len(listResp.Items))
	}
	prodIncID := listResp.Items[0].ID
	if listResp.Items[0].OwningTeamID == nil || *listResp.Items[0].OwningTeamID != teamA.ID {
		t.Fatalf("owningTeamId = %v, want teamA (%d) — spoofed team label must be ignored!", listResp.Items[0].OwningTeamID, teamA.ID)
	}
	detailRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncID), adminToken, "")
	if detailRec.Code != http.StatusOK {
		t.Fatalf("get incident detail = %d body=%s", detailRec.Code, detailRec.Body.String())
	}
	var detail model.IncidentDetail
	_ = json.Unmarshal(detailRec.Body.Bytes(), &detail)
	if detail.Resource == nil || detail.Resource.ID != prodSvc.ID || detail.Resource.Restricted {
		t.Fatalf("unexpected detail.Resource = %+v", detail.Resource)
	}
	if detail.TopologySummary == nil || len(detail.TopologySummary.Nodes) < 2 {
		t.Fatalf("expected 1-hop topology including prodDB, got %+v", detail.TopologySummary)
	}
	if len(detail.DeploymentReceipts) != 1 || detail.DeploymentReceipts[0].EventID != "prod-deploy-v120-1" {
		t.Fatalf("expected production 24h deployment receipt correlated, got %+v", detail.DeploymentReceipts)
	}
	if len(detail.Alerts) != 1 || detail.Alerts[0].GeneratorURL != nil || detail.Alerts[0].RunbookURL == nil || *detail.Alerts[0].RunbookURL != "https://runbooks.example.com/high-cpu" {
		t.Fatalf("expected javascript: generatorURL stripped and https runbook_url kept, got %+v", detail.Alerts)
	}

	// 2. Integration allowedEnvironmentId containment: Alertmanager (allowed=prod) referencing staging CI must be discarded as uncorrelated!
	outOfScopePayload := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"StgAlert","severity":"warning","environment":"staging","service":"billing-api-stg"}}]}`)
	rec = doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.1.0.2:1000", outOfScopePayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("out-of-scope alert ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	var uncorrCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE title LIKE '%StgAlert%' AND resource_id IS NULL`).Scan(&uncorrCount); err != nil || uncorrCount != 1 {
		t.Fatalf("expected staging CI outside allowedEnvironmentId to stay uncorrelated, count=%d err=%v", uncorrCount, err)
	}

	// 3. Grafana (maxPriority=P2) correlates via alias on prod CI (critical -> derived p1 -> capped to p2!).
	gfPayload := []byte(`{"status":"firing","groupKey":"gf-orders-latency","alerts":[{"status":"firing","labels":{"alertname":"LatencySpike","severity":"critical","ci_alias":"orders-alias-prod"},"annotations":{"summary":"P99 > 2s"}}]}`)
	rec = doAlertWebhookPost(t, router, gfInt.Integration.IntakePath, gfInt.Secret, "", "", "", "10.1.0.3:1000", gfPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("grafana ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	var gfSev string
	var gfResID sql.Null[uint64]
	if err := db.QueryRow(`SELECT severity, resource_id FROM incidents WHERE integration_id = ?`, gfInt.Integration.ID).Scan(&gfSev, &gfResID); err != nil || gfSev != "p2" || !gfResID.Valid || gfResID.V != prodSvc.ID {
		t.Fatalf("expected grafana maxPriority=P2 to cap prod critical to p2 and correlate prodSvc (%d), got sev=%q res=%+v err=%v", prodSvc.ID, gfSev, gfResID, err)
	}

	// 4. CloudMonitor + Generic correlate via exact (env, name).
	cmPayload := []byte(`{"AlarmName":"RDSCPUHigh","NewStateValue":"ALARM","severity":"high","environment":"staging","service":"billing-api-stg","AlarmDescription":"Billing CPU high"}`)
	if rec := doAlertWebhookPost(t, router, cmInt.Integration.IntakePath, cmInt.Secret, "", "", "", "10.1.0.4:1000", cmPayload); rec.Code != http.StatusOK {
		t.Fatalf("cloudmonitor ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	genPayload := []byte(`{"title":"Synthetic Check Failed","severity":"warning","status":"firing","environmentSlug":"staging","resourceRef":"billing-api-stg","summary":"Health probe failed"}`)
	if rec := doAlertWebhookPost(t, router, genInt.Integration.IntakePath, genInt.Secret, "", "", "", "10.1.0.5:1000", genPayload); rec.Code != http.StatusOK {
		t.Fatalf("generic ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	var correlatedBillingCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE resource_id = ? AND owning_team_id = ?`, stagingSvc.ID, teamB.ID).Scan(&correlatedBillingCount); err != nil || correlatedBillingCount != 2 {
		t.Fatalf("expected cloudmonitor+generic correlated to billing staging CI & teamB, got %d err=%v", correlatedBillingCount, err)
	}

	// 5. Concurrent identical firing alerts dedupe to ONE incident via partial-unique open_group_key.
	concPayload := []byte(`{"alerts":[{"title":"ConcurrentDedupe","severity":"warning","status":"firing","environmentSlug":"prod","resourceRef":"orders-api-prod","labels":{"alertname":"ConcurrentDedupe"}}]}`)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := doAlertWebhookPost(t, router, genInt.Integration.IntakePath, genInt.Secret, "", "", "", fmt.Sprintf("10.2.0.%d:1000", idx), concPayload)
			if r.Code != http.StatusOK {
				t.Errorf("concurrent ingest %d = %d body=%s", idx, r.Code, r.Body.String())
			}
		}(i)
	}
	wg.Wait()
	var concIncCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE title LIKE '%ConcurrentDedupe%'`).Scan(&concIncCount); err != nil || concIncCount != 1 {
		t.Fatalf("concurrent duplicate alerts created %d incidents, want exactly 1", concIncCount)
	}

	// 6. Resolving all firing alerts on an open incident moves triggered -> mitigated (NEVER silently resolved!).
	amResolve := []byte(`{
		"status":"resolved",
		"groupKey":"am-group-orders-cpu",
		"alerts":[{
			"status":"resolved",
			"labels":{"alertname":"HighCPU","severity":"critical","instance_id":"i-prod-orders-01","team":"billing-ops"}
		}]
	}`)
	if rec := doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.1.0.9:1000", amResolve); rec.Code != http.StatusOK {
		t.Fatalf("alertmanager resolve = %d body=%s", rec.Code, rec.Body.String())
	}
	var statusAfterResolve string
	if err := db.QueryRow(`SELECT status FROM incidents WHERE id = ?`, prodIncID).Scan(&statusAfterResolve); err != nil || statusAfterResolve != model.IncidentStatusMitigated {
		t.Fatalf("incident status after all alerts resolved = %q, want mitigated (never auto-resolved)", statusAfterResolve)
	}

	// 7. Incident storm cap (>20 distinct new incidents/min on one integration -> overflow storm incident).
	stormInt := createInt(`{"name":"Storm Gen","provider":"generic"}`)
	stormAlerts := make([]map[string]any, 25)
	for i := range stormAlerts {
		stormAlerts[i] = map[string]any{
			"title":    fmt.Sprintf("StormRule-%02d", i),
			"severity": "warning",
			"status":   "firing",
			"labels":   map[string]string{"alertname": fmt.Sprintf("StormRule-%02d", i), "node": fmt.Sprintf("n%d", i)},
		}
	}
	stormBody, _ := json.Marshal(map[string]any{"alerts": stormAlerts})
	stormRec := doAlertWebhookPost(t, router, stormInt.Integration.IntakePath, stormInt.Secret, "", "", "", "10.3.0.1:1000", stormBody)
	if stormRec.Code != http.StatusOK {
		t.Fatalf("storm ingest = %d body=%s", stormRec.Code, stormRec.Body.String())
	}
	var stormRes model.AlertIngestResult
	_ = json.Unmarshal(stormRec.Body.Bytes(), &stormRes)
	if stormRes.StormCapped == 0 {
		t.Fatalf("expected storm cap to trigger above 20/min, got %+v", stormRes)
	}
	var stormIncidents int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE integration_id = ?`, stormInt.Integration.ID).Scan(&stormIncidents); err != nil || stormIncidents > model.MaxNewIncidentsPerMinPerIntegration+1 {
		t.Fatalf("storm integration created %d incidents, want <= %d (20 + 1 storm overflow)", stormIncidents, model.MaxNewIncidentsPerMinPerIntegration+1)
	}
}

func TestAlertSilencesAndScopedVisibilityFailClosed(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "alert_scope", false)

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	resOwnerB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Data Team', 'data@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := resOwnerB.LastInsertId()
	ownerB := uint64(ownerB64)

	// Create Team A (scoped to staging + ownerA) and Team B (scoped to staging + ownerB).
	createTeam := func(slug, name string, ownerID uint64) model.AdminTeam {
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":%q,"name":%q,"ownerId":%d}`, slug, name, ownerID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create team %s = %d body=%s", slug, rec.Code, rec.Body.String())
		}
		var out model.AdminTeam
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	teamA := createTeam("scope-team-a", "Scope Team A", ownerA)
	teamB := createTeam("scope-team-b", "Scope Team B", ownerB)

	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, envStaging, ownerA)); rec.Code != http.StatusOK {
		t.Fatalf("set teamA scopes = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, envStaging, ownerB)); rec.Code != http.StatusOK {
		t.Fatalf("set teamB scopes = %d body=%s", rec.Code, rec.Body.String())
	}

	userAID := insertAuthzTestUser(t, db, "scoped-a@example.com", "editor")
	userBID := insertAuthzTestUser(t, db, "scoped-b@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, userAID, userBID)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, userAID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add userA to teamA = %d", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, userBID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add userB to teamB = %d", rec.Code)
	}
	tokenA := mustLogin(t, router, "scoped-a@example.com", "secret123")
	tokenB := mustLogin(t, router, "scoped-b@example.com", "secret123")

	// Seed staging service for Team A, and a PRODUCTION service owned by ownerA (out of userA's staging-only resource scope, but owned by teamA!).
	resRepo := mysql.NewResourceRepository(db)
	stgSvcA, _ := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "team-a-stg-svc", DisplayName: "Team A Staging",
		EnvironmentID: envStaging, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	prodSvcA, _ := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "secret-prod-svc", DisplayName: "Secret Prod Service",
		EnvironmentID: envProd, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})

	// 1. Scoped silence guardrails: >7d rejected (400), global silence rejected (403), valid <=7d scoped silence succeeds (201).
	tooLongEnd := time.Now().UTC().Add(8 * 24 * time.Hour).Format(time.RFC3339)
	if rec := doBearerWithBody(t, router, http.MethodPost, "/alert-silences", tokenA, fmt.Sprintf(`{"name":"Too Long","teamId":%d,"endsAt":%q}`, teamA.ID, tooLongEnd)); rec.Code != http.StatusBadRequest {
		t.Fatalf(">7d silence = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	validEnd := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	if rec := doBearerWithBody(t, router, http.MethodPost, "/alert-silences", tokenA, fmt.Sprintf(`{"name":"Global Attempt","severity":"warning","endsAt":%q}`, validEnd)); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin global silence = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	silRec := doBearerWithBody(t, router, http.MethodPost, "/alert-silences", tokenA, fmt.Sprintf(`{"name":"Maint Window A","resourceId":%d,"matchers":{"alertname":"MaintAlert"},"endsAt":%q}`, stgSvcA.ID, validEnd))
	if silRec.Code != http.StatusCreated {
		t.Fatalf("create scoped silence = %d body=%s", silRec.Code, silRec.Body.String())
	}
	var silence model.AlertSilence
	_ = json.Unmarshal(silRec.Body.Bytes(), &silence)

	// Team B cannot see or expire Team A's silence (404).
	if rec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/alert-silences/%d", silence.ID), tokenB, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-team expire silence = %d, want 404", rec.Code)
	}

	// Firing alert matching active silence is suppressed (0 incidents created).
	intRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"Scope Gen","provider":"generic"}`)
	var genInt model.AlertIntegrationWithSecret
	_ = json.Unmarshal(intRec.Body.Bytes(), &genInt)

	silencedAlert := []byte(`{"title":"MaintAlert firing","severity":"warning","status":"firing","environmentSlug":"staging","resourceRef":"team-a-stg-svc","labels":{"alertname":"MaintAlert"}}`)
	ingRec := doAlertWebhookPost(t, router, genInt.Integration.IntakePath, genInt.Secret, "", "", "", "10.4.0.1:1000", silencedAlert)
	if ingRec.Code != http.StatusOK {
		t.Fatalf("silenced ingest = %d body=%s", ingRec.Code, ingRec.Body.String())
	}
	var ingRes model.AlertIngestResult
	_ = json.Unmarshal(ingRec.Body.Bytes(), &ingRes)
	if ingRes.Suppressed != 1 || ingRes.IncidentsCreated != 0 {
		t.Fatalf("expected 1 suppressed alert and 0 incidents, got %+v", ingRes)
	}

	// Expire silence -> next firing alert creates an incident!
	if rec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/alert-silences/%d", silence.ID), tokenA, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("expire silence = %d body=%s", rec.Code, rec.Body.String())
	}
	ingRec2 := doAlertWebhookPost(t, router, genInt.Integration.IntakePath, genInt.Secret, "", "", "", "10.4.0.1:1000", silencedAlert)
	var ingRes2 model.AlertIngestResult
	_ = json.Unmarshal(ingRec2.Body.Bytes(), &ingRes2)
	if ingRes2.IncidentsCreated != 1 {
		t.Fatalf("expected 1 incident after silence expired, got %+v", ingRes2)
	}

	// 2. Uncorrelated incident (NULL scope_env, NULL scope_owner, NULL owning_team) MUST be hidden (404) from scoped users (ADR-2 fail-closed!).
	uncorrRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, `{"title":"Admin Global Uncorrelated","severity":"p3"}`)
	if uncorrRec.Code != http.StatusCreated {
		t.Fatalf("create uncorrelated incident = %d body=%s", uncorrRec.Code, uncorrRec.Body.String())
	}
	var uncorrInc model.Incident
	_ = json.Unmarshal(uncorrRec.Body.Bytes(), &uncorrInc)
	if rec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", uncorrInc.ID), tokenA, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("scoped user GET uncorrelated incident = %d, want 404 (fail-closed)", rec.Code)
	}

	// 3. Team A incident correlated to prodSvcA (which is outside userA's staging-only resource scope!):
	// userA can open the incident via owningTeamId, but detail.Resource MUST render {id, restricted: true} with ZERO CI name/topology/deployments leaked ([W1-P0-11])!
	// userB gets 404 on the same incident.
	prodAlert := []byte(`{"title":"Prod Latency","severity":"critical","status":"firing","environmentSlug":"prod","resourceRef":"secret-prod-svc","labels":{"alertname":"ProdLatency"}}`)
	if rec := doAlertWebhookPost(t, router, genInt.Integration.IntakePath, genInt.Secret, "", "", "", "10.4.0.2:1000", prodAlert); rec.Code != http.StatusOK {
		t.Fatalf("prod alert ingest = %d body=%s", rec.Code, rec.Body.String())
	}
	var prodIncID uint64
	if err := db.QueryRow(`SELECT id FROM incidents WHERE resource_id = ?`, prodSvcA.ID).Scan(&prodIncID); err != nil {
		t.Fatalf("lookup prod incident: %v", err)
	}
	if rec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncID), tokenB, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("teamB GET teamA incident = %d, want 404", rec.Code)
	}
	detailRecA := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", prodIncID), tokenA, "")
	if detailRecA.Code != http.StatusOK {
		t.Fatalf("teamA GET teamA incident = %d body=%s", detailRecA.Code, detailRecA.Body.String())
	}
	var detailA model.IncidentDetail
	_ = json.Unmarshal(detailRecA.Body.Bytes(), &detailA)
	if detailA.Resource == nil || !detailA.Resource.Restricted || detailA.Resource.ID != prodSvcA.ID {
		t.Fatalf("expected restricted CI stub for out-of-scope resource, got %+v", detailA.Resource)
	}
	if detailA.Resource.Name != "" || detailA.Resource.DisplayName != "" || detailA.TopologySummary != nil || len(detailA.DeploymentReceipts) != 0 {
		t.Fatalf("restricted CI leaked fields/topology/deployments: %+v", detailA)
	}
}

func TestIncidentLifecyclePostmortemAndSharedInvestigationLink(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "inc_life", false)

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"sre-life","name":"SRE Lifecycle","ownerId":%d}`, ownerA))
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &teamA)
	resRepo := mysql.NewResourceRepository(db)
	stgSvc, _ := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "life-stg-svc", DisplayName: "Life Staging Svc",
		EnvironmentID: envStaging, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})

	// Seed a personal and a shared investigation run for stgSvc.
	adminID := catalogCount(t, db, `SELECT id FROM users WHERE email='v120-admin@example.com'`)
	now := time.Now().UTC().Truncate(time.Microsecond)
	resPersonal, err := db.Exec(`
		INSERT INTO service_investigation_runs (service_resource_id, environment_id, owner_user_id, visibility, conclusion, evidence, captured_at)
		VALUES (?, ?, ?, 'personal', 'private note', '{}', ?)
	`, stgSvc.ID, envStaging, adminID, now)
	if err != nil {
		t.Fatalf("seed personal run: %v", err)
	}
	personalRunID, _ := resPersonal.LastInsertId()
	resShared, err := db.Exec(`
		INSERT INTO service_investigation_runs (service_resource_id, environment_id, owner_user_id, visibility, conclusion, evidence, captured_at)
		VALUES (?, ?, ?, 'shared', 'shared root cause', '{}', ?)
	`, stgSvc.ID, envStaging, adminID, now)
	if err != nil {
		t.Fatalf("seed shared run: %v", err)
	}
	sharedRunID, _ := resShared.LastInsertId()

	// Create manual incident -> ack -> mitigate -> resolve -> invalid ack (409) -> reopen -> note -> postmortem.
	crRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Checkout Error Spike","summary":"5xx > 5%%","severity":"p2","resourceId":%d}`, stgSvc.ID))
	if crRec.Code != http.StatusCreated {
		t.Fatalf("create incident = %d body=%s", crRec.Code, crRec.Body.String())
	}
	var inc model.Incident
	_ = json.Unmarshal(crRec.Body.Bytes(), &inc)

	for _, step := range []struct {
		action string
		want   string
	}{
		{"acknowledge", "acknowledged"},
		{"mitigate", "mitigated"},
		{"resolve", "resolved"},
	} {
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/%s", inc.ID, step.action), adminToken, `{"note":"step note"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", step.action, rec.Code, rec.Body.String())
		}
		var upd model.Incident
		_ = json.Unmarshal(rec.Body.Bytes(), &upd)
		if upd.Status != step.want {
			t.Fatalf("after %s status = %q, want %q", step.action, upd.Status, step.want)
		}
	}

	// Resolved -> acknowledge is invalid (409 incident_invalid_transition).
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/acknowledge", inc.ID), adminToken, `{}`); rec.Code != http.StatusConflict {
		t.Fatalf("resolved -> acknowledge = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/reopen", inc.ID), adminToken, `{"note":"regression"}`); rec.Code != http.StatusOK {
		t.Fatalf("reopen = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/notes", inc.ID), adminToken, `{"message":"Investigating pool saturation"}`); rec.Code != http.StatusCreated {
		t.Fatalf("add note = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/incidents/%d/postmortem", inc.ID), adminToken, `{"summary":"Connection pool leak","rootCause":"Unclosed tx","actionItems":"Add context timeout"}`); rec.Code != http.StatusOK {
		t.Fatalf("postmortem = %d body=%s", rec.Code, rec.Body.String())
	}

	// Link investigation: reject personal run (400), accept shared run (200), verify generic incident_links row!
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/link-investigation", inc.ID), adminToken, fmt.Sprintf(`{"investigationRunId":%d}`, personalRunID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("link personal investigation = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/link-investigation", inc.ID), adminToken, fmt.Sprintf(`{"investigationRunId":%d}`, sharedRunID)); rec.Code != http.StatusOK {
		t.Fatalf("link shared investigation = %d body=%s", rec.Code, rec.Body.String())
	}

	// A scoped user who belongs to teamA (can view the incident via owningTeamId) but has ZERO resource scope rules
	// MUST see the linked shared investigation ONLY as {id, restricted: true} ([W1-P0-12])!
	scopedNoResUser := insertAuthzTestUser(t, db, "scoped-no-res@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedNoResUser)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, scopedNoResUser), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add scoped user to teamA = %d", rec.Code)
	}
	scopedToken := mustLogin(t, router, "scoped-no-res@example.com", "secret123")
	detRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), scopedToken, "")
	if detRec.Code != http.StatusOK {
		t.Fatalf("scoped team member get incident = %d body=%s", detRec.Code, detRec.Body.String())
	}
	var det model.IncidentDetail
	_ = json.Unmarshal(detRec.Body.Bytes(), &det)
	if det.LinkedInvestigation == nil || !det.LinkedInvestigation.Restricted || det.LinkedInvestigation.ID != uint64(sharedRunID) {
		t.Fatalf("expected restricted linked investigation stub, got %+v", det.LinkedInvestigation)
	}
	if det.LinkedInvestigation.Conclusion != "" || det.LinkedInvestigation.AuthorLabel != "" {
		t.Fatalf("restricted investigation leaked private details: %+v", det.LinkedInvestigation)
	}
}

func TestDurableOutboxTeamRoutingFencingRetryAndSuperseded(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "outbox_ha", true)
	// Stop the background polling loop so we drive outbox.Worker.ProcessOnce deterministically!
	if parts.OutboxWorker != nil {
		parts.OutboxWorker.Close()
	}

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	resOwnerB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Search Team', 'search@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := resOwnerB.LastInsertId()
	ownerB := uint64(ownerB64)

	createTeam := func(slug, name string, ownerID uint64) model.AdminTeam {
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":%q,"name":%q,"ownerId":%d}`, slug, name, ownerID))
		var out model.AdminTeam
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	teamA := createTeam("outbox-team-a", "Outbox Team A", ownerA)
	teamB := createTeam("outbox-team-b", "Outbox Team B", ownerB)

	// Start 3 local HTTP receivers: Team A (WeCom, returns 45009 on attempt 1 then ok), Team B (must NEVER be called for Team A), Global (succeeds on attempt 1).
	var teamAHits, teamBHits, globalHits atomic.Int32
	var teamADeliveryIDs []string
	var globalBodies []string
	var mu sync.Mutex

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := teamAHits.Add(1)
		mu.Lock()
		teamADeliveryIDs = append(teamADeliveryIDs, r.Header.Get("X-ControlHub-Delivery-Id"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teamBHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	srvGlobal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		globalHits.Add(1)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		globalBodies = append(globalBodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srvGlobal.Close()

	registerHook := func(body string) {
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks", adminToken, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create webhook = %d body=%s", rec.Code, rec.Body.String())
		}
	}
	registerHook(fmt.Sprintf(`{"name":"Team A WeCom","url":%q,"signingSecret":"whsec_team_a_secret_0123456789","eventTypes":["incident.triggered","incident.resolved"],"payloadFormat":"wecom","teamId":%d}`, srvA.URL, teamA.ID))
	registerHook(fmt.Sprintf(`{"name":"Team B Hook","url":%q,"signingSecret":"whsec_team_b_secret_0123456789","eventTypes":["incident.triggered","incident.resolved"],"payloadFormat":"controlhub","teamId":%d}`, srvB.URL, teamB.ID))
	registerHook(fmt.Sprintf(`{"name":"Global Admin Hook","url":%q,"signingSecret":"whsec_global_secret_0123456789","eventTypes":["incident.triggered","incident.resolved"],"payloadFormat":"controlhub"}`, srvGlobal.URL))

	// 1. Open Team A incident -> creates pending ops_event_outbox row.
	crRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Payment Gateway Timeout","summary":"secret@example.com raw note","severity":"p1","owningTeamId":%d}`, teamA.ID))
	if crRec.Code != http.StatusCreated {
		t.Fatalf("create teamA incident = %d body=%s", crRec.Code, crRec.Body.String())
	}
	var inc model.Incident
	_ = json.Unmarshal(crRec.Body.Bytes(), &inc)

	outboxRepo := mysql.NewOutboxRepository(db)
	webhookRepo := mysql.NewWebhookRepository(db)
	cipher, _ := webhook.NewSecretCipher(authzIntegrationSecret)
	disp := webhook.NewDispatcher(webhookRepo, cipher, webhook.DispatcherOptions{AllowPrivate: true, AttemptTime: 2 * time.Second})
	defer disp.Close()
	worker := outbox.NewWorker(outboxRepo, webhookRepo, disp, outbox.WorkerOptions{ReplicaID: "test-worker-1"})

	// Pass 1: Global succeeds, Team A hits WeCom 45009 (retryable), Team B gets 0 calls!
	if n, err := worker.ProcessOnce(t.Context()); err != nil || n != 1 {
		t.Fatalf("ProcessOnce pass 1 = (%d, %v), want (1, nil)", n, err)
	}
	if globalHits.Load() != 1 || teamAHits.Load() != 1 || teamBHits.Load() != 0 {
		t.Fatalf("after pass 1 hits: global=%d teamA=%d teamB=%d, want (1,1,0)", globalHits.Load(), teamAHits.Load(), teamBHits.Load())
	}
	// Make the pending retry immediately claimable for deterministic test speed.
	mustExec(t, db, `UPDATE ops_event_outbox SET claimable_at = DATE_SUB(NOW(6), INTERVAL 1 SECOND) WHERE aggregate_id = ?`, inc.ID)
	mustExec(t, db, `UPDATE ops_event_deliveries SET next_attempt_at = DATE_SUB(NOW(6), INTERVAL 1 SECOND)`)

	// Pass 2: ONLY Team A retries (Global is NOT re-sent!) with the EXACT SAME X-ControlHub-Delivery-Id!
	if n, err := worker.ProcessOnce(t.Context()); err != nil || n != 1 {
		t.Fatalf("ProcessOnce pass 2 = (%d, %v), want (1, nil)", n, err)
	}
	if globalHits.Load() != 1 || teamAHits.Load() != 2 || teamBHits.Load() != 0 {
		t.Fatalf("after pass 2 hits: global=%d teamA=%d teamB=%d, want (1,2,0)", globalHits.Load(), teamAHits.Load(), teamBHits.Load())
	}
	mu.Lock()
	if len(teamADeliveryIDs) != 2 || teamADeliveryIDs[0] == "" || teamADeliveryIDs[0] != teamADeliveryIDs[1] {
		t.Fatalf("expected deterministic identical X-ControlHub-Delivery-Id across retries, got %v", teamADeliveryIDs)
	}
	if len(globalBodies) != 1 || strings.Contains(globalBodies[0], "secret@example.com") {
		t.Fatalf("global webhook payload leaked summary/email: %v", globalBodies)
	}
	mu.Unlock()

	var status string
	if err := db.QueryRow(`SELECT status FROM ops_event_outbox WHERE aggregate_id = ?`, inc.ID).Scan(&status); err != nil || status != "delivered" {
		t.Fatalf("outbox status = %q, want delivered", status)
	}

	// 2. Stale triggered event superseded when incident is already resolved ([W1-P0-17]).
	crRec2 := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Fast Resolved","severity":"p3","owningTeamId":%d}`, teamA.ID))
	var inc2 model.Incident
	_ = json.Unmarshal(crRec2.Body.Bytes(), &inc2)
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/resolve", inc2.ID), adminToken, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("resolve inc2 = %d", rec.Code)
	}
	// Per-aggregate FIFO: pass 1 claims ONLY the older triggered event (marking it superseded)
	// while incident.resolved waits strictly behind it; pass 2 claims and delivers incident.resolved.
	if n, err := worker.ProcessOnce(t.Context()); err != nil || n != 1 {
		t.Fatalf("ProcessOnce inc2 pass 1 = (%d, %v), want (1, nil)", n, err)
	}
	var trigStatus, resStatus string
	_ = db.QueryRow(`SELECT status FROM ops_event_outbox WHERE aggregate_id = ? AND event_type = 'incident.triggered'`, inc2.ID).Scan(&trigStatus)
	_ = db.QueryRow(`SELECT status FROM ops_event_outbox WHERE aggregate_id = ? AND event_type = 'incident.resolved'`, inc2.ID).Scan(&resStatus)
	if trigStatus != "superseded" || resStatus != "pending" {
		t.Fatalf("after FIFO pass 1: triggered=%q resolved=%q, want (superseded, pending)", trigStatus, resStatus)
	}
	if n, err := worker.ProcessOnce(t.Context()); err != nil || n != 1 {
		t.Fatalf("ProcessOnce inc2 pass 2 = (%d, %v), want (1, nil)", n, err)
	}
	_ = db.QueryRow(`SELECT status FROM ops_event_outbox WHERE aggregate_id = ? AND event_type = 'incident.resolved'`, inc2.ID).Scan(&resStatus)
	if resStatus != "delivered" {
		t.Fatalf("incident.resolved status = %q, want delivered", resStatus)
	}

	// 3. Fencing lease_token test: Worker 1 claims -> lease expires -> Worker 2 steals -> Worker 1 completion rejected!
	crRec3 := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Fencing Test","severity":"p2","owningTeamId":%d}`, teamA.ID))
	var inc3 model.Incident
	_ = json.Unmarshal(crRec3.Body.Bytes(), &inc3)

	claimed1, err := outboxRepo.ClaimDue(t.Context(), "replica-1", 30*time.Second, 10)
	if err != nil || len(claimed1) != 1 {
		t.Fatalf("replica-1 ClaimDue = (%d, %v), want 1", len(claimed1), err)
	}
	// Expire replica-1's lease so replica-2 steals it with a fresh fencing lease_token.
	mustExec(t, db, `UPDATE ops_event_outbox SET claimable_at = DATE_SUB(NOW(6), INTERVAL 1 SECOND), lease_expires_at = DATE_SUB(NOW(6), INTERVAL 1 SECOND) WHERE id = ?`, claimed1[0].ID)
	claimed2, err := outboxRepo.ClaimDue(t.Context(), "replica-2", 30*time.Second, 10)
	if err != nil || len(claimed2) != 1 || claimed2[0].LeaseToken == claimed1[0].LeaseToken {
		t.Fatalf("replica-2 steal claim = (%+v, %v), want fresh lease_token", claimed2, err)
	}
	appliedOld, err := outboxRepo.CompleteWithFence(t.Context(), claimed1[0].ID, claimed1[0].LeaseToken, "delivered", 0, "")
	if err != nil || appliedOld {
		t.Fatalf("stale replica-1 CompleteWithFence = (%v, %v), want (false, nil)", appliedOld, err)
	}
	appliedNew, err := outboxRepo.CompleteWithFence(t.Context(), claimed2[0].ID, claimed2[0].LeaseToken, "delivered", 0, "")
	if err != nil || !appliedNew {
		t.Fatalf("current replica-2 CompleteWithFence = (%v, %v), want (true, nil)", appliedNew, err)
	}

	// 4. Outbox pruner cleans aged terminal rows without violating RESTRICT FKs ([W1-P0-16]).
	mustExec(t, db, `UPDATE ops_event_outbox SET created_at = DATE_SUB(NOW(6), INTERVAL 40 DAY) WHERE status IN ('delivered','superseded')`)
	pruneRes, err := opscli.RunOutboxPrune(t.Context(), db, opscli.AuditPruneOptions{BeforeDays: 30, BatchSize: 100, DryRun: false}, time.Now().UTC())
	if err != nil || pruneRes.DeletedCount < 3 {
		t.Fatalf("RunOutboxPrune = (%+v, %v), want DeletedCount >= 3", pruneRes, err)
	}
}
