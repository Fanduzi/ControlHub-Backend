package opscli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func expectTenVaultTables(mock sqlmock.Sqlmock, firstTableTotal, firstTablePrimary int64) {
	tables := []string{
		"query_credential_secrets",
		"governance_webhooks",
		"user_mfa_totp",
		"alert_integrations",
		"runbook_targets",
		"im_callback_configs",
		"ci_integrations",
		"db_diagnostic_credentials",
		"db_execution_credentials",
		"gitops_sql_integrations",
	}
	for i, tbl := range tables {
		total, primary := int64(0), int64(0)
		if i == 0 {
			total, primary = firstTableTotal, firstTablePrimary
		}
		mock.ExpectQuery(`from ` + tbl).
			WillReturnRows(sqlmock.NewRows([]string{"total", "primary"}).AddRow(total, primary))
	}
}

func TestDoctorCheck10_KMSProvider_PassFailAndZeroSecretLeak(t *testing.T) {
	const sentinelToken = "kms-doctor-secret-token-999"
	healthy := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" && healthy {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"` + sentinelToken + `"}`))
	}))
	defer srv.Close()

	env := map[string]string{
		"CONTROLHUB_ENVIRONMENT":             "nonproduction",
		"JWT_SECRET":                         "doctor-kms-test-jwt-secret-0123456789abcdef",
		"CONTROLHUB_KMS_PROVIDER":            "http_kms",
		"CONTROLHUB_KMS_HTTP_ENDPOINT":       srv.URL,
		"CONTROLHUB_KMS_HTTP_KEY_ID":         "corp-key-1",
		"CONTROLHUB_KMS_HTTP_TOKEN":          sentinelToken,
		"CONTROLHUB_KMS_ALLOW_LOOPBACK":      "on",
		"CONTROLHUB_KMS_ALLOW_INSECURE_HTTP": "on",
	}

	okChk := checkDoctorKMSProvider(context.Background(), func(k string) string { return env[k] })
	if okChk.Name != "kms_provider" || okChk.Status != DoctorOK {
		t.Fatalf("healthy KMS check = %+v, want ok", okChk)
	}

	var buf bytes.Buffer
	if err := PrintDoctorReport(&buf, DoctorReport{Status: okChk.Status, Checks: []DoctorCheck{okChk}}, true); err != nil {
		t.Fatalf("PrintDoctorReport: %v", err)
	}
	if strings.Contains(buf.String(), sentinelToken) || strings.Contains(buf.String(), srv.URL) {
		t.Fatalf("doctor kms_provider leaked token or raw URL:\n%s", buf.String())
	}

	// Unreachable / 503 KMS must fail closed without leaking token.
	healthy = false
	failChk := checkDoctorKMSProvider(context.Background(), func(k string) string { return env[k] })
	if failChk.Status != DoctorFail {
		t.Fatalf("unhealthy KMS check = %+v, want fail", failChk)
	}
	rawFail, _ := json.Marshal(failChk)
	if strings.Contains(string(rawFail), sentinelToken) || strings.Contains(string(rawFail), srv.URL) {
		t.Fatalf("failed kms_provider check leaked token or URL: %s", string(rawFail))
	}

	// Production HTTP KMS must fail closed before any network dial.
	prodEnv := map[string]string{
		"CONTROLHUB_ENVIRONMENT":             "production",
		"CONTROLHUB_KMS_PROVIDER":            "http_kms",
		"CONTROLHUB_KMS_HTTP_ENDPOINT":       "http://10.0.0.5:8200",
		"CONTROLHUB_KMS_HTTP_KEY_ID":         "k1",
		"CONTROLHUB_KMS_HTTP_TOKEN":          sentinelToken,
		"CONTROLHUB_KMS_ALLOW_INSECURE_HTTP": "on",
	}
	prodFail := checkDoctorKMSProvider(context.Background(), func(k string) string { return prodEnv[k] })
	if prodFail.Status != DoctorFail {
		t.Fatalf("production insecure HTTP KMS check = %+v, want fail", prodFail)
	}
}
