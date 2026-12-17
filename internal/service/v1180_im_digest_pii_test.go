package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/dataclassification"
	"github.com/fan/controlhub/internal/model"
)

type stubDBHealthDigestStore struct {
	summary           model.DBHealthDigestSummary
	aggErr            error
	enqueueErr        error
	lastLookback      int
	lastTopLimit      int
	lastExcludeProd   bool
	enqueuedJobID     uint64
	enqueuedTeamID    *uint64
	enqueuedDedupeKey string
	enqueuedPayload   string
}

func (s *stubDBHealthDigestStore) AggregateDigest(_ context.Context, lookbackHours, topLimit int, excludeProduction bool, now time.Time) (model.DBHealthDigestSummary, error) {
	s.lastLookback = lookbackHours
	s.lastTopLimit = topLimit
	s.lastExcludeProd = excludeProduction
	if s.aggErr != nil {
		return model.DBHealthDigestSummary{}, s.aggErr
	}
	out := s.summary
	out.GeneratedAt = now
	return out, nil
}

func (s *stubDBHealthDigestStore) EnqueueDBHealthDigestEvent(_ context.Context, jobID uint64, teamID *uint64, dedupeKey, payloadJSON string) error {
	s.enqueuedJobID = jobID
	s.enqueuedTeamID = teamID
	s.enqueuedDedupeKey = dedupeKey
	s.enqueuedPayload = payloadJSON
	return s.enqueueErr
}

type fixedDigestClock struct{ now time.Time }

func (c fixedDigestClock) Now() time.Time { return c.now }

func TestDBHealthDigestService_PreviewAndScheduledJobRun(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	lag := int64(2500)
	lockWait := uint64(1800)
	xidPct := 42.5
	deadlocks := uint32(3)
	store := &stubDBHealthDigestStore{
		summary: model.DBHealthDigestSummary{
			FleetHealth: model.DBHealthDigestFleetHealth{
				TotalTargets:  4,
				HealthyCount:  2,
				WarningCount:  1,
				CriticalCount: 1,
			},
			TopDegradedTargets: []model.DBHealthDigestDegradedTarget{
				{
					ResourceID:       77,
					DisplayName:      "orders-mysql-replica",
					Engine:           "mysql",
					EnvironmentName:  "production",
					Status:           "critical",
					ReplicationLagMs: &lag,
					MaxLockWaitMs:    &lockWait,
					PGXIDFreezePct:   &xidPct,
					DeadlockDelta:    &deadlocks,
				},
			},
			TopSlowQueries: []model.DBHealthDigestSlowQuery{
				{
					ResourceID:     77,
					DisplayName:    "orders-mysql-replica",
					Engine:         "mysql",
					SchemaName:     "orders",
					Digest:         "abc12345deadbeef",
					DigestPreview:  "SELECT * FROM orders WHERE user_id = ?",
					CountStar:      120,
					TotalLatencyMs: 40860.0,
					AvgLatencyMs:   340.5,
					MaxLatencyMs:   920.0,
				},
			},
			OpenIncidentsCount: 2,
			PendingApprovals: model.DBHealthDigestPendingApprovals{
				PendingChanges:             3,
				PendingDataExports:         2,
				PendingQueryAccessRequests: 4,
				PendingDisclosureReveals:   1,
			},
		},
	}

	svc := NewDBHealthDigestService(store, fixedDigestClock{now: now})
	viewer := AuthenticatedUser{ID: 11, Role: "viewer"}

	// Invalid lookbackHours rejected.
	if _, err := svc.Preview(context.Background(), viewer, 169); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Preview(169) err = %v, want ErrValidationFailed", err)
	}
	// Missing actor rejected.
	if _, err := svc.Preview(context.Background(), AuthenticatedUser{}, 24); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("Preview(actor=0) err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Production MFA enforcement must exclude production when actor is not MFA-enrolled.
	mfaCtx := WithActorMFAState(context.Background(), false, true)
	preview, err := svc.Preview(mfaCtx, viewer, 0)
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if !store.lastExcludeProd {
		t.Fatal("expected Preview to pass excludeProduction=true when prod MFA is required and unenrolled")
	}
	if store.lastLookback != model.DefaultDBHealthDigestLookbackHours {
		t.Fatalf("lookback = %d, want default %d", store.lastLookback, model.DefaultDBHealthDigestLookbackHours)
	}
	if preview.PendingApprovals.TotalPending != 9 {
		t.Fatalf("TotalPending = %d, want 9 (3+2+4)", preview.PendingApprovals.TotalPending)
	}
	if !strings.Contains(preview.MarkdownPreview, "orders-mysql-replica") ||
		!strings.Contains(preview.MarkdownPreview, "lag=2500ms") ||
		!strings.Contains(preview.MarkdownPreview, "abc12345") {
		t.Fatalf("markdownPreview missing expected sections: %s", preview.MarkdownPreview)
	}

	// Scheduled executor execution path: dispatches db_health_digest and commits db.health_digest outbox event.
	teamID := uint64(5)
	exec := NewSchedulerExecutors(SchedulerExecutorsOptions{
		DBHealthDigestSvc: svc,
		Clock:             fixedDigestClock{now: now},
	})
	execRes := exec.Execute(context.Background(), model.ScheduledJob{
		ID:           91,
		Name:         "Morning DB Digest",
		JobKind:      model.ScheduledJobKindDBHealthDigest,
		IsGlobal:     true,
		OwningTeamID: &teamID,
		ConfigJSON:   json.RawMessage(`{"lookbackHours":12,"topLimit":3}`),
	})
	if !execRes.Succeeded {
		t.Fatalf("SchedulerExecutors.Execute(db_health_digest) failed errCode=%q errSummary=%q", execRes.ErrorCode, execRes.ErrorSummary)
	}
	if store.lastLookback != 12 || store.lastTopLimit != 3 || store.lastExcludeProd {
		t.Fatalf("unexpected scheduled aggregate args: lookback=%d topLimit=%d excludeProd=%v", store.lastLookback, store.lastTopLimit, store.lastExcludeProd)
	}
	if store.enqueuedJobID != 91 || store.enqueuedTeamID == nil || *store.enqueuedTeamID != 5 {
		t.Fatalf("unexpected outbox enqueue metadata: jobID=%d teamID=%v", store.enqueuedJobID, store.enqueuedTeamID)
	}
	var runSummary DBHealthDigestRunSummary
	if err := json.Unmarshal([]byte(execRes.SummaryJSON), &runSummary); err != nil {
		t.Fatalf("unmarshal run summary: %v", err)
	}
	if !runSummary.OutboxEnqueued || runSummary.CriticalCount != 1 || runSummary.PendingDataExports != 2 {
		t.Fatalf("unexpected run summary: %+v", runSummary)
	}
	var outboxPayload map[string]any
	if err := json.Unmarshal([]byte(store.enqueuedPayload), &outboxPayload); err != nil {
		t.Fatalf("unmarshal outbox payload: %v", err)
	}
	if outboxPayload["eventType"] != model.WebhookEventDBHealthDigest {
		t.Fatalf("outbox payload eventType = %v, want %s", outboxPayload["eventType"], model.WebhookEventDBHealthDigest)
	}
}

type stubCatalogNotesReader struct {
	notes []model.SchemaCatalogNote
	err   error
}

func (s *stubCatalogNotesReader) ListColumnNotesByScope(_ context.Context, _ uint64, _, _ string) ([]model.SchemaCatalogNote, error) {
	return s.notes, s.err
}

func TestDisclosureDiscoveryService_V1180DataDictionaryEnrichmentAndUnconfiguredMasking(t *testing.T) {
	stgEnv := uint64(1)
	targets := &stubDiffTargetRepo{
		targets: []model.QueryTarget{{
			ResourceID: 33, DisplayName: "crm-mysql", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging,
			ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Host: "10.0.0.33", Port: 3306, Environment: "staging"},
		}},
	}
	creds := &stubDiffCredStore{
		creds: map[uint64]model.QueryCredentialMetadata{
			33: {ResourceID: 33, Engine: "mysql", DatabaseName: "", CredentialRef: "REF_33", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		},
	}
	secrets := &stubDiffSecretResolver{
		secrets: map[string]string{"REF_33": "ro:pw@tcp(10.0.0.33:3306)/crm"},
	}
	resolver := NewTargetAccessResolver(targets, creds, secrets)
	store := &stubDiscoveryStore{}
	notesReader := &stubCatalogNotesReader{
		notes: []model.SchemaCatalogNote{
			{
				ResourceID: 33, Database: "crm", Schema: "", Table: "member_ext", Column: "ext_1",
				BusinessNote: "用户手机号", Tags: []string{"contact"},
			},
			{
				ResourceID: 33, Database: "crm", Schema: "", Table: "member_ext", Column: "c_val",
				BusinessNote: "客户扩展字段", Tags: []string{"PII"},
			},
			{
				ResourceID: 33, Database: "crm", Schema: "", Table: "member_ext", Column: "c_cfg_4",
				BusinessNote: "第三方支付密钥", Tags: []string{"secret"},
			},
		},
	}

	svc := NewDisclosureDiscoveryService(resolver, store, nil).WithCatalogNotesReader(notesReader)
	svc.catalogFn = func(_ context.Context, _ BoundTargetAccess, _, _ string) ([]dataclassification.ColumnMetadata, bool, int, error) {
		return []dataclassification.ColumnMetadata{
			{TableName: "member_ext", ColumnName: "ext_1", DataType: "varchar(64)"},
			{TableName: "member_ext", ColumnName: "c_val", DataType: "varchar(64)"},
			{TableName: "member_ext", ColumnName: "c_cfg_4", DataType: "varchar(128)"},
			{TableName: "member_ext", ColumnName: "plain_code", DataType: "varchar(32)"},
		}, false, 1, nil
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	disc, err := svc.Discover(context.Background(), admin, model.DisclosureDiscoveryRequest{
		TargetResourceID: 33, DatabaseName: "crm",
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if disc.Summary.SensitiveColumns != 3 || disc.Summary.UnconfiguredBlocked != 3 || disc.Summary.BusinessNoteMatched != 3 {
		t.Fatalf("unexpected summary: %+v", disc.Summary)
	}
	byCol := map[string]model.DisclosureDiscoveryItem{}
	for _, it := range disc.Items {
		byCol[it.ColumnName] = it
	}
	if byCol["ext_1"].RuleID != dataclassification.RulePIIPhone || byCol["ext_1"].MatchSource != dataclassification.MatchSourceBusinessNote || byCol["ext_1"].BusinessNote != "用户手机号" || !byCol["ext_1"].Actionable {
		t.Fatalf("unexpected ext_1 item: %+v", byCol["ext_1"])
	}
	if byCol["c_val"].RuleID != dataclassification.RulePIITagged || byCol["c_val"].MatchSource != dataclassification.MatchSourceTag || len(byCol["c_val"].Tags) != 1 || byCol["c_val"].Tags[0] != "PII" {
		t.Fatalf("unexpected c_val item: %+v", byCol["c_val"])
	}
	// Credential risk on unconfigured_blocked stays recommended keep_blocked (never encouraged to loosen).
	if byCol["c_cfg_4"].RecommendedAction != "keep_blocked" || byCol["c_cfg_4"].MatchSource != dataclassification.MatchSourceBusinessNote {
		t.Fatalf("c_cfg_4 item = %+v, want keep_blocked + business_note", byCol["c_cfg_4"])
	}

	// Bulk one-click mask of unconfigured_blocked columns accepts both "mask" and "tighten_to_masked" with PolicyID==0.
	applied, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID:   33,
		DatabaseName:       "crm",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items: []model.DisclosureDiscoveryApplyItem{
			{ObjectName: "member_ext", ColumnName: "ext_1", Action: model.DisclosureActionMask},
			{ObjectName: "member_ext", ColumnName: "c_val", Action: model.DisclosureTightenToMasked},
		},
	})
	if err != nil {
		t.Fatalf("ApplySuggestions(unconfigured_blocked mask) failed: %v", err)
	}
	if applied.CreatedMaskedCount != 2 || applied.TotalTightenedCount != 2 || applied.UpdatedToMaskedCount != 0 {
		t.Fatalf("unexpected apply counts: %+v", applied)
	}
	// Verify mask actions reached repo cleanly with PolicyID == 0.
	for _, sent := range store.lastApplyReq {
		if !model.IsDisclosureMaskAction(sent.Action) || sent.PolicyID != 0 {
			t.Fatalf("unexpected repo apply item: %+v", sent)
		}
	}
}

func TestVerifyAndParseIMCallback_V1180DataExportTicket(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	ts := fmt.Sprintf("%d", now.Unix())
	secret := "slack-signing-secret-v1180"

	payloadObj := map[string]any{
		"type": "block_actions",
		"team": map[string]any{"id": "T_V1180"},
		"user": map[string]any{"id": "U_ADMIN_1"},
		"container": map[string]any{
			"message_ts": "1765965600.000100",
		},
		"actions": []map[string]any{
			{
				"action_id": "controlhub_approve",
				"value":     `{"entityType":"data_export_ticket","entityId":42,"action":"approve","reason":"LGTM"}`,
			},
		},
	}
	payloadJSON, _ := json.Marshal(payloadObj)
	form := url.Values{}
	form.Set("payload", string(payloadJSON))
	rawBody := []byte(form.Encode())

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("v0:%s:%s", ts, string(rawBody))))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))

	parsed, err := VerifyAndParseIMCallback(
		model.IMProviderSlack,
		secret,
		"",
		"T_V1180",
		IMCallbackHeaders{
			ContentType:    "application/x-www-form-urlencoded",
			SlackTimestamp: ts,
			SlackSignature: sig,
		},
		rawBody,
		now,
	)
	if err != nil {
		t.Fatalf("VerifyAndParseIMCallback(data_export_ticket) failed: %v", err)
	}
	if parsed.EntityType != model.IMCallbackEntityDataExportTicket || parsed.EntityID != 42 || parsed.Action != model.IMCallbackActionApprove || parsed.Reason != "LGTM" {
		t.Fatalf("unexpected parsed callback: %+v", parsed)
	}
}
