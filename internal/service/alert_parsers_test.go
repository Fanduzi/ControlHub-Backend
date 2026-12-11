package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestParseAlertPayload_AllFourProvidersAndP0Guards(t *testing.T) {
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)

	t.Run("alertmanager v4 clamps 0001-01-01 and validates https URLs while blocking javascript XSS", func(t *testing.T) {
		body := `{
			"status": "firing",
			"groupKey": "{}:{alertname=\"OrdersDBDown\"}",
			"commonLabels": {"environment": "production"},
			"alerts": [{
				"status": "firing",
				"fingerprint": "untrusted-sender-fp",
				"generatorURL": "javascript:alert(1)",
				"labels": {"alertname": "OrdersDBDown", "severity": "critical", "instance_id": "rds-orders-01", "api_key": "must-strip"},
				"annotations": {"summary": "Orders DB unreachable", "description": "Primary MySQL failed", "runbook_url": "https://runbooks.example.com/mysql"},
				"startsAt": "0001-01-01T00:00:00Z",
				"endsAt": "0001-01-01T00:00:00Z"
			}]
		}`
		got, err := ParseAlertPayload(model.AlertProviderAlertmanager, []byte(body), now)
		if err != nil {
			t.Fatalf("ParseAlertPayload alertmanager: %v", err)
		}
		a := got[0]
		if a.Status != model.AlertStatusFiring || a.Severity != model.AlertSeverityCritical {
			t.Fatalf("unexpected alert: %+v", a)
		}
		if a.GeneratorURL != nil {
			t.Fatalf("javascript: generatorURL must be rejected, got %q", *a.GeneratorURL)
		}
		if a.RunbookURL == nil || *a.RunbookURL != "https://runbooks.example.com/mysql" {
			t.Fatalf("expected valid https runbook_url, got %v", a.RunbookURL)
		}
		if !a.OccurredAt.Equal(now) {
			t.Fatalf("0001-01-01 startsAt must clamp to server now, got %v", a.OccurredAt)
		}
		if a.GroupKeySeed == "" || len(a.RuleKey) == 0 || a.FingerprintSHA256 == ([32]byte{}) {
			t.Fatalf("expected server fingerprint, groupKey, and ruleKey: %+v", a)
		}
		if _, leaked := a.Labels["api_key"]; leaked {
			t.Fatal("sensitive label api_key must be stripped")
		}
	})

	t.Run("grafana unified alerting captures ruleUid as ruleKey", func(t *testing.T) {
		body := `{
			"status": "firing",
			"title": "[FIRING:1] Checkout Latency",
			"alerts": [{
				"status": "firing",
				"ruleUid": "graf-rule-checkout-p99",
				"generatorURL": "https://grafana.example.com/alerting/list",
				"labels": {"alertname": "CheckoutLatencyHigh", "severity": "high", "service": "checkout-api", "env": "staging"},
				"annotations": {"summary": "P99 latency > 2s"},
				"valueString": "[ var='A' value=2.45 ]"
			}]
		}`
		got, err := ParseAlertPayload(model.AlertProviderGrafana, []byte(body), now)
		if err != nil {
			t.Fatalf("ParseAlertPayload grafana: %v", err)
		}
		if string(got[0].RuleKey) != "grafana:graf-rule-checkout-p99" || got[0].CIName != "checkout-api" || got[0].EnvironmentSlug != "staging" {
			t.Fatalf("unexpected grafana alert: %+v", got[0])
		}
		if !strings.Contains(got[0].Summary, "2.45") {
			t.Fatalf("expected valueString fallback in summary, got %q", got[0].Summary)
		}
	})

	t.Run("cloudmonitor single object + resolved OK state", func(t *testing.T) {
		body := `{
			"AlarmName": "RDS-CPU-High",
			"NewStateValue": "ALARM",
			"NewStateReason": "CPU exceeded 95%",
			"severity": "CRITICAL",
			"environmentSlug": "production",
			"Trigger": {
				"MetricName": "CPUUtilization",
				"Namespace": "AWS/RDS",
				"Dimensions": [{"name": "DBInstanceIdentifier", "value": "orders-mysql-prod"}]
			}
		}`
		got, err := ParseAlertPayload(model.AlertProviderCloudMonitor, []byte(body), now)
		if err != nil || len(got) != 1 || got[0].ResourceRef != "orders-mysql-prod" || got[0].Severity != model.AlertSeverityCritical {
			t.Fatalf("unexpected cloudmonitor alert: %+v err=%v", got, err)
		}

		resBody := `{"alarmName":"RDS-CPU-High","state":"OK","instanceId":"orders-mysql-prod"}`
		resGot, err := ParseAlertPayload(model.AlertProviderCloudMonitor, []byte(resBody), now)
		if err != nil || len(resGot) != 1 || resGot[0].Status != model.AlertStatusResolved {
			t.Fatalf("unexpected cloudmonitor resolved: %+v err=%v", resGot, err)
		}
	})

	t.Run("generic over-limit batch > 100 returns ErrAlertPayloadTooLarge (413)", func(t *testing.T) {
		tooMany := make([]map[string]any, model.MaxAlertsPerIngestBatch+1)
		for i := range tooMany {
			tooMany[i] = map[string]any{"title": "Flood alert"}
		}
		rawFlood, _ := json.Marshal(map[string]any{"alerts": tooMany})
		if _, err := ParseAlertPayload(model.AlertProviderGeneric, rawFlood, now); !errors.Is(err, ErrAlertPayloadTooLarge) {
			t.Fatalf("over-limit batch err = %v, want ErrAlertPayloadTooLarge", err)
		}
	})
}
