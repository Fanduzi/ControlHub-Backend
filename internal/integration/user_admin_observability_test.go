//go:build integration

// Package integration provides real-MySQL coverage for team user management,
// self-service account security, /readyz readiness probes, and /metrics output.
package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestUserAdminLifecycleSelfSecurityAndObservability(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// Remember which admins were active before this test so we clean up cleanly.
	admin1ID := insertAuthzTestUser(t, db, "v060-admin1@example.com", "admin")
	var createdUserIDs []uint64
	t.Cleanup(func() {
		for _, id := range createdUserIDs {
			_, _ = db.Exec(`DELETE FROM audit_events WHERE actor_user_id = ?`, id)
			_, _ = db.Exec(`DELETE FROM users WHERE id = ?`, id)
		}
		_, _ = db.Exec(`DELETE FROM audit_events WHERE actor_user_id = ?`, admin1ID)
		deleteAuthzTestUser(t, db, admin1ID)
	})

	expectedVersion, err := migrations.LatestVersion()
	if err != nil {
		t.Fatalf("migrations.LatestVersion: %v", err)
	}

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	userAdminSvc := service.NewUserAdminService(userRepo, authSvc)
	readiness := mysql.NewReadinessChecker(db, expectedVersion)
	reg := metrics.NewRegistry("0.6.0-int").WithDBStats(db)

	router := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		UserAdminService: userAdminSvc,
		ReadinessChecker: readiness,
		MetricsRegistry:  reg,
		MetricsEnabled:   true,
		MetricsToken:     "int-metrics-secret",
	})

	doJSON := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	admin1Token := mustLogin(t, router, "v060-admin1@example.com", "secret123")

	// 1. Admin creates a new editor account.
	const initialMemberPass = "MemberInitPass99!"
	rec := doJSON(http.MethodPost, "/admin/users", admin1Token, fmt.Sprintf(
		`{"email":"V060-Member@Example.com","displayName":"V060 Member","role":"editor","password":%q}`,
		initialMemberPass,
	))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/users = %d; body=%s", rec.Code, rec.Body.String())
	}
	var member model.ManagedUser
	if err := json.Unmarshal(rec.Body.Bytes(), &member); err != nil {
		t.Fatalf("decode created user: %v", err)
	}
	createdUserIDs = append(createdUserIDs, member.ID)
	if member.Email != "v060-member@example.com" || member.Role != "editor" || !member.IsActive {
		t.Fatalf("unexpected created user: %+v", member)
	}

	// Duplicate email returns 409 user_email_conflict.
	dupRec := doJSON(http.MethodPost, "/admin/users", admin1Token,
		`{"email":"v060-member@example.com","displayName":"Dup","role":"editor","password":"AnotherPassword99!"}`)
	if dupRec.Code != http.StatusConflict || !strings.Contains(dupRec.Body.String(), `"error":"user_email_conflict"`) {
		t.Fatalf("duplicate create = %d %s, want 409 user_email_conflict", dupRec.Code, dupRec.Body.String())
	}

	// 2. List & filter users.
	listRec := doJSON(http.MethodGet, "/admin/users?q=v060-member&role=editor&status=active", admin1Token, "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/users = %d; body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp model.ManagedUserListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list users: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != member.ID {
		t.Fatalf("unexpected filtered users: %+v", listResp.Items)
	}

	// 2b. Admin creates and filters a read-only viewer account.
	viewerRec := doJSON(http.MethodPost, "/admin/users", admin1Token,
		`{"email":"v080-viewer@example.com","displayName":"V080 Viewer","role":"viewer","password":"ViewerPass99!"}`)
	if viewerRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/users viewer = %d; body=%s", viewerRec.Code, viewerRec.Body.String())
	}
	var viewerUser model.ManagedUser
	if err := json.Unmarshal(viewerRec.Body.Bytes(), &viewerUser); err != nil {
		t.Fatalf("decode viewer user: %v", err)
	}
	createdUserIDs = append(createdUserIDs, viewerUser.ID)
	if viewerUser.Role != "viewer" || !viewerUser.IsActive {
		t.Fatalf("unexpected viewer user: %+v", viewerUser)
	}
	viewerListRec := doJSON(http.MethodGet, "/admin/users?role=viewer&status=active", admin1Token, "")
	if viewerListRec.Code != http.StatusOK || !strings.Contains(viewerListRec.Body.String(), `"v080-viewer@example.com"`) {
		t.Fatalf("GET /admin/users?role=viewer = %d; body=%s", viewerListRec.Code, viewerListRec.Body.String())
	}

	// 3. Created member logs in; wrong currentPassword returns 403 invalid_credentials without invalidating the active session.
	memberToken1 := mustLogin(t, router, "v060-member@example.com", initialMemberPass)
	const rotatedMemberPass = "MemberRotatedPass88!"
	wrongPwRec := doJSON(http.MethodPost, "/me/password", memberToken1, fmt.Sprintf(
		`{"currentPassword":"WrongCurrentPass!","newPassword":%q}`,
		rotatedMemberPass,
	))
	if wrongPwRec.Code != http.StatusForbidden || !strings.Contains(wrongPwRec.Body.String(), `"error":"invalid_credentials"`) {
		t.Fatalf("wrong currentPassword = %d %s, want 403 invalid_credentials", wrongPwRec.Code, wrongPwRec.Body.String())
	}
	pwRec := doJSON(http.MethodPost, "/me/password", memberToken1, fmt.Sprintf(
		`{"currentPassword":%q,"newPassword":%q}`,
		initialMemberPass, rotatedMemberPass,
	))
	if pwRec.Code != http.StatusOK {
		t.Fatalf("POST /me/password = %d; body=%s", pwRec.Code, pwRec.Body.String())
	}

	// Prior token is invalidated immediately.
	staleRec := doJSON(http.MethodPost, "/me/sessions/revoke-all", memberToken1, fmt.Sprintf(`{"currentPassword":%q}`, rotatedMemberPass))
	if staleRec.Code != http.StatusUnauthorized {
		t.Fatalf("stale token after password change = %d, want 401; body=%s", staleRec.Code, staleRec.Body.String())
	}

	// Old password fails; new password succeeds.
	oldLogin := doJSON(http.MethodPost, "/auth/login", "", fmt.Sprintf(`{"email":"v060-member@example.com","password":%q}`, initialMemberPass))
	if oldLogin.Code != http.StatusUnauthorized {
		t.Fatalf("login with old password = %d, want 401", oldLogin.Code)
	}
	memberToken2 := mustLogin(t, router, "v060-member@example.com", rotatedMemberPass)

	// 4. Self-service revoke-all invalidates memberToken2 immediately.
	selfRevRec := doJSON(http.MethodPost, "/me/sessions/revoke-all", memberToken2, fmt.Sprintf(`{"currentPassword":%q}`, rotatedMemberPass))
	if selfRevRec.Code != http.StatusOK {
		t.Fatalf("POST /me/sessions/revoke-all = %d; body=%s", selfRevRec.Code, selfRevRec.Body.String())
	}
	staleAfterSelfRev := doJSON(http.MethodPost, "/me/sessions/revoke-all", memberToken2, fmt.Sprintf(`{"currentPassword":%q}`, rotatedMemberPass))
	if staleAfterSelfRev.Code != http.StatusUnauthorized {
		t.Fatalf("stale token after self revoke-all = %d, want 401", staleAfterSelfRev.Code)
	}

	// 5. Admin revoke-sessions invalidates member's fresh session immediately.
	memberToken3 := mustLogin(t, router, "v060-member@example.com", rotatedMemberPass)
	adminRevRec := doJSON(http.MethodPost, fmt.Sprintf("/admin/users/%d/revoke-sessions", member.ID), admin1Token, "")
	if adminRevRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/users/%d/revoke-sessions = %d; body=%s", member.ID, adminRevRec.Code, adminRevRec.Body.String())
	}
	staleAfterAdminRev := doJSON(http.MethodPost, "/me/sessions/revoke-all", memberToken3, fmt.Sprintf(`{"currentPassword":%q}`, rotatedMemberPass))
	if staleAfterAdminRev.Code != http.StatusUnauthorized {
		t.Fatalf("stale token after admin revoke-sessions = %d, want 401", staleAfterAdminRev.Code)
	}

	// 6. Admin self-action safeguards return 403 self_action_forbidden.
	selfDisableRec := doJSON(http.MethodPatch, fmt.Sprintf("/admin/users/%d", admin1ID), admin1Token, `{"isActive":false}`)
	if selfDisableRec.Code != http.StatusForbidden || !strings.Contains(selfDisableRec.Body.String(), `"error":"self_action_forbidden"`) {
		t.Fatalf("self disable = %d %s, want 403 self_action_forbidden", selfDisableRec.Code, selfDisableRec.Body.String())
	}
	selfRevokeRec := doJSON(http.MethodPost, fmt.Sprintf("/admin/users/%d/revoke-sessions", admin1ID), admin1Token, "")
	if selfRevokeRec.Code != http.StatusForbidden || !strings.Contains(selfRevokeRec.Body.String(), `"error":"self_action_forbidden"`) {
		t.Fatalf("self revoke = %d %s, want 403 self_action_forbidden", selfRevokeRec.Code, selfRevokeRec.Body.String())
	}

	// 7. Promote member to admin, then verify disabling admin1 succeeds while disabling last remaining admin is blocked.
	promoteRec := doJSON(http.MethodPatch, fmt.Sprintf("/admin/users/%d", member.ID), admin1Token, `{"role":"admin"}`)
	if promoteRec.Code != http.StatusOK {
		t.Fatalf("promote member = %d; body=%s", promoteRec.Code, promoteRec.Body.String())
	}
	admin2Token := mustLogin(t, router, "v060-member@example.com", rotatedMemberPass)

	// Snapshot any pre-existing active admins so last-admin test is deterministic even if other tests left none.
	var otherAdmins []uint64
	rows, err := db.Query(`select u.id from users u join roles r on r.id = u.role_id where r.name = 'admin' and u.is_active = 1 and u.id not in (?, ?)`, admin1ID, member.ID)
	if err != nil {
		t.Fatalf("query other active admins: %v", err)
	}
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan other active admin: %v", err)
		}
		otherAdmins = append(otherAdmins, id)
	}
	rows.Close()
	if len(otherAdmins) == 0 {
		// Disabling admin1 leaves member as sole active admin.
		disableAdmin1 := doJSON(http.MethodPatch, fmt.Sprintf("/admin/users/%d", admin1ID), admin2Token, `{"isActive":false}`)
		if disableAdmin1.Code != http.StatusOK {
			t.Fatalf("disable admin1 while admin2 active = %d; body=%s", disableAdmin1.Code, disableAdmin1.Body.String())
		}
		// Now promote a third check: service-level call attempting to disable sole active admin must hit last_admin_protected.
		inactive := false
		if _, err := userAdminSvc.UpdateUser(t.Context(), service.AuthenticatedUser{ID: admin1ID, Role: "admin"}, member.ID, model.UpdateUserRequest{IsActive: &inactive}); err != service.ErrLastAdminProtected {
			t.Fatalf("disable sole active admin err = %v, want ErrLastAdminProtected", err)
		}
	}

	// 8. Verify audit_events captured all user lifecycle actions without leaking any password.
	var eventCount int
	var leakedCount int
	if err := db.QueryRow(`
		select count(*),
		       coalesce(sum(case when cast(changes as char) like ? or cast(changes as char) like ? or cast(changes as char) like '%$argon2id$%' then 1 else 0 end), 0)
		from audit_events
		where actor_user_id in (?, ?)
		  and event_type in ('user.created', 'user.updated', 'user.password_changed', 'user.sessions_revoked')`,
		"%"+initialMemberPass+"%", "%"+rotatedMemberPass+"%", admin1ID, member.ID,
	).Scan(&eventCount, &leakedCount); err != nil {
		t.Fatalf("query user audit events: %v", err)
	}
	if eventCount < 4 {
		t.Fatalf("expected at least 4 user lifecycle audit events, got %d", eventCount)
	}
	if leakedCount != 0 {
		t.Fatalf("audit_events leaked password material in %d rows", leakedCount)
	}

	// 9. Verify /readyz against live MySQL.
	readyRec := doJSON(http.MethodGet, "/readyz", "", "")
	if readyRec.Code != http.StatusOK {
		t.Fatalf("GET /readyz = %d; body=%s", readyRec.Code, readyRec.Body.String())
	}
	var readyResp model.ReadinessResponse
	if err := json.Unmarshal(readyRec.Body.Bytes(), &readyResp); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	if readyResp.Status != "ready" || readyResp.SchemaVersion < expectedVersion || readyResp.ExpectedSchemaVersion != expectedVersion {
		t.Fatalf("unexpected /readyz response: %+v (expected >= %d)", readyResp, expectedVersion)
	}

	// 10. Verify /metrics exposes Prometheus text with DB stats and bounded chi route patterns.
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer int-metrics-secret")
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d; body=%s", mRec.Code, mRec.Body.String())
	}
	metricsBody := mRec.Body.String()
	for _, want := range []string{
		`controlhub_build_info{version="0.6.0-int"} 1`,
		`controlhub_db_open_connections `,
		`controlhub_http_requests_total{method="PATCH",route="/admin/users/{id}",status_class="2xx"}`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("/metrics missing expected metric %q:\n%s", want, metricsBody)
		}
	}
	if strings.Contains(metricsBody, fmt.Sprintf("/admin/users/%d", member.ID)) {
		t.Fatal("/metrics leaked raw user ID in route label instead of chi pattern")
	}
}
