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
		{"embedded chai token", "note", "invalid alert integration secret chai_live_secret_777"},
		{"embedded chmp token", "note", "invalid machine credential chmp_live_secret_999"},
		{"embedded chci token", "note", "bad ci receipt token chci_secret_abc123"},
		{"embedded chdr token", "note", "ddl runner bearer chdr_live_runner_token_42"},
		{"embedded mysql dsn", "note", "connect mysql://root:s3cr3t@10.0.0.5:3306/app"},
		{"embedded go mysql dsn", "note", "diag_ro:s3cr3t@tcp(10.0.0.5:3306)/?tls=true"},
		{"embedded go mysql unix dsn", "note", "diag_ro:s3cr3t@unix(/var/run/mysqld/mysqld.sock)/"},
		{"db diag secret ref key", "dbDiag.secretRef", "0123456789abcdef0123456789abcdef"},
		{"db diag dsn ciphertext key", "dbDiag.dsnCiphertext", "cv1.k1.secretpayload"},
		{"embedded postgres dsn", "note", "connect postgres://admin:pw@db.internal:5432/prod"},
		{"embedded redis dsn", "note", "cache redis://:pass@10.0.0.8:6379/0"},
		{"embedded mongodb dsn", "note", "store mongodb://user:pw@mongo.internal:27017/db"},
		{"embedded uri with userinfo", "note", "broker amqp://guest:pass@mq.internal:5672/vhost"},
		{"embedded https with text", "note", "https://user:pass@hooks.example.com/tok failed"},
		{"embedded https after leading free text", "note", "failed calling https://hooks.slack.com/services/T123/B456/SECRET"},
		{"embedded http after leading free text", "note", "webhook error http://internal.hook/api?token=secret123"},
		{"embedded url with equals prefix", "note", "target=https://open.feishu.cn/open-apis/bot/v2/hook/secret-tok"},
		{"benign hostname mixed with real ev1 envelope", "note", "dev1.example.com failed decrypting ev1.kms_vault.wrap.seal"},
		{"delimited cv1 envelope", "note", "ciphertext=cv1.k1.payload"},
		{"quoted wh1 envelope", "note", `("wh1.v1.secret")`},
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

	// Benign diagnostic metadata and hostnames/filenames containing dev1./rev1./csv1./swh1. stay intact.
	benign := []struct {
		key string
		val string
	}{
		{"reason", "approved production release window"},
		{"hostname", "dev1.example.com"},
		{"file", "rev1.yaml"},
		{"note", "deployed to dev1.example.com from rev1.yaml (prev1.tar.gz, csv1.internal, swh1.prod)"},
	}
	for _, tc := range benign {
		if got := scrubComplianceString(tc.key, tc.val); got != tc.val {
			t.Fatalf("benign string (%q, %q) unexpectedly modified: %q", tc.key, tc.val, got)
		}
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
