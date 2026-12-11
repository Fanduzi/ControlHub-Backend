//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func TestWave2Migration00054GuardedDown(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m54_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 54); err != nil {
		t.Fatalf("goose UpTo(54): %v", err)
	}

	var resID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE archived_at IS NULL ORDER BY id ASC LIMIT 1`).Scan(&resID); err != nil {
		t.Fatalf("find seed resource: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, enabled) VALUES (?, 'tcp', 3306, 1)`, resID); err != nil {
		t.Fatalf("insert probe config: %v", err)
	}

	downErr := goose.DownTo(db, ".", 53)
	if downErr == nil {
		t.Fatal("expected guarded DownTo(53) to refuse rollback while resource_probe_configs holds rows")
	}
	if !strings.Contains(downErr.Error(), "cannot drop resource_probe_configs") {
		t.Fatalf("unexpected guarded Down error: %v", downErr)
	}

	if _, err := db.Exec(`DELETE FROM resource_probe_configs`); err != nil {
		t.Fatalf("clear resource_probe_configs: %v", err)
	}
	if err := goose.DownTo(db, ".", 53); err != nil {
		t.Fatalf("expected DownTo(53) to succeed when 00054 tables are empty: %v", err)
	}
	if tableExists(t, db, "oncall_schedules") || tableExists(t, db, "resource_probe_configs") {
		t.Fatal("00054 tables must be dropped after clean DownTo(53)")
	}
	if err := goose.UpTo(db, ".", 54); err != nil {
		t.Fatalf("re-up 53 -> 54 failed: %v", err)
	}
}

func TestWave2OncallSchedulesOverridesVersioningAndScope(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_oncall", false)

	// Create team and users: editorA (member), editorB (member), viewerC (member), outsiderD (scoped non-member).
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"sre-core","name":"SRE Core"}`)
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create team = %d body=%s", teamRec.Code, teamRec.Body.String())
	}
	var team model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)

	editorAID := insertAuthzTestUser(t, db, "w2-oncall-a@example.com", "editor")
	editorBID := insertAuthzTestUser(t, db, "w2-oncall-b@example.com", "editor")
	viewerCID := insertAuthzTestUser(t, db, "w2-oncall-v@example.com", "viewer")
	outsiderDID := insertAuthzTestUser(t, db, "w2-oncall-out@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?, ?, ?)`, editorAID, editorBID, viewerCID, outsiderDID); err != nil {
		t.Fatalf("set scoped access_mode: %v", err)
	}
	for _, uid := range []uint64{editorAID, editorBID, viewerCID} {
		rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", team.ID, uid), adminToken, `{"role":"member"}`)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("add team member %d = %d body=%s", uid, rec.Code, rec.Body.String())
		}
	}

	editorAToken := mustLogin(t, router, "w2-oncall-a@example.com", "secret123")
	viewerCToken := mustLogin(t, router, "w2-oncall-v@example.com", "secret123")
	outsiderDToken := mustLogin(t, router, "w2-oncall-out@example.com", "secret123")

	// Create schedule via team member editorA.
	createBody := fmt.Sprintf(`{"teamId":%d,"name":"Primary On-Call","timezone":"America/New_York","rotationStartDate":"2026-01-05","handoffTime":"09:00","shiftLengthDays":7,"memberUserIds":[%d,%d]}`, team.ID, editorAID, editorBID)
	createRec := doBearerWithBody(t, router, http.MethodPost, "/oncall/schedules", editorAToken, createBody)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d body=%s", createRec.Code, createRec.Body.String())
	}
	var sched model.OncallSchedule
	_ = json.Unmarshal(createRec.Body.Bytes(), &sched)
	if len(sched.Members) != 2 || sched.Members[0].UserID != editorAID || sched.Members[1].UserID != editorBID {
		t.Fatalf("unexpected initial members: %+v", sched.Members)
	}

	// Viewer can read schedule, current, and timeline, but gets 403 on mutations.
	for _, p := range []string{
		fmt.Sprintf("/oncall/schedules/%d", sched.ID),
		fmt.Sprintf("/oncall/schedules/%d/current", sched.ID),
		fmt.Sprintf("/oncall/schedules/%d/timeline", sched.ID),
	} {
		rec := doBearerWithBody(t, router, http.MethodGet, p, viewerCToken, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("viewer GET %s = %d body=%s", p, rec.Code, rec.Body.String())
		}
	}
	viewerMut := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/oncall/schedules/%d", sched.ID), viewerCToken, `{"name":"Blocked"}`)
	if viewerMut.Code != http.StatusForbidden {
		t.Fatalf("viewer PATCH = %d, want 403", viewerMut.Code)
	}

	// Out-of-scope user gets 404 on schedule read/write/current/timeline/override.
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, fmt.Sprintf("/oncall/schedules/%d", sched.ID), ""},
		{http.MethodGet, fmt.Sprintf("/oncall/schedules/%d/current", sched.ID), ""},
		{http.MethodGet, fmt.Sprintf("/oncall/schedules/%d/timeline", sched.ID), ""},
		{http.MethodPatch, fmt.Sprintf("/oncall/schedules/%d", sched.ID), `{"name":"Stolen"}`},
		{http.MethodDelete, fmt.Sprintf("/oncall/schedules/%d", sched.ID), ""},
	} {
		rec := doBearerWithBody(t, router, tc.method, tc.path, outsiderDToken, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("outsider %s %s = %d, want 404; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Versioned member update: changing rotation members schedules cutover at next handoff (never rewrites active shift!).
	curBeforeRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/oncall/schedules/%d/current", sched.ID), editorAToken, "")
	var curBefore model.OncallCurrentResponse
	_ = json.Unmarshal(curBeforeRec.Body.Bytes(), &curBefore)
	if curBefore.OnCall == nil || curBefore.NextHandoffAt == nil {
		t.Fatalf("expected active onCall and nextHandoffAt: %+v", curBefore)
	}

	updRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/oncall/schedules/%d", sched.ID), editorAToken, fmt.Sprintf(`{"memberUserIds":[%d]}`, editorBID))
	if updRec.Code != http.StatusOK {
		t.Fatalf("update rotation members = %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated model.OncallSchedule
	_ = json.Unmarshal(updRec.Body.Bytes(), &updated)
	if len(updated.PendingMembers) != 1 || updated.PendingMembers[0].UserID != editorBID {
		t.Fatalf("expected pending next-handoff version with editorB, got active=%+v pending=%+v", updated.Members, updated.PendingMembers)
	}
	// Active responder RIGHT NOW must be unchanged!
	curAfterRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/oncall/schedules/%d/current", sched.ID), editorAToken, "")
	var curAfter model.OncallCurrentResponse
	_ = json.Unmarshal(curAfterRec.Body.Bytes(), &curAfter)
	if curAfter.OnCall == nil || curAfter.OnCall.UserID != curBefore.OnCall.UserID {
		t.Fatalf("active shift was reassigned immediately! before=%d after=%+v", curBefore.OnCall.UserID, curAfter.OnCall)
	}

	// Half-open UTC override creation, overlap conflict (409), and delete (204).
	ovStart := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	ovEnd := ovStart.Add(2 * time.Hour)
	ovBody := fmt.Sprintf(`{"userId":%d,"startsAt":%q,"endsAt":%q,"reason":"Covering dentist"}`, editorBID, ovStart.Format(time.RFC3339), ovEnd.Format(time.RFC3339))
	ovRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/oncall/schedules/%d/overrides", sched.ID), editorAToken, ovBody)
	if ovRec.Code != http.StatusCreated {
		t.Fatalf("create override = %d body=%s", ovRec.Code, ovRec.Body.String())
	}
	var ov model.OncallOverride
	_ = json.Unmarshal(ovRec.Body.Bytes(), &ov)

	// Overlapping override MUST be rejected with 409 oncall_override_conflict.
	overlapBody := fmt.Sprintf(`{"userId":%d,"startsAt":%q,"endsAt":%q,"reason":"Overlap"}`, editorAID, ovStart.Add(30*time.Minute).Format(time.RFC3339), ovEnd.Add(30*time.Minute).Format(time.RFC3339))
	overlapRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/oncall/schedules/%d/overrides", sched.ID), editorAToken, overlapBody)
	if overlapRec.Code != http.StatusConflict || !strings.Contains(overlapRec.Body.String(), "oncall_override_conflict") {
		t.Fatalf("overlapping override = %d body=%s, want 409 oncall_override_conflict", overlapRec.Code, overlapRec.Body.String())
	}

	// Current responder now reflects the override!
	curOvRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/oncall/schedules/%d/current", sched.ID), editorAToken, "")
	var curOv model.OncallCurrentResponse
	_ = json.Unmarshal(curOvRec.Body.Bytes(), &curOv)
	if curOv.OnCall == nil || curOv.OnCall.UserID != editorBID || curOv.OnCall.Source != model.OncallSourceOverride {
		t.Fatalf("expected override onCall=editorB, got %+v", curOv.OnCall)
	}

	delOvRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/oncall/schedules/%d/overrides/%d", sched.ID, ov.ID), editorAToken, "")
	if delOvRec.Code != http.StatusNoContent {
		t.Fatalf("delete override = %d body=%s", delOvRec.Code, delOvRec.Body.String())
	}
}

func TestWave2EscalationPolicyAutoAttachEligibilityTickerAndOutbox(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "w2_escalate", true)
	// Stop background workers so we drive EscalationTicker + OutboxWorker deterministically.
	parts.EscalationTicker.Close()
	parts.OutboxWorker.Close()

	// Create team scoped to Staging (env=2) + fallback webhook.
	var stagingEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE slug = 'staging' LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"payments-sre","name":"Payments SRE"}`)
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create team = %d body=%s", teamRec.Code, teamRec.Body.String())
	}
	var team model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)

	scopeRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", team.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d}]}`, stagingEnvID))
	if scopeRec.Code != http.StatusOK {
		t.Fatalf("set team scopes = %d body=%s", scopeRec.Code, scopeRec.Body.String())
	}

	inactiveUserID := insertAuthzTestUser(t, db, "w2-esc-inactive@example.com", "editor")
	activeEligibleID := insertAuthzTestUser(t, db, "w2-esc-active@example.com", "editor")
	for _, uid := range []uint64{inactiveUserID, activeEligibleID} {
		rec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", team.ID, uid), adminToken, `{"role":"member"}`)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("add member %d = %d body=%s", uid, rec.Code, rec.Body.String())
		}
	}

	// Create on-call schedule containing inactiveUserID, then deactivate inactiveUserID to prove live page-time filtering ([W2-P0-4]).
	schedRec := doBearerWithBody(t, router, http.MethodPost, "/oncall/schedules", adminToken, fmt.Sprintf(
		`{"teamId":%d,"name":"Tier1","timezone":"UTC","rotationStartDate":"2026-01-01","handoffTime":"00:00","shiftLengthDays":7,"memberUserIds":[%d]}`,
		team.ID, inactiveUserID,
	))
	if schedRec.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d body=%s", schedRec.Code, schedRec.Body.String())
	}
	var sched model.OncallSchedule
	_ = json.Unmarshal(schedRec.Body.Bytes(), &sched)
	if _, err := db.Exec(`UPDATE users SET is_active = 0 WHERE id = ?`, inactiveUserID); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}

	// Capture outbound webhook deliveries.
	var (
		mu       sync.Mutex
		received []string
	)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	whRec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks", adminToken, fmt.Sprintf(
		`{"name":"Payments Fallback","url":%q,"signingSecret":"0123456789abcdef0123456789abcdef","eventTypes":["incident.escalated"],"payloadFormat":"controlhub","teamId":%d,"isActive":true}`,
		whSrv.URL, team.ID,
	))
	if whRec.Code != http.StatusCreated {
		t.Fatalf("create webhook = %d body=%s", whRec.Code, whRec.Body.String())
	}
	var wh model.GovernanceWebhook
	_ = json.Unmarshal(whRec.Body.Bytes(), &wh)

	// Default escalation policy: step 1 = schedule (only inactive user -> 0 eligible -> MUST fall through immediately to step 2 activeEligibleID!).
	polRec := doBearerWithBody(t, router, http.MethodPost, "/escalation-policies", adminToken, fmt.Sprintf(
		`{"teamId":%d,"name":"Payments Default","repeatCount":1,"isDefault":true,"fallbackWebhookId":%d,"steps":[{"stepOrder":1,"delayMinutes":0,"targetType":"oncall_schedule","targetId":%d},{"stepOrder":2,"delayMinutes":5,"targetType":"user","targetId":%d}]}`,
		team.ID, wh.ID, sched.ID, activeEligibleID,
	))
	if polRec.Code != http.StatusCreated {
		t.Fatalf("create policy = %d body=%s", polRec.Code, polRec.Body.String())
	}
	var pol model.EscalationPolicy
	_ = json.Unmarshal(polRec.Body.Bytes(), &pol)

	// Schedule referenced by policy cannot be deleted (409 oncall_schedule_in_use).
	delSchedRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/oncall/schedules/%d", sched.ID), adminToken, "")
	if delSchedRec.Code != http.StatusConflict || !strings.Contains(delSchedRec.Body.String(), "oncall_schedule_in_use") {
		t.Fatalf("delete in-use schedule = %d body=%s, want 409 oncall_schedule_in_use", delSchedRec.Code, delSchedRec.Body.String())
	}

	// Manual incident auto-attaches the default escalation policy in the same tx!
	incRec := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(
		`{"title":"Checkout latency spike","severity":"p1","environmentId":%d,"owningTeamId":%d}`,
		stagingEnvID, team.ID,
	))
	if incRec.Code != http.StatusCreated {
		t.Fatalf("create incident = %d body=%s", incRec.Code, incRec.Body.String())
	}
	var inc model.Incident
	_ = json.Unmarshal(incRec.Body.Bytes(), &inc)

	// Run one synchronous EscalationTicker tick.
	ticker := service.NewEscalationTicker(mysql.NewEscalationRepository(db), service.EscalationTickerOptions{})
	processed, err := ticker.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("ProcessOnce: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed escalations = %d, want 1", processed)
	}

	// Verify incident timeline recorded fall-through to step 2 (activeEligibleID) and outbox enqueued incident.escalated.
	detRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", inc.ID), adminToken, "")
	var det model.IncidentDetail
	_ = json.Unmarshal(detRec.Body.Bytes(), &det)
	foundEscalated := false
	for _, ev := range det.Timeline {
		if ev.EventType == model.IncidentTimelineEscalated && strings.Contains(ev.Message, "step 2") {
			foundEscalated = true
		}
	}
	if !foundEscalated {
		t.Fatalf("expected escalated timeline event falling through to step 2, got %+v", det.Timeline)
	}

	// Drain outbox (per-aggregate FIFO: first incident.triggered, then incident.escalated)
	// and prove allowlist-only payload (ZERO raw email addresses!).
	whRepo := mysql.NewWebhookRepository(db)
	whCipher, _ := webhook.NewSecretCipher(authzIntegrationSecret)
	dispatcher := webhook.NewDispatcher(whRepo, whCipher, webhook.DispatcherOptions{AllowPrivate: true})
	defer dispatcher.Close()
	worker := outbox.NewWorker(mysql.NewOutboxRepository(db), whRepo, dispatcher, outbox.WorkerOptions{ReplicaID: "w2-test"})
	for i := 0; i < 3; i++ {
		if _, err := worker.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("outbox ProcessOnce %d: %v", i, err)
		}
	}

	mu.Lock()
	payloads := append([]string(nil), received...)
	mu.Unlock()
	if len(payloads) == 0 {
		t.Fatal("expected incident.escalated webhook delivery")
	}
	for _, p := range payloads {
		if strings.Contains(p, "@example.com") {
			t.Fatalf("outbox escalation payload leaked raw email address: %s", p)
		}
	}

	// Ack disables escalation state; Reopen resets it!
	ackRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/acknowledge", inc.ID), adminToken, `{"note":"on it"}`)
	if ackRec.Code != http.StatusOK {
		t.Fatalf("ack incident = %d body=%s", ackRec.Code, ackRec.Body.String())
	}
	var activeAfterAck int
	if err := db.QueryRow(`SELECT active FROM incident_escalation_state WHERE incident_id = ?`, inc.ID).Scan(&activeAfterAck); err != nil {
		t.Fatalf("read escalation state after ack: %v", err)
	}
	if activeAfterAck != 0 {
		t.Fatalf("escalation state active after ack = %d, want 0", activeAfterAck)
	}

	// Resolve then reopen -> escalation state must reset active=1.
	_ = doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/resolve", inc.ID), adminToken, `{"note":"done"}`)
	reopenRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/reopen", inc.ID), adminToken, `{"note":"regressed"}`)
	if reopenRec.Code != http.StatusOK {
		t.Fatalf("reopen incident = %d body=%s", reopenRec.Code, reopenRec.Body.String())
	}
	var activeAfterReopen int
	if err := db.QueryRow(`SELECT active FROM incident_escalation_state WHERE incident_id = ?`, inc.ID).Scan(&activeAfterReopen); err != nil {
		t.Fatalf("read escalation state after reopen: %v", err)
	}
	if activeAfterReopen != 1 {
		t.Fatalf("escalation state active after reopen = %d, want 1", activeAfterReopen)
	}

	// Escalation policy referenced by incident_escalation_state cannot be deleted (409 escalation_policy_in_use).
	delPolRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/escalation-policies/%d", pol.ID), adminToken, "")
	if delPolRec.Code != http.StatusConflict || !strings.Contains(delPolRec.Body.String(), "escalation_policy_in_use") {
		t.Fatalf("delete in-use policy = %d body=%s, want 409 escalation_policy_in_use", delPolRec.Code, delPolRec.Body.String())
	}
}

func TestWave2TopologyBlastRadiusDirectionsAndScopeRedaction(t *testing.T) {
	db, router, _, adminToken := setupAlertsIncidentsTestServer(t, "w2_blast", false)

	var prodEnvID, stagingEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE slug = 'prod' LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM environments WHERE slug = 'staging' LIMIT 1`).Scan(&stagingEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	createRes := func(rt, name string, envID uint64) uint64 {
		profileJSON := `{"systemName":"br-sys"}`
		subtype := "api"
		switch rt {
		case "database_instance":
			subtype = "mysql"
			profileJSON = fmt.Sprintf(`{"engine":"mysql","host":"10.20.0.1","port":3306,"role":"primary"}`)
		case "control_plane_component":
			subtype = "orchestrator"
			profileJSON = `{"componentSubtype":"orchestrator","endpoint":"http://10.20.0.5:3000","role":"active"}`
		}
		rec := doBearerWithBody(t, router, http.MethodPost, "/resources", adminToken, fmt.Sprintf(
			`{"resourceType":%q,"resourceSubtype":%q,"name":%q,"displayName":%q,"environmentId":%d,"ownerId":%d,"lifecycleStatus":"running","healthStatus":"healthy","profile":%s}`,
			rt, subtype, name, name, envID, ownerID, profileJSON,
		))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create resource %s = %d body=%s", name, rec.Code, rec.Body.String())
		}
		var r model.Resource
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		return r.ID
	}

	dbPrimary := createRes("database_instance", "br-db-primary", stagingEnvID)
	dbReplica := createRes("database_instance", "br-db-replica", stagingEnvID)
	stagingSvc := createRes("service", "br-staging-svc", stagingEnvID)
	prodSvc := createRes("service", "br-prod-secret-svc", prodEnvID)
	orch := createRes("control_plane_component", "br-orchestrator", stagingEnvID)

	// stagingSvc depends_on dbPrimary (reverse -> hard)
	// prodSvc depends_on dbPrimary (reverse -> hard, cross-env for scope test!)
	// dbPrimary replicates_to dbReplica (forward -> degraded)
	// orch manages dbPrimary (forward -> risk, MUST NOT re-propagate hard to stagingSvc!)
	insertRel := func(from, to uint64, relType string) {
		if _, err := db.Exec(`INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type) VALUES (?, ?, ?)`, from, to, relType); err != nil {
			t.Fatalf("insert relation %s: %v", relType, err)
		}
	}
	insertRel(stagingSvc, dbPrimary, "depends_on")
	insertRel(prodSvc, dbPrimary, "depends_on")
	insertRel(dbPrimary, dbReplica, "replicates_to")
	insertRel(orch, dbPrimary, "manages")

	// 1. Admin blast radius from dbPrimary sees stagingSvc (hard), prodSvc (hard), dbReplica (degraded).
	adminRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius?depth=4", dbPrimary), adminToken, "")
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin blast-radius = %d body=%s", adminRec.Code, adminRec.Body.String())
	}
	var adminResp model.BlastRadiusResponse
	_ = json.Unmarshal(adminRec.Body.Bytes(), &adminResp)
	if len(adminResp.ImpactedServices) != 2 || adminResp.HighestTier == nil || *adminResp.HighestTier != "production" {
		t.Fatalf("admin blast-radius unexpected summary: %+v", adminResp)
	}

	// 2. Admin blast radius from orch: manages -> risk on dbPrimary, MUST NOT propagate hard to stagingSvc/prodSvc ([W2-P0-6]).
	orchRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius?depth=4", orch), adminToken, "")
	var orchResp model.BlastRadiusResponse
	_ = json.Unmarshal(orchRec.Body.Bytes(), &orchResp)
	if len(orchResp.ImpactedServices) != 0 {
		t.Fatalf("orchestrator manages (risk) MUST NOT propagate hard outage to services; got %+v", orchResp.ImpactedServices)
	}

	// 3. Scoped user (staging ONLY) querying dbPrimary MUST redact prodSvc to minimal stub and NOT leak name/tier ([W2-P0-7]).
	teamRec := doBearerWithBody(t, router, http.MethodPost, "/admin/teams", adminToken, `{"slug":"staging-team","name":"Staging Team"}`)
	var stTeam model.AdminTeam
	_ = json.Unmarshal(teamRec.Body.Bytes(), &stTeam)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", stTeam.ID), adminToken, fmt.Sprintf(`{"scopes":[{"environmentId":%d}]}`, stagingEnvID))

	scopedID := insertAuthzTestUser(t, db, "w2-br-scoped@example.com", "viewer")
	_, _ = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedID)
	_ = doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", stTeam.ID, scopedID), adminToken, `{"role":"member"}`)
	scopedToken := mustLogin(t, router, "w2-br-scoped@example.com", "secret123")

	scopedRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius?depth=4", dbPrimary), scopedToken, "")
	if scopedRec.Code != http.StatusOK {
		t.Fatalf("scoped blast-radius = %d body=%s", scopedRec.Code, scopedRec.Body.String())
	}
	if strings.Contains(scopedRec.Body.String(), "br-prod-secret-svc") {
		t.Fatalf("scoped blast-radius leaked restricted resource name: %s", scopedRec.Body.String())
	}
	var scopedResp model.BlastRadiusResponse
	_ = json.Unmarshal(scopedRec.Body.Bytes(), &scopedResp)
	if !scopedResp.ScopeTruncated || scopedResp.RestrictedImpactedCount < 1 {
		t.Fatalf("expected scopeTruncated=true & restrictedImpactedCount>=1, got %+v", scopedResp)
	}
	if scopedResp.HighestTier == nil || *scopedResp.HighestTier != "staging" {
		t.Fatalf("scoped highestTier = %v, want staging (never production from restricted node!)", scopedResp.HighestTier)
	}
	if len(scopedResp.ImpactedServices) != 1 || scopedResp.ImpactedServices[0].ID != stagingSvc {
		t.Fatalf("scoped impactedServices = %+v, want only stagingSvc", scopedResp.ImpactedServices)
	}

	// Out-of-scope root returns 404.
	oosRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/blast-radius", prodSvc), scopedToken, "")
	if oosRec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope blast-radius root = %d, want 404", oosRec.Code)
	}
}

func TestWave2ProbeConfigAPIAndWave1AuditFollowUps(t *testing.T) {
	db, router, parts, adminToken := setupAlertsIncidentsTestServer(t, "w2_probes_w1fu", false)
	parts.EscalationTicker.Close()
	parts.OutboxWorker.Close()

	var resID uint64
	if err := db.QueryRow(`SELECT id FROM resources WHERE archived_at IS NULL ORDER BY id ASC LIMIT 1`).Scan(&resID); err != nil {
		t.Fatalf("find seed resource: %v", err)
	}

	// 1. Probe Config CRUD + admin-only enforcement + audit.
	editorID := insertAuthzTestUser(t, db, "w2-probe-editor@example.com", "editor")
	_ = editorID
	editorToken := mustLogin(t, router, "w2-probe-editor@example.com", "secret123")

	// Non-admin PUT forbidden.
	forbRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/probe-config", resID), editorToken, `{"protocol":"https","port":8443,"path":"/healthz","expectedStatus":200}`)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("editor PUT probe-config = %d, want 403", forbRec.Code)
	}
	// Admin PUT succeeds with atomic audit.
	putRec := doBearerWithBody(t, router, http.MethodPut, fmt.Sprintf("/resources/%d/probe-config", resID), adminToken, `{"protocol":"https","port":8443,"path":"/healthz","expectedStatus":200,"tlsServerName":"api.internal.example","enabled":true}`)
	if putRec.Code != http.StatusOK {
		t.Fatalf("admin PUT probe-config = %d body=%s", putRec.Code, putRec.Body.String())
	}
	// Editor GET & batch list succeed.
	getRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/probe-config", resID), editorToken, "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("editor GET probe-config = %d body=%s", getRec.Code, getRec.Body.String())
	}
	listRec := doBearerWithBody(t, router, http.MethodGet, "/resource-probe-configs?enabledOnly=true", editorToken, "")
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"protocol":"https"`) {
		t.Fatalf("GET /resource-probe-configs = %d body=%s", listRec.Code, listRec.Body.String())
	}
	var auditCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'resource.probe_config.upserted' AND target_resource_id = ?`, resID).Scan(&auditCount)
	if auditCount != 1 {
		t.Fatalf("expected 1 resource.probe_config.upserted audit row, got %d", auditCount)
	}
	// Admin DELETE removes config and records audit; subsequent GET returns 404 probe_config_not_found.
	delRec := doBearerWithBody(t, router, http.MethodDelete, fmt.Sprintf("/resources/%d/probe-config", resID), adminToken, "")
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE probe-config = %d body=%s", delRec.Code, delRec.Body.String())
	}
	missingRec := doBearerWithBody(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/probe-config", resID), editorToken, "")
	if missingRec.Code != http.StatusNotFound || !strings.Contains(missingRec.Body.String(), "probe_config_not_found") {
		t.Fatalf("GET deleted probe-config = %d body=%s, want 404 probe_config_not_found", missingRec.Code, missingRec.Body.String())
	}

	// 2. Wave 1 audit follow-up: suppressed alert dedupe (1 row, fired_count=2) + priority escalation on attach (p3 -> p1).
	intRec := doBearerWithBody(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, `{"name":"Wave2 Test AM","provider":"alertmanager","maxPriority":"P1","hmacEnabled":false}`)
	if intRec.Code != http.StatusCreated {
		t.Fatalf("create alert integration = %d body=%s", intRec.Code, intRec.Body.String())
	}
	var createdInt model.AlertIntegrationWithSecret
	_ = json.Unmarshal(intRec.Body.Bytes(), &createdInt)

	// Priority escalation on attach: warning (p3) then critical (p2 on uncorrelated) in the same groupKey.
	p3Payload := []byte(`{"groupKey":"diskfull-group-1","alerts":[{"status":"firing","labels":{"alertname":"DiskFull","severity":"warning","instance":"uncorr-host-99"},"startsAt":"2026-12-11T01:00:00Z"}]}`)
	r1 := doAlertWebhookPost(t, router, createdInt.Integration.IntakePath, createdInt.Secret, "", "", "", "10.1.2.3:1234", p3Payload)
	if r1.Code != http.StatusOK {
		t.Fatalf("ingest p3 = %d body=%s", r1.Code, r1.Body.String())
	}
	p2Payload := []byte(`{"groupKey":"diskfull-group-1","alerts":[{"status":"firing","labels":{"alertname":"DiskFull","severity":"critical","instance":"uncorr-host-99"},"startsAt":"2026-12-11T01:01:00Z"}]}`)
	r2 := doAlertWebhookPost(t, router, createdInt.Integration.IntakePath, createdInt.Secret, "", "", "", "10.1.2.3:1234", p2Payload)
	if r2.Code != http.StatusOK {
		t.Fatalf("ingest p2 = %d body=%s", r2.Code, r2.Body.String())
	}
	var gotSeverity string
	if err := db.QueryRow(`SELECT severity FROM incidents ORDER BY id DESC LIMIT 1`).Scan(&gotSeverity); err != nil {
		t.Fatalf("read escalated incident severity: %v", err)
	}
	if gotSeverity != "p2" {
		t.Fatalf("incident severity after critical attach = %q, want p2 (escalated from p3)", gotSeverity)
	}
	var escTimelineCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE event_type = 'severity_escalated'`).Scan(&escTimelineCount)
	if escTimelineCount != 1 {
		t.Fatalf("expected 1 severity_escalated timeline entry, got %d", escTimelineCount)
	}

	// Suppressed alert dedupe: create silence, send same firing alert twice -> 1 suppressed row with fired_count=2.
	var prodEnvID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE slug = 'prod' LIMIT 1`).Scan(&prodEnvID)
	silRec := doBearerWithBody(t, router, http.MethodPost, "/alert-silences", adminToken, fmt.Sprintf(
		`{"name":"Dedupe Silence","matchers":{"alertname":"NoisyAlert"},"endsAt":%q}`,
		time.Now().UTC().Add(2*time.Hour).Format(time.RFC3339),
	))
	if silRec.Code != http.StatusCreated {
		t.Fatalf("create silence = %d body=%s", silRec.Code, silRec.Body.String())
	}
	noisyPayload := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"NoisyAlert","severity":"warning","instance":"noisy-01"},"startsAt":"2026-12-11T01:05:00Z"}]}`)
	for i := 0; i < 2; i++ {
		sr := doAlertWebhookPost(t, router, createdInt.Integration.IntakePath, createdInt.Secret, "", "", "", "10.1.2.4:1234", noisyPayload)
		if sr.Code != http.StatusOK {
			t.Fatalf("suppressed ingest %d = %d body=%s", i, sr.Code, sr.Body.String())
		}
	}
	var suppressedRows, firedCount int
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(fired_count), 0) FROM alerts WHERE status = 'suppressed' AND title LIKE '%NoisyAlert%'`).Scan(&suppressedRows, &firedCount); err != nil {
		t.Fatalf("query suppressed alerts: %v", err)
	}
	if suppressedRows != 1 || firedCount != 2 {
		t.Fatalf("suppressed alert dedupe: rows=%d fired_count=%d, want 1 and 2", suppressedRows, firedCount)
	}
}
