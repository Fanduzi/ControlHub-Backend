package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type fixedPresenceClock struct {
	now time.Time
}

func (c *fixedPresenceClock) Now() time.Time { return c.now }

type memoryPresenceRepo struct {
	users    map[uint64]model.ManagedUser
	sessions map[string]struct {
		userID   uint64
		clientID string
		osLabel  string
		lastSeen time.Time
	}
	daily map[string]struct {
		userID            uint64
		activityDate      string
		activeMinutes     int
		lastCountedBucket time.Time
	}
}

func newMemoryPresenceRepo() *memoryPresenceRepo {
	return &memoryPresenceRepo{
		users: map[uint64]model.ManagedUser{
			1: {ID: 1, Email: "admin@example.com", DisplayName: "Alice Admin", AvatarKey: "corgi", Role: "admin", IsActive: true},
			2: {ID: 2, Email: "editor@example.com", DisplayName: "Bob Editor", AvatarKey: "shiba", Role: "editor", IsActive: true},
			3: {ID: 3, Email: "disabled@example.com", DisplayName: "Disabled", AvatarKey: "cat", Role: "viewer", IsActive: false},
		},
		sessions: make(map[string]struct {
			userID   uint64
			clientID string
			osLabel  string
			lastSeen time.Time
		}),
		daily: make(map[string]struct {
			userID            uint64
			activityDate      string
			activeMinutes     int
			lastCountedBucket time.Time
		}),
	}
}

func (r *memoryPresenceRepo) RecordHeartbeat(_ context.Context, userID uint64, clientID, osLabel string, nowUTC, onlineCutoffUTC, pruneCutoffUTC time.Time) (int, int, error) {
	key := strings.Join([]string{time.Unix(int64(userID), 0).Format("2006"), clientID}, "|")
	sessKey := key + "|" + string(rune(userID))
	s := r.sessions[sessKey]
	s.userID = userID
	s.clientID = clientID
	if osLabel != "" || s.osLabel == "" {
		s.osLabel = osLabel
	}
	if nowUTC.After(s.lastSeen) {
		s.lastSeen = nowUTC
	}
	r.sessions[sessKey] = s

	bucket := nowUTC.UTC().Truncate(time.Minute)
	dateStr := bucket.Format("2006-01-02")
	dKey := dateStr + "|" + string(rune(userID))
	d, exists := r.daily[dKey]
	if !exists {
		d.userID = userID
		d.activityDate = dateStr
		d.activeMinutes = 1
		d.lastCountedBucket = bucket
	} else if d.lastCountedBucket.Before(bucket) {
		d.activeMinutes++
		d.lastCountedBucket = bucket
	}
	r.daily[dKey] = d

	for k, v := range r.sessions {
		if v.lastSeen.Before(pruneCutoffUTC) {
			delete(r.sessions, k)
		}
	}

	onlineUsers := make(map[uint64]struct{})
	for _, v := range r.sessions {
		if !v.lastSeen.Before(onlineCutoffUTC) {
			if u, ok := r.users[v.userID]; ok && u.IsActive {
				onlineUsers[v.userID] = struct{}{}
			}
		}
	}
	return len(onlineUsers), d.activeMinutes, nil
}

func (r *memoryPresenceRepo) ListOnlineUsers(_ context.Context, onlineCutoffUTC time.Time, todayDateUTC string) ([]model.OnlineUserPresence, error) {
	best := make(map[uint64]struct {
		osLabel  string
		lastSeen time.Time
		clientID string
	})
	for _, s := range r.sessions {
		if s.lastSeen.Before(onlineCutoffUTC) {
			continue
		}
		u, ok := r.users[s.userID]
		if !ok || !u.IsActive {
			continue
		}
		cur, exists := best[s.userID]
		if !exists || s.lastSeen.After(cur.lastSeen) || (s.lastSeen.Equal(cur.lastSeen) && s.clientID > cur.clientID) {
			best[s.userID] = struct {
				osLabel  string
				lastSeen time.Time
				clientID string
			}{osLabel: s.osLabel, lastSeen: s.lastSeen, clientID: s.clientID}
		}
	}
	out := make([]model.OnlineUserPresence, 0, len(best))
	for uid, info := range best {
		u := r.users[uid]
		todayMin := r.daily[todayDateUTC+"|"+string(rune(uid))].activeMinutes
		out = append(out, model.OnlineUserPresence{
			UserID:       uid,
			DisplayName:  u.DisplayName,
			AvatarKey:    u.AvatarKey,
			Role:         u.Role,
			OSLabel:      info.osLabel,
			LastSeenAt:   info.lastSeen,
			TodayMinutes: todayMin,
		})
	}
	return out, nil
}

func (r *memoryPresenceRepo) ListDurationStats(_ context.Context, startDateUTC, endDateUTC string) ([]model.UserDurationStat, error) {
	totals := make(map[uint64]int)
	for _, d := range r.daily {
		if d.activityDate >= startDateUTC && d.activityDate <= endDateUTC {
			if u, ok := r.users[d.userID]; ok && u.IsActive {
				totals[d.userID] += d.activeMinutes
			}
		}
	}
	out := make([]model.UserDurationStat, 0, len(totals))
	for uid, mins := range totals {
		u := r.users[uid]
		out = append(out, model.UserDurationStat{
			UserID:      uid,
			DisplayName: u.DisplayName,
			AvatarKey:   u.AvatarKey,
			Role:        u.Role,
			Minutes:     mins,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minutes > out[j].Minutes })
	return out, nil
}

func TestUserAdminServiceOwnProfileAndAvatarValidation(t *testing.T) {
	repo := newMemoryUserAdminRepo()
	auth := NewAuthService(nil, "test-signing-secret-must-be-32-bytes!!")
	svc := NewUserAdminService(repo, auth)
	actor := AuthenticatedUser{ID: 2, Role: "editor", Email: "editor@example.com"}

	// Initial read.
	prof, err := svc.GetOwnProfile(context.Background(), actor)
	if err != nil {
		t.Fatalf("GetOwnProfile: %v", err)
	}
	if prof.UserID != 2 || prof.DisplayName != "Platform Editor" || prof.AvatarKey != "" {
		t.Fatalf("unexpected initial profile: %+v", prof)
	}

	// Update displayName and allowlisted avatarKey; authorization_version must stay unchanged.
	newName := "  Platform Lead  "
	newAvatar := "corgi"
	updated, err := svc.UpdateOwnProfile(context.Background(), actor, model.UpdateOwnProfileRequest{
		DisplayName: &newName,
		AvatarKey:   &newAvatar,
	})
	if err != nil {
		t.Fatalf("UpdateOwnProfile: %v", err)
	}
	if updated.DisplayName != "Platform Lead" || updated.AvatarKey != "corgi" {
		t.Fatalf("unexpected updated profile: %+v", updated)
	}
	if repo.authzVer[2] != 1 {
		t.Fatalf("profile update unexpectedly rotated authorization_version to %d", repo.authzVer[2])
	}
	if len(repo.auditLog) != 1 || repo.auditLog[0].eventType != "user.profile_updated" {
		t.Fatalf("expected 1 user.profile_updated audit, got %+v", repo.auditLog)
	}

	// No-op empty patch succeeds without extra audit event.
	noop, err := svc.UpdateOwnProfile(context.Background(), actor, model.UpdateOwnProfileRequest{})
	if err != nil || noop.AvatarKey != "corgi" {
		t.Fatalf("no-op patch failed: prof=%+v err=%v", noop, err)
	}
	if len(repo.auditLog) != 1 {
		t.Fatalf("no-op patch should not emit audit event, got %d", len(repo.auditLog))
	}

	// Resetting avatarKey to "" succeeds.
	emptyAvatar := ""
	cleared, err := svc.UpdateOwnProfile(context.Background(), actor, model.UpdateOwnProfileRequest{AvatarKey: &emptyAvatar})
	if err != nil || cleared.AvatarKey != "" {
		t.Fatalf("clearing avatar failed: prof=%+v err=%v", cleared, err)
	}

	// Non-allowlisted avatarKey fails validation.
	badAvatar := "../etc/passwd"
	if _, err := svc.UpdateOwnProfile(context.Background(), actor, model.UpdateOwnProfileRequest{AvatarKey: &badAvatar}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid avatarKey err = %v, want ErrValidationFailed", err)
	}

	// Control char in displayName fails validation.
	badName := "Bad\nName"
	if _, err := svc.UpdateOwnProfile(context.Background(), actor, model.UpdateOwnProfileRequest{DisplayName: &badName}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("control-char displayName err = %v, want ErrValidationFailed", err)
	}
}

func TestPresenceServiceMultiTabDeduplicationAndRanges(t *testing.T) {
	clk := &fixedPresenceClock{now: time.Date(2026, 12, 17, 2, 15, 10, 0, time.UTC)}
	repo := newMemoryPresenceRepo()
	svc := NewPresenceService(repo, clk)
	alice := AuthenticatedUser{ID: 1, Role: "admin"}
	bob := AuthenticatedUser{ID: 2, Role: "editor"}

	// Validation checks.
	if _, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "short"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("short clientId err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "bad client id!"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid chars clientId err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "tab-valid-001", OSLabel: strings.Repeat("x", 33)}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("long osLabel err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.GetPresence(context.Background(), alice, "90d"); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid range err = %v, want ErrValidationFailed", err)
	}

	// Two tabs for Alice in the SAME UTC minute must count only 1 active minute.
	resp1, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "alice-tab-1", OSLabel: "macOS"})
	if err != nil {
		t.Fatalf("heartbeat tab1: %v", err)
	}
	if !resp1.OK || resp1.OnlineCount != 1 || resp1.TodayMinutes != 1 {
		t.Fatalf("unexpected tab1 response: %+v", resp1)
	}

	clk.now = clk.now.Add(25 * time.Second) // Still 02:15 UTC
	resp2, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "alice-tab-2", OSLabel: "iOS"})
	if err != nil {
		t.Fatalf("heartbeat tab2: %v", err)
	}
	if resp2.OnlineCount != 1 || resp2.TodayMinutes != 1 {
		t.Fatalf("same-minute second tab double-counted: %+v", resp2)
	}

	// Next minute: Bob joins and Alice sends another heartbeat -> Alice gets minute 2.
	clk.now = time.Date(2026, 12, 17, 2, 16, 5, 0, time.UTC)
	if _, err := svc.Heartbeat(context.Background(), bob, model.PresenceHeartbeatRequest{ClientID: "bob-linux-1", OSLabel: "Linux"}); err != nil {
		t.Fatalf("bob heartbeat: %v", err)
	}
	resp3, err := svc.Heartbeat(context.Background(), alice, model.PresenceHeartbeatRequest{ClientID: "alice-tab-1", OSLabel: "macOS"})
	if err != nil {
		t.Fatalf("alice next-minute heartbeat: %v", err)
	}
	if resp3.OnlineCount != 2 || resp3.TodayMinutes != 2 {
		t.Fatalf("expected onlineCount=2 todayMinutes=2, got %+v", resp3)
	}

	// Verify GET /presence deduplicates Alice, sets isCurrentUser, and orders durationSummary descending.
	summary, err := svc.GetPresence(context.Background(), bob, "")
	if err != nil {
		t.Fatalf("GetPresence: %v", err)
	}
	if summary.Range != "today" || summary.OnlineWindowSeconds != 120 || summary.OnlineCount != 2 {
		t.Fatalf("unexpected summary header: %+v", summary)
	}
	if summary.DurationSummary.TotalMinutes != 3 || summary.DurationSummary.ActiveUserCount != 2 {
		t.Fatalf("unexpected duration summary totals: %+v", summary.DurationSummary)
	}
	if summary.DurationSummary.Items[0].UserID != 1 || summary.DurationSummary.Items[0].Minutes != 2 || summary.DurationSummary.Items[0].IsCurrentUser {
		t.Fatalf("unexpected first item: %+v", summary.DurationSummary.Items[0])
	}
	if summary.DurationSummary.Items[1].UserID != 2 || !summary.DurationSummary.Items[1].IsCurrentUser || !summary.DurationSummary.Items[1].IsOnline {
		t.Fatalf("unexpected second item: %+v", summary.DurationSummary.Items[1])
	}

	// Advance 3 minutes -> both expire from online window, but remain in 7d durationSummary with isOnline=false.
	clk.now = clk.now.Add(3 * time.Minute)
	afterExpiry, err := svc.GetPresence(context.Background(), alice, "7d")
	if err != nil {
		t.Fatalf("GetPresence 7d: %v", err)
	}
	if afterExpiry.OnlineCount != 0 || len(afterExpiry.OnlineUsers) != 0 {
		t.Fatalf("expected 0 online users after 3m idle, got %+v", afterExpiry)
	}
	if afterExpiry.DurationSummary.TotalMinutes != 3 || afterExpiry.DurationSummary.Items[0].IsOnline {
		t.Fatalf("expected offline historical stats in 7d range, got %+v", afterExpiry.DurationSummary)
	}
}

func TestAIProxyServiceSSRFBlockingAndProviderDispatch(t *testing.T) {
	t.Run("default policy blocks HTTP, loopback, RFC1918, and cloud metadata", func(t *testing.T) {
		svc := NewAIProxyService(nil)
		blockedURLs := []string{
			"http://api.openai.com/v1",
			"https://127.0.0.1:8443/v1",
			"https://localhost:11434/v1",
			"https://10.0.0.5/v1",
			"https://192.168.1.10/v1",
			"https://169.254.169.254/latest/meta-data",
			"https://metadata.google.internal/computeMetadata/v1",
			"https://100.100.100.200/latest/meta-data",
		}
		for _, target := range blockedURLs {
			_, err := svc.Chat(context.Background(), model.AIProxyChatRequest{
				Provider: model.AIProxyProviderOpenAI,
				BaseURL:  target,
				APIKey:   "sk-secret-do-not-echo",
				Model:    "gpt-4o-mini",
				Messages: []model.AIProxyMessage{{Role: "user", Content: "ping"}},
			})
			if !errors.Is(err, ErrAIProxySSRFBlocked) {
				t.Fatalf("baseUrl=%q err=%v, want ErrAIProxySSRFBlocked", target, err)
			}
			if strings.Contains(err.Error(), "sk-secret-do-not-echo") {
				t.Fatalf("error leaked apiKey: %v", err)
			}
		}
	})

	t.Run("allowlist rejects cloud metadata targets unconditionally", func(t *testing.T) {
		for _, bad := range []string{"169.254.169.254", "metadata.google.internal", "http://169.254.169.254:80", "100.100.100.200"} {
			if _, err := ParseAIProxyAllowlistEntry(bad); err == nil {
				t.Fatalf("ParseAIProxyAllowlistEntry(%q) succeeded, must reject metadata target", bad)
			}
		}
	})

	t.Run("OpenAI dispatch, auth failure mapping, and redirect refusal", func(t *testing.T) {
		var sawAuth string
		var sawModel string
		mode := "ok"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			sawAuth = r.Header.Get("Authorization")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sawModel, _ = body["model"].(string)
			switch mode {
			case "auth_fail":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid sk-secret-openai-key"}}`))
			case "auth_forbidden":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"forbidden sk-secret-openai-key"}}`))
			case "redirect":
				http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
			case "upstream_500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`internal trace`))
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "gpt-4o-mini-2026",
					"choices": []map[string]any{
						{"message": map[string]any{"role": "assistant", "content": "Hello from OpenAI!"}},
					},
					"usage": map[string]any{"prompt_tokens": 18, "completion_tokens": 7},
				})
			}
		}))
		defer srv.Close()

		// Without allowlist, loopback test server is blocked.
		defaultSvc := NewAIProxyService(nil)
		if _, err := defaultSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderOpenAI,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-secret-openai-key",
			Model:    "gpt-4o-mini",
			Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
		}); !errors.Is(err, ErrAIProxySSRFBlocked) {
			t.Fatalf("expected SSRF block without allowlist, got %v", err)
		}

		// With explicit allowlist origin, dispatch succeeds.
		allowSvc := NewAIProxyService([]string{srv.URL})
		temp := 0.3
		maxTok := 512
		resp, err := allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider:    model.AIProxyProviderOpenAI,
			BaseURL:     srv.URL + "/v1",
			APIKey:      "sk-secret-openai-key",
			Model:       "gpt-4o-mini",
			Messages:    []model.AIProxyMessage{{Role: "system", Content: "be concise"}, {Role: "user", Content: "hi"}},
			Temperature: &temp,
			MaxTokens:   &maxTok,
		})
		if err != nil {
			t.Fatalf("allowlisted OpenAI Chat: %v", err)
		}
		if sawAuth != "Bearer sk-secret-openai-key" || sawModel != "gpt-4o-mini" {
			t.Fatalf("unexpected upstream request auth=%q model=%q", sawAuth, sawModel)
		}
		if resp.Content != "Hello from OpenAI!" || resp.Model != "gpt-4o-mini-2026" || resp.Usage == nil || resp.Usage.PromptTokens != 18 || resp.Usage.CompletionTokens != 7 {
			t.Fatalf("unexpected OpenAI response: %+v", resp)
		}

		mode = "auth_fail"
		_, err = allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderOpenAI,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-secret-openai-key",
			Model:    "gpt-4o-mini",
			Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
		})
		if !errors.Is(err, ErrAIProxyAuthFailed) || strings.Contains(err.Error(), "sk-secret-openai-key") {
			t.Fatalf("auth failure 401 err=%v, want sanitized ErrAIProxyAuthFailed", err)
		}

		mode = "auth_forbidden"
		_, err = allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderOpenAI,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-secret-openai-key",
			Model:    "gpt-4o-mini",
			Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
		})
		if !errors.Is(err, ErrAIProxyAuthFailed) || strings.Contains(err.Error(), "sk-secret-openai-key") {
			t.Fatalf("auth failure 403 err=%v, want sanitized ErrAIProxyAuthFailed", err)
		}

		mode = "redirect"
		_, err = allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderOpenAI,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-secret-openai-key",
			Model:    "gpt-4o-mini",
			Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
		})
		if !errors.Is(err, ErrAIProxySSRFBlocked) {
			t.Fatalf("redirect err=%v, want ErrAIProxySSRFBlocked", err)
		}

		mode = "upstream_500"
		_, err = allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderOpenAI,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-secret-openai-key",
			Model:    "gpt-4o-mini",
			Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
		})
		if !errors.Is(err, ErrAIProxyUpstreamError) {
			t.Fatalf("500 err=%v, want ErrAIProxyUpstreamError", err)
		}
	})

	t.Run("Anthropic dispatch extracts system prompt and normalizes usage", func(t *testing.T) {
		var sawKey, sawVer, sawSystem string
		var sawMsgCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" {
				http.NotFound(w, r)
				return
			}
			sawKey = r.Header.Get("x-api-key")
			sawVer = r.Header.Get("anthropic-version")
			var body struct {
				System   string                 `json:"system"`
				Messages []model.AIProxyMessage `json:"messages"`
				MaxTok   int                    `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sawSystem = body.System
			sawMsgCount = len(body.Messages)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "claude-3-7-sonnet",
				"content": []map[string]any{
					{"type": "text", "text": "Part 1. "},
					{"type": "text", "text": "Part 2."},
				},
				"usage": map[string]any{"input_tokens": 42, "output_tokens": 19},
			})
		}))
		defer srv.Close()

		allowSvc := NewAIProxyService([]string{srv.URL})
		resp, err := allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderAnthropic,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-ant-test-key",
			Model:    "claude-3-7-sonnet",
			Messages: []model.AIProxyMessage{
				{Role: "system", Content: "You are a DBA assistant."},
				{Role: "user", Content: "Explain EXPLAIN."},
			},
		})
		if err != nil {
			t.Fatalf("Anthropic Chat: %v", err)
		}
		if sawKey != "sk-ant-test-key" || sawVer != aiProxyAnthropicVersion || sawSystem != "You are a DBA assistant." || sawMsgCount != 1 {
			t.Fatalf("unexpected Anthropic upstream payload: key=%q ver=%q sys=%q msgs=%d", sawKey, sawVer, sawSystem, sawMsgCount)
		}
		if resp.Content != "Part 1. Part 2." || resp.Usage == nil || resp.Usage.PromptTokens != 42 || resp.Usage.CompletionTokens != 19 {
			t.Fatalf("unexpected Anthropic response: %+v", resp)
		}

		// System-only message list must fail validation for Anthropic.
		if _, err := allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
			Provider: model.AIProxyProviderAnthropic,
			BaseURL:  srv.URL + "/v1",
			APIKey:   "sk-ant-test-key",
			Model:    "claude-3-7-sonnet",
			Messages: []model.AIProxyMessage{{Role: "system", Content: "Only system"}},
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("Anthropic system-only err = %v, want ErrValidationFailed", err)
		}
	})

	t.Run("malformed HTTP 200 payloads rejected as upstream errors for OpenAI and Anthropic", func(t *testing.T) {
		var responseBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(responseBody))
		}))
		defer srv.Close()

		allowSvc := NewAIProxyService([]string{srv.URL})
		for name, payload := range map[string]string{
			"empty object":            `{}`,
			"error envelope":          `{"error":{"message":"gateway rate limited"}}`,
			"empty choices":           `{"choices":[]}`,
			"missing message":         `{"choices":[{}]}`,
			"missing message content": `{"choices":[{"message":{"role":"assistant"}}]}`,
			"null message content":    `{"choices":[{"message":{"role":"assistant","content":null}}]}`,
		} {
			t.Run("openai/"+name, func(t *testing.T) {
				responseBody = payload
				_, err := allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
					Provider: model.AIProxyProviderOpenAI,
					BaseURL:  srv.URL + "/v1",
					APIKey:   "sk-openai-malformed",
					Model:    "gpt-4o-mini",
					Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
				})
				if !errors.Is(err, ErrAIProxyUpstreamError) {
					t.Fatalf("OpenAI malformed 200 (%s) err = %v, want ErrAIProxyUpstreamError", payload, err)
				}
			})
		}

		for name, payload := range map[string]string{
			"empty object":          `{}`,
			"error envelope":        `{"error":{"type":"overloaded_error","message":"busy"}}`,
			"type error envelope":   `{"type":"error","error":{"message":"busy"}}`,
			"empty content array":   `{"type":"message","content":[]}`,
			"non-text content only": `{"type":"message","content":[{"type":"unknown"}]}`,
		} {
			t.Run("anthropic/"+name, func(t *testing.T) {
				responseBody = payload
				_, err := allowSvc.Chat(context.Background(), model.AIProxyChatRequest{
					Provider: model.AIProxyProviderAnthropic,
					BaseURL:  srv.URL + "/v1",
					APIKey:   "sk-ant-malformed",
					Model:    "claude-3-7-sonnet",
					Messages: []model.AIProxyMessage{{Role: "user", Content: "hi"}},
				})
				if !errors.Is(err, ErrAIProxyUpstreamError) {
					t.Fatalf("Anthropic malformed 200 (%s) err = %v, want ErrAIProxyUpstreamError", payload, err)
				}
			})
		}
	})
}
