package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

// ErrAlertPayloadTooLarge signals an intake batch exceeding MaxAlertsPerIngestBatch
// or oversized request payload (mapped to HTTP 413 payload_too_large).
var ErrAlertPayloadTooLarge = errors.New("alert payload exceeds maximum allowed size or batch limit")

// NormalizedAlert is the provider-agnostic alert structure emitted by the four
// inbound alert payload adapters (alertmanager, grafana, cloudmonitor, generic).
type NormalizedAlert struct {
	FingerprintSHA256 [32]byte // server-computed canonical label+rule SHA-256 ([W1-P0-8])
	RuleKey           []byte   // bounded <= 64 bytes stable rule identity (§3 #2)
	GroupKeySeed      string   // Alertmanager groupKey, Grafana ruleUid, or alert group seed
	RuleName          string   // short allowlisted rule/alertname used for safe webhook titles
	Status            string
	Severity          string
	Title             string
	Summary           string
	Labels            map[string]string
	GeneratorURL      *string // strictly validated https?:// only ([W1-P0-5])
	RunbookURL        *string // strictly validated https?:// only ([W1-P0-5])
	ResourceRef       string
	ResourceAlias     string
	CIName            string
	ResourceType      string
	EnvironmentSlug   string
	OccurredAt        time.Time
}

// ParseAlertPayload parses and normalizes an inbound webhook payload for provider.
// Enforces UTF-8 validity, batch cap <= 100 (413 above), label/annotation caps,
// server-computed fingerprints, safe https?:// URLs, and 0001-01-01 time clamping.
func ParseAlertPayload(provider string, rawBody []byte, now time.Time) ([]NormalizedAlert, error) {
	if !utf8.Valid(rawBody) {
		return nil, fmt.Errorf("%w: alert payload must be valid UTF-8", ErrValidationFailed)
	}
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: alert payload must not be empty", ErrValidationFailed)
	}
	canonicalProvider, err := model.ValidateAlertProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	var alerts []NormalizedAlert
	switch canonicalProvider {
	case model.AlertProviderAlertmanager:
		alerts, err = parseAlertmanagerPayload(trimmed, now)
	case model.AlertProviderGrafana:
		alerts, err = parseGrafanaPayload(trimmed, now)
	case model.AlertProviderCloudMonitor:
		alerts, err = parseCloudMonitorPayload(trimmed, now)
	case model.AlertProviderGeneric:
		alerts, err = parseGenericAlertPayload(trimmed, now)
	}
	if err != nil {
		return nil, err
	}
	if len(alerts) == 0 {
		return nil, fmt.Errorf("%w: alert payload must contain at least 1 alert", ErrValidationFailed)
	}
	if len(alerts) > model.MaxAlertsPerIngestBatch {
		return nil, fmt.Errorf("%w: at most %d alerts may be submitted per request", ErrAlertPayloadTooLarge, model.MaxAlertsPerIngestBatch)
	}
	return alerts, nil
}

type alertmanagerPayload struct {
	Status            string                `json:"status"`
	GroupKey          string                `json:"groupKey"`
	GroupLabels       map[string]string     `json:"groupLabels"`
	CommonLabels      map[string]string     `json:"commonLabels"`
	CommonAnnotations map[string]string     `json:"commonAnnotations"`
	Alerts            []alertmanagerElement `json:"alerts"`
}

type alertmanagerElement struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	Fingerprint  string            `json:"fingerprint"`
	GeneratorURL string            `json:"generatorURL"`
}

func parseAlertmanagerPayload(raw []byte, now time.Time) ([]NormalizedAlert, error) {
	var payload alertmanagerPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("%w: invalid alertmanager JSON payload", ErrValidationFailed)
	}
	if len(payload.Alerts) == 0 {
		return nil, fmt.Errorf("%w: alertmanager payload requires non-empty alerts array", ErrValidationFailed)
	}
	if len(payload.Alerts) > model.MaxAlertsPerIngestBatch {
		return nil, fmt.Errorf("%w: at most %d alerts may be submitted per request", ErrAlertPayloadTooLarge, model.MaxAlertsPerIngestBatch)
	}

	out := make([]NormalizedAlert, 0, len(payload.Alerts))
	for _, elem := range payload.Alerts {
		mergedLabels := mergeStringMaps(payload.CommonLabels, elem.Labels)
		mergedAnn := boundAnnotationsMap(mergeStringMaps(payload.CommonAnnotations, elem.Annotations))
		status := normalizeAlertStatus(firstNonEmpty(elem.Status, payload.Status))
		severity := normalizeAlertSeverity(firstNonEmpty(mergedLabels["severity"], mergedLabels["level"], mergedLabels["priority"]))
		ruleName := model.CleanAlertText(firstNonEmpty(mergedLabels["alertname"], "AlertmanagerAlert"), 120, false)
		title := model.CleanAlertText(firstNonEmpty(
			mergedAnn["summary"],
			mergedAnn["title"],
			mergedLabels["alertname"],
			"Alertmanager alert",
		), model.MaxAlertTitleRunes, false)
		summary := model.CleanAlertText(firstNonEmpty(
			mergedAnn["description"],
			mergedAnn["summary"],
		), model.MaxAlertSummaryRunes, true)

		labels := model.SanitizeAlertLabels(mergedLabels)
		ruleKey := computeRuleKey("am", firstNonEmpty(mergedLabels["alertname"], title), firstNonEmpty(mergedLabels["alertgroup"], payload.GroupLabels["alertgroup"]))
		fp := computeServerFingerprint("alertmanager", ruleName, labels)
		occurredAt := parseOptionalAlertTime(firstNonEmpty(elem.StartsAt, elem.EndsAt), now)

		a := NormalizedAlert{
			FingerprintSHA256: fp,
			RuleKey:           ruleKey,
			GroupKeySeed:      strings.TrimSpace(payload.GroupKey),
			RuleName:          ruleName,
			Status:            status,
			Severity:          severity,
			Title:             title,
			Summary:           summary,
			Labels:            labels,
			GeneratorURL:      model.ValidateSafeAlertURL(elem.GeneratorURL),
			RunbookURL:        model.ValidateSafeAlertURL(firstNonEmpty(mergedAnn["runbook_url"], mergedAnn["runbookUrl"])),
			OccurredAt:        occurredAt,
		}
		populateCorrelationHints(&a, labels, "", "", "", "")
		out = append(out, a)
	}
	return out, nil
}

type grafanaPayload struct {
	Status            string           `json:"status"`
	GroupKey          string           `json:"groupKey"`
	Title             string           `json:"title"`
	Message           string           `json:"message"`
	CommonLabels      map[string]any   `json:"commonLabels"`
	CommonAnnotations map[string]any   `json:"commonAnnotations"`
	Alerts            []grafanaElement `json:"alerts"`
}

type grafanaElement struct {
	Status       string         `json:"status"`
	Labels       map[string]any `json:"labels"`
	Annotations  map[string]any `json:"annotations"`
	StartsAt     string         `json:"startsAt"`
	EndsAt       string         `json:"endsAt"`
	Fingerprint  string         `json:"fingerprint"`
	GeneratorURL string         `json:"generatorURL"`
	PanelURL     string         `json:"panelURL"`
	RuleUID      string         `json:"ruleUid"`
	ValueString  string         `json:"valueString"`
}

func parseGrafanaPayload(raw []byte, now time.Time) ([]NormalizedAlert, error) {
	var payload grafanaPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("%w: invalid grafana JSON payload", ErrValidationFailed)
	}
	if len(payload.Alerts) == 0 {
		return nil, fmt.Errorf("%w: grafana payload requires non-empty alerts array", ErrValidationFailed)
	}
	if len(payload.Alerts) > model.MaxAlertsPerIngestBatch {
		return nil, fmt.Errorf("%w: at most %d alerts may be submitted per request", ErrAlertPayloadTooLarge, model.MaxAlertsPerIngestBatch)
	}

	commonLabels := stringifyAnyMap(payload.CommonLabels)
	commonAnn := stringifyAnyMap(payload.CommonAnnotations)
	out := make([]NormalizedAlert, 0, len(payload.Alerts))
	for _, elem := range payload.Alerts {
		mergedLabels := mergeStringMaps(commonLabels, stringifyAnyMap(elem.Labels))
		mergedAnn := boundAnnotationsMap(mergeStringMaps(commonAnn, stringifyAnyMap(elem.Annotations)))
		status := normalizeAlertStatus(firstNonEmpty(elem.Status, payload.Status))
		severity := normalizeAlertSeverity(firstNonEmpty(mergedLabels["severity"], mergedLabels["level"], mergedLabels["priority"]))
		ruleName := model.CleanAlertText(firstNonEmpty(mergedLabels["alertname"], payload.Title, "GrafanaAlert"), 120, false)
		title := model.CleanAlertText(firstNonEmpty(
			mergedAnn["summary"],
			mergedAnn["title"],
			mergedLabels["alertname"],
			payload.Title,
			"Grafana alert",
		), model.MaxAlertTitleRunes, false)
		summary := model.CleanAlertText(firstNonEmpty(
			mergedAnn["description"],
			elem.ValueString,
			payload.Message,
		), model.MaxAlertSummaryRunes, true)

		labels := model.SanitizeAlertLabels(mergedLabels)
		ruleUID := strings.TrimSpace(firstNonEmpty(elem.RuleUID, mergedLabels["__alert_rule_uid__"], mergedLabels["rule_uid"]))
		var ruleKey []byte
		if ruleUID != "" {
			ruleKey = boundRuleKeyBytes("grafana:" + ruleUID)
		} else {
			ruleKey = computeRuleKey("grafana", ruleName, mergedLabels["grafana_folder"])
		}
		fp := computeServerFingerprint("grafana", firstNonEmpty(ruleUID, ruleName), labels)
		occurredAt := parseOptionalAlertTime(firstNonEmpty(elem.StartsAt, elem.EndsAt), now)

		a := NormalizedAlert{
			FingerprintSHA256: fp,
			RuleKey:           ruleKey,
			GroupKeySeed:      strings.TrimSpace(firstNonEmpty(ruleUID, payload.GroupKey)),
			RuleName:          ruleName,
			Status:            status,
			Severity:          severity,
			Title:             title,
			Summary:           summary,
			Labels:            labels,
			GeneratorURL:      model.ValidateSafeAlertURL(firstNonEmpty(elem.GeneratorURL, elem.PanelURL)),
			RunbookURL:        model.ValidateSafeAlertURL(firstNonEmpty(mergedAnn["runbook_url"], mergedAnn["runbookUrl"])),
			OccurredAt:        occurredAt,
		}
		populateCorrelationHints(&a, labels, "", "", "", "")
		out = append(out, a)
	}
	return out, nil
}

type cloudMonitorEnvelope struct {
	Alerts []cloudMonitorElement `json:"alerts"`
}

type cloudMonitorDimension struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Key   string `json:"key"`
}

type cloudMonitorTrigger struct {
	MetricName string                  `json:"MetricName"`
	Namespace  string                  `json:"Namespace"`
	Dimensions []cloudMonitorDimension `json:"Dimensions"`
}

type cloudMonitorElement struct {
	AlarmNameUpper   string               `json:"AlarmName"`
	AlarmName        string               `json:"alarmName"`
	AlertName        string               `json:"alertName"`
	Title            string               `json:"title"`
	NewStateValue    string               `json:"NewStateValue"`
	State            string               `json:"state"`
	Status           string               `json:"status"`
	AlertState       string               `json:"alertState"`
	NewStateReason   string               `json:"NewStateReason"`
	Reason           string               `json:"reason"`
	Summary          string               `json:"summary"`
	Description      string               `json:"description"`
	AlarmDescription string               `json:"AlarmDescription"`
	Severity         string               `json:"severity"`
	Level            string               `json:"level"`
	TriggerLevel     string               `json:"triggerLevel"`
	InstanceID       string               `json:"instanceId"`
	InstanceIDUpper  string               `json:"InstanceId"`
	ResourceID       string               `json:"resourceId"`
	ResourceIDUpper  string               `json:"ResourceId"`
	ResourceRef      string               `json:"resourceRef"`
	Service          string               `json:"service"`
	AlarmID          string               `json:"alarmId"`
	AlertID          string               `json:"alertId"`
	Region           string               `json:"region"`
	Namespace        string               `json:"namespace"`
	MetricName       string               `json:"metricName"`
	EnvironmentSlug  string               `json:"environmentSlug"`
	Environment      string               `json:"environment"`
	GeneratorURL     string               `json:"generatorUrl"`
	RunbookURL       string               `json:"runbookUrl"`
	StateChangeTime  string               `json:"StateChangeTime"`
	OccurredAt       string               `json:"occurredAt"`
	Labels           map[string]string    `json:"labels"`
	Trigger          *cloudMonitorTrigger `json:"Trigger"`
	TriggerLower     *cloudMonitorTrigger `json:"trigger"`
}

func parseCloudMonitorPayload(raw []byte, now time.Time) ([]NormalizedAlert, error) {
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawObj); err != nil {
		return nil, fmt.Errorf("%w: invalid cloudmonitor JSON payload", ErrValidationFailed)
	}

	var elems []cloudMonitorElement
	if _, hasAlerts := rawObj["alerts"]; hasAlerts {
		var env cloudMonitorEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("%w: invalid cloudmonitor alerts array", ErrValidationFailed)
		}
		elems = env.Alerts
	} else {
		var single cloudMonitorElement
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, fmt.Errorf("%w: invalid cloudmonitor object", ErrValidationFailed)
		}
		elems = []cloudMonitorElement{single}
	}
	if len(elems) == 0 {
		return nil, fmt.Errorf("%w: cloudmonitor payload must contain at least 1 alert", ErrValidationFailed)
	}
	if len(elems) > model.MaxAlertsPerIngestBatch {
		return nil, fmt.Errorf("%w: at most %d alerts may be submitted per request", ErrAlertPayloadTooLarge, model.MaxAlertsPerIngestBatch)
	}

	out := make([]NormalizedAlert, 0, len(elems))
	for _, elem := range elems {
		trig := elem.Trigger
		if trig == nil {
			trig = elem.TriggerLower
		}
		mergedLabels := mergeStringMaps(nil, elem.Labels)
		if elem.Region != "" {
			mergedLabels["region"] = elem.Region
		}
		if elem.Namespace != "" {
			mergedLabels["namespace"] = elem.Namespace
		}
		if elem.MetricName != "" {
			mergedLabels["metricName"] = elem.MetricName
		}
		var trigResourceRef string
		if trig != nil {
			if trig.Namespace != "" {
				mergedLabels["namespace"] = trig.Namespace
			}
			if trig.MetricName != "" {
				mergedLabels["metricName"] = trig.MetricName
			}
			for _, d := range trig.Dimensions {
				k := firstNonEmpty(d.Name, d.Key)
				if k != "" && d.Value != "" {
					mergedLabels[k] = d.Value
					lowerK := strings.ToLower(k)
					if trigResourceRef == "" && (strings.Contains(lowerK, "instance") || strings.Contains(lowerK, "resource") || strings.Contains(lowerK, "cluster") || strings.Contains(lowerK, "service")) {
						trigResourceRef = d.Value
					}
				}
			}
		}

		title := model.CleanAlertText(firstNonEmpty(
			elem.AlarmNameUpper,
			elem.AlarmName,
			elem.AlertName,
			elem.Title,
			elem.MetricName,
		), model.MaxAlertTitleRunes, false)
		if title == "" {
			return nil, fmt.Errorf("%w: cloudmonitor alert requires alarmName, alertName, or title", ErrValidationFailed)
		}
		resourceRef := firstNonEmpty(elem.ResourceRef, elem.InstanceID, elem.InstanceIDUpper, elem.ResourceID, elem.ResourceIDUpper, elem.Service, trigResourceRef)
		if resourceRef != "" && mergedLabels["instance_id"] == "" {
			mergedLabels["instance_id"] = resourceRef
		}
		status := normalizeAlertStatus(firstNonEmpty(elem.NewStateValue, elem.State, elem.Status, elem.AlertState))
		severity := normalizeAlertSeverity(firstNonEmpty(elem.Severity, elem.Level, elem.TriggerLevel, mergedLabels["severity"]))
		summary := model.CleanAlertText(firstNonEmpty(elem.NewStateReason, elem.Reason, elem.Summary, elem.Description, elem.AlarmDescription), model.MaxAlertSummaryRunes, true)

		labels := model.SanitizeAlertLabels(mergedLabels)
		ruleName := model.CleanAlertText(title, 120, false)
		ruleKey := computeRuleKey("cm", firstNonEmpty(elem.AlarmID, elem.AlertID, title), mergedLabels["namespace"])
		fp := computeServerFingerprint("cloudmonitor", firstNonEmpty(elem.AlarmID, elem.AlertID, title)+"|"+resourceRef, labels)
		occurredAt := parseOptionalAlertTime(firstNonEmpty(elem.StateChangeTime, elem.OccurredAt), now)

		a := NormalizedAlert{
			FingerprintSHA256: fp,
			RuleKey:           ruleKey,
			GroupKeySeed:      strings.TrimSpace(firstNonEmpty(elem.AlarmID, elem.AlertID)),
			RuleName:          ruleName,
			Status:            status,
			Severity:          severity,
			Title:             title,
			Summary:           summary,
			Labels:            labels,
			GeneratorURL:      model.ValidateSafeAlertURL(elem.GeneratorURL),
			RunbookURL:        model.ValidateSafeAlertURL(elem.RunbookURL),
			OccurredAt:        occurredAt,
		}
		populateCorrelationHints(&a, labels, resourceRef, "", "", firstNonEmpty(elem.EnvironmentSlug, elem.Environment))
		out = append(out, a)
	}
	return out, nil
}

type genericAlertEnvelope struct {
	GroupKey string                `json:"groupKey"`
	Alerts   []genericAlertElement `json:"alerts"`
}

type genericAlertElement struct {
	RuleKey         string            `json:"ruleKey"`
	GroupKey        string            `json:"groupKey"`
	Title           string            `json:"title"`
	Summary         string            `json:"summary"`
	Severity        string            `json:"severity"`
	Status          string            `json:"status"`
	ResourceRef     string            `json:"resourceRef"`
	CIAlias         string            `json:"ciAlias"`
	CIName          string            `json:"ciName"`
	EnvironmentSlug string            `json:"environmentSlug"`
	GeneratorURL    string            `json:"generatorUrl"`
	RunbookURL      string            `json:"runbookUrl"`
	Labels          map[string]string `json:"labels"`
	OccurredAt      string            `json:"occurredAt"`
}

func parseGenericAlertPayload(raw []byte, now time.Time) ([]NormalizedAlert, error) {
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawObj); err != nil {
		return nil, fmt.Errorf("%w: invalid generic alert JSON payload", ErrValidationFailed)
	}

	var (
		elems       []genericAlertElement
		topGroupKey string
	)
	if _, hasAlerts := rawObj["alerts"]; hasAlerts {
		var env genericAlertEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("%w: invalid generic alerts array", ErrValidationFailed)
		}
		elems = env.Alerts
		topGroupKey = env.GroupKey
	} else {
		var single genericAlertElement
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, fmt.Errorf("%w: invalid generic alert object", ErrValidationFailed)
		}
		elems = []genericAlertElement{single}
	}
	if len(elems) == 0 {
		return nil, fmt.Errorf("%w: generic payload must contain at least 1 alert", ErrValidationFailed)
	}
	if len(elems) > model.MaxAlertsPerIngestBatch {
		return nil, fmt.Errorf("%w: at most %d alerts may be submitted per request", ErrAlertPayloadTooLarge, model.MaxAlertsPerIngestBatch)
	}

	out := make([]NormalizedAlert, 0, len(elems))
	for _, elem := range elems {
		title := model.CleanAlertText(elem.Title, model.MaxAlertTitleRunes, false)
		if title == "" {
			return nil, fmt.Errorf("%w: generic alert requires non-empty title", ErrValidationFailed)
		}
		status := normalizeAlertStatus(elem.Status)
		severity := normalizeAlertSeverity(elem.Severity)
		summary := model.CleanAlertText(elem.Summary, model.MaxAlertSummaryRunes, true)
		labels := model.SanitizeAlertLabels(elem.Labels)
		ruleName := model.CleanAlertText(firstNonEmpty(labels["alertname"], title), 120, false)
		var ruleKey []byte
		if strings.TrimSpace(elem.RuleKey) != "" {
			ruleKey = boundRuleKeyBytes(strings.TrimSpace(elem.RuleKey))
		} else {
			ruleKey = computeRuleKey("generic", ruleName, "")
		}
		seed := strings.Join([]string{ruleName, elem.ResourceRef, elem.CIAlias, elem.CIName, elem.EnvironmentSlug}, "|")
		fp := computeServerFingerprint("generic", seed, labels)
		occurredAt := parseOptionalAlertTime(elem.OccurredAt, now)

		a := NormalizedAlert{
			FingerprintSHA256: fp,
			RuleKey:           ruleKey,
			GroupKeySeed:      strings.TrimSpace(firstNonEmpty(elem.GroupKey, topGroupKey)),
			RuleName:          ruleName,
			Status:            status,
			Severity:          severity,
			Title:             title,
			Summary:           summary,
			Labels:            labels,
			GeneratorURL:      model.ValidateSafeAlertURL(elem.GeneratorURL),
			RunbookURL:        model.ValidateSafeAlertURL(elem.RunbookURL),
			OccurredAt:        occurredAt,
		}
		populateCorrelationHints(&a, labels, elem.ResourceRef, elem.CIAlias, elem.CIName, elem.EnvironmentSlug)
		out = append(out, a)
	}
	return out, nil
}

// populateCorrelationHints extracts CI and environment identifiers. Note that
// developer-controlled "team" labels are intentionally NOT trusted for ownership
// derivation ([W1-P0-4]).
func populateCorrelationHints(a *NormalizedAlert, labels map[string]string, explicitRef, explicitAlias, explicitCIName, explicitEnv string) {
	a.ResourceRef = strings.TrimSpace(firstNonEmpty(
		explicitRef,
		labels["resourceRef"],
		labels["resource_ref"],
		labels["external_id"],
		labels["instance_id"],
		labels["resource_id"],
	))
	a.ResourceAlias = strings.ToLower(strings.TrimSpace(firstNonEmpty(
		explicitAlias,
		labels["ci_alias"],
		labels["alias"],
	)))
	a.CIName = strings.TrimSpace(firstNonEmpty(
		explicitCIName,
		labels["ci_name"],
		labels["service"],
		labels["resource"],
		labels["host"],
		labels["instance"],
	))
	a.ResourceType = strings.ToLower(strings.TrimSpace(labels["resource_type"]))
	a.EnvironmentSlug = strings.ToLower(strings.TrimSpace(firstNonEmpty(
		explicitEnv,
		labels["environment"],
		labels["env"],
	)))
}

// computeServerFingerprint computes a deterministic 32-byte SHA-256 digest of
// provider + rule seed + sorted canonical labels ([W1-P0-8]).
func computeServerFingerprint(provider, seed string, labels map[string]string) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(provider))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(seed)))
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte{'='})
			_, _ = h.Write([]byte(labels[k]))
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func computeRuleKey(prefix, name, group string) []byte {
	sum := sha256.Sum256([]byte(prefix + "\x00" + strings.TrimSpace(name) + "\x00" + strings.TrimSpace(group)))
	return boundRuleKeyBytes(prefix + ":" + hex.EncodeToString(sum[:])[:48])
}

func boundRuleKeyBytes(s string) []byte {
	if len(s) > 64 {
		s = s[:64]
	}
	return []byte(s)
}

func boundAnnotationsMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make(map[string]string, len(keys))
	remaining := model.MaxAlertAnnotationsTotalBytes
	for _, k := range keys {
		if remaining <= 0 {
			break
		}
		v := in[k]
		if len(v) > remaining {
			v = v[:remaining]
			for !utf8.ValidString(v) && len(v) > 0 {
				v = v[:len(v)-1]
			}
		}
		remaining -= len(v)
		out[k] = v
	}
	return out
}

func normalizeAlertStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "resolved", "ok", "normal", "recovered", "0", "closed":
		return model.AlertStatusResolved
	default:
		return model.AlertStatusFiring
	}
}

func normalizeAlertSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "crit", "p1", "sev1", "fatal", "emergency", "page":
		return model.AlertSeverityCritical
	case "high", "error", "err", "p2", "sev2", "major":
		return model.AlertSeverityHigh
	case "info", "informational", "low", "p4", "sev4", "notice":
		return model.AlertSeverityInfo
	default:
		return model.AlertSeverityWarning
	}
}

func parseOptionalAlertTime(raw string, fallback time.Time) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "0001-01-01") {
		return fallback.UTC().Truncate(time.Microsecond)
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, err := time.Parse(layout, trimmed); err == nil {
			if ts.Year() >= 2000 && ts.Year() <= 2100 {
				return ts.UTC().Truncate(time.Microsecond)
			}
		}
	}
	return fallback.UTC().Truncate(time.Microsecond)
}

func mergeStringMaps(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func stringifyAnyMap(in map[string]any) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v == nil {
			continue
		}
		switch typed := v.(type) {
		case string:
			out[k] = typed
		default:
			out[k] = fmt.Sprintf("%v", typed)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
