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
	summary         model.DBHealthDigestSummary
	aggErr          error
	lastLookback    int
	lastTopLimit    int
	lastExcludeProd bool
	lastIncludeSlow bool
}

func (s *stubDBHealthDigestStore) AggregateDigest(_ context.Context, lookbackHours, topLimit int, excludeProduction, includeSlowQueries bool, now time.Time) (model.DBHealthDigestSummary, error) {
	s.lastLookback = lookbackHours
	s.lastTopLimit = topLimit
	s.lastExcludeProd = excludeProduction
	s.lastIncludeSlow = includeSlowQueries
	if s.aggErr != nil {
		return model.DBHealthDigestSummary{}, s.aggErr
	}
	out := s.summary
	out.GeneratedAt = now
	return out, nil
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
	viewer := AuthenticatedUser{
		ID:          11,
		Role:        "viewer",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.UnrestrictedAccessScope(),
	}
	env1 := uint64(1)
	scopedViewer := AuthenticatedUser{
		ID:          12,
		Role:        "viewer",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.ScopedAccessScope([]model.AccessScopeRule{{EnvironmentID: &env1}}),
	}
	admin := AuthenticatedUser{
		ID:          1,
		Role:        "admin",
		AccessMode:  model.AccessModeGlobal,
		AccessScope: model.UnrestrictedAccessScope(),
	}

	// Invalid lookbackHours rejected.
	if _, err := svc.Preview(context.Background(), viewer, 169); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Preview(169) err = %v, want ErrValidationFailed", err)
	}
	// Missing actor rejected.
	if _, err := svc.Preview(context.Background(), AuthenticatedUser{}, 24); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("Preview(actor=0) err = %v, want ErrQueryCredentialForbidden", err)
	}

	// Production MFA enforcement must exclude production when actor is not MFA-enrolled.
	// Unrestricted viewer keeps topSlowQueries in both JSON and markdownPreview.
	mfaCtx := WithActorMFAState(context.Background(), false, true)
	preview, err := svc.Preview(mfaCtx, viewer, 0)
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if !store.lastExcludeProd || !store.lastIncludeSlow {
		t.Fatalf("expected Preview excludeProd=true includeSlow=true, got excludeProd=%v includeSlow=%v", store.lastExcludeProd, store.lastIncludeSlow)
	}
	if store.lastLookback != model.DefaultDBHealthDigestLookbackHours {
		t.Fatalf("lookback = %d, want default %d", store.lastLookback, model.DefaultDBHealthDigestLookbackHours)
	}
	if preview.PendingApprovals.TotalPending != 9 {
		t.Fatalf("TotalPending = %d, want 9 (3+2+4)", preview.PendingApprovals.TotalPending)
	}
	if len(preview.TopSlowQueries) != 1 {
		t.Fatalf("unrestricted viewer TopSlowQueries len = %d, want 1", len(preview.TopSlowQueries))
	}
	if !strings.Contains(preview.MarkdownPreview, "orders-mysql-replica") ||
		!strings.Contains(preview.MarkdownPreview, "lag=2500ms") ||
		!strings.Contains(preview.MarkdownPreview, "abc12345") {
		t.Fatalf("markdownPreview missing expected sections: %s", preview.MarkdownPreview)
	}

	// Scoped non-admin MUST have whole-instance slow queries redacted from both JSON and markdownPreview.
	scopedPreview, err := svc.Preview(context.Background(), scopedViewer, 24)
	if err != nil {
		t.Fatalf("Preview(scopedViewer) failed: %v", err)
	}
	if store.lastIncludeSlow {
		t.Fatal("expected scoped viewer Preview to call AggregateDigest with includeSlowQueries=false")
	}
	if len(scopedPreview.TopSlowQueries) != 0 {
		t.Fatalf("scoped viewer TopSlowQueries = %+v, want empty []", scopedPreview.TopSlowQueries)
	}
	if strings.Contains(scopedPreview.MarkdownPreview, "Top Slow Query Fingerprints") ||
		strings.Contains(scopedPreview.MarkdownPreview, "abc12345") ||
		strings.Contains(scopedPreview.MarkdownPreview, "SELECT * FROM orders") {
		t.Fatalf("scoped viewer markdownPreview leaked slow query details: %s", scopedPreview.MarkdownPreview)
	}

	// Admin retains slow-query ranking.
	adminPreview, err := svc.Preview(context.Background(), admin, 24)
	if err != nil || !store.lastIncludeSlow || len(adminPreview.TopSlowQueries) != 1 {
		t.Fatalf("admin Preview err=%v includeSlow=%v slowLen=%d", err, store.lastIncludeSlow, len(adminPreview.TopSlowQueries))
	}

	// Scheduled executor execution path: dispatches db_health_digest and returns
	// OutboxEvent to be committed atomically inside CompleteJobRunWithFence.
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
	if store.lastLookback != 12 || store.lastTopLimit != 3 || store.lastExcludeProd || !store.lastIncludeSlow {
		t.Fatalf("unexpected scheduled aggregate args: lookback=%d topLimit=%d excludeProd=%v includeSlow=%v", store.lastLookback, store.lastTopLimit, store.lastExcludeProd, store.lastIncludeSlow)
	}
	if execRes.OutboxEvent == nil || execRes.OutboxEvent.AggregateType != "db_health_digest" || execRes.OutboxEvent.EventType != model.WebhookEventDBHealthDigest || execRes.OutboxEvent.AggregateID != 91 || execRes.OutboxEvent.OwningTeamID == nil || *execRes.OutboxEvent.OwningTeamID != 5 {
		t.Fatalf("unexpected fenced outbox event: %+v", execRes.OutboxEvent)
	}
	var runSummary DBHealthDigestRunSummary
	if err := json.Unmarshal([]byte(execRes.SummaryJSON), &runSummary); err != nil {
		t.Fatalf("unmarshal run summary: %v", err)
	}
	if !runSummary.OutboxEnqueued || runSummary.CriticalCount != 1 || runSummary.PendingDataExports != 2 {
		t.Fatalf("unexpected run summary: %+v", runSummary)
	}
	var outboxPayload map[string]any
	if err := json.Unmarshal([]byte(execRes.OutboxEvent.PayloadJSON), &outboxPayload); err != nil {
		t.Fatalf("unmarshal outbox payload: %v", err)
	}
	if outboxPayload["eventType"] != model.WebhookEventDBHealthDigest {
		t.Fatalf("outbox payload eventType = %v, want %s", outboxPayload["eventType"], model.WebhookEventDBHealthDigest)
	}
}

type stubCatalogNotesReader struct {
	notes          []model.SchemaCatalogNote
	err            error
	lastTableNames []string
}

func (s *stubCatalogNotesReader) ListColumnNotesByScope(_ context.Context, _ uint64, _, _ string, tableNames []string) ([]model.SchemaCatalogNote, error) {
	s.lastTableNames = append([]string(nil), tableNames...)
	if s.err != nil {
		return nil, s.err
	}
	if len(tableNames) == 0 {
		return []model.SchemaCatalogNote{}, nil
	}
	allowed := make(map[string]struct{}, len(tableNames))
	for _, tbl := range tableNames {
		allowed[tbl] = struct{}{}
	}
	filtered := make([]model.SchemaCatalogNote, 0, len(s.notes))
	for _, n := range s.notes {
		if _, ok := allowed[n.Table]; ok {
			filtered = append(filtered, n)
		}
	}
	return filtered, nil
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

	// P2 #8: Same-rule dictionary edit (phone note -> phone tag; same ruleId pii_phone)
	// MUST invalidate expectedScanSha256 and fail with ErrDisclosureDiscoveryStale!
	notesReader.notes[0] = model.SchemaCatalogNote{
		ResourceID: 33, Database: "crm", Schema: "", Table: "member_ext", Column: "ext_1",
		BusinessNote: "", Tags: []string{"phone"},
	}
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID:   33,
		DatabaseName:       "crm",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items: []model.DisclosureDiscoveryApplyItem{
			{ObjectName: "member_ext", ColumnName: "ext_1", Action: model.DisclosureActionMask},
		},
	}); !errors.Is(err, ErrDisclosureDiscoveryStale) {
		t.Fatalf("same-rule dictionary edit ApplySuggestions err = %v, want ErrDisclosureDiscoveryStale", err)
	}
}

func TestDisclosureDiscoveryService_EngineSpecificIdentifierValidationRoundTrip(t *testing.T) {
	stgEnv := uint64(1)
	targets := &stubDiffTargetRepo{
		targets: []model.QueryTarget{
			{
				ResourceID: 41, DisplayName: "legacy-mysql", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Host: "10.0.0.41", Port: 3306, Environment: "staging"},
			},
			{
				ResourceID: 42, DisplayName: "quoted-pg", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "postgresql", Host: "10.0.0.42", Port: 5432, Environment: "staging"},
			},
		},
	}
	creds := &stubDiffCredStore{
		creds: map[uint64]model.QueryCredentialMetadata{
			41: {ResourceID: 41, Engine: "mysql", DatabaseName: "", CredentialRef: "REF_41", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			42: {ResourceID: 42, Engine: "postgresql", DatabaseName: "crm", CredentialRef: "REF_42", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		},
	}
	secrets := &stubDiffSecretResolver{
		secrets: map[string]string{
			"REF_41": "ro:pw@tcp(10.0.0.41:3306)/crm",
			"REF_42": "postgres://ro:pw@10.0.0.42:5432/crm?sslmode=disable",
		},
	}
	resolver := NewTargetAccessResolver(targets, creds, secrets)
	store := &stubDiscoveryStore{}
	svc := NewDisclosureDiscoveryService(resolver, store, nil)
	svc.catalogFn = func(_ context.Context, _ BoundTargetAccess, _, _ string) ([]dataclassification.ColumnMetadata, bool, int, error) {
		return []dataclassification.ColumnMetadata{
			{TableName: "order-items", ColumnName: "email", DataType: "varchar(128)"},
			{TableName: "customers", ColumnName: "email", DataType: "varchar(128)"},
		}, false, 2, nil
	}
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// MySQL: hyphenated `order-items` violates canonical MySQL/TiDB policy management identifier rules
	// (would be unmanageable by DELETE/PUT disclosure policy APIs), so it MUST be non-actionable
	// and rejected by ApplySuggestions, while standard `customers.email` remains actionable.
	mysqlDisc, err := svc.Discover(context.Background(), admin, model.DisclosureDiscoveryRequest{
		TargetResourceID: 41, DatabaseName: "crm",
	})
	if err != nil {
		t.Fatalf("MySQL Discover failed: %v", err)
	}
	mysqlByTable := map[string]model.DisclosureDiscoveryItem{}
	for _, it := range mysqlDisc.Items {
		mysqlByTable[it.ObjectName] = it
	}
	if mysqlByTable["order-items"].Actionable || len(mysqlByTable["order-items"].AllowedActions) != 0 {
		t.Fatalf("MySQL hyphenated table must not be actionable: %+v", mysqlByTable["order-items"])
	}
	if !mysqlByTable["customers"].Actionable {
		t.Fatalf("MySQL valid table must remain actionable: %+v", mysqlByTable["customers"])
	}
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID:   41,
		DatabaseName:       "crm",
		ExpectedScanSHA256: mysqlDisc.ScanSHA256,
		Items: []model.DisclosureDiscoveryApplyItem{
			{ObjectName: "order-items", ColumnName: "email", Action: model.DisclosureActionMask},
		},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("MySQL ApplySuggestions(order-items) err = %v, want ErrValidationFailed", err)
	}
	// Round-trip check with canonical validatePolicyScope for MySQL.
	if err := validatePolicyScope(targets.targets[0], "", "crm", "customers", "email"); err != nil {
		t.Fatalf("expected customers.email to pass validatePolicyScope: %v", err)
	}
	if err := validatePolicyScope(targets.targets[0], "", "crm", "order-items", "email"); err == nil {
		t.Fatal("expected MySQL order-items.email to fail validatePolicyScope")
	}

	// PostgreSQL: quoted hyphenated `order-items` IS legal across policy management APIs,
	// so it stays actionable and round-trips through ApplySuggestions and validatePolicyScope!
	pgDisc, err := svc.Discover(context.Background(), admin, model.DisclosureDiscoveryRequest{
		TargetResourceID: 42, DatabaseName: "crm", SchemaName: "app",
	})
	if err != nil {
		t.Fatalf("PostgreSQL Discover failed: %v", err)
	}
	pgByTable := map[string]model.DisclosureDiscoveryItem{}
	for _, it := range pgDisc.Items {
		pgByTable[it.ObjectName] = it
	}
	if !pgByTable["order-items"].Actionable {
		t.Fatalf("PostgreSQL quoted table must stay actionable: %+v", pgByTable["order-items"])
	}
	if err := validatePolicyScope(targets.targets[1], "app", "crm", "order-items", "email"); err != nil {
		t.Fatalf("expected PostgreSQL order-items.email to pass validatePolicyScope: %v", err)
	}
	pgApplied, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID:   42,
		DatabaseName:       "crm",
		SchemaName:         "app",
		ExpectedScanSHA256: pgDisc.ScanSHA256,
		Items: []model.DisclosureDiscoveryApplyItem{
			{ObjectName: "order-items", ColumnName: "email", Action: model.DisclosureActionMask},
		},
	})
	if err != nil || pgApplied.CreatedMaskedCount != 1 {
		t.Fatalf("PostgreSQL ApplySuggestions(order-items) = (%+v, %v), want createdMaskedCount=1", pgApplied, err)
	}
}

func TestDisclosureDiscoveryService_MoreThan2000NotesNeverTruncated(t *testing.T) {
	stgEnv := uint64(1)
	targets := &stubDiffTargetRepo{
		targets: []model.QueryTarget{{
			ResourceID: 51, DisplayName: "big-crm-mysql", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging,
			ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Host: "10.0.0.51", Port: 3306, Environment: "staging"},
		}},
	}
	creds := &stubDiffCredStore{
		creds: map[uint64]model.QueryCredentialMetadata{
			51: {ResourceID: 51, Engine: "mysql", DatabaseName: "", CredentialRef: "REF_51", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		},
	}
	secrets := &stubDiffSecretResolver{
		secrets: map[string]string{"REF_51": "ro:pw@tcp(10.0.0.51:3306)/crm"},
	}
	resolver := NewTargetAccessResolver(targets, creds, secrets)
	store := &stubDiscoveryStore{}

	cols := make([]dataclassification.ColumnMetadata, 0, 2010)
	notes := make([]model.SchemaCatalogNote, 0, 2010)
	for ti := 1; ti <= 10; ti++ {
		tbl := fmt.Sprintf("tbl_%02d", ti)
		for ci := 1; ci <= 201; ci++ {
			col := fmt.Sprintf("ext_%03d", ci)
			cols = append(cols, dataclassification.ColumnMetadata{TableName: tbl, ColumnName: col, DataType: "varchar(64)"})
			note := model.SchemaCatalogNote{
				ResourceID: 51, Database: "crm", Schema: "", Table: tbl, Column: col,
				BusinessNote: "ordinary metric field", Tags: []string{"analytics"},
			}
			if ti == 10 && ci == 201 {
				note.Tags = []string{"PII"}
				note.BusinessNote = "column 2010"
			}
			notes = append(notes, note)
		}
	}
	notesReader := &stubCatalogNotesReader{notes: notes}
	svc := NewDisclosureDiscoveryService(resolver, store, nil).WithCatalogNotesReader(notesReader)
	svc.catalogFn = func(_ context.Context, _ BoundTargetAccess, _, _ string) ([]dataclassification.ColumnMetadata, bool, int, error) {
		return cols, false, 10, nil
	}

	disc, err := svc.Discover(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, model.DisclosureDiscoveryRequest{
		TargetResourceID: 51, DatabaseName: "crm",
	})
	if err != nil {
		t.Fatalf("Discover(>2000 notes) failed: %v", err)
	}
	if disc.Truncated {
		t.Fatal("expected Truncated=false for 10 tables x 201 columns")
	}
	if len(notesReader.lastTableNames) != 10 {
		t.Fatalf("notesReader received %d tables, want 10", len(notesReader.lastTableNames))
	}
	if len(disc.Items) != 1 || disc.Items[0].ObjectName != "tbl_10" || disc.Items[0].ColumnName != "ext_201" || disc.Items[0].RuleID != dataclassification.RulePIITagged {
		t.Fatalf("expected note #2010 (tbl_10.ext_201) to match pii_annotated, got %+v", disc.Items)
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

	// DingTalk data_export_ticket decision MUST require signed raw body (timestamp-only rejected).
	tsMs := fmt.Sprintf("%d", now.UnixMilli())
	dingSecret := "ding-secret-v1180"
	dingBody := []byte(`{"corpId":"DING_V1180","userId":"dt_admin_1","outTrackId":"trk-42","value":{"entityType":"data_export_ticket","entityId":42,"action":"approve","reason":"ok"}}`)
	if _, err := VerifyAndParseIMCallback(
		model.IMProviderDingTalk, dingSecret, "", "DING_V1180",
		IMCallbackHeaders{
			DingTalkTimestamp: tsMs,
			DingTalkSign:      signDingTalkForTest(dingSecret, tsMs),
		},
		dingBody, now,
	); !errors.Is(err, ErrIMCallbackUnauthorized) {
		t.Fatalf("dingtalk timestamp-only data_export_ticket err = %v, want ErrIMCallbackUnauthorized", err)
	}
	dingParsed, err := VerifyAndParseIMCallback(
		model.IMProviderDingTalk, dingSecret, "", "DING_V1180",
		IMCallbackHeaders{
			DingTalkTimestamp:     tsMs,
			DingTalkSign:          signDingTalkForTest(dingSecret, tsMs),
			DingTalkBodySignature: signDingTalkBodyForTest(dingSecret, tsMs, dingBody),
		},
		dingBody, now,
	)
	if err != nil {
		t.Fatalf("dingtalk signed-body data_export_ticket failed: %v", err)
	}
	if dingParsed.EntityType != model.IMCallbackEntityDataExportTicket || dingParsed.EntityID != 42 || dingParsed.Action != model.IMCallbackActionApprove {
		t.Fatalf("unexpected dingtalk parsed callback: %+v", dingParsed)
	}
}
