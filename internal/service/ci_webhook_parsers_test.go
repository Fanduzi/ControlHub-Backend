package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestVerifyCIWebhookAuth_ProviderMatrix(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	secret := "chci_0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	digest := sha256.Sum256([]byte(secret))
	body := []byte(`{"eventId":"rel-1","serviceId":5,"status":"completed","sourceUrl":"https://github.com/org/repo/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	ghSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	ts := strconv.FormatInt(now.Unix(), 10)
	chMac := hmac.New(sha256.New, []byte(secret))
	_, _ = chMac.Write([]byte(ts + "." + string(body)))
	chSig := "sha256=" + hex.EncodeToString(chMac.Sum(nil))

	// GitHub Actions requires X-Hub-Signature-256 (Bearer alone MUST fail).
	ghRec := &model.CIIntegrationRecord{CIIntegration: model.CIIntegration{Provider: model.CIProviderGitHubActions, IsActive: true}, SecretSHA256: digest}
	if !VerifyCIWebhookAuth(ghRec, secret, CIWebhookHeaders{GitHubSignature256: ghSig}, body, now) {
		t.Fatal("expected valid GitHub X-Hub-Signature-256 to pass")
	}
	if VerifyCIWebhookAuth(ghRec, secret, CIWebhookHeaders{BearerToken: secret}, body, now) {
		t.Fatal("github_actions must reject bare Bearer token without X-Hub-Signature-256")
	}

	// GitLab CI verifies X-Gitlab-Token constant-time.
	glRec := &model.CIIntegrationRecord{CIIntegration: model.CIIntegration{Provider: model.CIProviderGitLabCI, IsActive: true}, SecretSHA256: digest}
	if !VerifyCIWebhookAuth(glRec, secret, CIWebhookHeaders{GitLabToken: secret}, body, now) {
		t.Fatal("expected valid GitLab token to pass")
	}
	if VerifyCIWebhookAuth(glRec, secret, CIWebhookHeaders{GitLabToken: "chmp_should_reject"}, body, now) {
		t.Fatal("gitlab_ci must reject chmp_ machine token")
	}

	// ArgoCD / Generic accept Bearer chci_ OR timestamp+HMAC, never chmp_.
	for _, prov := range []string{model.CIProviderArgoCD, model.CIProviderGeneric} {
		rec := &model.CIIntegrationRecord{CIIntegration: model.CIIntegration{Provider: prov, IsActive: true}, SecretSHA256: digest}
		if !VerifyCIWebhookAuth(rec, secret, CIWebhookHeaders{BearerToken: secret}, body, now) {
			t.Fatalf("%s Bearer auth failed", prov)
		}
		if !VerifyCIWebhookAuth(rec, secret, CIWebhookHeaders{ControlHubTimestamp: ts, ControlHubSignature256: chSig}, body, now) {
			t.Fatalf("%s HMAC auth failed", prov)
		}
		staleTS := strconv.FormatInt(now.Add(-305*time.Second).Unix(), 10)
		if VerifyCIWebhookAuth(rec, secret, CIWebhookHeaders{ControlHubTimestamp: staleTS, ControlHubSignature256: chSig}, body, now) {
			t.Fatalf("%s stale HMAC timestamp must fail", prov)
		}
		if VerifyCIWebhookAuth(rec, secret, CIWebhookHeaders{BearerToken: "chmp_wrong_prefix"}, body, now) {
			t.Fatalf("%s must reject chmp_ prefix", prov)
		}
	}
}

func TestValidateDeploymentSourceURL_GeneralizedHTTPSAndHardRejects(t *testing.T) {
	validURLs := []string{
		"https://github.com/Fanduzi/ControlHub-Backend/commit/" + strings.Repeat("a", 40),
		"https://gitlab.example.com/platform/orders-service/-/commit/" + strings.Repeat("b", 40),
		"https://gitlab.example.com/platform/orders-service/-/pipelines/987654",
		"https://argocd.ops.example.com/applications/orders-api-prod",
		"https://ci.example.com/builds/2026/12/11/" + strings.Repeat("x", 300),
	}
	for _, u := range validURLs {
		if err := model.ValidateDeploymentSourceURL(u); err != nil {
			t.Fatalf("expected valid sourceUrl %q, got err=%v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"http://github.com/org/repo/commit/" + strings.Repeat("a", 40),
		"https://github.com/org/repo/commit/" + strings.Repeat("a", 40) + "?query=1",
		"https://github.com/org/repo/commit/" + strings.Repeat("a", 40) + "#frag",
		"https://github.com/org/../commit/" + strings.Repeat("a", 40),
		"https://user:pass@gitlab.example.com/a/b",
		"https://127.0.0.1/builds/1",
		"https://169.254.169.254/latest/meta-data",
		"https://localhost/builds/1",
		"https://gitlab.example.com/",
		"https://ci.example.com/" + strings.Repeat("a", 500), // > 512 chars
	}
	for _, u := range invalidURLs {
		if err := model.ValidateDeploymentSourceURL(u); err == nil {
			t.Fatalf("expected invalid sourceUrl %q to be rejected", u)
		}
	}
}

func TestParseCIWebhookPayload_NativeGitHubAndGeneric(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	ghBody := []byte(`{
		"deployment_status":{"id":9001,"state":"success","environment":"staging","target_url":"https://github.com/Fanduzi/orders-api/actions/runs/555","updated_at":"2026-12-11T11:59:00Z"},
		"deployment":{"id":8001,"environment":"staging","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		"repository":{"name":"orders-api","html_url":"https://github.com/Fanduzi/orders-api"}
	}`)
	ev, err := ParseCIWebhookPayload(model.CIProviderGitHubActions, CIWebhookHeaders{GitHubDelivery: "deliv-1"}, ghBody, now)
	if err != nil {
		t.Fatalf("ParseCIWebhookPayload github: %v", err)
	}
	if ev.EventID != "gh-ds-9001" || ev.ServiceName != "orders-api" || ev.EnvironmentSlug != "staging" || ev.Status != model.CIStatusCompleted {
		t.Fatalf("unexpected github parsed event: %+v", ev)
	}
}
