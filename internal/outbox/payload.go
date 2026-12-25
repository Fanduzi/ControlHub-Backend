package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

var outboundEmailTokenRegexp = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)

// IncidentPayloadInput supplies strictly allowlisted non-secret fields serialized
// into ops_event_outbox.payload_json ([W1-P0-18]).
// NEVER include raw alert annotations, descriptions, raw label values,
// generatorURL, actor emails, or integration IDs/keys.
type IncidentPayloadInput struct {
	EventType           string
	OccurredAt          time.Time
	ActorUserID         *uint64
	IncidentID          uint64
	IncidentKey         string
	Title               string
	Priority            string
	State               string
	StateVersion        uint64
	TeamSlug            string
	EnvironmentSlug     string
	ResourceID          *uint64
	ResourceDisplayName string
	// Optional allowlisted escalation fields (never emails or alert annotations).
	StepOrder          uint32
	RepeatIteration    uint32
	TargetUserIDs      []uint64
	TargetUsernames    []string
	FallbackUsed       bool
	PreferredWebhookID *uint64
}

// MarshalSanitizedIncidentPayload builds an allowlist-only JSON payload for
// ops_event_outbox.payload_json carrying only incident ID/key, truncated title,
// priority, state, stateVersion, teamSlug, environmentSlug, resourceDisplayName,
// consolePath (/incidents/<id>), and optional escalation step/target IDs/names.
func MarshalSanitizedIncidentPayload(in IncidentPayloadInput) (string, error) {
	if !model.IsSupportedGovernanceWebhookEvent(in.EventType) {
		return "", fmt.Errorf("unsupported outbox event type %q", in.EventType)
	}
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}

	summary := map[string]any{
		"incidentId":   in.IncidentID,
		"incidentKey":  sanitizeBoundedText(in.IncidentKey, 32),
		"title":        sanitizeBoundedText(in.Title, maxOutboxTitleRunes),
		"priority":     strings.ToUpper(sanitizeBoundedText(in.Priority, 8)),
		"state":        sanitizeBoundedText(in.State, 32),
		"stateVersion": in.StateVersion,
		"consolePath":  fmt.Sprintf("/incidents/%d", in.IncidentID),
	}
	if in.TeamSlug != "" {
		summary["teamSlug"] = sanitizeBoundedText(in.TeamSlug, 64)
	}
	if in.EnvironmentSlug != "" {
		summary["environmentSlug"] = sanitizeBoundedText(in.EnvironmentSlug, 64)
	}
	if in.ResourceDisplayName != "" {
		summary["resourceDisplayName"] = sanitizeBoundedText(in.ResourceDisplayName, 120)
	}
	if in.StepOrder > 0 {
		summary["stepOrder"] = in.StepOrder
		summary["repeatIteration"] = in.RepeatIteration
	}
	if len(in.TargetUserIDs) > 0 {
		summary["targetUserIds"] = in.TargetUserIDs
	}
	if len(in.TargetUsernames) > 0 {
		cleanNames := make([]string, 0, len(in.TargetUsernames))
		for _, n := range in.TargetUsernames {
			// Strip anything resembling an email address just in case a display name holds one.
			if strings.Contains(n, "@") {
				continue
			}
			if cleaned := sanitizeBoundedText(n, 80); cleaned != "" {
				cleanNames = append(cleanNames, cleaned)
			}
		}
		if len(cleanNames) > 0 {
			summary["targetUsernames"] = cleanNames
		}
	}
	if in.FallbackUsed {
		summary["fallbackUsed"] = true
	}
	if in.PreferredWebhookID != nil && *in.PreferredWebhookID > 0 {
		summary["preferredWebhookId"] = *in.PreferredWebhookID
	}

	ev := model.GovernanceWebhookEvent{
		EventType:        in.EventType,
		OccurredAt:       occurredAt,
		ActorUserID:      in.ActorUserID,
		TargetResourceID: in.ResourceID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized outbox payload: %w", err)
	}
	return string(raw), nil
}

// GovernancePayloadInput supplies strictly allowlisted non-secret metadata for
// change_request, runbook_execution, and governance_window outbox events.
// NEVER place raw request payloads, runbook params, secrets, or emails in Summary.
type GovernancePayloadInput struct {
	EventType          string
	OccurredAt         time.Time
	ActorUserID        *uint64
	TargetResourceID   *uint64
	EntityType         string
	EntityID           uint64
	EntityKey          string
	EntityVersion      uint64
	StepOrder          int
	StageLabel         string
	TotalStages        int
	Title              string
	Status             string
	RiskLevel          string
	EnvironmentTier    string
	IMApprovalEligible bool
	WindowKind         string
	FreezeOverride     bool
	ScheduleStatus     string
	ScheduleReason     string
	ConsolePath        string
}

// MarshalSanitizedGovernancePayload builds an allowlist-only JSON payload for
// change.*, runbook.*, and governance_window.* outbox events.
func MarshalSanitizedGovernancePayload(in GovernancePayloadInput) (string, error) {
	if !model.IsSupportedGovernanceWebhookEvent(in.EventType) {
		return "", fmt.Errorf("unsupported outbox event type %q", in.EventType)
	}
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	summary := map[string]any{
		"entityType": sanitizeBoundedText(in.EntityType, 32),
		"entityId":   in.EntityID,
	}
	if in.EntityKey != "" {
		summary["entityKey"] = sanitizeBoundedText(in.EntityKey, 64)
	}
	if in.EntityVersion > 0 {
		summary["entityVersion"] = in.EntityVersion
	}
	if in.StepOrder > 0 {
		summary["stepOrder"] = in.StepOrder
	}
	if in.StageLabel != "" {
		summary["stageLabel"] = sanitizeBoundedText(in.StageLabel, 120)
	}
	if in.TotalStages > 0 {
		summary["totalStages"] = in.TotalStages
	}
	if in.ScheduleStatus != "" {
		summary["scheduleStatus"] = sanitizeBoundedText(in.ScheduleStatus, 32)
	}
	if in.ScheduleReason != "" {
		summary["scheduleReason"] = sanitizeBoundedText(in.ScheduleReason, 240)
	}
	if in.Title != "" {
		summary["title"] = sanitizeBoundedText(in.Title, maxOutboxTitleRunes)
	}
	if in.Status != "" {
		summary["status"] = sanitizeBoundedText(in.Status, 32)
	}
	if in.RiskLevel != "" {
		summary["riskLevel"] = sanitizeBoundedText(in.RiskLevel, 16)
	}
	if in.EnvironmentTier != "" {
		summary["environmentTier"] = sanitizeBoundedText(in.EnvironmentTier, 32)
	}
	if in.EventType == model.WebhookEventChangeSubmitted ||
		in.EventType == model.WebhookEventRunbookApprovalRequested ||
		in.EventType == model.WebhookEventQueryAccessSubmitted ||
		in.EventType == model.WebhookEventDataExportSubmitted {
		summary["imApprovalEligible"] = in.IMApprovalEligible
	}
	if in.WindowKind != "" {
		summary["windowKind"] = sanitizeBoundedText(in.WindowKind, 32)
	}
	if in.FreezeOverride {
		summary["freezeOverride"] = true
	}
	if in.ConsolePath != "" {
		summary["consolePath"] = sanitizeBoundedText(in.ConsolePath, 128)
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        in.EventType,
		OccurredAt:       occurredAt,
		ActorUserID:      in.ActorUserID,
		TargetResourceID: in.TargetResourceID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized governance outbox payload: %w", err)
	}
	return string(raw), nil
}

// ExpiryPayloadInput supplies strictly allowlisted non-secret fields serialized
// into ops_event_outbox.payload_json for expiry.warning and expiry.critical
// events (ADR-6 / W1-P0-11). NEVER include emails, tokens, hashes, or raw PEMs.
type ExpiryPayloadInput struct {
	EventType        string
	OccurredAt       time.Time
	TargetResourceID *uint64
	ItemKind         string
	ItemID           uint64
	DisplayName      string
	Bucket           string
	ExpiresAt        time.Time
	DaysRemaining    int
	EnvironmentSlug  string
}

// MarshalSanitizedExpiryPayload builds an allowlist-only JSON payload for
// expiry.warning and expiry.critical governance outbox events.
func MarshalSanitizedExpiryPayload(in ExpiryPayloadInput) (string, error) {
	if in.EventType != model.WebhookEventExpiryWarning && in.EventType != model.WebhookEventExpiryCritical {
		return "", fmt.Errorf("unsupported expiry outbox event type %q", in.EventType)
	}
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	displayName := safeExpiryOutboundDisplayName(in.ItemKind, in.ItemID, in.DisplayName)
	summary := map[string]any{
		"itemKind":      sanitizeBoundedText(in.ItemKind, 32),
		"itemId":        in.ItemID,
		"displayName":   displayName,
		"bucket":        sanitizeBoundedText(in.Bucket, 16),
		"expiresAt":     in.ExpiresAt.UTC().Format(time.RFC3339),
		"daysRemaining": in.DaysRemaining,
		"consolePath":   "/expiry-radar",
	}
	if in.EnvironmentSlug != "" {
		summary["environmentSlug"] = sanitizeBoundedText(in.EnvironmentSlug, 64)
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        in.EventType,
		OccurredAt:       occurredAt,
		TargetResourceID: in.TargetResourceID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized expiry outbox payload: %w", err)
	}
	return string(raw), nil
}

// DBRemediationPayloadInput supplies strictly allowlisted non-secret fields
// serialized into ops_event_outbox.payload_json for db.remediation.executed.
// NEVER include free-form operator reason, raw SQL, credentials, or session text.
type DBRemediationPayloadInput struct {
	OccurredAt  time.Time
	ActorUserID uint64
	ResourceID  uint64
	ActionKey   string
	Engine      string
	ActionKind  string
	Status      string
	OutcomeCode string
}

// MarshalSanitizedDBRemediationPayload builds an allowlist-only JSON payload
// for db.remediation.executed governance outbox events (zero raw reason or SQL).
func MarshalSanitizedDBRemediationPayload(in DBRemediationPayloadInput) (string, error) {
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	actorID := in.ActorUserID
	resID := in.ResourceID
	summary := map[string]any{
		"actionKey":   sanitizeBoundedText(in.ActionKey, 32),
		"resourceId":  resID,
		"engine":      sanitizeBoundedText(in.Engine, 16),
		"actionKind":  sanitizeBoundedText(in.ActionKind, 32),
		"status":      sanitizeBoundedText(in.Status, 32),
		"actorUserId": actorID,
		"occurredAt":  occurredAt.Format(time.RFC3339),
		"consolePath": fmt.Sprintf("/databases/%d/diagnostics", resID),
	}
	if in.OutcomeCode != "" {
		summary["outcomeCode"] = sanitizeBoundedText(in.OutcomeCode, 64)
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        model.WebhookEventDBRemediationExecuted,
		OccurredAt:       occurredAt,
		ActorUserID:      &actorID,
		TargetResourceID: &resID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized db remediation outbox payload: %w", err)
	}
	return string(raw), nil
}

// DataExportPayloadInput supplies strictly allowlisted non-secret fields
// DataExportPayloadInput supplies strictly allowlisted non-secret fields
// serialized into ops_event_outbox.payload_json for data_export.submitted.
// NEVER include raw SQL statements, credentials, email addresses, or free-text
// user justification content. Reason is inspected only to set hasJustification
// and is NEVER copied into durable outbox JSON.
type DataExportPayloadInput struct {
	OccurredAt         time.Time
	TicketID           uint64
	EntityVersion      uint64
	StepOrder          int
	StageLabel         string
	TotalStages        int
	TargetResourceID   uint64
	TargetName         string
	Engine             string
	DatabaseName       string
	SchemaName         string
	Format             string
	MaxRows            int
	MaskingMode        string
	Reason             string
	Status             string
	RequesterUserID    uint64
	RequesterName      string
	EnvironmentTier    string
	IMApprovalEligible bool
}

const dataExportControlledReasonIndicator = "Review justification in ControlHub Console"

// MarshalSanitizedDataExportPayload builds an allowlist-only JSON payload for
// data_export.submitted governance outbox events with a strict zero-raw-content
// guarantee: raw SQL, result rows, and free-text justification are never
// serialized into ops_event_outbox or outbound webhook cards.
func MarshalSanitizedDataExportPayload(in DataExportPayloadInput) (string, error) {
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	actorID := in.RequesterUserID
	resID := in.TargetResourceID
	cleanRequester := sanitizeBoundedText(outboundEmailTokenRegexp.ReplaceAllString(in.RequesterName, "[redacted]"), 80)
	if cleanRequester == "" || strings.Contains(cleanRequester, "@") {
		cleanRequester = fmt.Sprintf("user#%d", in.RequesterUserID)
	}
	summary := map[string]any{
		"entityType":         model.IMCallbackEntityDataExportTicket,
		"entityId":           in.TicketID,
		"entityKey":          fmt.Sprintf("EXP-%06d", in.TicketID),
		"ticketId":           in.TicketID,
		"requesterUserId":    in.RequesterUserID,
		"requester":          cleanRequester,
		"targetName":         sanitizeBoundedText(in.TargetName, 120),
		"engine":             sanitizeBoundedText(in.Engine, 16),
		"databaseName":       sanitizeBoundedText(in.DatabaseName, 128),
		"format":             sanitizeBoundedText(in.Format, 16),
		"maxRows":            in.MaxRows,
		"maskingMode":        sanitizeBoundedText(in.MaskingMode, 32),
		"hasJustification":   strings.TrimSpace(in.Reason) != "",
		"reason":             dataExportControlledReasonIndicator,
		"status":             sanitizeBoundedText(in.Status, 32),
		"environmentTier":    sanitizeBoundedText(in.EnvironmentTier, 32),
		"imApprovalEligible": in.IMApprovalEligible,
		"consolePath":        fmt.Sprintf("/query/exports?ticketId=%d", in.TicketID),
	}
	if in.SchemaName != "" {
		summary["schemaName"] = sanitizeBoundedText(in.SchemaName, 128)
	}
	if in.EntityVersion > 0 {
		summary["entityVersion"] = in.EntityVersion
	}
	if in.StepOrder > 0 {
		summary["stepOrder"] = in.StepOrder
	}
	if in.StageLabel != "" {
		summary["stageLabel"] = sanitizeBoundedText(in.StageLabel, 120)
	}
	if in.TotalStages > 0 {
		summary["totalStages"] = in.TotalStages
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        model.WebhookEventDataExportSubmitted,
		OccurredAt:       occurredAt,
		ActorUserID:      &actorID,
		TargetResourceID: &resID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized data export outbox payload: %w", err)
	}
	return string(raw), nil
}

// QueryAccessPayloadInput supplies strictly allowlisted non-secret fields
// serialized into ops_event_outbox.payload_json for query_access_request.submitted
// stage advancement notifications.
type QueryAccessPayloadInput struct {
	OccurredAt               time.Time
	ActorUserID              *uint64
	RequestID                uint64
	EntityVersion            uint64
	StepOrder                int
	StageLabel               string
	TotalStages              int
	Kind                     string
	Status                   string
	TargetResourceID         uint64
	TargetName               string
	DatabaseName             string
	SchemaName               string
	ObjectName               string
	ColumnName               string
	RequesterUserID          uint64
	RequestedDurationMinutes int
	EnvironmentTier          string
	IMApprovalEligible       bool
}

// MarshalSanitizedQueryAccessPayload builds an allowlist-only JSON payload for
// query_access_request.submitted outbox events (zero raw justification/emails).
func MarshalSanitizedQueryAccessPayload(in QueryAccessPayloadInput) (string, error) {
	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	resID := in.TargetResourceID
	summary := map[string]any{
		"entityType":               model.IMCallbackEntityQueryAccessRequest,
		"entityId":                 in.RequestID,
		"entityKey":                fmt.Sprintf("QAR-%06d", in.RequestID),
		"requestId":                in.RequestID,
		"kind":                     sanitizeBoundedText(in.Kind, 32),
		"status":                   sanitizeBoundedText(in.Status, 32),
		"requesterUserId":          in.RequesterUserID,
		"requestedDurationMinutes": in.RequestedDurationMinutes,
		"environmentTier":          sanitizeBoundedText(in.EnvironmentTier, 32),
		"imApprovalEligible":       in.IMApprovalEligible,
		"consolePath":              fmt.Sprintf("/query-access?requestId=%d", in.RequestID),
	}
	if in.EntityVersion > 0 {
		summary["entityVersion"] = in.EntityVersion
	}
	if in.StepOrder > 0 {
		summary["stepOrder"] = in.StepOrder
	}
	if in.StageLabel != "" {
		summary["stageLabel"] = sanitizeBoundedText(in.StageLabel, 120)
	}
	if in.TotalStages > 0 {
		summary["totalStages"] = in.TotalStages
	}
	if in.TargetName != "" {
		summary["targetName"] = sanitizeBoundedText(in.TargetName, 120)
	}
	if in.DatabaseName != "" {
		summary["databaseName"] = sanitizeBoundedText(in.DatabaseName, 128)
	}
	if in.Kind == string(model.QueryAccessRequestKindDisclosureReveal) {
		if in.SchemaName != "" {
			summary["schemaName"] = sanitizeBoundedText(in.SchemaName, 128)
		}
		if in.ObjectName != "" {
			summary["objectName"] = sanitizeBoundedText(in.ObjectName, 128)
		}
		if in.ColumnName != "" {
			summary["columnName"] = sanitizeBoundedText(in.ColumnName, 128)
		}
		colParts := make([]string, 0, 3)
		if in.SchemaName != "" {
			colParts = append(colParts, sanitizeBoundedText(in.SchemaName, 128))
		} else if in.DatabaseName != "" {
			colParts = append(colParts, sanitizeBoundedText(in.DatabaseName, 128))
		}
		if in.ObjectName != "" {
			colParts = append(colParts, sanitizeBoundedText(in.ObjectName, 128))
		}
		if in.ColumnName != "" {
			colParts = append(colParts, sanitizeBoundedText(in.ColumnName, 128))
		}
		if len(colParts) > 0 {
			summary["columnPath"] = strings.Join(colParts, ".")
		}
	}
	ev := model.GovernanceWebhookEvent{
		EventType:        model.WebhookEventQueryAccessSubmitted,
		OccurredAt:       occurredAt,
		ActorUserID:      in.ActorUserID,
		TargetResourceID: &resID,
		Summary:          summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized query access outbox payload: %w", err)
	}
	return string(raw), nil
}

// DBHealthDigestPayloadInput supplies strictly allowlisted non-secret fields
// serialized into ops_event_outbox.payload_json for db.health_digest.
type DBHealthDigestPayloadInput struct {
	JobID   uint64
	JobName string
	Summary model.DBHealthDigestSummary
}

// MarshalSanitizedDBHealthDigestPayload builds an allowlist-only JSON payload
// for db.health_digest scheduled governance outbox events.
func MarshalSanitizedDBHealthDigestPayload(in DBHealthDigestPayloadInput) (string, error) {
	occurredAt := in.Summary.GeneratedAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	degraded := make([]map[string]any, 0, len(in.Summary.TopDegradedTargets))
	for _, t := range in.Summary.TopDegradedTargets {
		entry := map[string]any{
			"resourceId":  t.ResourceID,
			"displayName": sanitizeBoundedText(t.DisplayName, 120),
			"engine":      sanitizeBoundedText(t.Engine, 16),
			"status":      sanitizeBoundedText(t.Status, 16),
		}
		if t.EnvironmentName != "" {
			entry["environmentName"] = sanitizeBoundedText(t.EnvironmentName, 64)
		}
		if t.ReplicationLagMs != nil {
			entry["replicationLagMs"] = *t.ReplicationLagMs
		}
		if t.BlockedSessions != nil {
			entry["blockedSessions"] = *t.BlockedSessions
		}
		if t.MaxLockWaitMs != nil {
			entry["maxLockWaitMs"] = *t.MaxLockWaitMs
		}
		if t.DeadlockDelta != nil {
			entry["deadlockDelta"] = *t.DeadlockDelta
		}
		if t.PGXIDFreezePct != nil {
			entry["pgXidFreezeRatioPct"] = *t.PGXIDFreezePct
		}
		degraded = append(degraded, entry)
	}
	slowQueries := make([]map[string]any, 0, len(in.Summary.TopSlowQueries))
	for _, sq := range in.Summary.TopSlowQueries {
		entry := map[string]any{
			"resourceId":     sq.ResourceID,
			"displayName":    sanitizeBoundedText(sq.DisplayName, 120),
			"engine":         sanitizeBoundedText(sq.Engine, 16),
			"schemaName":     sanitizeBoundedText(sq.SchemaName, 128),
			"digest":         sanitizeBoundedText(sq.Digest, 64),
			"countStar":      sq.CountStar,
			"totalLatencyMs": sq.TotalLatencyMs,
			"avgLatencyMs":   sq.AvgLatencyMs,
			"fullScanCount":  sq.FullScanCount,
		}
		if sq.DigestPreview != "" {
			entry["digestPreview"] = sanitizeBoundedText(sq.DigestPreview, 160)
		}
		if sq.DeltaLatencyMs != nil {
			entry["deltaTotalLatencyMs"] = *sq.DeltaLatencyMs
		}
		slowQueries = append(slowQueries, entry)
	}
	scoreDrops := make([]map[string]any, 0, len(in.Summary.TopScoreDrops))
	for _, drop := range in.Summary.TopScoreDrops {
		scoreDrops = append(scoreDrops, map[string]any{
			"resourceId":        drop.ResourceID,
			"resourceName":      sanitizeBoundedText(drop.ResourceName, 120),
			"engine":            sanitizeBoundedText(drop.Engine, 16),
			"environmentSlug":   sanitizeBoundedText(drop.EnvironmentSlug, 64),
			"overallScore":      drop.OverallScore,
			"grade":             sanitizeBoundedText(drop.Grade, 16),
			"scoreDelta24h":     drop.ScoreDelta24h,
			"criticalFindings":  drop.CriticalFindings,
			"topFindingSummary": sanitizeBoundedText(drop.TopFindingSummary, 200),
		})
	}
	capacityRisks := make([]map[string]any, 0, len(in.Summary.TopCapacityRisks))
	for _, risk := range in.Summary.TopCapacityRisks {
		capacityRisks = append(capacityRisks, map[string]any{
			"resourceId":                risk.ResourceID,
			"resourceName":              sanitizeBoundedText(risk.ResourceName, 120),
			"engine":                    sanitizeBoundedText(risk.Engine, 16),
			"totalStorageBytes":         risk.TotalStorageBytes,
			"estimatedDailyGrowthBytes": risk.EstimatedDailyGrowthBytes,
			"daysUntilThreshold":        risk.DaysUntilThreshold,
		})
	}
	summary := map[string]any{
		"jobId":                in.JobID,
		"jobName":              sanitizeBoundedText(in.JobName, 128),
		"generatedAt":          occurredAt.Format(time.RFC3339),
		"lookbackHours":        in.Summary.LookbackHours,
		"fleetHealth":          in.Summary.FleetHealth,
		"topDegradedTargets":   degraded,
		"topSlowQueries":       slowQueries,
		"pendingApprovals":     in.Summary.PendingApprovals,
		"openIncidentsCount":   in.Summary.OpenIncidentsCount,
		"healthProfileSummary": in.Summary.HealthProfileSummary,
		"topScoreDrops":        scoreDrops,
		"topCapacityRisks":     capacityRisks,
		"markdownPreview":      sanitizeMultilineBoundedText(in.Summary.MarkdownPreview, 3000),
		"consolePath":          "/schedules",
	}
	ev := model.GovernanceWebhookEvent{
		EventType:  model.WebhookEventDBHealthDigest,
		OccurredAt: occurredAt,
		Summary:    summary,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("marshal sanitized db health digest outbox payload: %w", err)
	}
	return string(raw), nil
}

func extractPreferredWebhookID(summary map[string]any) uint64 {
	if len(summary) == 0 {
		return 0
	}
	raw, ok := summary["preferredWebhookId"]
	if !ok {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return uint64(v)
		}
	case uint64:
		return v
	case int64:
		if v > 0 {
			return uint64(v)
		}
	case int:
		if v > 0 {
			return uint64(v)
		}
	}
	return 0
}

func decodeOutboxWebhookEvent(row Event) (model.GovernanceWebhookEvent, error) {
	var ev model.GovernanceWebhookEvent
	if err := json.Unmarshal([]byte(row.PayloadJSON), &ev); err != nil {
		return model.GovernanceWebhookEvent{}, err
	}
	if ev.EventType == "" {
		ev.EventType = row.EventType
	}
	if !model.IsSupportedGovernanceWebhookEvent(ev.EventType) {
		return model.GovernanceWebhookEvent{}, errors.New("unsupported outbox event type")
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = row.CreatedAt.UTC()
	}
	return ev, nil
}

func safeExpiryOutboundDisplayName(itemKind string, itemID uint64, raw string) string {
	if itemKind == model.ExpiryItemKindMachineCredential {
		return fmt.Sprintf("credential#%d", itemID)
	}
	cleaned := sanitizeBoundedText(outboundEmailTokenRegexp.ReplaceAllString(raw, "[redacted]"), 160)
	if cleaned == "" {
		return fmt.Sprintf("%s#%d", sanitizeBoundedText(itemKind, 32), itemID)
	}
	return cleaned
}

func sanitizeBoundedText(raw string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func sanitizeMultilineBoundedText(raw string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(raw) {
		if r == '\r' {
			continue
		}
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			r = ' '
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func truncateOutboxError(s string) string {
	s = sanitizeBoundedText(s, maxOutboxErrorLen)
	if len(s) <= maxOutboxErrorLen {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxOutboxErrorLen {
			break
		}
		cut = i
	}
	if !utf8.ValidString(s[:cut]) {
		return s[:maxOutboxErrorLen]
	}
	return s[:cut]
}
