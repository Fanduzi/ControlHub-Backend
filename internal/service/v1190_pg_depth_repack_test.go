package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

func TestV1190GetPGMaintenanceAdvisor_XIDIdleInTxRedactionAndObservationHandle(t *testing.T) {
	svc, repo, col := newTestPGAdvisorService(t, model.DBDiagEnginePostgreSQL, "staging")
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	ts := now.Add(-15 * time.Minute)
	remCredID := uint64(2)
	target := repo.targets[1]
	target.RemediationCredentialID = &remCredID
	repo.targets[1] = target
	svc.cfg.AllowHardTerminate = true

	datID := uint32(16384)
	useSysID := uint32(16385)
	col.res = dbdiag.PGMaintenanceAdvisorResult{
		CollectedAt:     now,
		CatalogDatabase: "ledger",
		Tables: []dbdiag.RawPGTableMaintenance{
			{
				SchemaName:            "public",
				TableName:             "orders",
				LiveTuples:            50000,
				DeadTuples:            40000,
				TableSizeBytes:        128 * 1024 * 1024,
				HasPrimaryOrUniqueKey: true,
				LastAutovacuumAt:      &ts,
				LastAnalyzeAt:         &ts,
			},
		},
		XIDHealth: &dbdiag.RawPGXIDHealth{
			XIDAge:           500_000_000,
			XIDFreezeMaxAge:  200_000_000,
			MXIDAge:          1_200_000_000,
			MXIDFreezeMaxAge: 400_000_000,
			TopFreezeAgeTables: []model.DBDiagPGFreezeAgeTableItem{
				{
					SchemaName:     "public",
					TableName:      "orders",
					XIDAge:         500_000_000,
					MXIDAge:        1_200_000_000,
					TableSizeBytes: 128 * 1024 * 1024,
					SuggestedSQL:   `VACUUM (FREEZE, ANALYZE) "public"."orders";`,
				},
			},
		},
		IdleInTx: &model.PGIdleInTxSummary{
			IdleInTxCount:         2,
			MaxIdleInTxSec:        720,
			OldestXminAgeSec:      750,
			HasHoldingBackendXmin: true,
			MaxIdleHoldingXminSec: 720,
			Sessions: []model.PGIdleInTxSessionItem{
				{
					PID:                4102,
					BackendStart:       now.Add(-time.Hour).Format(time.RFC3339Nano),
					DBName:             "ledger",
					Usename:            "app_rw",
					ApplicationName:    "checkout",
					State:              "idle in transaction",
					XactDurationSec:    750,
					IdleDurationSec:    720,
					HoldingBackendXmin: true,
					QueryPreview:       "UPDATE public.orders SET status = ?",
					DatID:              &datID,
					UseSysID:           &useSysID,
					BackendType:        "client backend",
					BackendStartTime:   &ts,
				},
				{
					PID:              4103,
					BackendStart:     now.Add(-time.Hour).Format(time.RFC3339Nano),
					DBName:           "ledger",
					Usename:          "postgres",
					State:            "idle in transaction",
					IdleDurationSec:  120,
					BackendType:      "background worker",
					BackendStartTime: &ts,
				},
				{
					PID:              4104,
					BackendStart:     "",
					DBName:           "ledger",
					Usename:          "app_rw",
					State:            "idle in transaction",
					IdleDurationSec:  110,
					BackendType:      "client backend",
					BackendStartTime: nil,
				},
			},
		},
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	adminResp, err := svc.GetPGMaintenanceAdvisor(context.Background(), admin, 101)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(admin): %v", err)
	}
	if adminResp.DetailRedactedByScope {
		t.Fatal("admin must not be scope-redacted")
	}
	if len(adminResp.Tables) != 1 || !adminResp.Tables[0].RepackEligible || adminResp.Tables[0].RepackTarget != `"public"."orders"` {
		t.Fatalf("unexpected repack fields: %+v", adminResp.Tables)
	}
	if adminResp.XIDHealth == nil || len(adminResp.XIDHealth.TopFreezeAgeTables) != 1 {
		t.Fatalf("expected XIDHealth with 1 freeze-age table, got %+v", adminResp.XIDHealth)
	}
	if adminResp.CatalogDatabase != "ledger" {
		t.Fatalf("CatalogDatabase = %q, want ledger", adminResp.CatalogDatabase)
	}
	if adminResp.IdleInTxSummary == nil || len(adminResp.IdleInTxSummary.Sessions) != 3 {
		t.Fatalf("expected IdleInTxSummary with 3 sessions, got %+v", adminResp.IdleInTxSummary)
	}
	if adminResp.IdleInTxSummary.Sessions[0].DBName != "ledger" {
		t.Fatalf("expected session[0].DBName = ledger, got %+v", adminResp.IdleInTxSummary.Sessions[0])
	}
	if adminResp.IdleInTxSummary.Sessions[0].ObservationHandle == nil || *adminResp.IdleInTxSummary.Sessions[0].ObservationHandle == "" {
		t.Fatalf("expected observationHandle sealed on actionable client backend session, got %+v", adminResp.IdleInTxSummary.Sessions[0])
	}
	if adminResp.IdleInTxSummary.Sessions[1].ObservationHandle != nil {
		t.Fatalf("background worker session must NOT receive observationHandle, got %+v", adminResp.IdleInTxSummary.Sessions[1])
	}
	if adminResp.IdleInTxSummary.Sessions[2].ObservationHandle != nil {
		t.Fatalf("session with empty/nil backendStart must NOT receive observationHandle, got %+v", adminResp.IdleInTxSummary.Sessions[2])
	}

	// Scoped non-admin receives aggregate counts/metrics with detail slices emptied.
	scoped := AuthenticatedUser{ID: 9, Role: "viewer", AccessMode: model.AccessModeScoped, AccessScope: model.AccessScope{Unrestricted: false}}
	scopedResp, err := svc.GetPGMaintenanceAdvisor(context.Background(), scoped, 101)
	if err != nil {
		t.Fatalf("GetPGMaintenanceAdvisor(scoped): %v", err)
	}
	if !scopedResp.DetailRedactedByScope {
		t.Fatal("expected detailRedactedByScope=true")
	}
	if scopedResp.XIDHealth == nil || scopedResp.XIDHealth.MXIDAge != 1_200_000_000 {
		t.Fatalf("scoped XIDHealth aggregates must remain intact, got %+v", scopedResp.XIDHealth)
	}
	if scopedResp.XIDHealth.TopFreezeAgeTables == nil || len(scopedResp.XIDHealth.TopFreezeAgeTables) != 0 {
		t.Fatalf("scoped XIDHealth.TopFreezeAgeTables must be empty non-nil slice, got %#v", scopedResp.XIDHealth.TopFreezeAgeTables)
	}
	if scopedResp.IdleInTxSummary == nil || scopedResp.IdleInTxSummary.IdleInTxCount != 2 || scopedResp.IdleInTxSummary.MaxIdleInTxSec != 720 {
		t.Fatalf("scoped IdleInTxSummary aggregates must remain intact, got %+v", scopedResp.IdleInTxSummary)
	}
	if scopedResp.IdleInTxSummary.Sessions == nil || len(scopedResp.IdleInTxSummary.Sessions) != 0 {
		t.Fatalf("scoped IdleInTxSummary.Sessions must be empty non-nil slice, got %#v", scopedResp.IdleInTxSummary.Sessions)
	}
}

func TestV1190GetOverview_PGDepthScopeRedaction(t *testing.T) {
	now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	mxidAge := uint64(1_300_000_000)
	mxidPct := 60.54
	overview := model.DBDiagOverviewResponse{
		ResourceID: 101,
		Engine:     model.DBDiagEnginePostgreSQL,
		Locks: model.DBDiagLockSummary{
			Status: model.DBDiagCapAvailable,
			PGIdleInTx: &model.PGIdleInTxSummary{
				IdleInTxCount:    3,
				MaxIdleInTxSec:   420,
				OldestXminAgeSec: 450,
				Status:           model.DBDiagStatusWarning,
				Sessions: []model.PGIdleInTxSessionItem{
					{PID: 500, BackendStart: now.Format(time.RFC3339Nano), Usename: "app", State: "idle in transaction", QueryPreview: "SELECT ?"},
				},
			},
		},
		PGBloatAndXID: &model.DBDiagPGBloatXIDSummary{
			Status:            model.DBDiagCapAvailable,
			MXIDAge:           &mxidAge,
			MXIDWraparoundPct: &mxidPct,
			MXIDStatus:        model.DBDiagStatusWarning,
			TopFreezeAgeTables: []model.DBDiagPGFreezeAgeTableItem{
				{SchemaName: "public", TableName: "orders", XIDAge: 250_000_000, MXIDAge: 1_300_000_000},
			},
		},
	}

	redactOverviewForScopedViewer(&overview)
	redacted := overview
	if !redacted.DetailRedactedByScope {
		t.Fatal("expected DetailRedactedByScope=true")
	}
	if redacted.PGBloatAndXID == nil || redacted.PGBloatAndXID.MXIDAge == nil || *redacted.PGBloatAndXID.MXIDAge != mxidAge {
		t.Fatalf("expected MXIDAge preserved, got %+v", redacted.PGBloatAndXID)
	}
	if redacted.PGBloatAndXID.TopFreezeAgeTables == nil || len(redacted.PGBloatAndXID.TopFreezeAgeTables) != 0 {
		t.Fatalf("expected TopFreezeAgeTables emptied, got %#v", redacted.PGBloatAndXID.TopFreezeAgeTables)
	}
	if redacted.Locks.PGIdleInTx == nil || redacted.Locks.PGIdleInTx.IdleInTxCount != 3 {
		t.Fatalf("expected PGIdleInTx aggregate counts preserved, got %+v", redacted.Locks.PGIdleInTx)
	}
	if redacted.Locks.PGIdleInTx.Sessions == nil || len(redacted.Locks.PGIdleInTx.Sessions) != 0 {
		t.Fatalf("expected PGIdleInTx.Sessions emptied, got %#v", redacted.Locks.PGIdleInTx.Sessions)
	}
}

func newTestPGRepackPlanService(t *testing.T, meta sqlexec.TableSafetyMetadata, aud SQLExecDeltaScopeAuditor) (*SQLExecPlanService, *stubSQLExecPlanRepo) {
	t.Helper()
	kr := newTestExecKeyring(t)
	secretRef := "11112222333344445555666677778888"
	dsn := "postgres://repack_svc:pw@10.10.0.20:5432/orders_pg?sslmode=disable"
	ct, kid, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD(secretRef), dsn)
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}
	credRepo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			1: {
				DBExecCredential: model.DBExecCredential{
					ID:               1,
					Name:             "orders-pg-repack",
					ResourceID:       7,
					Engine:           model.DBExecEnginePostgreSQL,
					BoundHost:        "10.10.0.20",
					BoundPort:        5432,
					AllowedDatabases: []string{"orders_pg"},
					AllowedModes:     []string{model.SQLExecModePGRepack, model.SQLExecModePGSafeDDL},
					KeyID:            kid,
					Enabled:          true,
					PolicyVersion:    1,
				},
				SecretRef:     secretRef,
				DSNCiphertext: ct,
			},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			7: {
				ResourceID:      7,
				ResourceType:    "database_instance",
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   model.DBExecEnginePostgreSQL,
				ProfileHost:     "10.10.0.20",
				ProfilePort:     5432,
			},
		},
	}
	tier := model.EnvironmentTierStaging
	planRepo := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID:         88,
			ChangeType:       model.ChangeTypeDatabaseDDL,
			ChangeStatus:     model.ChangeStatusDraft,
			ChangeSpecSHA256: strings.Repeat("b", 64),
			EnvironmentTier:  &tier,
		},
	}
	svc := NewSQLExecPlanService(
		planRepo,
		credRepo,
		kr,
		config.SQLExecConfig{IsProduction: false, AllowPrivate: true},
		aud,
		fixedClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)},
	).WithTableInspector(func(context.Context, string, string, string, string, string, sqlexec.DSNPolicy, sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
		return meta, nil
	})
	return svc, planRepo
}

func TestV1190SQLExecPlanService_CompilePGRepack(t *testing.T) {
	actor := AuthenticatedUser{ID: 5, Role: "editor"}
	validMeta := sqlexec.TableSafetyMetadata{
		Engine:             model.DBExecEnginePostgreSQL,
		ServerFlavor:       "postgresql",
		EngineVersion:      "16.4",
		DatabaseName:       "orders_pg",
		SchemaName:         "public",
		TableName:          "orders",
		Exists:             true,
		IsBaseTable:        true,
		StorageEngine:      "permanent",
		PrimaryKeyColumns:  []string{"id"},
		NonNullUniqueKeys:  []sqlexec.UniqueKeyMeta{{Name: "orders_pkey", Columns: []string{"id"}}},
		IsReplica:          false,
		PGRepackExtVersion: "1.5.0",
	}

	t.Run("target-only request server-forces noKillBackend=true and skips DeltaScope reject", func(t *testing.T) {
		// Even with a rejecting DeltaScope auditor, non-SQL pg_repack plan compiles cleanly.
		rejectAud := &stubDeltaScopeAuditor{resp: &model.SQLExecExternalAudit{Provider: "deltascope", Status: "audited", Verdict: "reject"}}
		svc, repo := newTestPGRepackPlanService(t, validMeta, rejectAud)
		waitSec := uint32(90)
		jobs := uint32(2)
		falseVal := false
		plan, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			PGRepackOptions: &model.SQLExecPGRepackOptions{
				TargetTable:    `"public"."orders"`,
				OnlyIndexes:    true,
				WaitTimeoutSec: &waitSec,
				Jobs:           &jobs,
				NoKillBackend:  &falseVal, // MUST be overridden to true!
			},
		})
		if err != nil {
			t.Fatalf("CompileAndAttach(pg_repack) failed: %v", err)
		}
		if plan.ExecutionMode != model.SQLExecModePGRepack || plan.Bounds.PGRepackOptions == nil {
			t.Fatalf("unexpected compiled plan: %+v", plan)
		}
		if !plan.Bounds.PGRepackOptions.NoKillBackend {
			t.Fatal("server MUST force pgRepackOptions.noKillBackend = true")
		}
		if !plan.Bounds.PGRepackOptions.OnlyIndexes || plan.Bounds.PGRepackOptions.WaitTimeoutSec != 90 || plan.Bounds.PGRepackOptions.Jobs != 2 {
			t.Fatalf("unexpected pgRepackOptions bounds: %+v", plan.Bounds.PGRepackOptions)
		}
		if repo.savedIn == nil || repo.savedIn.AutoPrecheck == nil || repo.savedIn.AutoPrecheck.HasCriticalFindings {
			t.Fatalf("expected clean auto-precheck for target-only pg_repack, got %+v", repo.savedIn)
		}
		if len(plan.RenderedSteps) != 1 || !strings.Contains(plan.RenderedSteps[0].RenderedSQL, "--no-kill-backend") || !strings.Contains(plan.RenderedSteps[0].RenderedSQL, "--only-indexes") {
			t.Fatalf("unexpected rendered step: %+v", plan.RenderedSteps)
		}
	})

	t.Run("bounds validation rejects waitTimeoutSec and jobs out of range", func(t *testing.T) {
		svc, _ := newTestPGRepackPlanService(t, validMeta, nil)
		badWait := uint32(5)
		if _, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: `"public"."orders"`, WaitTimeoutSec: &badWait},
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("err = %v, want ErrValidationFailed", err)
		}
		badJobs := uint32(8)
		if _, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: `"public"."orders"`, Jobs: &badJobs},
		}); !errors.Is(err, ErrValidationFailed) {
			t.Fatalf("err = %v, want ErrValidationFailed", err)
		}
	})

	t.Run("strict pg_repack CLI directive options compile cleanly and reject mismatches or unknown flags", func(t *testing.T) {
		svc, repo := newTestPGRepackPlanService(t, validMeta, nil)
		plan, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			SQL:              "pg_repack --table public.orders --only-indexes --wait-timeout 10 --jobs 3",
		})
		if err != nil {
			t.Fatalf("CompileAndAttach(directive) failed: %v", err)
		}
		if plan.Bounds.PGRepackOptions == nil ||
			!plan.Bounds.PGRepackOptions.OnlyIndexes ||
			plan.Bounds.PGRepackOptions.WaitTimeoutSec != 10 ||
			plan.Bounds.PGRepackOptions.Jobs != 3 ||
			!plan.Bounds.PGRepackOptions.NoKillBackend {
			t.Fatalf("directive flags were not honored in bounds: %+v", plan.Bounds.PGRepackOptions)
		}
		wantRendered := `pg_repack --table "public"."orders" --wait-timeout 10 --jobs 3 --no-kill-backend --only-indexes`
		if len(plan.RenderedSteps) != 1 || plan.RenderedSteps[0].DDLSubKind != "pg_repack_indexes" || plan.RenderedSteps[0].RenderedSQL != wantRendered {
			t.Fatalf("rendered step = %+v, want SQL %q", plan.RenderedSteps, wantRendered)
		}
		if repo.savedIn == nil || repo.savedIn.AutoPrecheck == nil || !strings.Contains(repo.savedIn.AutoPrecheck.SQLText, "--only-indexes") {
			t.Fatalf("expected precheck and rendered command to agree on --only-indexes, got %+v", repo.savedIn)
		}

		// Explicit matching structured pgRepackOptions + directive flags succeed cleanly.
		wait10 := uint32(10)
		jobs3 := uint32(3)
		if _, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			SQL:              "pg_repack --table public.orders --only-indexes --wait-timeout 10 --jobs 3 --no-kill-backend",
			PGRepackOptions: &model.SQLExecPGRepackOptions{
				TargetTable:    "public.orders",
				OnlyIndexes:    true,
				WaitTimeoutSec: &wait10,
				Jobs:           &jobs3,
			},
		}); err != nil {
			t.Fatalf("matching directive + structured options failed: %v", err)
		}

		// Conflicts and unknown trailing tokens MUST be rejected with ErrSQLExecPlanRejected.
		wait60 := uint32(60)
		jobs1 := uint32(1)
		conflictCases := []struct {
			name string
			req  model.ChangeSQLExecutionPlanCreateRequest
		}{
			{
				name: "unknown trailing directive flag",
				req: model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					SQL:              "pg_repack --table public.orders --kill-backend",
				},
			},
			{
				name: "directive --only-indexes vs structured onlyIndexes=false",
				req: model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					SQL:              "pg_repack --table public.orders --only-indexes",
					PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: "public.orders", OnlyIndexes: false},
				},
			},
			{
				name: "directive omits --only-indexes vs structured onlyIndexes=true",
				req: model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					SQL:              "pg_repack --table public.orders",
					PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: "public.orders", OnlyIndexes: true},
				},
			},
			{
				name: "directive --wait-timeout conflicts with structured waitTimeoutSec",
				req: model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					SQL:              "pg_repack --table public.orders --wait-timeout 10",
					PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: "public.orders", WaitTimeoutSec: &wait60},
				},
			},
			{
				name: "directive --jobs conflicts with structured jobs",
				req: model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					SQL:              "pg_repack --table public.orders --jobs 3",
					PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: "public.orders", Jobs: &jobs1},
				},
			},
		}
		for _, tc := range conflictCases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := svc.CompileAndAttach(context.Background(), actor, 88, tc.req); !errors.Is(err, ErrSQLExecPlanRejected) {
					t.Fatalf("%s: err = %v, want ErrSQLExecPlanRejected", tc.name, err)
				}
			})
		}

		// Stored precheck directive options must also be honored when compiling via precheckId.
		preID := uint64(501)
		repo.parent.Precheck = &model.ChangeSQLPrecheck{
			ID:               preID,
			ChangeSpecSHA256: repo.parent.ChangeSpecSHA256,
			Engine:           "postgresql",
			SQLText:          "pg_repack --table public.orders --only-indexes --wait-timeout 20 --jobs 2",
			SQLSHA256:        strings.Repeat("d", 64),
		}
		prePlan, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
			ExecCredentialID: 1,
			DatabaseName:     "orders_pg",
			ExecutionMode:    model.SQLExecModePGRepack,
			PrecheckID:       &preID,
		})
		if err != nil {
			t.Fatalf("CompileAndAttach(precheckId) failed: %v", err)
		}
		if prePlan.Bounds.PGRepackOptions == nil || !prePlan.Bounds.PGRepackOptions.OnlyIndexes || prePlan.Bounds.PGRepackOptions.WaitTimeoutSec != 20 || prePlan.Bounds.PGRepackOptions.Jobs != 2 {
			t.Fatalf("stored precheck directive flags not honored: %+v", prePlan.Bounds.PGRepackOptions)
		}
	})

	t.Run("standby, missing extension, and missing PK/unique reject plan", func(t *testing.T) {
		for name, mutate := range map[string]func(*sqlexec.TableSafetyMetadata){
			"standby":     func(m *sqlexec.TableSafetyMetadata) { m.IsReplica = true },
			"missing ext": func(m *sqlexec.TableSafetyMetadata) { m.PGRepackExtVersion = "" },
			"no PK or UK": func(m *sqlexec.TableSafetyMetadata) { m.PrimaryKeyColumns = nil; m.NonNullUniqueKeys = nil },
		} {
			t.Run(name, func(t *testing.T) {
				m := validMeta
				mutate(&m)
				svc, _ := newTestPGRepackPlanService(t, m, nil)
				_, err := svc.CompileAndAttach(context.Background(), actor, 88, model.ChangeSQLExecutionPlanCreateRequest{
					ExecCredentialID: 1,
					DatabaseName:     "orders_pg",
					ExecutionMode:    model.SQLExecModePGRepack,
					PGRepackOptions:  &model.SQLExecPGRepackOptions{TargetTable: `"public"."orders"`},
				})
				if !errors.Is(err, ErrSQLExecPlanRejected) {
					t.Fatalf("err = %v, want ErrSQLExecPlanRejected", err)
				}
			})
		}
	})
}

type stubPGRepackDDLRunnerRepo struct {
	lastToolJSON json.RawMessage
	claimedRow   *DDLRunnerClaimedRow
	runners      map[uint64]model.DBDDLRunnerRecord
	nextID       uint64
}

func (r *stubPGRepackDDLRunnerRepo) ListRunners(context.Context) ([]model.DBDDLRunner, error) {
	return nil, nil
}
func (r *stubPGRepackDDLRunnerRepo) GetRunnerByID(_ context.Context, id uint64) (*model.DBDDLRunnerRecord, error) {
	rec, ok := r.runners[id]
	if !ok {
		return nil, ErrDBDDLRunnerNotFound
	}
	return &rec, nil
}
func (r *stubPGRepackDDLRunnerRepo) VerifyRunnerScopeAndResources(context.Context, *uint64, []uint64) error {
	return nil
}
func (r *stubPGRepackDDLRunnerRepo) CreateRunnerWithAudit(_ context.Context, actorID uint64, rec model.DBDDLRunnerRecord, now time.Time) (model.DBDDLRunner, error) {
	r.nextID++
	rec.ID = r.nextID
	rec.Version = 1
	rec.CreatedByUserID = actorID
	rec.CreatedAt = now
	rec.UpdatedAt = now
	r.runners[rec.ID] = rec
	return rec.DBDDLRunner, nil
}
func (r *stubPGRepackDDLRunnerRepo) UpdateRunnerWithAudit(context.Context, uint64, uint64, DBDDLRunnerUpdateInput) (model.DBDDLRunner, error) {
	return model.DBDDLRunner{}, nil
}
func (r *stubPGRepackDDLRunnerRepo) RotateRunnerTokenWithAudit(context.Context, uint64, uint64, string, int, time.Time) (model.DBDDLRunner, *time.Time, error) {
	return model.DBDDLRunner{}, nil, nil
}
func (r *stubPGRepackDDLRunnerRepo) DeleteRunnerWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (r *stubPGRepackDDLRunnerRepo) AuthenticateRunnerTokenHash(context.Context, string) (*model.DBDDLRunnerRecord, error) {
	return nil, ErrDDLRunnerUnauthorized
}
func (r *stubPGRepackDDLRunnerRepo) RecordRunnerHeartbeat(_ context.Context, runnerID uint64, toolVersionsJSON json.RawMessage) (model.DDLRunnerHeartbeatResponse, error) {
	r.lastToolJSON = append([]byte(nil), toolVersionsJSON...)
	return model.DDLRunnerHeartbeatResponse{RunnerID: runnerID, RunnerKey: "rk_pg", Status: model.DDLRunnerStatusActive, LastHeartbeatAt: time.Now().UTC()}, nil
}
func (r *stubPGRepackDDLRunnerRepo) ClaimNextRunnerJob(context.Context, model.DBDDLRunner, time.Duration) (*DDLRunnerClaimedRow, error) {
	return r.claimedRow, nil
}
func (r *stubPGRepackDDLRunnerRepo) RenewRunnerLeaseAndPoll(context.Context, uint64, uint64, model.DDLRunnerLeaseRequest, time.Duration) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{}, nil
}
func (r *stubPGRepackDDLRunnerRepo) CompleteRunnerJobWithAudit(_ context.Context, _, execID uint64, req model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	return model.DDLRunnerCompleteResponse{ExecutionID: execID, Status: req.Outcome}, nil
}

func TestV1190DBDDLRunnerService_PGRepackModeHeartbeatAndClaim(t *testing.T) {
	kr, err := credvault.NewDerivedKeyring("v1190-runner-test", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	secretRef := "aaaabbbbccccdddd1111222233334444"
	rawDSN := "postgres://repack:pw@10.0.0.30:5432/orders_pg?sslmode=disable"
	ct, _, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD(secretRef), rawDSN)
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}

	repo := &stubPGRepackDDLRunnerRepo{
		runners: make(map[uint64]model.DBDDLRunnerRecord),
		claimedRow: &DDLRunnerClaimedRow{
			ExecutionID:             501,
			ExecutionKey:            "exec-pgrepack-501",
			JobKind:                 model.DDLRunnerJobKindPGRepack,
			TargetResourceID:        101,
			TargetEnvironmentTier:   "staging",
			DatabaseName:            "orders_pg",
			SchemaName:              "public",
			TableName:               "orders",
			TargetHost:              "10.0.0.30",
			TargetPort:              5432,
			CredentialSecretRef:     secretRef,
			CredentialDSNCiphertext: ct,
			LeaseToken:              "lt-501",
			AttemptEpoch:            1,
			LeaseExpiresAt:          time.Now().UTC().Add(time.Minute),
			Step:                    model.SQLExecPlanStep{Ordinal: 1, Kind: model.SQLExecModePGRepack, SchemaName: "public", TableName: "orders"},
		},
	}
	svc := NewDBDDLRunnerService(repo, kr, fixedClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)})
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	created, err := svc.CreateRunner(context.Background(), admin, model.DBDDLRunnerCreateRequest{
		Name:               "pg-repack-runner-1",
		AllowedResourceIDs: []uint64{101},
		AllowedModes:       []string{model.DDLRunnerModePGRepack},
	})
	if err != nil {
		t.Fatalf("CreateRunner(pg_repack) failed: %v", err)
	}
	if len(created.Runner.AllowedModes) != 1 || created.Runner.AllowedModes[0] != model.DDLRunnerModePGRepack {
		t.Fatalf("unexpected allowedModes: %+v", created.Runner.AllowedModes)
	}

	if _, err := svc.RecordHeartbeat(context.Background(), created.Runner, model.DDLRunnerHeartbeatRequest{
		RunnerVersion:   "v1.19.0",
		GhOstVersion:    "1.1.11",
		PgRepackVersion: "pg_repack 1.5.0",
	}); err != nil {
		t.Fatalf("RecordHeartbeat failed: %v", err)
	}
	var tv model.DBDDLRunnerToolVersions
	if err := json.Unmarshal(repo.lastToolJSON, &tv); err != nil {
		t.Fatalf("unmarshal toolVersionsJSON: %v", err)
	}
	if tv.PgRepackVersion != "pg_repack 1.5.0" || tv.GhOstVersion != "1.1.11" || tv.RunnerVersion != "v1.19.0" {
		t.Fatalf("unexpected persisted toolVersions: %+v", tv)
	}

	claimed, err := svc.ClaimJob(context.Background(), created.Runner)
	if err != nil {
		t.Fatalf("ClaimJob failed: %v", err)
	}
	if claimed.JobKind != model.DDLRunnerJobKindPGRepack || claimed.SchemaName != "public" || claimed.TargetDSN != rawDSN {
		t.Fatalf("unexpected claimed pg_repack job: %+v", claimed)
	}
}
