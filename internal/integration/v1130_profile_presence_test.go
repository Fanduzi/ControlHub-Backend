//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

type mutableIntegrationClock struct {
	now time.Time
}

func (c *mutableIntegrationClock) Now() time.Time { return c.now }

func TestV1130ProfileAvatarAndPresenceMySQL(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "v1130-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v1130-editor@example.com", "editor")
	viewerID := insertAuthzTestUser(t, db, "v1130-viewer@example.com", "viewer")
	t.Cleanup(func() {
		for _, id := range []uint64{adminID, editorID, viewerID} {
			_, _ = db.Exec(`DELETE FROM user_presence_sessions WHERE user_id = ?`, id)
			_, _ = db.Exec(`DELETE FROM user_presence_daily_minutes WHERE user_id = ?`, id)
			_, _ = db.Exec(`DELETE FROM audit_events WHERE actor_user_id = ?`, id)
			deleteAuthzTestUser(t, db, id)
		}
	})

	// Pin a deterministic UTC clock for exact minute-bucket deduplication and range testing.
	clk := &mutableIntegrationClock{now: time.Date(2026, 12, 17, 10, 5, 10, 0, time.UTC)}

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret).WithClock(clk.Now)
	userAdminSvc := service.NewUserAdminService(userRepo, authSvc)
	presenceSvc := service.NewPresenceService(mysql.NewPresenceRepository(db), clk)

	router := api.NewRouter(api.Dependencies{
		AuthService:      authSvc,
		UserAdminService: userAdminSvc,
		PresenceService:  presenceSvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{
			Clock: clk.Now,
		},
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

	adminToken := mustLogin(t, router, "v1130-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v1130-editor@example.com", "secret123")
	viewerToken := mustLogin(t, router, "v1130-viewer@example.com", "secret123")

	// 1. Self-service profile & curated avatar persistence on real MySQL (migration 00067).
	getRec := doJSON(http.MethodGet, "/me/profile", editorToken, "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /me/profile = %d %s", getRec.Code, getRec.Body.String())
	}
	var prof model.UserProfileResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &prof); err != nil {
		t.Fatalf("decode GET /me/profile: %v", err)
	}
	if prof.UserID != editorID || prof.AvatarKey != "" {
		t.Fatalf("unexpected initial profile: %+v", prof)
	}

	patchRec := doJSON(http.MethodPatch, "/me/profile", editorToken, `{"displayName":"Editor Corgi","avatarKey":"corgi"}`)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /me/profile = %d %s", patchRec.Code, patchRec.Body.String())
	}
	if err := json.Unmarshal(patchRec.Body.Bytes(), &prof); err != nil {
		t.Fatalf("decode PATCH /me/profile: %v", err)
	}
	if prof.DisplayName != "Editor Corgi" || prof.AvatarKey != "corgi" {
		t.Fatalf("unexpected patched profile: %+v", prof)
	}

	// Verify login and /admin/users both reflect the persisted avatarKey and displayName.
	loginRec := doJSON(http.MethodPost, "/auth/login", "", `{"email":"v1130-editor@example.com","password":"secret123"}`)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /auth/login = %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp model.LoginResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode loginResp: %v", err)
	}
	if loginResp.AvatarKey != "corgi" || loginResp.DisplayName != "Editor Corgi" {
		t.Fatalf("login response missing persisted avatar/displayName: %+v", loginResp)
	}

	usersRec := doJSON(http.MethodGet, "/admin/users?q=v1130-editor", adminToken, "")
	if usersRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/users = %d %s", usersRec.Code, usersRec.Body.String())
	}
	var userList model.ManagedUserListResponse
	if err := json.Unmarshal(usersRec.Body.Bytes(), &userList); err != nil {
		t.Fatalf("decode userList: %v", err)
	}
	if len(userList.Items) != 1 || userList.Items[0].AvatarKey != "corgi" {
		t.Fatalf("GET /admin/users missing avatarKey=corgi: %+v", userList.Items)
	}

	// Non-allowlisted avatarKey is rejected with 400 validation_failed.
	badAvatarRec := doJSON(http.MethodPatch, "/me/profile", viewerToken, `{"avatarKey":"invalid-animal"}`)
	if badAvatarRec.Code != http.StatusBadRequest || !strings.Contains(badAvatarRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("invalid avatarKey = %d %s, want 400 validation_failed", badAvatarRec.Code, badAvatarRec.Body.String())
	}

	// 2. Presence heartbeat multi-client minute deduplication in real MySQL!
	hb1 := doJSON(http.MethodPost, "/presence/heartbeat", editorToken, `{"clientId":"editor-tab-0001","osLabel":"macOS"}`)
	if hb1.Code != http.StatusOK {
		t.Fatalf("heartbeat 1 = %d %s", hb1.Code, hb1.Body.String())
	}
	var hbResp model.PresenceHeartbeatResponse
	if err := json.Unmarshal(hb1.Body.Bytes(), &hbResp); err != nil {
		t.Fatalf("decode hb1: %v", err)
	}
	if !hbResp.OK || hbResp.OnlineCount != 1 || hbResp.TodayMinutes != 1 {
		t.Fatalf("hb1 = %+v, want ok=true onlineCount=1 todayMinutes=1", hbResp)
	}

	// Second tab for the SAME user 20s later in the SAME UTC minute (10:05:30) MUST NOT double-count!
	clk.now = clk.now.Add(20 * time.Second)
	hb2 := doJSON(http.MethodPost, "/presence/heartbeat", editorToken, `{"clientId":"editor-tab-0002","osLabel":"iOS"}`)
	if hb2.Code != http.StatusOK {
		t.Fatalf("heartbeat 2 = %d %s", hb2.Code, hb2.Body.String())
	}
	if err := json.Unmarshal(hb2.Body.Bytes(), &hbResp); err != nil {
		t.Fatalf("decode hb2: %v", err)
	}
	if hbResp.OnlineCount != 1 || hbResp.TodayMinutes != 1 {
		t.Fatalf("same-minute second tab double-counted in MySQL! got %+v", hbResp)
	}

	// Advance into the next UTC minute (10:06:05): editor increments to 2; viewer joins with 1.
	clk.now = time.Date(2026, 12, 17, 10, 6, 5, 0, time.UTC)
	hb3 := doJSON(http.MethodPost, "/presence/heartbeat", editorToken, `{"clientId":"editor-tab-0001","osLabel":"macOS"}`)
	if hb3.Code != http.StatusOK {
		t.Fatalf("heartbeat 3 = %d %s", hb3.Code, hb3.Body.String())
	}
	if err := json.Unmarshal(hb3.Body.Bytes(), &hbResp); err != nil {
		t.Fatalf("decode hb3: %v", err)
	}
	if hbResp.TodayMinutes != 2 {
		t.Fatalf("next-minute heartbeat todayMinutes = %d, want 2", hbResp.TodayMinutes)
	}

	hbViewer := doJSON(http.MethodPost, "/presence/heartbeat", viewerToken, `{"clientId":"viewer-win-0001","osLabel":"Windows"}`)
	if hbViewer.Code != http.StatusOK {
		t.Fatalf("viewer heartbeat = %d %s", hbViewer.Code, hbViewer.Body.String())
	}
	if err := json.Unmarshal(hbViewer.Body.Bytes(), &hbResp); err != nil {
		t.Fatalf("decode viewer hb: %v", err)
	}
	if hbResp.OnlineCount != 2 || hbResp.TodayMinutes != 1 {
		t.Fatalf("viewer hb = %+v, want onlineCount=2 todayMinutes=1", hbResp)
	}

	// Seed historical daily minutes for 5 days ago (inside 7d) and 15 days ago (only inside 30d).
	if _, err := db.Exec(`
		INSERT INTO user_presence_daily_minutes (user_id, activity_date, active_minutes, last_counted_bucket)
		VALUES
			(?, '2026-12-12', 10, '2026-12-12 09:00:00'),
			(?, '2026-12-02', 25, '2026-12-02 09:00:00')`,
		adminID, adminID,
	); err != nil {
		t.Fatalf("seed historical presence minutes: %v", err)
	}

	// 3. Verify GET /presence?range=today, 7d, 30d.
	readPresence := func(rng string) model.TeamPresenceResponse {
		t.Helper()
		rec := doJSON(http.MethodGet, "/presence?range="+rng, viewerToken, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /presence?range=%s = %d %s", rng, rec.Code, rec.Body.String())
		}
		var out model.TeamPresenceResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode GET /presence?range=%s: %v", rng, err)
		}
		return out
	}

	todayResp := readPresence("today")
	if todayResp.OnlineCount != 2 || len(todayResp.OnlineUsers) != 2 {
		t.Fatalf("today online users = %+v, want 2 deduplicated users", todayResp.OnlineUsers)
	}
	if todayResp.DurationSummary.TotalMinutes != 3 || todayResp.DurationSummary.ActiveUserCount != 2 {
		t.Fatalf("today durationSummary = %+v, want totalMinutes=3 activeUserCount=2", todayResp.DurationSummary)
	}
	if todayResp.DurationSummary.Items[0].UserID != editorID || todayResp.DurationSummary.Items[0].AvatarKey != "corgi" || todayResp.DurationSummary.Items[0].Minutes != 2 {
		t.Fatalf("expected editor first in today ranking: %+v", todayResp.DurationSummary.Items[0])
	}
	if todayResp.DurationSummary.Items[1].UserID != viewerID || !todayResp.DurationSummary.Items[1].IsCurrentUser || !todayResp.DurationSummary.Items[1].IsOnline {
		t.Fatalf("expected viewer second & marked isCurrentUser+isOnline: %+v", todayResp.DurationSummary.Items[1])
	}

	sevenDay := readPresence("7d")
	if sevenDay.DurationSummary.TotalMinutes != 13 || sevenDay.DurationSummary.ActiveUserCount != 3 {
		t.Fatalf("7d durationSummary = %+v, want totalMinutes=13 activeUserCount=3", sevenDay.DurationSummary)
	}
	if sevenDay.DurationSummary.Items[0].UserID != adminID || sevenDay.DurationSummary.Items[0].Minutes != 10 || sevenDay.DurationSummary.Items[0].IsOnline {
		t.Fatalf("expected offline admin first in 7d ranking: %+v", sevenDay.DurationSummary.Items[0])
	}

	thirtyDay := readPresence("30d")
	if thirtyDay.DurationSummary.TotalMinutes != 38 || thirtyDay.DurationSummary.Items[0].UserID != adminID || thirtyDay.DurationSummary.Items[0].Minutes != 35 {
		t.Fatalf("30d durationSummary = %+v, want totalMinutes=38 admin=35", thirtyDay.DurationSummary)
	}

	// 4. Stale session (>24h) is opportunistically pruned on next heartbeat.
	if _, err := db.Exec(`
		INSERT INTO user_presence_sessions (user_id, client_id, os_label, last_seen_at, created_at)
		VALUES (?, 'stale-session-old', 'Linux', '2026-12-15 00:00:00.000', '2026-12-15 00:00:00.000')`,
		adminID,
	); err != nil {
		t.Fatalf("seed stale session: %v", err)
	}
	clk.now = clk.now.Add(1 * time.Minute)
	if rec := doJSON(http.MethodPost, "/presence/heartbeat", viewerToken, `{"clientId":"viewer-win-0001","osLabel":"Windows"}`); rec.Code != http.StatusOK {
		t.Fatalf("prune trigger heartbeat = %d %s", rec.Code, rec.Body.String())
	}
	var staleCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM user_presence_sessions WHERE client_id = 'stale-session-old'`).Scan(&staleCount); err != nil {
		t.Fatalf("check stale session prune: %v", err)
	}
	if staleCount != 0 {
		t.Fatalf("stale session >24h was not pruned, count = %d", staleCount)
	}

	// 5. Verify migration 00067 Down refuses rollback when durable data exists and leaves schema & data intact.
	t.Run("migration_00067_populated_down_guard", func(t *testing.T) {
		guardDBName := uniqueImportDBName("v1130_guard")
		createDatabase(t, db, guardDBName)
		t.Cleanup(func() { dropDatabase(t, db, guardDBName) })

		guardDB := openNamedTestDB(t, guardDBName)
		goose.SetBaseFS(migrations.FS)
		defer goose.SetBaseFS(nil)
		if err := goose.SetDialect("mysql"); err != nil {
			t.Fatalf("goose.SetDialect: %v", err)
		}
		if err := goose.UpTo(guardDB, ".", 67); err != nil {
			t.Fatalf("goose.UpTo(67): %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 67)

		userID := insertAuthzTestUser(t, guardDB, "v1130-guard@example.com", "editor")
		if _, err := guardDB.Exec(`UPDATE users SET avatar_key = 'corgi' WHERE id = ?`, userID); err != nil {
			t.Fatalf("seed avatar_key: %v", err)
		}
		if _, err := guardDB.Exec(`
			INSERT INTO user_presence_daily_minutes (user_id, activity_date, active_minutes, last_counted_bucket)
			VALUES (?, '2026-12-17', 5, '2026-12-17 10:00:00')`, userID); err != nil {
			t.Fatalf("seed daily minutes: %v", err)
		}
		if _, err := guardDB.Exec(`
			INSERT INTO user_presence_sessions (user_id, client_id, os_label, last_seen_at, created_at)
			VALUES (?, 'transient-tab-1', 'macOS', '2026-12-17 10:00:00.000', '2026-12-17 10:00:00.000')`, userID); err != nil {
			t.Fatalf("seed transient session: %v", err)
		}

		// Refused when user_presence_daily_minutes is populated; schema and data stay intact.
		if err := goose.DownTo(guardDB, ".", 66); err == nil || !strings.Contains(err.Error(), "user_presence_daily_minutes") {
			t.Fatalf("expected DownTo(66) refused for user_presence_daily_minutes, got %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 67)
		if !tableExists(t, guardDB, "user_presence_daily_minutes") || !tableExists(t, guardDB, "user_presence_sessions") || !columnExists(t, guardDB, "users", "avatar_key") {
			t.Fatal("refused rollback must leave 00067 schema intact")
		}
		var mins int
		if err := guardDB.QueryRow(`SELECT active_minutes FROM user_presence_daily_minutes WHERE user_id = ?`, userID).Scan(&mins); err != nil || mins != 5 {
			t.Fatalf("daily minutes row altered after refused rollback: mins=%d err=%v", mins, err)
		}

		// Clear daily minutes but keep non-default avatar_key -> still refused!
		if _, err := guardDB.Exec(`DELETE FROM user_presence_daily_minutes`); err != nil {
			t.Fatalf("clear daily minutes: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 66); err == nil || !strings.Contains(err.Error(), "avatar_key") {
			t.Fatalf("expected DownTo(66) refused for users.avatar_key, got %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 67)
		var avatar string
		if err := guardDB.QueryRow(`SELECT avatar_key FROM users WHERE id = ?`, userID).Scan(&avatar); err != nil || avatar != "corgi" {
			t.Fatalf("avatar_key altered after refused rollback: avatar=%q err=%v", avatar, err)
		}

		// Clear avatar_key (leaving transient user_presence_sessions row) -> rollback succeeds cleanly!
		if _, err := guardDB.Exec(`UPDATE users SET avatar_key = '' WHERE id = ?`, userID); err != nil {
			t.Fatalf("clear avatar_key: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 66); err != nil {
			t.Fatalf("clean DownTo(66) with only transient session failed: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 66)
		if tableExists(t, guardDB, "user_presence_daily_minutes") || tableExists(t, guardDB, "user_presence_sessions") || columnExists(t, guardDB, "users", "avatar_key") {
			t.Fatal("00067 schema objects must be dropped after clean DownTo(66)")
		}
		if err := goose.UpTo(guardDB, ".", 67); err != nil {
			t.Fatalf("re-apply UpTo(67) after clean rollback: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 67)
	})
}
