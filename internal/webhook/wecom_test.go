package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

func TestRedactURL_MasksSecretQueryParams(t *testing.T) {
	got := RedactURL("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=693a91f6-7xxx-4bc4-97a0-0ec2sifa5aaa&debug=1")
	if strings.Contains(got, "693a91f6") || strings.Contains(got, "0ec2sifa5aaa") {
		t.Fatalf("RedactURL leaked secret key: %q", got)
	}
	if !strings.Contains(got, "key=****5aaa") {
		t.Fatalf("RedactURL = %q, expected redacted suffix key=****5aaa", got)
	}
	if !strings.HasPrefix(got, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?") {
		t.Fatalf("RedactURL altered scheme/host/path: %q", got)
	}

	gotShort := RedactURL("https://oapi.dingtalk.com/robot/send?access_token=abc")
	if strings.Contains(gotShort, "abc") || !strings.Contains(gotShort, "access_token=****") {
		t.Fatalf("short token not masked safely: %q", gotShort)
	}

	// P1-2: Slack path-embedded webhook secrets (/services/T.../B.../TOKEN).
	gotSlack := RedactURL("https://hooks.slack.com/services/T12345678/B87654321/superSecretSlackToken1234")
	if strings.Contains(gotSlack, "T12345678") || strings.Contains(gotSlack, "B87654321") || strings.Contains(gotSlack, "superSecretSlackToken") {
		t.Fatalf("RedactURL leaked Slack path secrets: %q", gotSlack)
	}
	if gotSlack != "https://hooks.slack.com/services/****/****/****1234" {
		t.Fatalf("RedactURL(slack) = %q, want https://hooks.slack.com/services/****/****/****1234", gotSlack)
	}

	// P1-2: Feishu / Lark path-embedded webhook secrets (/open-apis/bot/v2/hook/<token>).
	gotFeishu := RedactURL("https://open.feishu.cn/open-apis/bot/v2/hook/9a8b7c6d-1234-5678-90ab-cdef12345678")
	if strings.Contains(gotFeishu, "9a8b7c6d") || strings.Contains(gotFeishu, "90ab") {
		t.Fatalf("RedactURL leaked Feishu path token: %q", gotFeishu)
	}
	if gotFeishu != "https://open.feishu.cn/open-apis/bot/v2/hook/****5678" {
		t.Fatalf("RedactURL(feishu) = %q, want https://open.feishu.cn/open-apis/bot/v2/hook/****5678", gotFeishu)
	}

	// Lark international domain, Slack GovCloud, Slack proxy/test host, Discord, and idempotency.
	gotLark := RedactURL("https://open.larksuite.com/open-apis/bot/v2/hook/lark-secret-token-abcd?sign=rawsign9999")
	if strings.Contains(gotLark, "lark-secret") || strings.Contains(gotLark, "rawsign") {
		t.Fatalf("RedactURL leaked Lark path or query token: %q", gotLark)
	}
	if gotLark != "https://open.larksuite.com/open-apis/bot/v2/hook/****abcd?sign=****9999" {
		t.Fatalf("RedactURL(lark) = %q", gotLark)
	}
	gotSlackGov := RedactURL("https://hooks.slack-gov.com/services/T1111/B2222/govSecret9876")
	if gotSlackGov != "https://hooks.slack-gov.com/services/****/****/****9876" {
		t.Fatalf("RedactURL(slack-gov) = %q", gotSlackGov)
	}
	gotSlackProxy := RedactURL("http://127.0.0.1:18080/services/T12345678/B87654321/localSecretToken4321")
	if gotSlackProxy != "http://127.0.0.1:18080/services/****/****/****4321" {
		t.Fatalf("RedactURL(slack-proxy) = %q", gotSlackProxy)
	}
	gotDiscord := RedactURL("https://discord.com/api/webhooks/1234567890/superSecretDiscordToken5555")
	if gotDiscord != "https://discord.com/api/webhooks/****/****5555" {
		t.Fatalf("RedactURL(discord) = %q", gotDiscord)
	}

	// P0-3: Versioned Discord APIs, official subdomains, trailing suffixes, double-slashes,
	// dot-segments, proxy-prefixed paths, and URL-encoded DingTalk/path tokens.
	p03Cases := []struct {
		name      string
		raw       string
		want      string
		forbidden []string
	}{
		{
			name:      "discord v10",
			raw:       "https://discord.com/api/v10/webhooks/1234567890/superSecretDiscordToken5555",
			want:      "https://discord.com/api/v10/webhooks/****/****5555",
			forbidden: []string{"1234567890", "superSecretDiscordToken"},
		},
		{
			name:      "discord canary subdomain",
			raw:       "https://canary.discord.com/api/webhooks/1234567890/superSecretDiscordToken5555",
			want:      "https://canary.discord.com/api/webhooks/****/****5555",
			forbidden: []string{"1234567890", "superSecretDiscordToken"},
		},
		{
			name:      "discord ptb v9 with slack suffix",
			raw:       "https://ptb.discord.com/api/v9/webhooks/1234567890/superSecretDiscordToken5555/slack",
			want:      "https://ptb.discord.com/api/v9/webhooks/****/****5555/slack",
			forbidden: []string{"1234567890", "superSecretDiscordToken"},
		},
		{
			name:      "discordapp www v8 with github suffix",
			raw:       "https://www.discordapp.com/api/v8/webhooks/1234567890/superSecretDiscordToken5555/github",
			want:      "https://www.discordapp.com/api/v8/webhooks/****/****5555/github",
			forbidden: []string{"1234567890", "superSecretDiscordToken"},
		},
		{
			name:      "proxied discord snowflake",
			raw:       "https://proxy.corp.example/discord/api/v10/webhooks/123456789012345678/superSecretDiscordToken5555",
			want:      "https://proxy.corp.example/discord/api/v10/webhooks/****/****5555",
			forbidden: []string{"123456789012345678", "superSecretDiscordToken"},
		},
		{
			name:      "slack double slash",
			raw:       "https://hooks.slack.com//services/T12345678/B87654321/superSecretToken9999",
			want:      "https://hooks.slack.com/services/****/****/****9999",
			forbidden: []string{"T12345678", "B87654321", "superSecretToken"},
		},
		{
			name:      "feishu double slash",
			raw:       "https://open.feishu.cn//open-apis/bot/v2/hook/secret-token-12345678",
			want:      "https://open.feishu.cn/open-apis/bot/v2/hook/****5678",
			forbidden: []string{"secret-token", "1234"},
		},
		{
			name:      "feishu dot segment",
			raw:       "https://open.feishu.cn/./open-apis/bot/v2/hook/secret-token-12345678",
			want:      "https://open.feishu.cn/open-apis/bot/v2/hook/****5678",
			forbidden: []string{"secret-token", "1234"},
		},
		{
			name:      "proxy-prefixed slack",
			raw:       "https://proxy.corp.example/slack/services/T12345678/B87654321/superSecretToken9999",
			want:      "https://proxy.corp.example/slack/services/****/****/****9999",
			forbidden: []string{"T12345678", "B87654321", "superSecretToken"},
		},
		{
			name:      "proxy-prefixed enterprise grid slack",
			raw:       "https://proxy.corp.example/slack/services/E12345678/T12345678/B87654321/superSecretToken9999",
			want:      "https://proxy.corp.example/slack/services/****/****/****/****9999",
			forbidden: []string{"E12345678", "T12345678", "B87654321", "superSecretToken"},
		},
		{
			name:      "proxy-prefixed feishu",
			raw:       "https://proxy.corp.example/feishu/open-apis/bot/v2/hook/secret-token-12345678",
			want:      "https://proxy.corp.example/feishu/open-apis/bot/v2/hook/****5678",
			forbidden: []string{"secret-token", "1234"},
		},
		{
			name:      "dingtalk base64 encoded plus and equals query token",
			raw:       "https://oapi.dingtalk.com/robot/send?access_token=abcdef123456&sign=abc123def%2B45%3D",
			want:      "https://oapi.dingtalk.com/robot/send?access_token=****3456&sign=*****45*",
			forbidden: []string{"abcdef", "abc123def", "+", "="},
		},
		{
			name:      "query token with encoded ampersand and equals",
			raw:       "https://oapi.dingtalk.com/robot/send?sign=secret%26foo%3Dbar",
			want:      "https://oapi.dingtalk.com/robot/send?sign=*****bar",
			forbidden: []string{"secret", "foo"},
		},
		{
			name:      "path token with encoded question mark",
			raw:       "https://open.feishu.cn/open-apis/bot/v2/hook/secret-token%3Ffoo",
			want:      "https://open.feishu.cn/open-apis/bot/v2/hook/*****foo",
			forbidden: []string{"secret-token", "?"},
		},
		{
			name:      "userinfo and fragment stripped",
			raw:       "https://user:pass@hooks.example.com/webhooks/controlhub#secretToken99",
			want:      "https://hooks.example.com/webhooks/controlhub",
			forbidden: []string{"user", "pass", "secretToken"},
		},
	}

	allRedacted := []string{got, gotSlack, gotFeishu, gotLark, gotSlackGov, gotSlackProxy, gotDiscord}
	for _, tc := range p03Cases {
		gotCase := RedactURL(tc.raw)
		if gotCase != tc.want {
			t.Fatalf("RedactURL(%s) = %q, want %q", tc.name, gotCase, tc.want)
		}
		for _, bad := range tc.forbidden {
			// Skip checking "=" inside "key=" query delimiters when testing query values.
			if bad == "=" {
				if idx := strings.Index(gotCase, "sign="); idx >= 0 && strings.Contains(gotCase[idx+len("sign="):], "=") {
					t.Fatalf("RedactURL(%s) left unescaped '=' in masked value: %q", tc.name, gotCase)
				}
				continue
			}
			if strings.Contains(gotCase, bad) {
				t.Fatalf("RedactURL(%s) leaked %q in %q", tc.name, bad, gotCase)
			}
		}
		allRedacted = append(allRedacted, gotCase)
	}

	for _, redacted := range allRedacted {
		if again := RedactURL(redacted); again != redacted {
			t.Fatalf("RedactURL not idempotent: first=%q second=%q", redacted, again)
		}
	}

	// Plain webhook URLs without query/path secrets stay untouched.
	for _, plain := range []string{
		"https://hooks.example.com/webhooks/controlhub",
		"https://api.example.com/services/Target/Backend/health",
	} {
		if got := RedactURL(plain); got != plain {
			t.Fatalf("RedactURL(plain) = %q, want %q", got, plain)
		}
	}
}

func TestValidateURLForFormat_WeComHostPinning(t *testing.T) {
	validWeCom := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=12345678-abcd-efgh"
	if _, err := ValidateURLForFormat(validWeCom, model.WebhookPayloadFormatWeCom, false); err != nil {
		t.Fatalf("expected valid WeCom URL, got err=%v", err)
	}

	for _, bad := range []string{
		"https://hooks.example.com/cgi-bin/webhook/send?key=1234",
		"https://qyapi.weixin.qq.com/wrong/path?key=1234",
		"http://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=1234",
	} {
		if _, err := ValidateURLForFormat(bad, model.WebhookPayloadFormatWeCom, false); !errors.Is(err, ErrURLForbidden) {
			t.Fatalf("expected ErrURLForbidden for WeCom URL %q, got %v", bad, err)
		}
	}

	if _, err := ValidateURLForFormat("http://127.0.0.1:18080/cgi-bin/webhook/send?key=test", model.WebhookPayloadFormatWeCom, true); err != nil {
		t.Fatalf("expected allowPrivate=true to permit loopback WeCom test URL, got %v", err)
	}
}

func TestFormatPayload_WeComMarkdownEscapingAndCJK4096ByteBudget(t *testing.T) {
	summary := map[string]any{
		"note":   "check [alert](https://evil) `rm -rf` <script>",
		"detail": strings.Repeat("企业微信告警详情测试", 500),
	}
	for i := 0; i < 40; i++ {
		summary["k_"+strings.Repeat("甲", i+1)] = strings.Repeat("中文载荷", 60)
	}
	evt := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventSecurityPolicyUpdated,
		OccurredAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		Summary:    summary,
	}

	body, err := FormatPayload(model.WebhookPayloadFormatWeCom, "dlv-wecom-1", evt)
	if err != nil {
		t.Fatalf("FormatPayload(wecom): %v", err)
	}
	var parsed struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal wecom payload: %v", err)
	}
	if parsed.MsgType != "markdown" {
		t.Fatalf("msgtype = %q, want markdown", parsed.MsgType)
	}
	content := parsed.Markdown.Content
	if len(content) > 4096 {
		t.Fatalf("markdown.content byte length = %d, exceeds 4096-byte WeCom limit", len(content))
	}
	if !utf8.ValidString(content) {
		t.Fatal("markdown.content is not valid UTF-8 after CJK truncation")
	}
	if strings.Contains(content, "[alert]") || strings.Contains(content, "`rm") || strings.Contains(content, "<script>") {
		t.Fatalf("markdown metacharacters were not escaped in WeCom content: %q", content)
	}
}

type recordingWebhookStore struct {
	mu         sync.Mutex
	records    []model.GovernanceWebhookRecord
	deliveries []model.GovernanceWebhookDelivery
}

func (s *recordingWebhookStore) ListActiveByEventType(_ context.Context, _ string) ([]model.GovernanceWebhookRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.GovernanceWebhookRecord(nil), s.records...), nil
}

func (s *recordingWebhookStore) UpdateDeliveryStatus(_ context.Context, _ uint64, _ time.Time, _ string, _ *int) error {
	return nil
}

func (s *recordingWebhookStore) RecordDelivery(_ context.Context, rec DeliveryRecordInput) (model.GovernanceWebhookDelivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := model.GovernanceWebhookDelivery{
		ID:            uint64(len(s.deliveries) + 1),
		WebhookID:     rec.WebhookID,
		DeliveryUUID:  rec.DeliveryUUID,
		EventType:     rec.EventType,
		PayloadFormat: rec.PayloadFormat,
		Status:        rec.Status,
		HTTPStatus:    rec.HTTPStatus,
		Attempts:      rec.Attempts,
		ErrorSummary:  rec.ErrorSummary,
		PayloadJSON:   rec.PayloadJSON,
		OutboxEventID: rec.OutboxEventID,
		CreatedAt:     rec.CreatedAt,
		CompletedAt:   rec.CompletedAt,
	}
	s.deliveries = append(s.deliveries, d)
	return d, nil
}

func TestDispatcher_IM2xxBusinessErrorDetectionAndEncryptedURL(t *testing.T) {
	cipher, err := NewSecretCipher("test-webhook-cipher-secret-0123456789")
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	secretCipher, err := cipher.EncryptSigningSecret(1, "whsec_signing_secret_0123456789")
	if err != nil {
		t.Fatalf("Encrypt signing secret: %v", err)
	}

	cases := []struct {
		name        string
		format      string
		respBody    string
		wantOK      bool
		wantErrCode string
	}{
		{"wecom errcode nonzero fails", model.WebhookPayloadFormatWeCom, `{"errcode":93000,"errmsg":"invalid webhook url"}`, false, "wecom_errcode_93000"},
		{"wecom errcode zero succeeds", model.WebhookPayloadFormatWeCom, `{"errcode":0,"errmsg":"ok"}`, true, ""},
		{"dingtalk errcode nonzero fails", model.WebhookPayloadFormatDingTalk, `{"errcode":310000,"errmsg":"keywords not in content"}`, false, "dingtalk_errcode_310000"},
		{"feishu code nonzero fails", model.WebhookPayloadFormatFeishu, `{"code":19024,"msg":"Key Words Not Found"}`, false, "feishu_errcode_19024"},
		{"feishu code zero succeeds", model.WebhookPayloadFormatFeishu, `{"code":0,"msg":"success"}`, true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotRawQuery string
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotRawQuery = r.URL.RawQuery
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			fullURL := srv.URL + "/cgi-bin/webhook/send?key=super-secret-wecom-key-9999"
			urlCipher, err := cipher.EncryptURL(1, fullURL)
			if err != nil {
				t.Fatalf("Encrypt URL: %v", err)
			}

			store := &recordingWebhookStore{
				records: []model.GovernanceWebhookRecord{{
					GovernanceWebhook: model.GovernanceWebhook{
						ID:            1,
						Name:          tc.name,
						URL:           RedactURL(fullURL),
						PayloadFormat: tc.format,
						IsActive:      true,
					},
					URLCiphertext:           urlCipher,
					SigningSecretCiphertext: secretCipher,
				}},
			}
			disp := NewDispatcher(store, cipher, DispatcherOptions{AllowPrivate: true, AttemptTime: 2 * time.Second})
			disp.Emit(model.GovernanceWebhookEvent{
				EventType:  model.WebhookEventSecurityPolicyUpdated,
				OccurredAt: time.Now().UTC(),
				Summary:    map[string]any{"requireMfaForAdmins": true},
			})
			disp.Close()

			mu.Lock()
			q := gotRawQuery
			mu.Unlock()
			if q != "key=super-secret-wecom-key-9999" {
				t.Fatalf("dispatcher sent query %q, expected decrypted full URL query", q)
			}
			if len(store.deliveries) != 1 {
				t.Fatalf("expected 1 recorded delivery, got %d", len(store.deliveries))
			}
			wantStatus := "succeeded"
			if !tc.wantOK {
				wantStatus = "failed"
			}
			if store.deliveries[0].Status != wantStatus {
				t.Fatalf("recorded delivery status = %q, want %q (err=%q)", store.deliveries[0].Status, wantStatus, store.deliveries[0].ErrorSummary)
			}
			if tc.wantErrCode != "" && store.deliveries[0].ErrorSummary != tc.wantErrCode {
				t.Fatalf("ErrorSummary = %q, want %q", store.deliveries[0].ErrorSummary, tc.wantErrCode)
			}
			if store.deliveries[0].PayloadFormat != tc.format {
				t.Fatalf("recorded delivery payloadFormat = %q, want %q", store.deliveries[0].PayloadFormat, tc.format)
			}
			if strings.Contains(store.deliveries[0].PayloadJSON, "super-secret-wecom-key") || strings.Contains(store.deliveries[0].ErrorSummary, "super-secret-wecom-key") {
				t.Fatal("secret webhook URL leaked into delivery record")
			}
		})
	}
}
