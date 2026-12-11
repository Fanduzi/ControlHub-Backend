package mysql

import (
	"strings"
	"testing"
)

func TestScrubComplianceString_RedactsTrimmedAndEmbeddedSecrets(t *testing.T) {
	mustRedact := []struct {
		name string
		key  string
		val  string
	}{
		{"trimmed cv1", "note", "  cv1.primary.abc123  "},
		{"embedded cv1", "note", "failed decrypting cv1.primary.abc123 for row 9"},
		{"embedded ev1", "note", "rewrap error on ev1.kms_vault_k.wrap.seal"},
		{"embedded wh1", "note", "legacy webhook wh1.v1.deadbeef"},
		{"embedded argon2", "note", "hash=$argon2id$v=19$m=65536,t=3,p=2$abc$def"},
		{"embedded bcrypt", "note", "legacy $2a$10$abcdefghijklmnopqrstuv"},
		{"embedded chmp token", "note", "invalid machine credential chmp_live_secret_999"},
		{"embedded chci token", "note", "bad ci receipt token chci_secret_abc123"},
		{"embedded mysql dsn", "note", "connect mysql://root:s3cr3t@10.0.0.5:3306/app"},
		{"embedded postgres dsn", "note", "connect postgres://admin:pw@db.internal:5432/prod"},
		{"embedded redis dsn", "note", "cache redis://:pass@10.0.0.8:6379/0"},
		{"embedded mongodb dsn", "note", "store mongodb://user:pw@mongo.internal:27017/db"},
		{"embedded uri with userinfo", "note", "broker amqp://guest:pass@mq.internal:5672/vhost"},
		{"embedded https with text", "note", "https://user:pass@hooks.example.com/tok failed"},
	}

	for _, tc := range mustRedact {
		t.Run(tc.name, func(t *testing.T) {
			got := scrubComplianceString(tc.key, tc.val)
			if got != "[redacted]" {
				t.Fatalf("scrubComplianceString(%q, %q) = %q, want [redacted]", tc.key, tc.val, got)
			}
		})
	}

	// Standalone HTTP(S) URLs are stripped to scheme://host/[redacted] without userinfo or path.
	if got := scrubComplianceString("target", "https://user:pass@hooks.example.com/services/T123/B456/SECRET?token=1"); got != "https://hooks.example.com/[redacted]" {
		t.Fatalf("standalone URL = %q, want https://hooks.example.com/[redacted]", got)
	}

	// Benign diagnostic metadata stays intact.
	if got := scrubComplianceString("reason", "approved production release window"); got != "approved production release window" {
		t.Fatalf("benign string unexpectedly modified: %q", got)
	}

	// Full audit JSON changes payload redaction end-to-end.
	rawJSON := `[{"field":"message","operation":"update","before":"ok","after":"err mysql://root:topsecret@10.0.0.5:3306/db with chmp_tok_123 and chci_tok_456 and ev1.k.w.s"}]`
	cleaned := sanitizeAuditChangesForCompliance(rawJSON)
	for _, leaked := range []string{"topsecret", "mysql://", "chmp_tok_123", "chci_tok_456", "ev1.k.w.s"} {
		if strings.Contains(cleaned, leaked) {
			t.Fatalf("sanitizeAuditChangesForCompliance leaked %q in %s", leaked, cleaned)
		}
	}
	if !strings.Contains(cleaned, `"[redacted]"`) {
		t.Fatalf("expected [redacted] in %s", cleaned)
	}
}
