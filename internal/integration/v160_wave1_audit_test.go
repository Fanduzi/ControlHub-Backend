//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

// TestV160Wave1Audit_TLSScopeTransferNoLeakAndReopenConflict verifies:
//   - Astra P1-1: Transferring & renaming a prod resource between P3 and P2 TLS sweeps
//     never leaks the new team's display name into the prior team's incident detail/timeline,
//     and creates a dedicated scoped P2 incident + escalation for the new owning team.
//   - Astra P1-4: Reopening an older resolved TLS incident while a newer open incident
//     exists for the same scoped group is blocked with 409 (ErrIncidentInvalidTransition)
//     by uk_incidents_open_internal_group, both sequentially and concurrently against sweeps.
func TestV160Wave1Audit_TLSScopeTransferNoLeakAndReopenConflict(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_tls_inc")
	cfg := config.Config{
		JWTSecret: "v160-audit-tls-inc-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	adminID := insertAuthzTestUser(t, db, "v160-aud1-admin@example.com", "admin")
	editorAID := insertAuthzTestUser(t, db, "v160-aud1-editor-a@example.com", "editor")
	editorBID := insertAuthzTestUser(t, db, "v160-aud1-editor-b@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, editorAID, editorBID); err != nil {
		t.Fatalf("set scoped mode: %v", err)
	}

	var prodEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}

	resOwnA, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Audit TLS Owner A', 'audit-tls-owner-a@internal')`)
	if err != nil {
		t.Fatalf("insert owner A: %v", err)
	}
	ownerAID64, _ := resOwnA.LastInsertId()
	ownerAID := uint64(ownerAID64)
	resOwnB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Audit TLS Owner B', 'audit-tls-owner-b@internal')`)
	if err != nil {
		t.Fatalf("insert owner B: %v", err)
	}
	ownerBID64, _ := resOwnB.LastInsertId()
	ownerBID := uint64(ownerBID64)

	resTeamA, err := db.Exec(`INSERT INTO teams (slug, name, owner_id) VALUES ('audit-tls-team-a', 'Audit TLS Team A', ?)`, ownerAID)
	if err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	teamAID64, _ := resTeamA.LastInsertId()
	teamAID := uint64(teamAID64)
	resTeamB, err := db.Exec(`INSERT INTO teams (slug, name, owner_id) VALUES ('audit-tls-team-b', 'Audit TLS Team B', ?)`, ownerBID)
	if err != nil {
		t.Fatalf("insert team B: %v", err)
	}
	teamBID64, _ := resTeamB.LastInsertId()
	teamBID := uint64(teamBID64)

	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role) VALUES (?, ?, 'member'), (?, ?, 'member')`,
		teamAID, editorAID, teamBID, editorBID); err != nil {
		t.Fatalf("seed team_members: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, ?), (?, ?, ?)`,
		teamAID, prodEnvID, ownerAID, teamBID, prodEnvID, ownerBID); err != nil {
		t.Fatalf("seed team_scopes: %v", err)
	}

	// Default escalation policies for both Team A and Team B so escalation assignment is verifiable.
	for _, tc := range []struct {
		teamID uint64
		name   string
	}{
		{teamAID, "Team A Default Esc"},
		{teamBID, "Team B Default Esc"},
	} {
		epRes, err := db.Exec(`INSERT INTO escalation_policies (team_id, name, is_default, created_by) VALUES (?, ?, 1, ?)`,
			tc.teamID, tc.name, adminID)
		if err != nil {
			t.Fatalf("seed escalation policy %s: %v", tc.name, err)
		}
		epID, _ := epRes.LastInsertId()
		if _, err := db.Exec(`INSERT INTO escalation_steps (policy_id, step_order, delay_minutes, target_type, target_id) VALUES (?, 1, 5, 'user', ?)`,
			epID, adminID); err != nil {
			t.Fatalf("seed escalation step: %v", err)
		}
	}

	// Seed prod resource owned by Team A with 5d expiring cert -> Sweep 1 creates Team A P3 incident.
	svcRes, err := db.Exec(`
		INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
		VALUES ('team-a-gateway-prod', 'Team A Legacy Gateway', 'service', 'api', ?, ?, 'active', 'manual', JSON_OBJECT())
	`, prodEnvID, ownerAID)
	if err != nil {
		t.Fatalf("insert prod svc: %v", err)
	}
	resID64, _ := svcRes.LastInsertId()
	resID := uint64(resID64)

	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES (?, 'gw.prod.example', 443, 'gw.prod.example', 'gw.prod.example', 'Test CA', 'aa', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, resID, strings.Repeat("a", 64), now.Add(-10*24*time.Hour), now.Add(5*24*time.Hour), now, now); err != nil {
		t.Fatalf("seed tls cert: %v", err)
	}

	expiryRepo := mysql.NewExpiryRadarRepository(db)
	expirySvc := service.NewExpiryRadarService(expiryRepo, nil)
	sweepCfg := model.ExpiryRadarSweepJobConfig{HorizonDays: 30, AutoCreateProdTLSIncidents: true}

	s1, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil || s1.IncidentsCreated != 1 {
		t.Fatalf("sweep 1 = (%+v, %v), want IncidentsCreated=1", s1, err)
	}
	var teamAIncID uint64
	if err := db.QueryRow(`SELECT id FROM incidents WHERE resource_id = ? AND owning_team_id = ?`, resID, teamAID).Scan(&teamAIncID); err != nil {
		t.Fatalf("lookup team A incident: %v", err)
	}

	// Transfer resource to Team B and rename it to a sensitive Team B name, then expire cert.
	const secretTeamBName = "Team B Secret Checkout Vault"
	if _, err := db.Exec(`UPDATE resources SET owner_id = ?, display_name = ? WHERE id = ?`, ownerBID, secretTeamBName, resID); err != nil {
		t.Fatalf("transfer & rename resource: %v", err)
	}
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ? WHERE resource_id = ?`, now.Add(-2*time.Hour), resID); err != nil {
		t.Fatalf("expire cert: %v", err)
	}

	s2, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil {
		t.Fatalf("sweep 2 after ownership transfer: %v", err)
	}
	if s2.IncidentsCreated != 1 || s2.IncidentsUpgraded != 0 {
		t.Fatalf("expected dedicated Team B P2 incident created (not Team A upgraded), got %+v", s2)
	}

	// Team A's full incident detail & timeline MUST NOT contain Team B's new display name!
	editorAToken := mustLogin(t, router, "v160-aud1-editor-a@example.com", "secret123")
	recA := doBearer(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", teamAIncID), editorAToken)
	if recA.Code != http.StatusOK {
		t.Fatalf("editor A GET Team A incident failed: %d body=%s", recA.Code, recA.Body.String())
	}
	if strings.Contains(recA.Body.String(), secretTeamBName) {
		t.Fatalf("SCOPE LEAK: Team A incident detail/timeline contains Team B's renamed resource %q: %s", secretTeamBName, recA.Body.String())
	}

	// Verify Team B got its own P2 incident with Team B's escalation policy!
	var teamBIncID uint64
	var teamBSev string
	var teamBEscTeamID uint64
	if err := db.QueryRow(`
		SELECT i.id, i.severity, ep.team_id
		FROM incidents i
		JOIN incident_escalation_state ies ON ies.incident_id = i.id
		JOIN escalation_policies ep ON ep.id = ies.policy_id
		WHERE i.resource_id = ? AND i.owning_team_id = ?
	`, resID, teamBID).Scan(&teamBIncID, &teamBSev, &teamBEscTeamID); err != nil {
		t.Fatalf("lookup Team B incident & escalation: %v", err)
	}
	if teamBSev != "p2" || teamBEscTeamID != teamBID {
		t.Fatalf("Team B incident sev=%q escTeam=%d, want p2 & team=%d", teamBSev, teamBEscTeamID, teamBID)
	}

	// --- Astra P1-4: Single-open-incident guarantee across resolve + sweep + reopen ---
	adminToken := mustLogin(t, router, "v160-aud1-admin@example.com", "secret123")
	// Resolve Team B's incident A (teamBIncID).
	resolveRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/resolve", teamBIncID), adminToken, `{"note":"resolved A"}`)
	if resolveRec.Code != http.StatusOK {
		t.Fatalf("resolve incident A failed: %d body=%s", resolveRec.Code, resolveRec.Body.String())
	}
	// Sweep creates fresh open incident B for Team B.
	s3, err := expirySvc.RunSweep(context.Background(), sweepCfg)
	if err != nil || s3.IncidentsCreated != 1 {
		t.Fatalf("sweep after resolve = (%+v, %v), want IncidentsCreated=1", s3, err)
	}
	var teamBIncBID uint64
	if err := db.QueryRow(`SELECT id FROM incidents WHERE resource_id = ? AND owning_team_id = ? AND status <> 'resolved'`, resID, teamBID).Scan(&teamBIncBID); err != nil {
		t.Fatalf("lookup incident B: %v", err)
	}
	if teamBIncBID == teamBIncID {
		t.Fatalf("expected new incident B != %d", teamBIncID)
	}

	// Attempting to reopen A while B is open MUST fail with 409 incident_invalid_transition!
	reopenRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/reopen", teamBIncID), adminToken, `{"note":"stale reopen"}`)
	if reopenRec.Code != http.StatusConflict {
		t.Fatalf("reopen resolved incident A while B is open = %d, want 409; body=%s", reopenRec.Code, reopenRec.Body.String())
	}
	var openTeamBCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE resource_id = ? AND owning_team_id = ? AND status <> 'resolved'`, resID, teamBID).Scan(&openTeamBCount); err != nil {
		t.Fatalf("count open Team B incidents: %v", err)
	}
	if openTeamBCount != 1 {
		t.Fatalf("expected exactly 1 open Team B incident after blocked reopen, got %d", openTeamBCount)
	}

	// Concurrent reopen vs sweep race: resolve B, then race reopen(B) against RunSweep!
	resolveBRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/resolve", teamBIncBID), adminToken, `{"note":"resolved B"}`)
	if resolveBRec.Code != http.StatusOK {
		t.Fatalf("resolve incident B failed: %d body=%s", resolveBRec.Code, resolveBRec.Body.String())
	}
	incRepo := mysql.NewIncidentRepository(db)
	var (
		wg        sync.WaitGroup
		reopenErr error
		sweepErr  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, reopenErr = incRepo.TransitionIncidentWithAudit(context.Background(), adminID, teamBIncBID, model.IncidentStatusTriggered, "race reopen", time.Now().UTC())
	}()
	go func() {
		defer wg.Done()
		_, sweepErr = expirySvc.RunSweep(context.Background(), sweepCfg)
	}()
	wg.Wait()

	if sweepErr != nil {
		t.Fatalf("concurrent sweep returned unexpected error: %v", sweepErr)
	}
	if reopenErr != nil && !errors.Is(reopenErr, service.ErrIncidentInvalidTransition) {
		t.Fatalf("concurrent reopen returned unexpected error (want nil or ErrIncidentInvalidTransition): %v", reopenErr)
	}

	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE resource_id = ? AND owning_team_id = ? AND status <> 'resolved'`, resID, teamBID).Scan(&openTeamBCount); err != nil {
		t.Fatalf("count open Team B incidents after race: %v", err)
	}
	if openTeamBCount != 1 {
		t.Fatalf("expected strictly 1 open Team B incident after concurrent reopen vs sweep, got %d", openTeamBCount)
	}
}

// TestV160Wave1Audit_WriteAuthAfterResourceScopeRevocation verifies Astra P1-2:
// A team editor who creates a non-prod scheduled job and later loses their last
// resource scope rule (while still remaining a team member) MUST be denied on
// PATCH, DELETE, and POST /trigger with zero mutation and zero manual run.
func TestV160Wave1Audit_WriteAuthAfterResourceScopeRevocation(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_write_auth")
	cfg := config.Config{
		JWTSecret: "v160-audit-write-auth-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	editorID := insertAuthzTestUser(t, db, "v160-aud2-editor@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, editorID); err != nil {
		t.Fatalf("set scoped mode: %v", err)
	}
	var stagingEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}
	resOwn, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('Audit Scope Owner', 'audit-scope-owner@internal')`)
	if err != nil {
		t.Fatalf("insert owner: %v", err)
	}
	ownerID64, _ := resOwn.LastInsertId()
	ownerID := uint64(ownerID64)
	resTeam, err := db.Exec(`INSERT INTO teams (slug, name, owner_id) VALUES ('audit-scope-team', 'Audit Scope Team', ?)`, ownerID)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID64, _ := resTeam.LastInsertId()
	teamID := uint64(teamID64)

	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role) VALUES (?, ?, 'member')`, teamID, editorID); err != nil {
		t.Fatalf("seed team member: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, ?)`, teamID, stagingEnvID, ownerID); err != nil {
		t.Fatalf("seed team scope: %v", err)
	}

	editorToken := mustLogin(t, router, "v160-aud2-editor@example.com", "secret123")
	createRec := doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", editorToken, fmt.Sprintf(`{
		"name": "Editor Non-Prod Probe",
		"jobKind": "active_health_probe",
		"cronExpr": "*/5 * * * *",
		"timezone": "UTC",
		"scopeEnvironmentId": %d,
		"scopeOwnerId": %d,
		"owningTeamId": %d,
		"configJson": {"timeoutSeconds": 3, "maxTargets": 10}
	}`, stagingEnvID, ownerID, teamID))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("editor create non-prod job failed: %d body=%s", createRec.Code, createRec.Body.String())
	}
	var job model.ScheduledJob
	if err := json.Unmarshal(createRec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}

	// Revoke the team's last resource scope rule while keeping editor on the team!
	if _, err := db.Exec(`DELETE FROM team_scopes WHERE team_id = ?`, teamID); err != nil {
		t.Fatalf("delete team_scopes: %v", err)
	}

	// PATCH, POST /trigger, and DELETE MUST all be denied (403 forbidden) with zero mutation!
	patchRec := doBearerWithBody(t, router, http.MethodPatch, fmt.Sprintf("/ops/schedules/%d", job.ID), editorToken,
		fmt.Sprintf(`{"version":%d,"name":"Hijacked Name"}`, job.Version))
	if patchRec.Code != http.StatusForbidden {
		t.Fatalf("PATCH after scope revocation = %d, want 403; body=%s", patchRec.Code, patchRec.Body.String())
	}
	trigRec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/ops/schedules/%d/trigger", job.ID), editorToken)
	if trigRec.Code != http.StatusForbidden {
		t.Fatalf("POST /trigger after scope revocation = %d, want 403; body=%s", trigRec.Code, trigRec.Body.String())
	}
	delRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/ops/schedules/%d", job.ID), editorToken)
	if delRec.Code != http.StatusForbidden {
		t.Fatalf("DELETE after scope revocation = %d, want 403; body=%s", delRec.Code, delRec.Body.String())
	}

	// Verify zero mutation, zero pending trigger, and job still intact.
	var storedName string
	var pendingTrig sql.NullInt64
	if err := db.QueryRow(`SELECT name, pending_trigger_by_user_id FROM ops_scheduled_jobs WHERE id = ?`, job.ID).Scan(&storedName, &pendingTrig); err != nil {
		t.Fatalf("verify job untouched: %v", err)
	}
	if storedName != "Editor Non-Prod Probe" || pendingTrig.Valid {
		t.Fatalf("job mutated after denied writes: name=%q pendingTrig=%+v", storedName, pendingTrig)
	}
}

// TestV160Wave1Audit_StaleDiscoveryBarrierRenewalRevokeArchive verifies Astra P1-3:
// If a TLS cert is renewed, a machine credential is revoked, or a resource is
// archived AFTER candidate discovery and BEFORE per-item dispatch TX runs,
// ProcessSweepCandidate aborts cleanly with zero ledger row, zero outbox event,
// and zero incident.
func TestV160Wave1Audit_StaleDiscoveryBarrierRenewalRevokeArchive(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_stale_barrier")
	adminID := insertAuthzTestUser(t, db, "v160-aud3-admin@example.com", "admin")

	var prodEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	res1, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('renewed-cert-svc', 'Renewed Cert Svc', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, prodEnvID)
	if err != nil {
		t.Fatalf("insert res1: %v", err)
	}
	res1ID64, _ := res1.LastInsertId()
	res1ID := uint64(res1ID64)
	res2, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('archived-cert-svc', 'Archived Cert Svc', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, prodEnvID)
	if err != nil {
		t.Fatalf("insert res2: %v", err)
	}
	res2ID64, _ := res2.LastInsertId()
	res2ID := uint64(res2ID64)

	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES
			(?, 'r1.example.com', 443, 'r1.example.com', 'r1.example.com', 'CA', '01', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?),
			(?, 'r2.example.com', 443, 'r2.example.com', 'r2.example.com', 'CA', '02', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, res1ID, strings.Repeat("1", 64), now.Add(-10*24*time.Hour), now.Add(-1*time.Hour), now, now,
		res2ID, strings.Repeat("2", 64), now.Add(-10*24*time.Hour), now.Add(-1*time.Hour), now, now); err != nil {
		t.Fatalf("seed certs: %v", err)
	}

	pRes, _ := db.Exec(`INSERT INTO machine_principals (name, created_by_user_id, created_at) VALUES ('stale-cred-principal', ?, ?)`, adminID, now)
	pID, _ := pRes.LastInsertId()
	cRes, _ := db.Exec(`INSERT INTO machine_principal_credentials (machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at) VALUES (?, 'stalelookup00001', UNHEX(REPEAT('ab', 32)), JSON_ARRAY('inventory:read'), ?, ?, ?)`,
		pID, now.Add(12*time.Hour), adminID, now)
	credID64, _ := cRes.LastInsertId()
	credID := uint64(credID64)

	gRes, _ := db.Exec(`
		INSERT INTO query_access_requests (
			kind, target_resource_id, database_name, requester_user_id, reason,
			requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes,
			approved_at, expires_at, created_at, updated_at
		) VALUES ('target_access', ?, 'orders', ?, 'stale grant', 1440, 'approved', ?, 1440, ?, ?, ?, ?)
	`, res2ID, adminID, adminID, now.Add(-23*time.Hour-30*time.Minute), now.Add(30*time.Minute), now, now)
	grantID64, _ := gRes.LastInsertId()
	grantID := uint64(grantID64)

	repo := mysql.NewExpiryRadarRepository(db)
	// Step 1: Discover candidates BEFORE mutations (barrier!).
	refs, err := repo.ListSweepCandidateIDs(context.Background(), 30, true, now)
	if err != nil {
		t.Fatalf("ListSweepCandidateIDs: %v", err)
	}
	if len(refs) < 4 {
		t.Fatalf("expected >=4 discovered candidates before barrier, got %d", len(refs))
	}

	// Step 2: Commit renewal (res1), archive (res2 -> affects cert + grant), and revocation (cred).
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ?, chain_verified = 1 WHERE resource_id = ?`, now.Add(90*24*time.Hour), res1ID); err != nil {
		t.Fatalf("renew res1 cert: %v", err)
	}
	if _, err := db.Exec(`UPDATE resources SET archived_at = ? WHERE id = ?`, now, res2ID); err != nil {
		t.Fatalf("archive res2: %v", err)
	}
	if _, err := db.Exec(`UPDATE machine_principal_credentials SET revoked_at = ? WHERE id = ?`, now, credID); err != nil {
		t.Fatalf("revoke cred: %v", err)
	}

	// Step 3: Resume dispatch on stale candidate list -> EVERY item must abort cleanly!
	for _, ref := range refs {
		out, err := repo.ProcessSweepCandidate(context.Background(), ref, 30, true, now)
		if err != nil {
			t.Fatalf("ProcessSweepCandidate(%+v): %v", ref, err)
		}
		if out.AlertDispatched || out.IncidentCreated || out.IncidentUpgraded {
			t.Fatalf("stale candidate %+v must not dispatch/create incident, got %+v", ref, out)
		}
		if (ref.ItemID == res1ID || ref.ItemID == res2ID || ref.ItemID == credID || ref.ItemID == grantID) && !out.StaleSkipped {
			t.Fatalf("expected StaleSkipped=true for mutated candidate %+v, got %+v", ref, out)
		}
	}

	// Step 4 (Astra #3): Configured horizonDays=1 must be re-applied under the lock!
	// Discover verified prod cert expiring in 12h with horizonDays=1 -> renew to 6d before
	// ProcessSweepCandidate -> must discard cleanly (0 ledger, 0 outbox, 0 incidents).
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ?, chain_verified = 1 WHERE resource_id = ?`, now.Add(12*time.Hour), res1ID); err != nil {
		t.Fatalf("set 12h expiry on res1: %v", err)
	}
	h1Refs, err := repo.ListSweepCandidateIDs(context.Background(), 1, true, now)
	if err != nil || len(h1Refs) != 1 || h1Refs[0].ItemID != res1ID {
		t.Fatalf("expected 1 horizonDays=1 candidate for res1, got refs=%+v err=%v", h1Refs, err)
	}
	// Renew to 6d (still within 7d bucket, but OUTSIDE configured horizonDays=1!).
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ?, chain_verified = 1 WHERE resource_id = ?`, now.Add(6*24*time.Hour), res1ID); err != nil {
		t.Fatalf("renew res1 to 6d: %v", err)
	}
	h1Out, err := repo.ProcessSweepCandidate(context.Background(), h1Refs[0], 1, true, now)
	if err != nil {
		t.Fatalf("ProcessSweepCandidate(horizonDays=1): %v", err)
	}
	if !h1Out.StaleSkipped || h1Out.AlertDispatched || h1Out.IncidentCreated || h1Out.IncidentUpgraded {
		t.Fatalf("expected 6d renewal to be discarded under horizonDays=1, got %+v", h1Out)
	}

	var ledgerCnt, outboxCnt, incCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM expiry_alert_dispatches`).Scan(&ledgerCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE aggregate_type = 'expiry_radar'`).Scan(&outboxCnt)
	_ = db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE resource_id IN (?, ?)`, res1ID, res2ID).Scan(&incCnt)
	if ledgerCnt != 0 || outboxCnt != 0 || incCnt != 0 {
		t.Fatalf("expected zero ledger/outbox/incidents after stale & horizon barriers, got ledger=%d outbox=%d inc=%d", ledgerCnt, outboxCnt, incCnt)
	}
}

// TestV160Wave1Audit_MonotonicTLSUpsertAndDateTimeBounds verifies Astra P1-5,
// Internal P1-1, and Internal P2-2:
//   - Older out-of-order scans never overwrite newer snapshots.
//   - Transient failure on same endpoint preserves last-known not_after & cert metadata
//     so expiring certs stay visible in Expiry Radar and sweeps.
//   - Endpoint change + failed scan clears unrelated previous cert metadata.
//   - Out-of-range MySQL DATETIME(6) years (<1000 or >9999) are NULL-guarded cleanly.
func TestV160Wave1Audit_MonotonicTLSUpsertAndDateTimeBounds(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_tls_upsert")
	adminID := insertAuthzTestUser(t, db, "v160-aud5-admin@example.com", "admin")
	var prodEnvID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	svcRes, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('tls-mono-svc', 'TLS Mono Svc', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, prodEnvID)
	if err != nil {
		t.Fatalf("insert tls-mono-svc: %v", err)
	}
	resID64, _ := svcRes.LastInsertId()
	resID := uint64(resID64)

	setProbeEndpoint := func(host string, port int) {
		t.Helper()
		if _, err := db.Exec(`
			INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by)
			VALUES (?, 'https', ?, ?, 1, ?)
			ON DUPLICATE KEY UPDATE port = VALUES(port), target_host = VALUES(target_host), enabled = 1
		`, resID, port, host, adminID); err != nil {
			t.Fatalf("set probe endpoint %s:%d: %v", host, port, err)
		}
	}
	setProbeEndpoint("api.example.com", 443)

	probeRepo := mysql.NewSchedulerProbeRepository(db, mysql.NewResourceRepository(db))
	now := time.Now().UTC().Truncate(time.Microsecond)
	t1 := now.Add(-2 * time.Minute)
	t2 := now.Add(-1 * time.Minute)
	t3 := now
	t4 := now.Add(time.Minute)

	nearExpiry := now.Add(48 * time.Hour)
	renewedExpiry := now.Add(60 * 24 * time.Hour)
	nb := now.Add(-24 * time.Hour)

	// 1. Reverse completion order: T2 newer valid scan arrives first, then older T1 arrives late.
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		SubjectCN: "new.example.com", IssuerCN: "CA", SerialHex: "22", FingerprintSHA256: strings.Repeat("2", 64),
		TLSVersion: "TLS 1.3", NotBefore: &nb, NotAfter: &renewedExpiry, ChainVerified: true, ScanStatus: "ok", ScannedAt: t2,
	}); err != nil {
		t.Fatalf("upsert T2: %v", err)
	}
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		SubjectCN: "old.example.com", IssuerCN: "CA", SerialHex: "11", FingerprintSHA256: strings.Repeat("1", 64),
		TLSVersion: "TLS 1.3", NotBefore: &nb, NotAfter: &nearExpiry, ChainVerified: false, ScanStatus: "ok", ScannedAt: t1,
	}); err != nil {
		t.Fatalf("upsert stale T1: %v", err)
	}
	var gotCN string
	var gotNA sql.NullTime
	var gotStatus string
	_ = db.QueryRow(`SELECT subject_cn, not_after, scan_status FROM resource_tls_certificates WHERE resource_id = ?`, resID).Scan(&gotCN, &gotNA, &gotStatus)
	if gotCN != "new.example.com" || !gotNA.Valid || !gotNA.Time.UTC().Equal(renewedExpiry) {
		t.Fatalf("stale T1 overwrote newer T2! got cn=%q not_after=%v", gotCN, gotNA)
	}

	// 2. Near-expiry scan at T3 followed by timeout failure on SAME endpoint at T4 preserves cert metadata.
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		SubjectCN: "expiring.example.com", IssuerCN: "CA", SerialHex: "33", FingerprintSHA256: strings.Repeat("3", 64),
		TLSVersion: "TLS 1.3", NotBefore: &nb, NotAfter: &nearExpiry, ChainVerified: true, ScanStatus: "ok", ScannedAt: t3,
	}); err != nil {
		t.Fatalf("upsert T3: %v", err)
	}
	errMsg := "tls handshake timeout"
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		ScanStatus: "error", LastError: &errMsg, ScannedAt: t4,
	}); err != nil {
		t.Fatalf("upsert T4 timeout: %v", err)
	}
	_ = db.QueryRow(`SELECT subject_cn, not_after, scan_status FROM resource_tls_certificates WHERE resource_id = ?`, resID).Scan(&gotCN, &gotNA, &gotStatus)
	if gotStatus != "error" || gotCN != "expiring.example.com" || !gotNA.Valid || !gotNA.Time.UTC().Equal(nearExpiry) {
		t.Fatalf("transient same-endpoint failure erased metadata! status=%q cn=%q not_after=%v", gotStatus, gotCN, gotNA)
	}
	// Still visible in Expiry Radar!
	expiryRepo := mysql.NewExpiryRadarRepository(db)
	refs, err := expiryRepo.ListSweepCandidateIDs(context.Background(), 30, true, now)
	if err != nil || len(refs) != 1 || refs[0].ItemID != resID {
		t.Fatalf("expected expiring cert still visible in sweep after transient timeout, got refs=%+v err=%v", refs, err)
	}

	// 3. Endpoint changed in probe_config + failed scan for NEW endpoint clears unrelated old metadata.
	t5 := t4.Add(time.Minute)
	setProbeEndpoint("new-host.example.com", 8443)
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "new-host.example.com", Port: 8443, ServerName: "new-host.example.com",
		ScanStatus: "error", LastError: &errMsg, ScannedAt: t5,
	}); err != nil {
		t.Fatalf("upsert T5 changed endpoint failure: %v", err)
	}
	_ = db.QueryRow(`SELECT subject_cn, not_after, scan_status FROM resource_tls_certificates WHERE resource_id = ?`, resID).Scan(&gotCN, &gotNA, &gotStatus)
	if gotStatus != "error" || gotCN != "" || gotNA.Valid {
		t.Fatalf("changed-endpoint failure must clear old metadata, got status=%q cn=%q not_after=%+v", gotStatus, gotCN, gotNA)
	}

	// 4. Astra #5: Delayed scan of superseded endpoint X (with LATER scanned_at) must NEVER
	// overwrite or clear current endpoint Y's committed cert snapshot (both ok and error outcomes)!
	tY := t5.Add(time.Minute)
	tLateXOK := tY.Add(30 * time.Second)
	tLateXErr := tY.Add(60 * time.Second)
	yExpiry := now.Add(45 * 24 * time.Hour)
	setProbeEndpoint("y.example.com", 443)
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "y.example.com", Port: 443, ServerName: "y.example.com",
		SubjectCN: "y.example.com", IssuerCN: "CA", SerialHex: "77", FingerprintSHA256: strings.Repeat("7", 64),
		TLSVersion: "TLS 1.3", NotBefore: &nb, NotAfter: &yExpiry, ChainVerified: true, ScanStatus: "ok", ScannedAt: tY,
	}); err != nil {
		t.Fatalf("commit endpoint Y cert: %v", err)
	}
	// Delayed Job A finishes scanning old endpoint X (both ok and error) AFTER Y committed!
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		SubjectCN: "stale-x.example.com", IssuerCN: "CA", SerialHex: "88", FingerprintSHA256: strings.Repeat("8", 64),
		TLSVersion: "TLS 1.3", NotBefore: &nb, NotAfter: &nearExpiry, ChainVerified: false, ScanStatus: "ok", ScannedAt: tLateXOK,
	}); err != nil {
		t.Fatalf("delayed X ok upsert: %v", err)
	}
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "api.example.com", Port: 443, ServerName: "api.example.com",
		ScanStatus: "error", LastError: &errMsg, ScannedAt: tLateXErr,
	}); err != nil {
		t.Fatalf("delayed X error upsert: %v", err)
	}
	var gotHost string
	_ = db.QueryRow(`SELECT target_host, subject_cn, not_after, scan_status FROM resource_tls_certificates WHERE resource_id = ?`, resID).Scan(&gotHost, &gotCN, &gotNA, &gotStatus)
	if gotHost != "y.example.com" || gotCN != "y.example.com" || gotStatus != "ok" || !gotNA.Valid || !gotNA.Time.UTC().Equal(yExpiry) {
		t.Fatalf("delayed superseded endpoint X corrupted Y's snapshot! host=%q cn=%q status=%q not_after=%v", gotHost, gotCN, gotStatus, gotNA)
	}

	// 5. Out-of-bounds MySQL DATETIME(6) year (year 10000 / year 500) does not trigger Error 1292.
	t6 := tLateXErr.Add(time.Minute)
	setProbeEndpoint("weird.example.com", 443)
	tooOld := time.Date(500, 1, 1, 0, 0, 0, 0, time.UTC)
	tooFar := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
		ResourceID: resID, TargetHost: "weird.example.com", Port: 443, ServerName: "weird.example.com",
		SubjectCN: "weird", NotBefore: &tooOld, NotAfter: &tooFar, ScanStatus: "ok", ScannedAt: t6,
	}); err != nil {
		t.Fatalf("expected out-of-range DATETIME safely NULL-guarded, got err: %v", err)
	}
}

// TestV160Wave1Audit_Rotation201TargetsAnd501ExpiryItemsAndNegativeGrants verifies Astra P1-6:
//   - 201 active probe targets & 201 TLS scan targets rotate fairly across runs (target 201 scanned on run 2).
//   - 500 expired TLS certs + 1 expiring in 1d, AND 500 expired query grants + 1 expiring_1h:
//     API bucket filtering, exact summary totals, and keyset-paginated sweep all include #501!
//   - Negative query-grant visibility fixtures: foreign in-scope grant + own out-of-scope grant
//     are excluded from both items and summary counts for a scoped editor.
func TestV160Wave1Audit_Rotation201TargetsAnd501ExpiryItemsAndNegativeGrants(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_rotation_501")
	adminID := insertAuthzTestUser(t, db, "v160-aud6-admin@example.com", "admin")
	editorAID := insertAuthzTestUser(t, db, "v160-aud6-ed-a@example.com", "editor")
	editorBID := insertAuthzTestUser(t, db, "v160-aud6-ed-b@example.com", "editor")

	var prodEnvID, stgEnvID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)

	// --- Part A: 201 probe & TLS targets fair rotation ---
	probeRepo := mysql.NewSchedulerProbeRepository(db, mysql.NewResourceRepository(db))
	now := time.Now().UTC().Truncate(time.Microsecond)
	targetIDs := make([]uint64, 0, 201)
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin seed 201 tx: %v", err)
	}
	for i := 1; i <= 201; i++ {
		rRes, err := tx.Exec(`
			INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
			VALUES (?, ?, 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())
		`, fmt.Sprintf("rot-svc-%03d", i), fmt.Sprintf("Rot Svc %03d", i), stgEnvID)
		if err != nil {
			t.Fatalf("insert rot svc %d: %v", i, err)
		}
		id64, _ := rRes.LastInsertId()
		id := uint64(id64)
		targetIDs = append(targetIDs, id)
		if _, err := tx.Exec(`
			INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by)
			VALUES (?, 'https', 443, ?, 1, ?)
		`, id, fmt.Sprintf("rot-%03d.example.com", i), adminID); err != nil {
			t.Fatalf("insert probe config %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit 201 targets: %v", err)
	}

	target201 := targetIDs[200]
	batch1, err := probeRepo.ListActiveProbeTargets(context.Background(), false, 200)
	if err != nil || len(batch1) != 200 {
		t.Fatalf("active probe batch 1 len=%d err=%v, want 200", len(batch1), err)
	}
	// Mark batch 1 observed; target 201 has NULL observed_at -> must appear FIRST in batch 2!
	for _, tgt := range batch1 {
		if err := probeRepo.UpsertHealthObservationNoNotify(context.Background(), tgt.Resource.ID, model.HealthObservation{
			Status:     model.HealthStatusHealthy,
			ObservedAt: now,
			Observer:   service.BuiltinSchedulerObserver,
		}); err != nil {
			t.Fatalf("upsert obs %d: %v", tgt.Resource.ID, err)
		}
	}
	batch2, err := probeRepo.ListActiveProbeTargets(context.Background(), false, 200)
	if err != nil || len(batch2) != 200 || batch2[0].Resource.ID != target201 {
		t.Fatalf("active probe batch 2 first id=%d (len=%d err=%v), want target #201 (%d)", batch2[0].Resource.ID, len(batch2), err, target201)
	}

	tlsBatch1, err := probeRepo.ListTLSScanTargets(context.Background(), 200)
	if err != nil || len(tlsBatch1) != 200 {
		t.Fatalf("tls batch 1 len=%d err=%v, want 200", len(tlsBatch1), err)
	}
	for _, tgt := range tlsBatch1 {
		if err := probeRepo.UpsertResourceTLSCertificate(context.Background(), model.ResourceTLSCertificate{
			ResourceID: tgt.ResourceID, TargetHost: tgt.TargetHost, Port: tgt.Port, ServerName: tgt.ServerName,
			ScanStatus: "ok", ScannedAt: now,
		}); err != nil {
			t.Fatalf("upsert tls %d: %v", tgt.ResourceID, err)
		}
	}
	tlsBatch2, err := probeRepo.ListTLSScanTargets(context.Background(), 200)
	if err != nil || len(tlsBatch2) != 200 || tlsBatch2[0].ResourceID != target201 {
		t.Fatalf("tls batch 2 first id=%d (len=%d err=%v), want target #201 (%d)", tlsBatch2[0].ResourceID, len(tlsBatch2), err, target201)
	}

	// --- Part B: 501 TLS items (500 expired + 1 in 1d) & 501 query grants (500 expired + 1 expiring_1h) ---
	// Seed 300 more resources so we have 501 total resources for 501 TLS certs.
	tx2, _ := db.Begin()
	for i := 202; i <= 501; i++ {
		rRes, err := tx2.Exec(`
			INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
			VALUES (?, ?, 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())
		`, fmt.Sprintf("exp-svc-%03d", i), fmt.Sprintf("Exp Svc %03d", i), stgEnvID)
		if err != nil {
			t.Fatalf("insert exp svc %d: %v", i, err)
		}
		id64, _ := rRes.LastInsertId()
		targetIDs = append(targetIDs, uint64(id64))
	}
	// First 500 TLS certs: expired 2 days ago. #501: expiring in 12 hours (1d bucket).
	for i := 0; i < 501; i++ {
		expAt := now.Add(-48 * time.Hour)
		if i == 500 {
			expAt = now.Add(12 * time.Hour)
		}
		if _, err := tx2.Exec(`
			INSERT INTO resource_tls_certificates (
				resource_id, target_host, port, server_name, subject_cn, issuer_cn,
				serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
				chain_verified, scan_status, scanned_at, updated_at
			) VALUES (?, 't.example.com', 443, 't.example.com', 't.example.com', 'CA', 'aa', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
			ON DUPLICATE KEY UPDATE not_after = VALUES(not_after), scanned_at = VALUES(scanned_at)
		`, targetIDs[i], strings.Repeat("c", 64), now.Add(-100*time.Hour), expAt, now, now); err != nil {
			t.Fatalf("seed 501 tls %d: %v", i, err)
		}
	}
	// First 500 query grants: expired 2h ago. #501: approved 24h grant expiring in 30m (expiring_1h bucket).
	var grant501ID uint64
	for i := 0; i < 501; i++ {
		expAt := now.Add(-2 * time.Hour)
		if i == 500 {
			expAt = now.Add(30 * time.Minute)
		}
		gRes, err := tx2.Exec(`
			INSERT INTO query_access_requests (
				kind, target_resource_id, database_name, requester_user_id, reason,
				requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes,
				approved_at, expires_at, created_at, updated_at
			) VALUES ('target_access', ?, 'orders', ?, 'bulk grant', 1440, 'approved', ?, 1440, ?, ?, ?, ?)
		`, targetIDs[0], adminID, adminID, now.Add(-23*time.Hour), expAt, now, now)
		if err != nil {
			t.Fatalf("seed 501 grant %d: %v", i, err)
		}
		if i == 500 {
			id64, _ := gRes.LastInsertId()
			grant501ID = uint64(id64)
		}
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit 501 expiry seed: %v", err)
	}

	tls501ID := targetIDs[500]
	expiryRepo := mysql.NewExpiryRadarRepository(db)
	expirySvc := service.NewExpiryRadarService(expiryRepo, nil)
	adminActor := service.AuthenticatedUser{ID: adminID, Role: "admin"}

	// Filter bucket=1d must immediately surface TLS #501 with exact summary!
	resp1d, err := expirySvc.List(context.Background(), adminActor, model.ExpiryRadarListQuery{Bucket: model.ExpiryBucket1d, HorizonDays: 30, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("List bucket=1d: %v", err)
	}
	if resp1d.Summary.Total != 1 || resp1d.Summary.Critical != 1 || len(resp1d.Items) != 1 || resp1d.Items[0].ItemID != tls501ID {
		t.Fatalf("bucket=1d missed #501: summary=%+v items=%+v", resp1d.Summary, resp1d.Items)
	}

	// Filter bucket=expiring_1h must immediately surface Grant #501!
	resp1h, err := expirySvc.List(context.Background(), adminActor, model.ExpiryRadarListQuery{Bucket: model.ExpiryBucketExpiring1h, HorizonDays: 30, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("List bucket=expiring_1h: %v", err)
	}
	if resp1h.Summary.Total != 1 || resp1h.Summary.Warning != 1 || len(resp1h.Items) != 1 || resp1h.Items[0].ItemID != grant501ID {
		t.Fatalf("bucket=expiring_1h missed #501: summary=%+v items=%+v", resp1h.Summary, resp1h.Items)
	}

	// Unfiltered summary totals must reflect all 1002 items (zero 500-row truncation)!
	respAll, err := expirySvc.List(context.Background(), adminActor, model.ExpiryRadarListQuery{HorizonDays: 30, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("List unfiltered: %v", err)
	}
	if respAll.Summary.Total != 1002 || respAll.Summary.Expired != 1000 || respAll.Summary.Critical != 1 || respAll.Summary.Warning != 1 || respAll.PageInfo.TotalItems != 1002 {
		t.Fatalf("unfiltered summary/total truncated: summary=%+v pageInfo=%+v", respAll.Summary, respAll.PageInfo)
	}

	// Keyset-paginated sweep must discover and alert on BOTH #501 items beyond row 500,
	// AND after a mid-sweep cancellation following a committed prefix, the next sweep must
	// skip the committed prefix in SQL and enqueue both tail events (Astra #6b)!
	refs, err := expiryRepo.ListSweepCandidateIDs(context.Background(), 30, true, now)
	if err != nil {
		t.Fatalf("ListSweepCandidateIDs: %v", err)
	}
	seenTLS501, seenGrant501 := false, false
	for _, r := range refs {
		if r.ItemKind == model.ExpiryItemKindTLSCert && r.ItemID == tls501ID {
			seenTLS501 = true
		}
		if r.ItemKind == model.ExpiryItemKindQueryAccessGrant && r.ItemID == grant501ID {
			seenGrant501 = true
		}
	}
	if !seenTLS501 || !seenGrant501 {
		t.Fatalf("sweep discovery missed #501 items: seenTLS501=%t seenGrant501=%t (total=%d)", seenTLS501, seenGrant501, len(refs))
	}

	// Simulate mid-sweep timeout after committing the first 25 items via a canceling wrapper repo.
	cancelCtx, cancelSweep := context.WithCancel(context.Background())
	cancelingRepo := &cancelAfterNExpiryRepo{
		ExpiryRadarRepository: expiryRepo,
		limit:                 25,
		cancel:                cancelSweep,
	}
	cancelingSvc := service.NewExpiryRadarService(cancelingRepo, nil)
	partialSum, cancelErr := cancelingSvc.RunSweep(cancelCtx, model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("expected context.Canceled after prefix commit, got err=%v sum=%+v", cancelErr, partialSum)
	}
	if partialSum.Evaluated != 25 || partialSum.AlertsDispatched != 25 {
		t.Fatalf("expected Evaluated=25 & AlertsDispatched=25 before cancel, got %+v", partialSum)
	}

	// Next sweep skips the 25 committed items in SQL and finishes the remaining 477 items (including BOTH tail #501 events)!
	resumeSum, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil {
		t.Fatalf("follow-up resume sweep failed: %v (sum=%+v)", err, resumeSum)
	}
	if resumeSum.Evaluated != len(refs)-25 || resumeSum.AlertsDispatched != len(refs)-25 {
		t.Fatalf("expected follow-up sweep to skip 25 committed prefix items and dispatch remaining %d, got %+v", len(refs)-25, resumeSum)
	}
	var tailTLSEvents, tailGrantEvents int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE dedupe_key LIKE ?`, fmt.Sprintf("expiry:tls_cert:%d:%%", tls501ID)).Scan(&tailTLSEvents); err != nil {
		t.Fatalf("count tail tls outbox: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE dedupe_key LIKE ?`, fmt.Sprintf("expiry:query_access_grant:%d:%%", grant501ID)).Scan(&tailGrantEvents); err != nil {
		t.Fatalf("count tail grant outbox: %v", err)
	}
	if tailTLSEvents != 1 || tailGrantEvents != 1 {
		t.Fatalf("expected both tail #501 events enqueued after resume, got tls=%d grant=%d", tailTLSEvents, tailGrantEvents)
	}

	// --- Part C: Negative query-grant visibility fixtures (foreign in-scope + own out-of-scope) ---
	ownRes, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('neg-grant-prod', 'Neg Grant Prod', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, prodEnvID)
	if err != nil {
		t.Fatalf("insert neg-grant-prod: %v", err)
	}
	prodResID64, _ := ownRes.LastInsertId()
	prodResID := uint64(prodResID64)
	// Foreign in-scope grant (requester = editorB on staging targetIDs[0])
	if _, err := db.Exec(`INSERT INTO query_access_requests (kind, target_resource_id, database_name, requester_user_id, reason, requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes, approved_at, expires_at, created_at, updated_at) VALUES ('target_access', ?, 'orders', ?, 'foreign in-scope', 1440, 'approved', ?, 1440, ?, ?, ?, ?)`,
		targetIDs[0], editorBID, adminID, now.Add(-23*time.Hour), now.Add(30*time.Minute), now, now); err != nil {
		t.Fatalf("insert foreign in-scope grant: %v", err)
	}
	// Own out-of-scope grant (requester = editorA on prod prodResID)
	if _, err := db.Exec(`INSERT INTO query_access_requests (kind, target_resource_id, database_name, requester_user_id, reason, requested_duration_minutes, status, reviewer_user_id, approved_duration_minutes, approved_at, expires_at, created_at, updated_at) VALUES ('target_access', ?, 'orders', ?, 'own out-of-scope', 1440, 'approved', ?, 1440, ?, ?, ?, ?)`,
		prodResID, editorAID, adminID, now.Add(-23*time.Hour), now.Add(30*time.Minute), now, now); err != nil {
		t.Fatalf("insert own out-of-scope grant: %v", err)
	}

	// Scoped Editor A (can ONLY see stgEnvID) must see 0 grants in items AND 0 in summary!
	edACtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{{EnvironmentID: &stgEnvID}}))
	edAActor := service.AuthenticatedUser{ID: editorAID, Role: "editor"}
	edAGrants, err := expirySvc.List(edACtx, edAActor, model.ExpiryRadarListQuery{ItemKind: model.ExpiryItemKindQueryAccessGrant, HorizonDays: 30, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("editor A grant list: %v", err)
	}
	if edAGrants.Summary.Total != 0 || edAGrants.Summary.QueryAccessGrants != 0 || len(edAGrants.Items) != 0 {
		t.Fatalf("SCOPE LEAK: editor A saw foreign in-scope or own out-of-scope grants: summary=%+v items=%+v", edAGrants.Summary, edAGrants.Items)
	}
}

// TestV160Wave1Audit_PatchDuringRun_NonUTCSession_DuplicateTrigger_ReapDisabled verifies:
//   - Astra P1-8: PATCHing cron/TZ while running (both hourly->5m and 5m->hourly) is honored
//     by fenced completion instead of overwritten by stale claim struct.
//   - Astra P1-9: Non-UTC MySQL session time_zone ('+08:00') behaves identically to UTC
//     across create, due-claim, trigger cooldown, lease expiry, and completion.
//   - Astra P1-10 / Internal P1-2 / Internal P2-4: Duplicate pre-claim triggers return 409
//     with single audit row, preserve immediate eligibility across idle PATCH, and attribute
//     claimed run to the first actor.
//   - Astra P2-18: Abandoned lease on a paused (enabled=0) job is reaped cleanly without
//     starting a new run, re-enabling schedules future next_run_at, and late old-token
//     completion is rejected.
func TestV160Wave1Audit_PatchDuringRun_NonUTCSession_DuplicateTrigger_ReapDisabled(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_sched_lifecycle")
	admin1ID := insertAuthzTestUser(t, db, "v160-aud8-admin1@example.com", "admin")
	admin2ID := insertAuthzTestUser(t, db, "v160-aud8-admin2@example.com", "admin")
	admin1 := service.AuthenticatedUser{ID: admin1ID, Role: "admin"}
	admin2 := service.AuthenticatedUser{ID: admin2ID, Role: "admin"}

	// Open a connection pool explicitly using MySQL session time_zone = '+08:00' (Astra P1-9)!
	tzDB, err := sql.Open("mysql", dsnForDatabase("ch_v160_audit_sched_lifecycle")+"&time_zone=%27%2B08%3A00%27")
	if err != nil {
		t.Fatalf("open +08:00 db: %v", err)
	}
	t.Cleanup(func() { _ = tzDB.Close() })
	var sessTZ string
	if err := tzDB.QueryRow(`SELECT @@session.time_zone`).Scan(&sessTZ); err != nil || sessTZ != "+08:00" {
		t.Fatalf("expected +08:00 session timezone, got %q (err=%v)", sessTZ, err)
	}

	repo := mysql.NewScheduledJobRepository(tzDB)
	svc := service.NewScheduledJobService(repo, nil)
	ctx := service.WithActorMFAState(context.Background(), true, true)

	// 1. Non-UTC +08:00 session: creating an hourly job MUST NOT make it immediately due!
	hourlyJob, err := svc.Create(ctx, admin1, model.ScheduledJobCreateRequest{
		Name:     "Hourly Non-UTC Job",
		JobKind:  model.ScheduledJobKindTLSCertScan,
		CronExpr: "0 * * * *",
		Timezone: "UTC",
		IsGlobal: true,
	})
	if err != nil {
		t.Fatalf("create hourly job under +08:00: %v", err)
	}
	claimedEarly, err := repo.ClaimDueJobs(ctx, "replica-tz", 60*time.Second, 4)
	if err != nil {
		t.Fatalf("claim early under +08:00: %v", err)
	}
	if len(claimedEarly) != 0 {
		t.Fatalf("BUG (Astra P1-9): future hourly job was claimed early under +08:00 MySQL session! claimed=%+v", claimedEarly)
	}

	// 2. Duplicate pre-claim triggers (Astra P1-10) + idle PATCH preserves immediate claimability!
	trig1, err := svc.Trigger(ctx, admin1, hourlyJob.ID)
	if err != nil || !trig1.Queued {
		t.Fatalf("first trigger failed: (%+v, %v)", trig1, err)
	}
	if _, err := svc.Trigger(ctx, admin2, hourlyJob.ID); !errors.Is(err, service.ErrScheduledJobAlreadyRunning) {
		t.Fatalf("second pre-claim trigger err = %v, want ErrScheduledJobAlreadyRunning", err)
	}
	var trigAuditCnt int
	if err := tzDB.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'scheduled_job.triggered'`).Scan(&trigAuditCnt); err != nil {
		t.Fatalf("count trigger audits: %v", err)
	}
	if trigAuditCnt != 1 {
		t.Fatalf("expected strictly 1 trigger audit row after duplicate trigger, got %d", trigAuditCnt)
	}

	// PATCH description/cron while idle with pending trigger -> must preserve immediate claimability & first actor!
	newDesc := "edited before claim"
	hourlyJob, err = svc.Update(ctx, admin1, hourlyJob.ID, model.ScheduledJobPatchRequest{
		Version:     hourlyJob.Version,
		Description: &newDesc,
	})
	if err != nil {
		t.Fatalf("idle PATCH with pending trigger: %v", err)
	}
	claimed1, err := repo.ClaimDueJobs(ctx, "replica-1", 60*time.Second, 4)
	if err != nil || len(claimed1) != 1 || claimed1[0].TriggerSource != model.ScheduledJobTriggerManual {
		t.Fatalf("expected immediate manual claim after idle PATCH, got claimed=%+v err=%v", claimed1, err)
	}
	var runActor uint64
	_ = tzDB.QueryRow(`SELECT triggered_by_user_id FROM ops_scheduled_job_runs WHERE id = ?`, claimed1[0].RunID).Scan(&runActor)
	if runActor != admin1ID {
		t.Fatalf("claimed manual run attributed to user %d, want first caller %d", runActor, admin1ID)
	}

	// 3. In-flight PATCH while running (Astra P1-8): Direction 1 (hourly -> */5)
	every5 := "*/5 * * * *"
	hourlyJob, err = svc.Update(ctx, admin1, hourlyJob.ID, model.ScheduledJobPatchRequest{
		Version:  hourlyJob.Version,
		CronExpr: &every5,
	})
	if err != nil {
		t.Fatalf("PATCH running job hourly->*/5: %v", err)
	}
	applied, err := repo.CompleteJobRunWithFence(ctx, service.ScheduledJobCompletionInput{
		JobID:      hourlyJob.ID,
		RunID:      claimed1[0].RunID,
		LeaseToken: claimed1[0].LeaseToken,
		RunStatus:  model.ScheduledJobRunStatusSucceeded,
	})
	if err != nil || !applied {
		t.Fatalf("complete job after hourly->*/5 PATCH: applied=%t err=%v", applied, err)
	}
	var dbNow, gotNext time.Time
	_ = tzDB.QueryRow(`SELECT UTC_TIMESTAMP(6), next_run_at FROM ops_scheduled_jobs WHERE id = ?`, hourlyJob.ID).Scan(&dbNow, &gotNext)
	if diff := gotNext.UTC().Sub(dbNow.UTC()); diff <= 0 || diff > 5*time.Minute+5*time.Second {
		t.Fatalf("hourly->*/5 PATCH overwritten on completion! next_run_at=%s dbNow=%s diff=%s", gotNext, dbNow, diff)
	}

	// Direction 2 (*/5 -> 0 * * * *): force due, claim, PATCH to hourly, complete -> must schedule at :00 next hour!
	_, _ = tzDB.Exec(`UPDATE ops_scheduled_jobs SET claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 SECOND) WHERE id = ?`, hourlyJob.ID)
	claimed2, err := repo.ClaimDueJobs(ctx, "replica-1", 60*time.Second, 4)
	if err != nil || len(claimed2) != 1 {
		t.Fatalf("claim2: len=%d err=%v", len(claimed2), err)
	}
	hourlyExpr := "0 * * * *"
	hourlyJob, err = svc.Update(ctx, admin1, hourlyJob.ID, model.ScheduledJobPatchRequest{
		Version:  hourlyJob.Version,
		CronExpr: &hourlyExpr,
	})
	if err != nil {
		t.Fatalf("PATCH running job */5->hourly: %v", err)
	}
	applied, err = repo.CompleteJobRunWithFence(ctx, service.ScheduledJobCompletionInput{
		JobID:      hourlyJob.ID,
		RunID:      claimed2[0].RunID,
		LeaseToken: claimed2[0].LeaseToken,
		RunStatus:  model.ScheduledJobRunStatusSucceeded,
	})
	if err != nil || !applied {
		t.Fatalf("complete job after */5->hourly PATCH: applied=%t err=%v", applied, err)
	}
	_ = tzDB.QueryRow(`SELECT UTC_TIMESTAMP(6), next_run_at FROM ops_scheduled_jobs WHERE id = ?`, hourlyJob.ID).Scan(&dbNow, &gotNext)
	if gotNext.UTC().Minute() != 0 {
		t.Fatalf("*/5->hourly PATCH overwritten on completion! next_run_at=%s (want minute=00)", gotNext.UTC())
	}

	// 4. Paused job abandoned lease reaping (Astra P2-18):
	// Claim -> disable (enabled=false) -> expire lease -> ReapExpiredDisabledLeases -> resume -> late old token rejected!
	_, _ = tzDB.Exec(`UPDATE ops_scheduled_jobs SET claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 SECOND) WHERE id = ?`, hourlyJob.ID)
	claimed3, err := repo.ClaimDueJobs(ctx, "crashed-replica", 60*time.Second, 4)
	if err != nil || len(claimed3) != 1 {
		t.Fatalf("claim3: len=%d err=%v", len(claimed3), err)
	}
	disabled := false
	hourlyJob, err = svc.Update(ctx, admin1, hourlyJob.ID, model.ScheduledJobPatchRequest{
		Version: hourlyJob.Version,
		Enabled: &disabled,
	})
	if err != nil {
		t.Fatalf("disable running job: %v", err)
	}
	// Simulate worker crash + lease expiration while disabled.
	_, _ = tzDB.Exec(`
		UPDATE ops_scheduled_jobs
		SET lease_expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 MINUTE),
		    claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 MINUTE)
		WHERE id = ?
	`, hourlyJob.ID)

	reaped, err := repo.ReapExpiredDisabledLeases(ctx, 8)
	if err != nil || reaped != 1 {
		t.Fatalf("ReapExpiredDisabledLeases = (%d, %v), want (1, nil)", reaped, err)
	}
	var run3Status, jobStatus string
	var leaseTok sql.NullString
	_ = tzDB.QueryRow(`SELECT status FROM ops_scheduled_job_runs WHERE id = ?`, claimed3[0].RunID).Scan(&run3Status)
	_ = tzDB.QueryRow(`SELECT status, lease_token FROM ops_scheduled_jobs WHERE id = ?`, hourlyJob.ID).Scan(&jobStatus, &leaseTok)
	if run3Status != model.ScheduledJobRunStatusLeaseExpired || jobStatus != model.ScheduledJobStatusIdle || leaseTok.Valid {
		t.Fatalf("reap disabled lease failed: runStatus=%q jobStatus=%q leaseTok=%+v", run3Status, jobStatus, leaseTok)
	}

	// Resume job -> claimable_at must be strictly future (not overdue), and late completion with old token MUST be rejected!
	enabled := true
	hourlyJob, err = svc.Update(ctx, admin1, hourlyJob.ID, model.ScheduledJobPatchRequest{
		Version: hourlyJob.Version,
		Enabled: &enabled,
	})
	if err != nil {
		t.Fatalf("re-enable job: %v", err)
	}
	claimedAfterResume, err := repo.ClaimDueJobs(ctx, "replica-resume", 60*time.Second, 4)
	if err != nil || len(claimedAfterResume) != 0 {
		t.Fatalf("re-enabled job should wait for future next_run_at, got claimed=%+v err=%v", claimedAfterResume, err)
	}
	lateApplied, err := repo.CompleteJobRunWithFence(ctx, service.ScheduledJobCompletionInput{
		JobID:      hourlyJob.ID,
		RunID:      claimed3[0].RunID,
		LeaseToken: claimed3[0].LeaseToken,
		RunStatus:  model.ScheduledJobRunStatusSucceeded,
	})
	if err != nil || lateApplied {
		t.Fatalf("late completion with reaped old token must be rejected, got applied=%t err=%v", lateApplied, err)
	}
}

// TestV160Wave1Audit_OutboxFIFO_PostPruneDedupe_SameBucketRenewal_RunbookPinning verifies:
//   - Astra P2-15 / Internal P1-4: Same numeric ID across tls_cert and machine_credential
//     never head-of-line blocks in OutboxRepository.ClaimDue (aggregate_id = 0).
//   - Astra P2-19: Re-sweeping a 181d expired cert after 180d ledger pruning reports a
//     dedupe hit (0 dispatched, 1 durable outbox row); renewing within the SAME 7d bucket
//     still dispatches a fresh alert because target_expires_at shifted.
//   - Astra P2-12 / Internal P2-5: Scheduling runbook_dry_run rejects unpublished v2, pins
//     published v1 when omitted, and fails dry-run (valid=false) when webhook target is disabled.
func TestV160Wave1Audit_OutboxFIFO_PostPruneDedupe_SameBucketRenewal_RunbookPinning(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_fifo_dedupe_rb")
	adminID := insertAuthzTestUser(t, db, "v160-aud19-admin@example.com", "admin")
	var stgEnvID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID)

	now := time.Now().UTC().Truncate(time.Microsecond)

	// --- 1. Kind-tagged FIFO (Astra #15) with ZERO background outbox worker running ---
	// Seed tls_cert#4242 at 10d (14d warning) and machine_credential#4242 at 5d (7d critical).
	const sharedID uint64 = 4242
	if _, err := db.Exec(`
		INSERT INTO resources (id, name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels)
		VALUES (?, 'fifo-tls-svc', 'FIFO TLS Svc', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())
	`, sharedID, stgEnvID); err != nil {
		t.Fatalf("insert resource %d: %v", sharedID, err)
	}
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES (?, 'fifo.example.com', 443, 'fifo.example.com', 'fifo.example.com', 'CA', 'ff', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, sharedID, strings.Repeat("f", 64), now.Add(-10*24*time.Hour), now.Add(10*24*time.Hour), now, now); err != nil {
		t.Fatalf("insert tls cert %d: %v", sharedID, err)
	}
	pRes, err := db.Exec(`INSERT INTO machine_principals (name, created_by_user_id, created_at) VALUES ('ops@example.invalid', ?, ?)`, adminID, now)
	if err != nil {
		t.Fatalf("insert principal: %v", err)
	}
	pID, _ := pRes.LastInsertId()
	if _, err := db.Exec(`
		INSERT INTO machine_principal_credentials (id, machine_principal_id, lookup_id, secret_hash, scopes, expires_at, created_by_user_id, created_at)
		VALUES (?, ?, 'fifolookup000001', UNHEX(REPEAT('ab', 32)), JSON_ARRAY('inventory:read'), ?, ?, ?)
	`, sharedID, pID, now.Add(5*24*time.Hour), adminID, now); err != nil {
		t.Fatalf("insert cred %d: %v", sharedID, err)
	}

	expiryRepo := mysql.NewExpiryRadarRepository(db)
	expirySvc := service.NewExpiryRadarService(expiryRepo, nil)
	s1, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || s1.AlertsDispatched != 2 {
		t.Fatalf("sweep 1 = (%+v, %v), want AlertsDispatched=2", s1, err)
	}
	// Verify credential outbox payload scrubbed ops@example.invalid (Astra P2-16)!
	var credPayload string
	if err := db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE dedupe_key LIKE 'expiry:machine_credential:4242:%'`).Scan(&credPayload); err != nil {
		t.Fatalf("query cred payload: %v", err)
	}
	if strings.Contains(credPayload, "ops@example.invalid") || !strings.Contains(credPayload, "credential#4242") {
		t.Fatalf("credential outbox payload leaked email or missing safe label: %s", credPayload)
	}

	// Put tls_cert#4242's 14d warning row into leased retry backoff (future claimable_at).
	if _, err := db.Exec(`
		UPDATE ops_event_outbox
		SET status = 'leased', claimable_at = DATE_ADD(NOW(6), INTERVAL 10 MINUTE)
		WHERE dedupe_key LIKE 'expiry:tls_cert:4242:14d:%'
	`); err != nil {
		t.Fatalf("lease tls warning outbox row: %v", err)
	}

	// Advance tls_cert#4242 into 7d critical bucket -> enqueues a second event for the SAME item!
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ? WHERE resource_id = ?`, now.Add(5*24*time.Hour), sharedID); err != nil {
		t.Fatalf("advance tls cert to 7d critical: %v", err)
	}
	sCrit, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || sCrit.AlertsDispatched != 1 {
		t.Fatalf("sweep for tls_cert#4242 critical = (%+v, %v), want AlertsDispatched=1", sCrit, err)
	}

	outboxRepo := mysql.NewOutboxRepository(db)
	claimedOutbox, err := outboxRepo.ClaimDue(context.Background(), "worker-fifo", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimDue: %v", err)
	}
	foundCredEvent := false
	foundTLSCritEarly := false
	for _, ev := range claimedOutbox {
		if strings.HasPrefix(ev.DedupeKey, "expiry:machine_credential:4242:") {
			foundCredEvent = true
		}
		if strings.HasPrefix(ev.DedupeKey, "expiry:tls_cert:4242:7d:") {
			foundTLSCritEarly = true
		}
	}
	if !foundCredEvent {
		t.Fatalf("cross-kind FIFO blocking! machine_credential#4242 blocked by leased tls_cert#4242 (claimed=%+v)", claimedOutbox)
	}
	if foundTLSCritEarly {
		t.Fatalf("same-item FIFO violated! tls_cert#4242 7d critical overtook leased 14d warning (claimed=%+v)", claimedOutbox)
	}

	// Once tls_cert#4242's 14d warning is delivered, its 7d critical event MUST be claimed immediately!
	if _, err := db.Exec(`UPDATE ops_event_outbox SET status = 'delivered' WHERE dedupe_key LIKE 'expiry:tls_cert:4242:14d:%'`); err != nil {
		t.Fatalf("mark tls warning delivered: %v", err)
	}
	claimedAfterDelivery, err := outboxRepo.ClaimDue(context.Background(), "worker-fifo", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimDue after delivery: %v", err)
	}
	foundTLSCritAfter := false
	for _, ev := range claimedAfterDelivery {
		if strings.HasPrefix(ev.DedupeKey, "expiry:tls_cert:4242:7d:") {
			foundTLSCritAfter = true
		}
	}
	if !foundTLSCritAfter {
		t.Fatalf("expected tls_cert#4242 7d critical claimed once 14d warning delivered, got %+v", claimedAfterDelivery)
	}

	// --- 2. Same-bucket renewal (5d -> 6d, both in 7d bucket!) MUST dispatch a fresh alert (Astra P2-19) ---
	if _, err := db.Exec(`UPDATE resource_tls_certificates SET not_after = ? WHERE resource_id = ?`, now.Add(6*24*time.Hour), sharedID); err != nil {
		t.Fatalf("renew cert within same 7d bucket: %v", err)
	}
	sSameBucket, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || sSameBucket.AlertsDispatched != 1 {
		t.Fatalf("same-bucket renewal must trigger 1 fresh alert, got (%+v, %v)", sSameBucket, err)
	}

	// --- 3. Post-180d-prune dedupe (Astra P2-19): 181d-old expired cert -> sweep -> prune -> sweep = 0 dispatched, 1 dedupe hit ---
	oldRes, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('ancient-expired-svc', 'Ancient Expired Svc', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, stgEnvID)
	if err != nil {
		t.Fatalf("insert ancient-expired-svc: %v", err)
	}
	oldResID64, _ := oldRes.LastInsertId()
	oldResID := uint64(oldResID64)
	ancientExp := now.Add(-181 * 24 * time.Hour)
	if _, err := db.Exec(`
		INSERT INTO resource_tls_certificates (
			resource_id, target_host, port, server_name, subject_cn, issuer_cn,
			serial_hex, fingerprint_sha256, tls_version, not_before, not_after,
			chain_verified, scan_status, scanned_at, updated_at
		) VALUES (?, 'old.example.com', 443, 'old.example.com', 'old.example.com', 'CA', 'ee', ?, 'TLS 1.3', ?, ?, 1, 'ok', ?, ?)
	`, oldResID, strings.Repeat("e", 64), ancientExp.Add(-30*24*time.Hour), ancientExp, now, now); err != nil {
		t.Fatalf("seed 181d expired cert: %v", err)
	}
	sOld1, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || sOld1.AlertsDispatched != 1 {
		t.Fatalf("181d expired sweep 1 = (%+v, %v), want AlertsDispatched=1", sOld1, err)
	}
	if err := expiryRepo.PruneExpiryAlertDispatches(context.Background(), now.Add(-180*24*time.Hour)); err != nil {
		t.Fatalf("PruneExpiryAlertDispatches: %v", err)
	}
	sOld2, err := expirySvc.RunSweep(context.Background(), model.ExpiryRadarSweepJobConfig{HorizonDays: 30})
	if err != nil || sOld2.AlertsDispatched != 0 || sOld2.AlertsDedupeHits < 1 {
		t.Fatalf("post-prune sweep 2 inflated dispatch count! got (%+v, %v)", sOld2, err)
	}
	var ancientOutboxCnt int
	_ = db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE dedupe_key LIKE ?`, fmt.Sprintf("expiry:tls_cert:%d:%%", oldResID)).Scan(&ancientOutboxCnt)
	if ancientOutboxCnt != 1 {
		t.Fatalf("expected strictly 1 durable outbox event for 181d cert, got %d", ancientOutboxCnt)
	}

	// --- 4. Runbook version pinning & disabled webhook target rejection (Astra P2-12 / Internal P2-5) ---
	cfg := config.Config{
		JWTSecret: "v160-audit-fifo-jwt-secret-0123456789abcdef",
		Scheduler: config.SchedulerConfig{Enabled: false},
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "v160-aud19-admin@example.com", "secret123")
	targetRec := doBearerWithBody(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, fmt.Sprintf(`{
		"name": "audit-stg-webhook",
		"targetType": "webhook",
		"scopeEnvironmentId": %d,
		"enabled": true,
		"config": {"webhook": {"url": "https://hooks.example.com/runbook", "method": "POST", "authMode": "none", "timeoutSeconds": 5}}
	}`, stgEnvID))
	if targetRec.Code != http.StatusCreated {
		t.Fatalf("create webhook runbook target failed: %d body=%s", targetRec.Code, targetRec.Body.String())
	}
	var target model.RunbookTarget
	_ = json.Unmarshal(targetRec.Body.Bytes(), &target)

	rbRec := doBearerWithBody(t, router, http.MethodPost, "/runbooks", adminToken, fmt.Sprintf(`{
		"slug": "audit-wh-rb",
		"name": "Audit Webhook Runbook",
		"actionKind": "webhook_call",
		"targetId": %d,
		"scopeEnvironmentId": %d,
		"sopMarkdown": "# webhook"
	}`, target.ID, stgEnvID))
	if rbRec.Code != http.StatusCreated {
		t.Fatalf("create webhook runbook failed: %d body=%s", rbRec.Code, rbRec.Body.String())
	}
	var rbDetail model.RunbookDetail
	_ = json.Unmarshal(rbRec.Body.Bytes(), &rbDetail)

	// Publish v1, then append unpublished draft v2.
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", rbDetail.Runbook.ID), adminToken, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("publish v1 failed: %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/versions", rbDetail.Runbook.ID), adminToken, fmt.Sprintf(`{
		"actionKind": "webhook_call", "targetId": %d, "sopMarkdown": "# draft v2"
	}`, target.ID)); rec.Code != http.StatusCreated {
		t.Fatalf("create draft v2 failed: %d body=%s", rec.Code, rec.Body.String())
	}

	// Scheduling explicit unpublished version 2 MUST fail with 409 runbook_not_published!
	badSchedRec := doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", adminToken, fmt.Sprintf(`{
		"name": "Draft V2 DryRun", "jobKind": "runbook_dry_run", "cronExpr": "*/10 * * * *", "timezone": "UTC",
		"scopeEnvironmentId": %d, "configJson": {"runbookId": %d, "version": 2}
	}`, stgEnvID, rbDetail.Runbook.ID))
	if badSchedRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for unpublished draft v2, got %d body=%s", badSchedRec.Code, badSchedRec.Body.String())
	}

	// Scheduling without version pins published version 1 in configJson!
	okSchedRec := doBearerWithBody(t, router, http.MethodPost, "/ops/schedules", adminToken, fmt.Sprintf(`{
		"name": "Pinned V1 Webhook DryRun", "jobKind": "runbook_dry_run", "cronExpr": "*/10 * * * *", "timezone": "UTC",
		"scopeEnvironmentId": %d, "configJson": {"runbookId": %d}
	}`, stgEnvID, rbDetail.Runbook.ID))
	if okSchedRec.Code != http.StatusCreated {
		t.Fatalf("create pinned runbook_dry_run failed: %d body=%s", okSchedRec.Code, okSchedRec.Body.String())
	}
	var pinnedJob model.ScheduledJob
	_ = json.Unmarshal(okSchedRec.Body.Bytes(), &pinnedJob)
	var savedCfg model.RunbookDryRunJobConfig
	_ = json.Unmarshal(pinnedJob.ConfigJSON, &savedCfg)
	if savedCfg.Version == nil || *savedCfg.Version != 1 {
		t.Fatalf("expected configJson.version pinned to 1, got %s", string(pinnedJob.ConfigJSON))
	}

	// Disable the webhook target -> running scheduled dry-run MUST report failed & valid=false!
	if _, err := db.Exec(`UPDATE runbook_targets SET enabled = 0 WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("disable target: %v", err)
	}
	schedRepo := mysql.NewScheduledJobRepository(db)
	rbSvc := service.NewRunbookService(
		mysql.NewRunbookRepository(db),
		mysql.NewRunbookTargetRepository(db),
		mysql.NewGovernanceWindowRepository(db),
		mysql.NewIncidentRepository(db),
		service.NewBlastRadiusService(mysql.NewBlastRadiusRepository(db, mysql.NewRelationRepository(db)), nil),
		nil,
	)
	executors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ScopeResolver: schedRepo,
		RunbookSvc:    rbSvc,
	})
	execRes := executors.Execute(context.Background(), pinnedJob)
	if execRes.Succeeded {
		t.Fatalf("expected disabled webhook target dry-run to fail, got %+v", execRes)
	}
	var drySum struct {
		Valid bool `json:"valid"`
	}
	if err := json.Unmarshal([]byte(execRes.SummaryJSON), &drySum); err != nil || drySum.Valid {
		t.Fatalf("expected valid=false summary on disabled target, got %s (err=%v)", execRes.SummaryJSON, err)
	}
}

type cancelAfterNExpiryRepo struct {
	*mysql.ExpiryRadarRepository
	limit  int
	done   int
	cancel context.CancelFunc
}

func (c *cancelAfterNExpiryRepo) ProcessSweepCandidate(
	ctx context.Context,
	ref service.ExpirySweepCandidateRef,
	horizonDays int,
	autoCreateProdTLSIncidents bool,
	now time.Time,
) (service.ExpiryAlertOutcome, error) {
	out, err := c.ExpiryRadarRepository.ProcessSweepCandidate(ctx, ref, horizonDays, autoCreateProdTLSIncidents, now)
	if err == nil {
		c.done++
		if c.done >= c.limit && c.cancel != nil {
			c.cancel()
		}
	}
	return out, err
}

// TestV160Wave1Audit_SkippedTargetsNeverStarveValidTargets verifies Astra #6a:
// An enabled HTTPS service without targetHost (lowest ID) must NEVER consume
// the LIMIT maxTargets budget or starve a valid second service for either
// active_health_probe or tls_cert_scan.
func TestV160Wave1Audit_SkippedTargetsNeverStarveValidTargets(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_skip_starve")
	adminID := insertAuthzTestUser(t, db, "v160-aud6a-admin@example.com", "admin")
	var stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup non-prod env: %v", err)
	}

	// Service #1 (lowest ID): enabled HTTPS probe config WITHOUT target_host (unresolvable).
	r1, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('svc-no-host', 'Svc No Host', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, stgEnvID)
	if err != nil {
		t.Fatalf("insert svc1: %v", err)
	}
	svc1ID64, _ := r1.LastInsertId()
	svc1ID := uint64(svc1ID64)
	if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by) VALUES (?, 'https', 443, NULL, 1, ?)`, svc1ID, adminID); err != nil {
		t.Fatalf("insert svc1 probe config: %v", err)
	}

	// Service #1b: enabled TCP service WITH valid target_host but omitted port (Go ResolveTarget rejects port=0).
	rTCP, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('svc-tcp-noport', 'Svc TCP No Port', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, stgEnvID)
	if err != nil {
		t.Fatalf("insert tcp svc: %v", err)
	}
	tcpID64, _ := rTCP.LastInsertId()
	if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by) VALUES (?, 'tcp', NULL, 'tcp-no-port.example.com', 1, ?)`, uint64(tcpID64), adminID); err != nil {
		t.Fatalf("insert tcp probe config: %v", err)
	}

	// 55 database instances whose profile host contains a port ('db.example.com:3306', rejected by Go host validation)
	// forcing keyset pagination to cross the 50-row page boundary before reaching valid svc2!
	for i := 1; i <= 55; i++ {
		rDBI, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES (?, ?, 'database_instance', 'mysql', ?, 1, 'active', 'manual', JSON_OBJECT())`, fmt.Sprintf("dbi-bad-host-%02d", i), fmt.Sprintf("DBI Bad Host %02d", i), stgEnvID)
		if err != nil {
			t.Fatalf("insert dbi bad host %d: %v", i, err)
		}
		dbiID64, _ := rDBI.LastInsertId()
		if _, err := db.Exec(`INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec) VALUES (?, 'mysql', '8.0', 'db.example.com:3306', 3306, 'primary', JSON_OBJECT())`, uint64(dbiID64)); err != nil {
			t.Fatalf("insert dbi profile %d: %v", i, err)
		}
		if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, enabled, updated_by) VALUES (?, 'https', 443, 1, ?)`, uint64(dbiID64), adminID); err != nil {
			t.Fatalf("insert dbi probe config %d: %v", i, err)
		}
	}

	// Service #2 (higher ID): enabled HTTPS probe config WITH valid target_host.
	r2, err := db.Exec(`INSERT INTO resources (name, display_name, resource_type, resource_subtype, environment_id, owner_id, lifecycle_status, origin, labels) VALUES ('svc-valid-host', 'Svc Valid Host', 'service', 'api', ?, 1, 'active', 'manual', JSON_OBJECT())`, stgEnvID)
	if err != nil {
		t.Fatalf("insert svc2: %v", err)
	}
	svc2ID64, _ := r2.LastInsertId()
	svc2ID := uint64(svc2ID64)
	if _, err := db.Exec(`INSERT INTO resource_probe_configs (resource_id, protocol, port, target_host, enabled, updated_by) VALUES (?, 'https', 443, 'valid.example.com', 1, ?)`, svc2ID, adminID); err != nil {
		t.Fatalf("insert svc2 probe config: %v", err)
	}

	probeRepo := mysql.NewSchedulerProbeRepository(db, mysql.NewResourceRepository(db))

	activeTargets, err := probeRepo.ListActiveProbeTargets(context.Background(), false, 1)
	if err != nil {
		t.Fatalf("ListActiveProbeTargets: %v", err)
	}
	if len(activeTargets) != 1 || activeTargets[0].Resource.ID != svc2ID {
		t.Fatalf("active_health_probe starved valid service #2 (%d)! got %+v", svc2ID, activeTargets)
	}

	tlsTargets, err := probeRepo.ListTLSScanTargets(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListTLSScanTargets: %v", err)
	}
	if len(tlsTargets) != 1 || tlsTargets[0].ResourceID != svc2ID {
		t.Fatalf("tls_cert_scan starved valid service #2 (%d)! got %+v", svc2ID, tlsTargets)
	}
}

// TestV160Wave1Audit_DailyScheduleUnderNonUTCSessionAndDriverLoc verifies Astra #9:
// Varying MySQL session time_zone ('+08:00') AND go-sql-driver/mysql loc ('Asia/Shanghai')
// independently (and together) against a daily 09:00Z schedule never shifts stored UTC
// wall times, never fires early or 8h late, and completes back to exact 09:00:00 UTC.
func TestV160Wave1Audit_DailyScheduleUnderNonUTCSessionAndDriverLoc(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v160_audit_driver_loc")
	adminID := insertAuthzTestUser(t, db, "v160-aud9-admin@example.com", "admin")
	admin := service.AuthenticatedUser{ID: adminID, Role: "admin"}

	cases := []struct {
		name      string
		extraDSN  string
		expectTZ  string
		jobSuffix string
	}{
		{
			name:      "session_+0800_driver_UTC",
			extraDSN:  "&time_zone=%27%2B08%3A00%27",
			expectTZ:  "+08:00",
			jobSuffix: "sess8-drvutc",
		},
		{
			name:      "session_UTC_driver_AsiaShanghai",
			extraDSN:  "&time_zone=%27%2B00%3A00%27&loc=Asia%2FShanghai",
			expectTZ:  "+00:00",
			jobSuffix: "sess0-drvsh",
		},
		{
			name:      "session_+0800_driver_AsiaShanghai",
			extraDSN:  "&time_zone=%27%2B08%3A00%27&loc=Asia%2FShanghai",
			expectTZ:  "+08:00",
			jobSuffix: "sess8-drvsh",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawDSN := dsnForDatabase("ch_v160_audit_driver_loc") + tc.extraDSN
			caseDB, err := sql.Open("mysql", rawDSN)
			if err != nil {
				t.Fatalf("open %s db: %v", tc.name, err)
			}
			defer caseDB.Close()

			var sessTZ string
			if err := caseDB.QueryRow(`SELECT @@session.time_zone`).Scan(&sessTZ); err != nil || sessTZ != tc.expectTZ {
				t.Fatalf("session time_zone = %q (err=%v), want %q", sessTZ, err, tc.expectTZ)
			}

			repo := mysql.NewScheduledJobRepository(caseDB)
			svc := service.NewScheduledJobService(repo, nil)
			ctx := service.WithActorMFAState(context.Background(), true, true)

			created, err := svc.Create(ctx, admin, model.ScheduledJobCreateRequest{
				Name:     "Daily 09Z " + tc.jobSuffix,
				JobKind:  model.ScheduledJobKindTLSCertScan,
				CronExpr: "0 9 * * *",
				Timezone: "UTC",
				IsGlobal: true,
			})
			if err != nil {
				t.Fatalf("create daily 09Z job: %v", err)
			}
			if created.NextRunAt.UTC().Hour() != 9 || created.NextRunAt.UTC().Minute() != 0 {
				t.Fatalf("created.NextRunAt = %s, want 09:00 UTC", created.NextRunAt.UTC().Format(time.RFC3339))
			}

			var storedHMS string
			if err := caseDB.QueryRow(`SELECT DATE_FORMAT(next_run_at, '%H:%i:%s') FROM ops_scheduled_jobs WHERE id = ?`, created.ID).Scan(&storedHMS); err != nil {
				t.Fatalf("read stored next_run_at: %v", err)
			}
			if storedHMS != "09:00:00" {
				t.Fatalf("stored DB next_run_at wall time = %q, want 09:00:00 (driver loc shifted write!)", storedHMS)
			}

			// Future daily job must NOT be claimed early!
			early, err := repo.ClaimDueJobs(ctx, "replica-"+tc.jobSuffix, 60*time.Second, 4)
			if err != nil {
				t.Fatalf("ClaimDueJobs early: %v", err)
			}
			if len(early) != 0 {
				t.Fatalf("future daily 09Z job claimed early under %s: %+v", tc.name, early)
			}

			// Advance claimable_at into the past (UTC) -> claim -> complete -> next_run_at must stay exact 09:00:00 UTC!
			if _, err := caseDB.Exec(`UPDATE ops_scheduled_jobs SET claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 2 SECOND) WHERE id = ?`, created.ID); err != nil {
				t.Fatalf("make job due: %v", err)
			}
			claimed, err := repo.ClaimDueJobs(ctx, "replica-"+tc.jobSuffix, 60*time.Second, 4)
			if err != nil || len(claimed) != 1 || claimed[0].Job.ID != created.ID {
				t.Fatalf("expected claim of job %d, got claimed=%+v err=%v", created.ID, claimed, err)
			}
			applied, err := repo.CompleteJobRunWithFence(ctx, service.ScheduledJobCompletionInput{
				JobID:      created.ID,
				RunID:      claimed[0].RunID,
				LeaseToken: claimed[0].LeaseToken,
				RunStatus:  model.ScheduledJobRunStatusSucceeded,
			})
			if err != nil || !applied {
				t.Fatalf("CompleteJobRunWithFence = (%t, %v), want (true, nil)", applied, err)
			}
			if err := caseDB.QueryRow(`SELECT DATE_FORMAT(next_run_at, '%H:%i:%s') FROM ops_scheduled_jobs WHERE id = ?`, created.ID).Scan(&storedHMS); err != nil {
				t.Fatalf("read post-complete next_run_at: %v", err)
			}
			if storedHMS != "09:00:00" {
				t.Fatalf("post-complete DB next_run_at wall time = %q, want 09:00:00", storedHMS)
			}

			// Clean up row so subsequent subcases don't interfere with ClaimDueJobs.
			if err := svc.Delete(ctx, admin, created.ID); err != nil {
				t.Fatalf("delete job %d: %v", created.ID, err)
			}
		})
	}

	// Upgrade continuity: an old v1.5.1 writer on a +08:00 session enqueuing an outbox
	// row via NOW(6) must remain immediately claimable by an upgraded v1.6.0 reader
	// normalized via config.NormalizeControlPlaneDSN (zero 8-hour upgrade delay).
	t.Run("upgrade_outbox_continuity_plus0800_session", func(t *testing.T) {
		oldDSN := dsnForDatabase("ch_v160_audit_driver_loc") + "&time_zone=%27%2B08%3A00%27"
		oldDB, err := sql.Open("mysql", oldDSN)
		if err != nil {
			t.Fatalf("open old +08:00 db: %v", err)
		}
		defer oldDB.Close()

		upgradedDSN, err := config.NormalizeControlPlaneDSN(oldDSN + "&loc=Asia%2FShanghai")
		if err != nil {
			t.Fatalf("NormalizeControlPlaneDSN: %v", err)
		}
		upgradedDB, err := sql.Open("mysql", upgradedDSN)
		if err != nil {
			t.Fatalf("open upgraded db: %v", err)
		}
		defer upgradedDB.Close()

		if _, err := oldDB.Exec(`
			INSERT INTO ops_event_outbox (
				event_uuid, event_type, aggregate_type, aggregate_id, aggregate_version,
				dedupe_key, team_id, payload_json, status, attempts, max_attempts,
				claimable_at, created_at
			) VALUES (
				'00000000-0000-4000-8000-000000009901', 'incident.triggered', 'incident', 9901, 1,
				'upgrade-tz-continuity-9901', NULL, '{"ok":true}', 'pending', 0, 5,
				NOW(6), NOW(6)
			)
		`); err != nil {
			t.Fatalf("old writer insert outbox row: %v", err)
		}

		claimed, err := mysql.NewOutboxRepository(upgradedDB).ClaimDue(context.Background(), "upgraded-v160", 30*time.Second, 10)
		if err != nil {
			t.Fatalf("upgraded reader ClaimDue: %v", err)
		}
		found := false
		for _, ev := range claimed {
			if ev.DedupeKey == "upgrade-tz-continuity-9901" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("upgraded v1.6.0 reader failed to claim old +08:00 outbox row immediately (got %d rows)", len(claimed))
		}
	})
}
