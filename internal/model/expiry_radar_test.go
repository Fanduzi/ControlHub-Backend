package model

import (
	"testing"
	"time"
)

func TestClassifyExpiryBucket_PerKindThresholdMatrix(t *testing.T) {
	now := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)

	tlsCases := []struct {
		delta      time.Duration
		wantBucket string
		wantEvent  string
		wantAlert  bool
	}{
		{-2 * time.Hour, ExpiryBucketExpired, WebhookEventExpiryCritical, true},
		{0, ExpiryBucketExpired, WebhookEventExpiryCritical, true},
		{12 * time.Hour, ExpiryBucket1d, WebhookEventExpiryCritical, true},
		{24 * time.Hour, ExpiryBucket1d, WebhookEventExpiryCritical, true},
		{3 * 24 * time.Hour, ExpiryBucket7d, WebhookEventExpiryCritical, true},
		{7 * 24 * time.Hour, ExpiryBucket7d, WebhookEventExpiryCritical, true},
		{10 * 24 * time.Hour, ExpiryBucket14d, WebhookEventExpiryWarning, true},
		{20 * 24 * time.Hour, ExpiryBucket30d, WebhookEventExpiryWarning, true},
		{31 * 24 * time.Hour, ExpiryBucketHealthy, "", false},
	}
	for _, kind := range []string{ExpiryItemKindTLSCert, ExpiryItemKindMachineCredential} {
		for _, tc := range tlsCases {
			b, ev, alert := ClassifyExpiryBucket(kind, now.Add(tc.delta), now, 0)
			if b != tc.wantBucket || ev != tc.wantEvent || alert != tc.wantAlert {
				t.Errorf("ClassifyExpiryBucket(%s, +%s) = (%q,%q,%v), want (%q,%q,%v)",
					kind, tc.delta, b, ev, alert, tc.wantBucket, tc.wantEvent, tc.wantAlert)
			}
		}
	}

	// Query access grants (max approved lifetime 24h) MUST NOT fire 30d/14d/7d/1d alert spam!
	grantCases := []struct {
		name        string
		delta       time.Duration
		durationMin int
		wantBucket  string
		wantEvent   string
		wantAlert   bool
	}{
		{"fresh 24h grant does not spam", 23 * time.Hour, 1440, ExpiryBucketHealthy, "", false},
		{"24h grant with 45m left alerts expiring_1h", 45 * time.Minute, 1440, ExpiryBucketExpiring1h, WebhookEventExpiryWarning, true},
		{"4h grant with 30m left alerts expiring_1h", 30 * time.Minute, 240, ExpiryBucketExpiring1h, WebhookEventExpiryWarning, true},
		{"1h grant with 45m left does not immediately spam", 45 * time.Minute, 60, ExpiryBucketHealthy, "", false},
		{"expired grant visible in radar without webhook spam", -10 * time.Minute, 1440, ExpiryBucketExpired, "", false},
	}
	for _, tc := range grantCases {
		t.Run(tc.name, func(t *testing.T) {
			b, ev, alert := ClassifyExpiryBucket(ExpiryItemKindQueryAccessGrant, now.Add(tc.delta), now, tc.durationMin)
			if b != tc.wantBucket || ev != tc.wantEvent || alert != tc.wantAlert {
				t.Fatalf("got (%q,%q,%v), want (%q,%q,%v)", b, ev, alert, tc.wantBucket, tc.wantEvent, tc.wantAlert)
			}
		})
	}
}
