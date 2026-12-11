//go:build integration

package integration

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

func TestAlertIntakeP01_SharedGroupKeyAcrossTeamsIsolatesIncidentsAndWebhooks(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "p01_group", true)
	if parts.OutboxWorker != nil {
		parts.OutboxWorker.Close()
	}

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	resOwnerB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Payments Team', 'payments@internal')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerB64, _ := resOwnerB.LastInsertId()
	ownerB := uint64(ownerB64)

	createTeam := func(slug, name string, ownerID uint64) model.AdminTeam {
		t.Helper()
		rec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":%q,"name":%q,"ownerId":%d}`, slug, name, ownerID))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create team %s = %d body=%s", slug, rec.Code, rec.Body.String())
		}
		var out model.AdminTeam
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	teamA := createTeam("p01-team-a", "P01 Team A", ownerA)
	teamB := createTeam("p01-team-b", "P01 Team B", ownerB)

	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, envProd, ownerA)); rec.Code != http.StatusOK {
		t.Fatalf("set teamA scopes = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamB.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, envProd, ownerB)); rec.Code != http.StatusOK {
		t.Fatalf("set teamB scopes = %d body=%s", rec.Code, rec.Body.String())
	}

	userAID := insertAuthzTestUser(t, db, "p01-user-a@example.com", "editor")
	userBID := insertAuthzTestUser(t, db, "p01-user-b@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, userAID, userBID)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, userAID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add userA = %d", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamB.ID, userBID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add userB = %d", rec.Code)
	}
	tokenA := mustLogin(t, router, "p01-user-a@example.com", "secret123")
	tokenB := mustLogin(t, router, "p01-user-b@example.com", "secret123")

	resRepo := mysql.NewResourceRepository(db)
	svcA, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "p01-svc-a", DisplayName: "P01 Service A",
		EnvironmentID: envProd, OwnerID: ownerA, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatalf("create svcA: %v", err)
	}
	svcB, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "p01-svc-b", DisplayName: "P01 Service B",
		EnvironmentID: envProd, OwnerID: ownerB, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatalf("create svcB: %v", err)
	}

	var mu sync.Mutex
	var bodiesA, bodiesB []string
	var hitsA, hitsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodiesA = append(bodiesA, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodiesB = append(bodiesB, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	for _, body := range []string{
		fmt.Sprintf(`{"name":"P01 Team A Hook","url":%q,"signingSecret":"whsec_p01_team_a_secret_0123456","eventTypes":["incident.triggered"],"payloadFormat":"controlhub","teamId":%d}`, srvA.URL, teamA.ID),
		fmt.Sprintf(`{"name":"P01 Team B Hook","url":%q,"signingSecret":"whsec_p01_team_b_secret_0123456","eventTypes":["incident.triggered"],"payloadFormat":"controlhub","teamId":%d}`, srvB.URL, teamB.ID),
	} {
		if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks", adminToken, body); rec.Code != http.StatusCreated {
			t.Fatalf("create team webhook = %d body=%s", rec.Code, rec.Body.String())
		}
	}

	intRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"Company Alertmanager","provider":"alertmanager"}`)
	if intRec.Code != http.StatusCreated {
		t.Fatalf("create alertmanager integration = %d body=%s", intRec.Code, intRec.Body.String())
	}
	var amInt model.AlertIntegrationWithSecret
	_ = json.Unmarshal(intRec.Body.Bytes(), &amInt)

	// Send ONE Alertmanager payload with a SINGLE groupKey containing TWO alerts
	// correlating to CIs owned by TWO DIFFERENT teams.
	const titleA = "TEAM_A_CONFIDENTIAL_ERROR_DETAIL"
	const titleB = "TEAM_B_CONFIDENTIAL_ERROR_DETAIL"
	amPayload := []byte(fmt.Sprintf(`{
		"version": "4",
		"groupKey": "{}:{alertname=\"HighErrorRate\"}",
		"status": "firing",
		"alerts": [
			{
				"status": "firing",
				"labels": {"alertname": "HighErrorRate", "severity": "critical", "environment": "prod", "service": "p01-svc-a"},
				"annotations": {"summary": %q, "description": "Team A internal details"},
				"startsAt": "2026-12-11T10:00:00Z",
				"endsAt": "0001-01-01T00:00:00Z"
			},
			{
				"status": "firing",
				"labels": {"alertname": "HighErrorRate", "severity": "critical", "environment": "prod", "service": "p01-svc-b"},
				"annotations": {"summary": %q, "description": "Team B internal details"},
				"startsAt": "2026-12-11T10:00:01Z",
				"endsAt": "0001-01-01T00:00:00Z"
			}
		]
	}`, titleA, titleB))

	ingRec := doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.61.0.1:4444", amPayload)
	if ingRec.Code != http.StatusOK {
		t.Fatalf("ingest shared groupKey = %d body=%s", ingRec.Code, ingRec.Body.String())
	}
	var ingRes model.AlertIngestResult
	_ = json.Unmarshal(ingRec.Body.Bytes(), &ingRes)
	if ingRes.IncidentsCreated != 2 || len(ingRes.IncidentKeys) != 2 {
		t.Fatalf("expected 2 isolated incidents for shared groupKey across teams, got %+v", ingRes)
	}

	var incAID, incBID uint64
	var incAKey, incBKey string
	if err := db.QueryRow(`SELECT id, incident_key FROM incidents WHERE resource_id = ? AND owning_team_id = ?`, svcA.ID, teamA.ID).Scan(&incAID, &incAKey); err != nil {
		t.Fatalf("lookup Team A incident: %v", err)
	}
	if err := db.QueryRow(`SELECT id, incident_key FROM incidents WHERE resource_id = ? AND owning_team_id = ?`, svcB.ID, teamB.ID).Scan(&incBID, &incBKey); err != nil {
		t.Fatalf("lookup Team B incident: %v", err)
	}
	if incAID == incBID {
		t.Fatalf("Team A and Team B shared the same incident id %d", incAID)
	}

	// Exactly 2 outbox events enqueued (one per team) and strictly routed to their respective webhooks.
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM ops_event_outbox WHERE aggregate_id IN (?, ?)`, incAID, incBID); n != 2 {
		t.Fatalf("expected 2 outbox rows, got %d", n)
	}
	outboxRepo := mysql.NewOutboxRepository(db)
	webhookRepo := mysql.NewWebhookRepository(db)
	cipher, _ := webhook.NewSecretCipher(authzIntegrationSecret)
	disp := webhook.NewDispatcher(webhookRepo, cipher, webhook.DispatcherOptions{AllowPrivate: true, AttemptTime: 2 * time.Second})
	defer disp.Close()
	worker := outbox.NewWorker(outboxRepo, webhookRepo, disp, outbox.WorkerOptions{ReplicaID: "p01-worker"})

	for range 5 {
		n, err := worker.ProcessOnce(t.Context())
		if err != nil {
			t.Fatalf("worker.ProcessOnce: %v", err)
		}
		if n == 0 {
			break
		}
	}

	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("webhook hits: teamA=%d teamB=%d, want (1, 1)", hitsA.Load(), hitsB.Load())
	}
	mu.Lock()
	bodyA := strings.Join(bodiesA, "\n")
	bodyB := strings.Join(bodiesB, "\n")
	mu.Unlock()
	if !strings.Contains(bodyA, incAKey) || strings.Contains(bodyA, incBKey) || strings.Contains(bodyA, titleB) {
		t.Fatalf("Team A webhook payload mismatch/leak: %s", bodyA)
	}
	if !strings.Contains(bodyB, incBKey) || strings.Contains(bodyB, incAKey) || strings.Contains(bodyB, titleA) {
		t.Fatalf("Team B webhook payload mismatch/leak: %s", bodyB)
	}

	// Verify scoped views and that NEITHER incident timeline contains the other team's alert title.
	detRecA := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", incAID), tokenA, "")
	if detRecA.Code != http.StatusOK {
		t.Fatalf("teamA GET incA = %d body=%s", detRecA.Code, detRecA.Body.String())
	}
	if strings.Contains(detRecA.Body.String(), titleB) {
		t.Fatalf("Team A incident detail/timeline leaked Team B alert title: %s", detRecA.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", incBID), tokenA, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("teamA GET incB = %d, want 404", rec.Code)
	}

	detRecB := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", incBID), tokenB, "")
	if detRecB.Code != http.StatusOK {
		t.Fatalf("teamB GET incB = %d body=%s", detRecB.Code, detRecB.Body.String())
	}
	if strings.Contains(detRecB.Body.String(), titleA) {
		t.Fatalf("Team B incident detail/timeline leaked Team A alert title: %s", detRecB.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", incAID), tokenB, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("teamB GET incA = %d, want 404", rec.Code)
	}

	// Also verify storm overflow groups are partitioned by (integration, owning_team, scope_env, scope_owner).
	now := time.Now().UTC().Truncate(time.Microsecond)
	for i := range model.MaxNewIncidentsPerMinPerIntegration {
		if _, err := db.Exec(`
			INSERT INTO incidents (incident_key, integration_id, title, summary, severity, status, source, triggered_at, created_at, updated_at)
			VALUES (?, ?, 'Storm Seed', '', 'p3', 'resolved', 'alert', ?, ?, ?)
		`, fmt.Sprintf("INC-SEED-%02d", i), amInt.Integration.ID, now, now, now); err != nil {
			t.Fatalf("seed storm cap row %d: %v", i, err)
		}
	}
	stormPayload := []byte(`{
		"version": "4",
		"status": "firing",
		"alerts": [
			{
				"status": "firing",
				"labels": {"alertname": "StormRuleA", "severity": "warning", "environment": "prod", "service": "p01-svc-a"},
				"annotations": {"summary": "STORM_TEAM_A_ONLY"},
				"startsAt": "2026-12-11T10:05:00Z"
			},
			{
				"status": "firing",
				"labels": {"alertname": "StormRuleB", "severity": "warning", "environment": "prod", "service": "p01-svc-b"},
				"annotations": {"summary": "STORM_TEAM_B_ONLY"},
				"startsAt": "2026-12-11T10:05:01Z"
			}
		]
	}`)
	stormRec := doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.61.0.2:4444", stormPayload)
	if stormRec.Code != http.StatusOK {
		t.Fatalf("storm ingest = %d body=%s", stormRec.Code, stormRec.Body.String())
	}
	var stormRes model.AlertIngestResult
	_ = json.Unmarshal(stormRec.Body.Bytes(), &stormRes)
	if stormRes.StormCapped != 2 || stormRes.IncidentsCreated != 2 {
		t.Fatalf("expected 2 separate team-scoped storm incidents, got %+v", stormRes)
	}
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM incidents WHERE title = 'Alert storm overflow' AND owning_team_id = ?`, teamA.ID); n != 1 {
		t.Fatalf("expected 1 storm incident for Team A, got %d", n)
	}
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM incidents WHERE title = 'Alert storm overflow' AND owning_team_id = ?`, teamB.ID); n != 1 {
		t.Fatalf("expected 1 storm incident for Team B, got %d", n)
	}
}

func TestIncidentP02_TransitionOutboxNeverLeaksAlertAnnotation(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "p02_redact", true)
	if parts.OutboxWorker != nil {
		parts.OutboxWorker.Close()
	}

	var mu sync.Mutex
	var deliveredBodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		deliveredBodies = append(deliveredBodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hookBody := fmt.Sprintf(`{
		"name": "P02 Global Audit Hook",
		"url": %q,
		"signingSecret": "whsec_p02_global_secret_01234567",
		"eventTypes": ["incident.triggered","incident.acknowledged","incident.mitigated","incident.resolved"],
		"payloadFormat": "controlhub"
	}`, srv.URL)
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks", adminToken, hookBody); rec.Code != http.StatusCreated {
		t.Fatalf("create global webhook = %d body=%s", rec.Code, rec.Body.String())
	}

	intRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"P02 Alertmanager","provider":"alertmanager"}`)
	if intRec.Code != http.StatusCreated {
		t.Fatalf("create integration = %d body=%s", intRec.Code, intRec.Body.String())
	}
	var amInt model.AlertIntegrationWithSecret
	_ = json.Unmarshal(intRec.Body.Bytes(), &amInt)

	// Uncorrelated alert whose annotations.summary contains a sensitive sentinel.
	const sentinel = "SECRET_ANNOTATION_SENTINEL_P02"
	payload := []byte(fmt.Sprintf(`{
		"version": "4",
		"status": "firing",
		"alerts": [{
			"status": "firing",
			"labels": {"alertname": "DiskPressure", "severity": "warning"},
			"annotations": {"summary": "%s host=10.9.8.7 dsn=secret"},
			"startsAt": "2026-12-11T10:10:00Z"
		}]
	}`, sentinel))
	ingRec := doAlertWebhookPost(t, router, amInt.Integration.IntakePath, amInt.Secret, "", "", "", "10.62.0.1:4444", payload)
	if ingRec.Code != http.StatusOK {
		t.Fatalf("ingest uncorrelated alert = %d body=%s", ingRec.Code, ingRec.Body.String())
	}

	var incID uint64
	var incKey string
	if err := db.QueryRow(`SELECT id, incident_key FROM incidents WHERE integration_id = ?`, amInt.Integration.ID).Scan(&incID, &incKey); err != nil {
		t.Fatalf("lookup uncorrelated incident: %v", err)
	}

	// Walk through every transition that enqueues an outbox row.
	for _, action := range []string{"acknowledge", "mitigate", "resolve", "reopen"} {
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/%s", incID, action), adminToken, `{"note":"operator note"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("transition %s = %d body=%s", action, rec.Code, rec.Body.String())
		}
	}

	rows, err := db.Query(`SELECT event_type, payload_json FROM ops_event_outbox WHERE aggregate_id = ? ORDER BY id ASC`, incID)
	if err != nil {
		t.Fatalf("query outbox rows: %v", err)
	}
	defer rows.Close()
	rowCount := 0
	for rows.Next() {
		var evType, payloadJSON string
		if err := rows.Scan(&evType, &payloadJSON); err != nil {
			t.Fatalf("scan outbox row: %v", err)
		}
		rowCount++
		if strings.Contains(payloadJSON, sentinel) || strings.Contains(payloadJSON, "10.9.8.7") {
			t.Fatalf("outbox %s leaked raw alert annotation sentinel: %s", evType, payloadJSON)
		}
		if evType != model.WebhookEventIncidentTriggered && !strings.Contains(payloadJSON, fmt.Sprintf(`"title":%q`, incKey)) {
			t.Fatalf("expected transition %s title to equal %q, got payload=%s", evType, incKey, payloadJSON)
		}
	}
	if rowCount != 5 {
		t.Fatalf("expected 5 outbox rows (trigger+ack+mitigate+resolve+reopen), got %d", rowCount)
	}

	outboxRepo := mysql.NewOutboxRepository(db)
	webhookRepo := mysql.NewWebhookRepository(db)
	cipher, _ := webhook.NewSecretCipher(authzIntegrationSecret)
	disp := webhook.NewDispatcher(webhookRepo, cipher, webhook.DispatcherOptions{AllowPrivate: true, AttemptTime: 2 * time.Second})
	defer disp.Close()
	worker := outbox.NewWorker(outboxRepo, webhookRepo, disp, outbox.WorkerOptions{ReplicaID: "p02-worker"})

	for range 10 {
		n, err := worker.ProcessOnce(t.Context())
		if err != nil {
			t.Fatalf("worker.ProcessOnce: %v", err)
		}
		if n == 0 {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deliveredBodies) == 0 {
		t.Fatal("expected at least one delivered webhook body")
	}
	for i, body := range deliveredBodies {
		if strings.Contains(body, sentinel) || strings.Contains(body, "10.9.8.7") {
			t.Fatalf("delivered webhook #%d leaked alert annotation sentinel: %s", i, body)
		}
	}
}

func TestServiceDeploymentP03_ProdReceiptCorrelatesWhileInvestigationsStayNonProd(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("p03_dep_gate")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const adminEmail, editorEmail = "p03-admin@example.com", "p03-editor@example.com"
	insertAuthzTestUser(t, db, adminEmail, "admin")
	editorID := insertAuthzTestUser(t, db, editorEmail, "editor")

	cfg := config.Config{
		JWTSecret:               authzIntegrationSecret,
		DeploymentInvestigation: true,
		PersonalQueryTokens:     true,
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")

	personalToken, err := parts.MachinePrincipals.CreateOwn(t.Context(), service.AuthenticatedUser{ID: editorID, Role: "editor"}, model.PersonalMachinePrincipalCreateRequest{
		Name:   "p03-personal-inv-token",
		Scopes: []model.MachineScope{model.MachineScopeInvestigationsRead},
	})
	if err != nil {
		t.Fatalf("CreateOwn personal token: %v", err)
	}

	ownerID := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	resRepo := mysql.NewResourceRepository(db)
	createRes := func(rType model.ResourceType, sub, name string, envID uint64) uint64 {
		t.Helper()
		res, err := resRepo.CreateResource(t.Context(), model.ResourceCreateInput{
			ResourceType: rType, ResourceSubtype: sub, Name: name, DisplayName: name,
			EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, Origin: model.ResourceOriginManual,
		})
		if err != nil {
			t.Fatalf("create resource %s: %v", name, err)
		}
		return res.ID
	}

	prodSvcID := createRes(model.ResourceTypeService, "api", "p03-prod-svc", envProd)
	prodDBID := createRes(model.ResourceTypeDatabaseInstance, "mysql", "p03-prod-db", envProd)
	stgSvcID := createRes(model.ResourceTypeService, "api", "p03-stg-svc", envStaging)
	stgDBID := createRes(model.ResourceTypeDatabaseInstance, "mysql", "p03-stg-db", envStaging)

	// 1. ADR-1: Recording a production deployment receipt succeeds and correlates onto a production incident!
	depTime := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	prodReceipt := fmt.Sprintf(`{"eventId":"p03-prod-rel-1","serviceId":%d,"environmentId":%d,"deployedAt":%q,"sourceUrl":"https://github.com/Fanduzi/ControlHub-Backend/commit/46ac6c44a46e492f45964912fd5d3f16183f6092"}`, prodSvcID, envProd, depTime.Format(time.RFC3339))
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", adminToken, prodReceipt); rec.Code != http.StatusOK {
		t.Fatalf("record prod deployment = %d body=%s", rec.Code, rec.Body.String())
	}
	incRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{"title":"Prod Incident P03","severity":"p1","resourceId":%d}`, prodSvcID))
	if incRec.Code != http.StatusCreated {
		t.Fatalf("create prod incident = %d body=%s", incRec.Code, incRec.Body.String())
	}
	var inc model.Incident
	_ = json.Unmarshal(incRec.Body.Bytes(), &inc)

	detRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), adminToken, "")
	if detRec.Code != http.StatusOK {
		t.Fatalf("GET prod incident detail = %d body=%s", detRec.Code, detRec.Body.String())
	}
	var detail model.IncidentDetail
	_ = json.Unmarshal(detRec.Body.Bytes(), &detail)
	if len(detail.DeploymentReceipts) != 1 || detail.DeploymentReceipts[0].EventID != "p03-prod-rel-1" {
		t.Fatalf("expected prod deployment receipt correlated on incident, got %+v", detail.DeploymentReceipts)
	}

	// 2. [P0-3]: Production targets MUST STILL BE REFUSED (404) on both investigation routes
	// for BOTH operator JWTs and personal machine tokens!
	prodPaths := []string{
		fmt.Sprintf("/resources/%d/deployment-investigation", prodDBID),
		fmt.Sprintf("/resources/%d/service-investigation", prodSvcID),
	}
	for _, p := range prodPaths {
		if rec := doBearerWithBody(t, router, http.MethodGet, p, adminToken, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("admin GET %s = %d, want 404 (production investigation must stay refused); body=%s", p, rec.Code, rec.Body.String())
		}
		if rec := doBearerWithBody(t, router, http.MethodGet, p, personalToken.Secret, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("personal token GET %s = %d, want 404 (personal tokens strictly non-production); body=%s", p, rec.Code, rec.Body.String())
		}
	}

	// 3. Positive control: non-production (staging) targets still work on both investigation routes
	// for personal tokens!
	for _, p := range []string{
		fmt.Sprintf("/resources/%d/deployment-investigation", stgDBID),
		fmt.Sprintf("/resources/%d/service-investigation", stgSvcID),
	} {
		if rec := doBearerWithBody(t, router, http.MethodGet, p, personalToken.Secret, ""); rec.Code != http.StatusOK {
			t.Fatalf("personal token GET staging %s = %d, want 200; body=%s", p, rec.Code, rec.Body.String())
		}
	}
}

func TestAlertIngestP11_RandomKeySprayBoundedAndPruned(t *testing.T) {
	db, router, _, _ := setupAlertsIncidentsTestServer(t, "p11_rl_bound", false)

	randKey := func() string {
		var raw [32]byte
		_, _ = rand.Read(raw[:])
		return base64.RawURLEncoding.EncodeToString(raw[:])
	}

	const attackerIP = "10.88.1.9:54321"
	body := []byte(`{"alerts":[]}`)

	// Spray 35 distinct unknown 43-char keys + 5 malformed keys from one IP.
	for i := range model.AlertIngestFailedAuthLimitPerMin {
		key := randKey()
		if i < 5 {
			key = fmt.Sprintf("malformed-key-%d", i)
		}
		rec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+key, "chai_wrong_secret", "", "", "", attackerIP, body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("spray attempt %d = %d, want 401; body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	for i := range 5 {
		rec := doAlertWebhookPost(t, router, "/api/v1/alert-webhooks/"+randKey(), "chai_wrong_secret", "", "", "", attackerIP, body)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("post-cap spray attempt %d = %d, want 429; body=%s", i+1, rec.Code, rec.Body.String())
		}
	}

	// ONLY 1 row (the single IP-only bucket) may exist in alert_ingest_rate_limits!
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM alert_ingest_rate_limits`); n != 1 {
		t.Fatalf("alert_ingest_rate_limits row count = %d, want 1 (bounded against random-key spray)", n)
	}
	var scopeKey string
	if err := db.QueryRow(`SELECT scope_key FROM alert_ingest_rate_limits LIMIT 1`).Scan(&scopeKey); err != nil {
		t.Fatalf("scan scope_key: %v", err)
	}
	if !strings.HasPrefix(scopeKey, "failip:") {
		t.Fatalf("expected failip: bucket, got %q", scopeKey)
	}

	// Backdate updated_at past retention window and verify opscli outbox prune removes it.
	mustExec(t, db, `UPDATE alert_ingest_rate_limits SET updated_at = DATE_SUB(NOW(6), INTERVAL 20 MINUTE)`)
	dryRes, err := opscli.RunOutboxPrune(t.Context(), db, opscli.AuditPruneOptions{BeforeDays: 7, BatchSize: 100, DryRun: true}, time.Now().UTC())
	if err != nil || dryRes.EligibleRateLimits != 1 {
		t.Fatalf("RunOutboxPrune dry-run = (%+v, %v), want EligibleRateLimits=1", dryRes, err)
	}
	pruneRes, err := opscli.RunOutboxPrune(t.Context(), db, opscli.AuditPruneOptions{BeforeDays: 7, BatchSize: 100, DryRun: false}, time.Now().UTC())
	if err != nil || pruneRes.PrunedRateLimits != 1 {
		t.Fatalf("RunOutboxPrune live = (%+v, %v), want PrunedRateLimits=1", pruneRes, err)
	}
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM alert_ingest_rate_limits`); n != 0 {
		t.Fatalf("expected 0 rate limit rows after outbox prune, got %d", n)
	}

	// Also verify AlertIngestRateLimitRepository.PruneExpired (wired into OutboxWorker) cleans expired rows.
	rlRepo := mysql.NewAlertIngestRateLimitRepository(db)
	old := time.Now().UTC().Add(-20 * time.Minute)
	if _, err := rlRepo.CheckAlertIngestBucket(t.Context(), "failip:expired-worker-check", 30, time.Minute, old); err != nil {
		t.Fatalf("seed expired rate limit row: %v", err)
	}
	if err := rlRepo.PruneExpired(t.Context(), time.Now().UTC().Add(-15*time.Minute)); err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM alert_ingest_rate_limits`); n != 0 {
		t.Fatalf("expected 0 rate limit rows after worker PruneExpired, got %d", n)
	}
}

func TestIncidentP18_ScopedUserManualIncidentRejectsOutOfScopeEnvironment(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "p18_manual_env", false)

	ownerA := catalogCount(t, db, `SELECT id FROM owners WHERE name='Platform Team'`)
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, fmt.Sprintf(`{"slug":"p18-team-a","name":"P18 Team A","ownerId":%d}`, ownerA))
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create teamA = %d body=%s", teamRec.Code, teamRec.Body.String())
	}
	var teamA model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &teamA)

	// Scope Team A strictly to staging + ownerA (NOT prod!).
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d,"ownerId":%d}]}`, envStaging, ownerA)); rec.Code != http.StatusOK {
		t.Fatalf("set teamA scopes = %d body=%s", rec.Code, rec.Body.String())
	}
	userAID := insertAuthzTestUser(t, db, "p18-scoped@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, userAID)
	if rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamA.ID, userAID), adminToken, `{"role":"member"}`); rec.Code != http.StatusOK {
		t.Fatalf("add userA = %d", rec.Code)
	}
	tokenA := mustLogin(t, router, "p18-scoped@example.com", "secret123")

	// 1. Out-of-scope environmentId (prod) paired with user's own team -> MUST reject with 404!
	crossEnvRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", tokenA, fmt.Sprintf(`{"title":"Cross-env manual injection","severity":"p2","owningTeamId":%d,"environmentId":%d}`, teamA.ID, envProd))
	if crossEnvRec.Code != http.StatusNotFound {
		t.Fatalf("scoped manual incident in out-of-scope prod env = %d, want 404; body=%s", crossEnvRec.Code, crossEnvRec.Body.String())
	}

	// 2. Non-existent environmentId also returns uniform 404 incident_not_found (no existence oracle).
	nonExistRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", tokenA, fmt.Sprintf(`{"title":"Non-existent env manual","severity":"p2","owningTeamId":%d,"environmentId":999999}`, teamA.ID))
	if nonExistRec.Code != http.StatusNotFound {
		t.Fatalf("scoped manual incident in non-existent env = %d, want 404; body=%s", nonExistRec.Code, nonExistRec.Body.String())
	}
	if n := catalogCount(t, db, `SELECT COUNT(*) FROM incidents`); n != 0 {
		t.Fatalf("expected 0 incidents after rejected out-of-scope attempts, got %d", n)
	}

	// 3. In-scope environmentId (staging) paired with user's own team -> succeeds (201)!
	okRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", tokenA, fmt.Sprintf(`{"title":"In-scope staging incident","severity":"p2","owningTeamId":%d,"environmentId":%d}`, teamA.ID, envStaging))
	if okRec.Code != http.StatusCreated {
		t.Fatalf("scoped manual incident in allowed staging env = %d, want 201; body=%s", okRec.Code, okRec.Body.String())
	}
}
