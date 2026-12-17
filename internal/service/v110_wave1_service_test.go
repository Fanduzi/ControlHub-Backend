package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/dataclassification"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

type stubDiffTargetRepo struct {
	targets []model.QueryTarget
}

func (r *stubDiffTargetRepo) ListQueryTargets(_ context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	if q.TargetID != 0 {
		for _, t := range r.targets {
			if t.ResourceID == q.TargetID {
				return []model.QueryTarget{t}, 1, nil
			}
		}
		return nil, 0, nil
	}
	return r.targets, len(r.targets), nil
}

type stubDiffCredStore struct {
	creds map[uint64]model.QueryCredentialMetadata
}

func (s *stubDiffCredStore) GetCredential(_ context.Context, targetResourceID uint64, database string) (model.QueryCredentialMetadata, error) {
	c, ok := s.creds[targetResourceID]
	if !ok || (c.DatabaseName != "" && c.DatabaseName != database) {
		return model.QueryCredentialMetadata{}, ErrSchemaConnectionNotFound
	}
	return c, nil
}

type stubDiffSecretResolver struct {
	secrets map[string]string
}

func (s *stubDiffSecretResolver) Resolve(_ context.Context, ref string) (string, error) {
	v, ok := s.secrets[ref]
	if !ok {
		return "", errors.New("missing secret")
	}
	return v, nil
}

type stubManagedDraftStore struct {
	called int
	last   ManagedSQLDraftCreateInput
}

func (s *stubManagedDraftStore) CreateManagedSQLDraftWithPrecheck(_ context.Context, in ManagedSQLDraftCreateInput) (model.ChangeRequest, model.ChangeSQLPrecheck, error) {
	s.called++
	s.last = in
	resID := in.TargetResourceID
	now := in.Now.UTC()
	chg := model.ChangeRequest{
		ID:              101,
		ChangeKey:       "CHG-000101",
		Title:           in.Title,
		Description:     in.Description,
		ChangeType:      in.ChangeType,
		ExecutionKind:   model.ChangeExecutionKindManagedSQL,
		RiskLevel:       in.RiskLevel,
		Status:          model.ChangeStatusDraft,
		ResourceID:      &resID,
		RequesterUserID: in.Requester.ID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	pre := model.ChangeSQLPrecheck{
		ID:               201,
		ChangeRequestID:  101,
		Engine:           in.Precheck.Engine,
		TargetResourceID: &resID,
		DatabaseName:     in.Precheck.DatabaseName,
		SchemaName:       in.Precheck.SchemaName,
		SQLText:          in.Precheck.SQLText,
		SQLSHA256:        in.Precheck.SQLSHA256,
		StatementCount:   in.Precheck.StatementCount,
		RiskLevel:        in.Precheck.RiskLevel,
		LiveCheckStatus:  in.Precheck.LiveCheckStatus,
		CreatedByUserID:  in.Requester.ID,
		CreatedAt:        now,
	}
	return chg, pre, nil
}

type stubDiffAuditWriter struct {
	events []string
}

func (w *stubDiffAuditWriter) InsertAuditEventWithChanges(_ context.Context, _ uint64, _ uint64, eventType string, _ string, _ []model.AuditChange) error {
	w.events = append(w.events, eventType)
	return nil
}

func TestSchemaDiffService_TwoSidedAuthzMFACrossFamilyAndStaleTOCTOU(t *testing.T) {
	stgEnv := uint64(1)
	prodEnv := uint64(2)
	ownerA := uint64(10)
	ownerB := uint64(20)

	targets := &stubDiffTargetRepo{
		targets: []model.QueryTarget{
			{
				ResourceID: 10, DisplayName: "tidb-stg", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging, OwnerID: ownerA,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "tidb", Host: "10.0.0.10", Port: 4000, Environment: "staging"},
			},
			{
				ResourceID: 20, DisplayName: "mysql-prod", EnvironmentID: prodEnv, EnvironmentTier: model.EnvironmentTierProduction, OwnerID: ownerA,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Host: "10.0.0.20", Port: 3306, Environment: "production"},
			},
			{
				ResourceID: 30, DisplayName: "pg-stg", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging, OwnerID: ownerA,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "postgresql", Host: "10.0.0.30", Port: 5432, Environment: "staging"},
			},
			{
				ResourceID: 40, DisplayName: "other-team-mysql", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging, OwnerID: ownerB,
				ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql", Host: "10.0.0.40", Port: 3306, Environment: "staging"},
			},
		},
	}
	creds := &stubDiffCredStore{
		creds: map[uint64]model.QueryCredentialMetadata{
			10: {ResourceID: 10, Engine: "tidb", CredentialRef: "REF_10", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			20: {ResourceID: 20, Engine: "mysql", CredentialRef: "REF_20", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			30: {ResourceID: 30, Engine: "postgresql", DatabaseName: "appdb", DefaultSchema: "public", CredentialRef: "REF_30", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		},
	}
	secrets := &stubDiffSecretResolver{
		secrets: map[string]string{
			"REF_10": "ro:pw@tcp(10.0.0.10:4000)/appdb",
			"REF_20": "ro:pw@tcp(10.0.0.20:3306)/appdb",
			"REF_30": "postgres://ro:pw@10.0.0.30:5432/appdb?sslmode=disable",
		},
	}
	resolver := NewTargetAccessResolver(targets, creds, secrets)
	drafts := &stubManagedDraftStore{}
	audits := &stubDiffAuditWriter{}
	svc := NewSchemaDiffService(resolver, drafts, audits, fixedClock{now: time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)})

	targetSnapshots := map[uint64]schemadiff.Snapshot{
		10: {
			Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "tidb", Database: "appdb"},
			Tables: []schemadiff.TableMeta{
				{
					Name: "orders",
					Columns: []schemadiff.ColumnMeta{
						{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"},
						{Name: "region", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(64)", Nullable: true, DefaultKind: schemadiff.DefaultNull},
					},
				},
				{
					Name:    "extra_src_tbl",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
				},
			},
		},
		20: {
			Endpoint: schemadiff.Endpoint{TargetResourceID: 20, Engine: "mysql", Database: "appdb"},
			Tables: []schemadiff.TableMeta{
				{
					Name:    "orders",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}},
				},
			},
		},
	}
	svc.snapshotFn = func(_ context.Context, bound BoundTargetAccess, _, _ string) (schemadiff.Snapshot, error) {
		return targetSnapshots[bound.Target.ResourceID], nil
	}

	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	scopedCtx := model.WithAccessScope(context.Background(), model.AccessScope{
		Rules: []model.AccessScopeRule{{OwnerID: &ownerA}},
	})

	// 1. Two-sided 404 isolation: out-of-scope source OR target must both return ErrSchemaDiffTargetNotFound.
	if _, err := svc.Compare(scopedCtx, editor, model.SchemaDiffRequest{SourceTargetID: 40, SourceDatabase: "appdb", TargetTargetID: 10, TargetDatabase: "appdb"}); !errors.Is(err, ErrSchemaDiffTargetNotFound) {
		t.Fatalf("out-of-scope source returned %v, want ErrSchemaDiffTargetNotFound", err)
	}
	if _, err := svc.Compare(scopedCtx, editor, model.SchemaDiffRequest{SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 40, TargetDatabase: "appdb"}); !errors.Is(err, ErrSchemaDiffTargetNotFound) {
		t.Fatalf("out-of-scope target returned %v, want ErrSchemaDiffTargetNotFound", err)
	}

	// 2. Production MFA policy blocks comparison if EITHER side is production without enrolled MFA.
	noMFACtx := WithActorMFAState(scopedCtx, false, true)
	if _, err := svc.Compare(noMFACtx, editor, model.SchemaDiffRequest{SourceTargetID: 20, SourceDatabase: "appdb", TargetTargetID: 10, TargetDatabase: "appdb"}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("prod source without MFA returned %v, want ErrMFAEnrollmentRequired", err)
	}
	if _, err := svc.Compare(noMFACtx, editor, model.SchemaDiffRequest{SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb"}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("prod target without MFA returned %v, want ErrMFAEnrollmentRequired", err)
	}

	// 3. Cross-family mismatch rejected cleanly with ErrSchemaDiffEngineMismatch.
	mfaCtx := WithActorMFAState(scopedCtx, true, true)
	if _, err := svc.Compare(mfaCtx, editor, model.SchemaDiffRequest{SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 30, TargetDatabase: "appdb"}); !errors.Is(err, ErrSchemaDiffEngineMismatch) {
		t.Fatalf("cross-family tidb vs pg returned %v, want ErrSchemaDiffEngineMismatch", err)
	}

	// 4. Successful MySQL -> TiDB compare + preview-only block + stale digest block + valid create-change.
	diffRes, err := svc.Compare(mfaCtx, editor, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
	})
	if err != nil {
		t.Fatalf("Compare failed: %v", err)
	}
	if diffRes.DiffSHA256 == "" || len(diffRes.Statements) < 2 {
		t.Fatalf("unexpected diff response: %+v", diffRes)
	}
	var addColOrd, createTblOrd int
	for _, st := range diffRes.Statements {
		if st.OperationKind == "add_column" {
			addColOrd = st.Ordinal
		}
		if st.OperationKind == "create_table" {
			createTblOrd = st.Ordinal
		}
	}
	if addColOrd == 0 || createTblOrd == 0 {
		t.Fatalf("expected add_column and create_table statements, got %+v", diffRes.Statements)
	}

	// Preview-only CREATE TABLE cannot create a managed SQL change.
	if _, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		ExpectedDiffSHA256: diffRes.DiffSHA256, SelectedStatementOrdinal: createTblOrd,
	}); !errors.Is(err, ErrSchemaDiffStatementNotEligible) {
		t.Fatalf("create-change on create_table returned %v, want ErrSchemaDiffStatementNotEligible", err)
	}

	// Stale expectedDiffSha256 is rejected with ErrSchemaDiffStale before creating any draft.
	if _, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		ExpectedDiffSHA256: strings.Repeat("f", 64), SelectedStatementOrdinal: addColOrd,
	}); !errors.Is(err, ErrSchemaDiffStale) {
		t.Fatalf("stale diff digest returned %v, want ErrSchemaDiffStale", err)
	}
	if drafts.called != 0 {
		t.Fatalf("draft store called %d times on stale digest, want 0", drafts.called)
	}

	// Valid create-change succeeds and audits counts-only + precheck SQL.
	created, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		ExpectedDiffSHA256: diffRes.DiffSHA256, SelectedStatementOrdinal: addColOrd,
	})
	if err != nil {
		t.Fatalf("CreateManagedChange failed: %v", err)
	}
	if created.Change.ExecutionKind != model.ChangeExecutionKindManagedSQL || created.Precheck.SQLText == "" || created.SuggestedExecutionMode != model.SQLExecModeMySQLInplace {
		t.Fatalf("unexpected CreateManagedChange result: %+v", created)
	}
	if strings.Contains(created.Change.Description, "ALTER TABLE") {
		t.Fatalf("governance description must not embed raw SQL: %q", created.Change.Description)
	}

	// Verify reverse direction (target = TiDB #10) creates a draft with tidb -> mysql lint dialect and tidb_native_ddl mode!
	diffToTiDB, err := svc.Compare(mfaCtx, editor, model.SchemaDiffRequest{
		SourceTargetID: 20, SourceDatabase: "appdb", TargetTargetID: 10, TargetDatabase: "appdb", IncludeDestructive: true,
	})
	if err != nil {
		t.Fatalf("Compare -> TiDB failed: %v", err)
	}
	var dropColTiDB int
	for _, st := range diffToTiDB.Statements {
		if st.OperationKind == "drop_column" && st.CompileEligible {
			dropColTiDB = st.Ordinal
			if st.SuggestedExecutionMode != model.SQLExecModeTiDBNative {
				t.Fatalf("TiDB suggested mode = %q, want tidb_native_ddl", st.SuggestedExecutionMode)
			}
		}
	}
	if dropColTiDB == 0 {
		t.Fatalf("expected compileEligible TiDB statement, got %+v", diffToTiDB.Statements)
	}
	createdTiDB, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 20, SourceDatabase: "appdb", TargetTargetID: 10, TargetDatabase: "appdb",
		IncludeDestructive: true, ExpectedDiffSHA256: diffToTiDB.DiffSHA256, SelectedStatementOrdinal: dropColTiDB,
	})
	if err != nil {
		t.Fatalf("CreateManagedChange -> TiDB failed: %v", err)
	}
	if createdTiDB.Precheck.Engine != "mysql" || createdTiDB.SuggestedExecutionMode != model.SQLExecModeTiDBNative {
		t.Fatalf("unexpected TiDB precheck/mode: %+v", createdTiDB)
	}

	// v1.10.1: tableNames filtering + combined per-table ALTER draft creation + mutual exclusion checks.
	filteredDiff, err := svc.Compare(mfaCtx, editor, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		TableNames: []string{"orders"},
	})
	if err != nil {
		t.Fatalf("Compare(tableNames=[orders]) failed: %v", err)
	}
	if len(filteredDiff.TableDiffs) != 1 || filteredDiff.TableDiffs[0].TableName != "orders" {
		t.Fatalf("expected only orders table diff, got %+v", filteredDiff.TableDiffs)
	}
	if filteredDiff.TableDiffs[0].SourceCreateSQL == "" || filteredDiff.TableDiffs[0].TargetCreateSQL == "" {
		t.Fatalf("expected populated sourceCreateSql and targetCreateSql on modified table")
	}
	if filteredDiff.TableDiffs[0].CombinedAlter == nil || !filteredDiff.TableDiffs[0].CombinedAlter.CompileEligible {
		t.Fatalf("expected compile-eligible combinedAlter on orders, got %+v", filteredDiff.TableDiffs[0].CombinedAlter)
	}
	if filteredDiff.DiffSHA256 == diffRes.DiffSHA256 {
		t.Fatalf("filtered diffSha256 must differ from unfiltered diffSha256")
	}

	// Mutual exclusion: neither or both selectors rejected with ErrValidationFailed.
	if _, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		ExpectedDiffSHA256: filteredDiff.DiffSHA256,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("missing selector = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		ExpectedDiffSHA256: filteredDiff.DiffSHA256, SelectedStatementOrdinal: 1, SelectedCombinedTable: "orders",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("both selectors = %v, want ErrValidationFailed", err)
	}

	// Valid selectedCombinedTable + tableNames creates governed managed_sql draft matching combinedAlter.SQL.
	createdComb, err := svc.CreateManagedChange(mfaCtx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		TableNames:            []string{"orders"},
		ExpectedDiffSHA256:    filteredDiff.DiffSHA256,
		SelectedCombinedTable: "orders",
	})
	if err != nil {
		t.Fatalf("CreateManagedChange(selectedCombinedTable) failed: %v", err)
	}
	if createdComb.Precheck.SQLText != filteredDiff.TableDiffs[0].CombinedAlter.SQL {
		t.Fatalf("combined draft SQL mismatch: got %q want %q", createdComb.Precheck.SQLText, filteredDiff.TableDiffs[0].CombinedAlter.SQL)
	}

	// P2 #13: 200 names accepted, 201 names rejected; duplicate/unsorted tableNames canonicalize identically.
	twoHundred := make([]string, 200)
	for i := range twoHundred {
		twoHundred[i] = "t_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
	}
	if _, err := model.NormalizeSchemaDiffTableNames(twoHundred); err != nil {
		t.Fatalf("200 tableNames should succeed: %v", err)
	}
	if _, err := model.NormalizeSchemaDiffTableNames(append(twoHundred, "t_extra")); err == nil {
		t.Fatalf("201 tableNames must fail validation")
	}
	dupA, err := svc.Compare(mfaCtx, editor, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "appdb", TargetTargetID: 20, TargetDatabase: "appdb",
		TableNames: []string{"orders", "orders"},
	})
	if err != nil {
		t.Fatalf("Compare(duplicate tableNames) failed: %v", err)
	}
	if dupA.DiffSHA256 != filteredDiff.DiffSHA256 {
		t.Fatalf("duplicate tableNames must canonicalize to identical diffSha256")
	}
}

func TestSchemaDiffService_P1_2_ExactPGIdentifierAndP2_9_HighLintRisk(t *testing.T) {
	pgSrcTarget := model.QueryTarget{
		ResourceID: 30, ResourceName: "pg-src", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "postgresql", Host: "127.0.0.1", Port: 5432},
	}
	pgDstTarget := model.QueryTarget{
		ResourceID: 40, ResourceName: "pg-dst", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "postgresql", Host: "127.0.0.1", Port: 5432},
	}
	mySrcTarget := model.QueryTarget{
		ResourceID: 50, ResourceName: "my-src", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	myDstTarget := model.QueryTarget{
		ResourceID: 60, ResourceName: "my-dst", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	resolver := NewTargetAccessResolver(
		&stubDiffTargetRepo{targets: []model.QueryTarget{pgSrcTarget, pgDstTarget, mySrcTarget, myDstTarget}},
		&stubDiffCredStore{creds: map[uint64]model.QueryCredentialMetadata{
			30: {ResourceID: 30, Engine: "postgresql", DatabaseName: "appdb", DefaultSchema: "public", CredentialRef: "PG_S", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			40: {ResourceID: 40, Engine: "postgresql", DatabaseName: "appdb", DefaultSchema: "public", CredentialRef: "PG_D", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			50: {ResourceID: 50, Engine: "mysql", CredentialRef: "MY_S", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
			60: {ResourceID: 60, Engine: "mysql", CredentialRef: "MY_D", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		}},
		&stubDiffSecretResolver{secrets: map[string]string{
			"PG_S": "postgres://ro:pw@127.0.0.1:5432/appdb?sslmode=disable",
			"PG_D": "postgres://ro:pw@127.0.0.1:5432/appdb?sslmode=disable",
			"MY_S": "ro:pw@tcp(127.0.0.1:3306)/appdb",
			"MY_D": "ro:pw@tcp(127.0.0.1:3306)/appdb",
		}},
	)
	draftStore := &stubManagedDraftStore{}
	svc := NewSchemaDiffService(resolver, draftStore, &stubDiffAuditWriter{}, nil)
	svc.snapshotFn = func(_ context.Context, bound BoundTargetAccess, database, schema string) (schemadiff.Snapshot, error) {
		switch bound.Target.ResourceID {
		case 30:
			return schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 30, Engine: "postgresql", Database: database, Schema: schema},
				Tables: []schemadiff.TableMeta{
					{Name: "orders", Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}, {Name: "a", OrdinalPosition: 2, DataType: "text", Nullable: true}}},
					{Name: " orders", Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}, {Name: "b", OrdinalPosition: 2, DataType: "text", Nullable: true}}},
				},
			}, nil
		case 40:
			return schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 40, Engine: "postgresql", Database: database, Schema: schema},
				Tables: []schemadiff.TableMeta{
					{Name: "orders", Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}}},
					{Name: " orders", Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint"}}},
				},
			}, nil
		case 50:
			return schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 50, Engine: "mysql", Database: database},
				Tables: []schemadiff.TableMeta{{
					Name:    "events",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}, {Name: "code", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)"}},
					Indexes: []schemadiff.IndexMeta{{Name: "idx_code", Unique: false, Valid: true, IndexMethod: "btree", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "code", OrdinalInKey: 1}}}},
				}},
			}, nil
		default:
			return schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 60, Engine: "mysql", Database: database},
				Tables: []schemadiff.TableMeta{{
					Name:    "events",
					Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}, {Name: "code", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)"}},
				}},
			}, nil
		}
	}

	ctx := WithActorMFAState(context.Background(), true, true)
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// P1 #2: " orders" and "orders" stay distinct in tableNames and selectedCombinedTable.
	pgDiff, err := svc.Compare(ctx, editor, model.SchemaDiffRequest{
		SourceTargetID: 30, SourceDatabase: "appdb", SourceSchema: "public",
		TargetTargetID: 40, TargetDatabase: "appdb", TargetSchema: "public",
		TableNames: []string{"orders", " orders"},
	})
	if err != nil {
		t.Fatalf("PG Compare failed: %v", err)
	}
	if len(pgDiff.TableDiffs) != 2 {
		t.Fatalf("expected 2 distinct PG tableDiffs, got %+v", pgDiff.TableDiffs)
	}
	createdSpaced, err := svc.CreateManagedChange(ctx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 30, SourceDatabase: "appdb", SourceSchema: "public",
		TargetTargetID: 40, TargetDatabase: "appdb", TargetSchema: "public",
		TableNames:            []string{"orders", " orders"},
		ExpectedDiffSHA256:    pgDiff.DiffSHA256,
		SelectedCombinedTable: " orders",
	})
	if err != nil {
		t.Fatalf("CreateManagedChange(\" orders\") failed: %v", err)
	}
	if !strings.Contains(createdSpaced.Precheck.SQLText, `" orders"`) || !strings.Contains(createdSpaced.Precheck.SQLText, `ADD COLUMN "b"`) {
		t.Fatalf("expected SQL for \" orders\", got %q", createdSpaced.Precheck.SQLText)
	}

	// P2 #9: non-unique MySQL ADD INDEX has high lint severity -> default draft riskLevel must be high for both selectors.
	myDiff, err := svc.Compare(ctx, editor, model.SchemaDiffRequest{
		SourceTargetID: 50, SourceDatabase: "appdb",
		TargetTargetID: 60, TargetDatabase: "appdb",
	})
	if err != nil {
		t.Fatalf("MySQL Compare failed: %v", err)
	}
	combHigh, err := svc.CreateManagedChange(ctx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 50, SourceDatabase: "appdb", TargetTargetID: 60, TargetDatabase: "appdb",
		ExpectedDiffSHA256: myDiff.DiffSHA256, SelectedCombinedTable: "events",
	})
	if err != nil {
		t.Fatalf("CreateManagedChange(combined high lint) failed: %v", err)
	}
	if combHigh.Precheck.RiskLevel != model.ChangeRiskHigh || combHigh.Change.RiskLevel != model.ChangeRiskHigh {
		t.Fatalf("expected combined high lint default risk=high, got change=%q precheck=%q", combHigh.Change.RiskLevel, combHigh.Precheck.RiskLevel)
	}
	ordHigh, err := svc.CreateManagedChange(ctx, editor, model.SchemaDiffCreateChangeRequest{
		SourceTargetID: 50, SourceDatabase: "appdb", TargetTargetID: 60, TargetDatabase: "appdb",
		ExpectedDiffSHA256: myDiff.DiffSHA256, SelectedStatementOrdinal: 1,
	})
	if err != nil {
		t.Fatalf("CreateManagedChange(ordinal high lint) failed: %v", err)
	}
	if ordHigh.Precheck.RiskLevel != model.ChangeRiskHigh || ordHigh.Change.RiskLevel != model.ChangeRiskHigh {
		t.Fatalf("expected ordinal high lint default risk=high, got change=%q precheck=%q", ordHigh.Change.RiskLevel, ordHigh.Precheck.RiskLevel)
	}
}

type stubDiscoveryStore struct {
	policies        []model.ResultDisclosurePolicy
	scanAudits      int
	lastScanChanges []model.AuditChange
	applyCalled     int
	applyErr        error
	lastApplyReq    []model.DisclosureDiscoveryApplyItem
}

func (s *stubDiscoveryStore) ListPoliciesByScope(_ context.Context, _ uint64, _, _ string) ([]model.ResultDisclosurePolicy, error) {
	return s.policies, nil
}
func (s *stubDiscoveryStore) RecordDiscoveryScanAudit(_ context.Context, _, _ uint64, changes []model.AuditChange) error {
	s.scanAudits++
	s.lastScanChanges = changes
	return nil
}
func (s *stubDiscoveryStore) ApplyTighteningBatchWithAudit(_ context.Context, _, _ uint64, _, _ string, items []model.DisclosureDiscoveryApplyItem) (model.DisclosureDiscoveryApplyResponse, error) {
	s.applyCalled++
	s.lastApplyReq = items
	if s.applyErr != nil {
		return model.DisclosureDiscoveryApplyResponse{}, s.applyErr
	}
	var resp model.DisclosureDiscoveryApplyResponse
	for _, it := range items {
		switch {
		case model.IsDisclosureMaskAction(it.Action):
			if it.PolicyID == 0 {
				resp.CreatedMaskedCount++
			} else {
				resp.UpdatedToMaskedCount++
			}
		case it.Action == model.DisclosureTightenDeleteRow:
			resp.DeletedPolicyCount++
		default:
			return model.DisclosureDiscoveryApplyResponse{}, ErrValidationFailed
		}
	}
	resp.TotalTightenedCount = resp.UpdatedToMaskedCount + resp.CreatedMaskedCount + resp.DeletedPolicyCount
	return resp, nil
}

func TestDisclosureDiscoveryService_TighteningOnlyAndStaleConflict(t *testing.T) {
	stgEnv := uint64(1)
	targets := &stubDiffTargetRepo{
		targets: []model.QueryTarget{{
			ResourceID: 22, DisplayName: "orders-pg", EnvironmentID: stgEnv, EnvironmentTier: model.EnvironmentTierStaging,
			ConnectionContext: model.QueryTargetConnectionContext{Engine: "postgresql", Host: "10.0.0.22", Port: 5432, Environment: "staging"},
		}},
	}
	creds := &stubDiffCredStore{
		creds: map[uint64]model.QueryCredentialMetadata{
			22: {ResourceID: 22, Engine: "postgresql", DatabaseName: "orders", DefaultSchema: "app", CredentialRef: "REF_22", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
		},
	}
	secrets := &stubDiffSecretResolver{
		secrets: map[string]string{"REF_22": "postgres://ro:pw@10.0.0.22:5432/orders?sslmode=disable"},
	}
	resolver := NewTargetAccessResolver(targets, creds, secrets)
	store := &stubDiscoveryStore{
		policies: []model.ResultDisclosurePolicy{
			{ID: 11, TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app", ObjectName: "users", ColumnName: "email", Mode: model.ResultDisclosureRawCopyAllowed},
			{ID: 12, TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app", ObjectName: "users", ColumnName: "api_secret", Mode: model.ResultDisclosureRawCopyAllowed},
			{ID: 13, TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app", ObjectName: "users", ColumnName: "phone", Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}

	svc := NewDisclosureDiscoveryService(resolver, store, nil)
	svc.catalogFn = func(_ context.Context, _ BoundTargetAccess, _, _ string) ([]dataclassification.ColumnMetadata, bool, int, error) {
		return []dataclassification.ColumnMetadata{
			{TableName: "users", ColumnName: "email", DataType: "character varying(255)"},
			{TableName: "users", ColumnName: "api_secret", DataType: "text"},
			{TableName: "users", ColumnName: "phone", DataType: "varchar(32)"},
			{TableName: "users", ColumnName: "national_id", DataType: "varchar(64)"}, // unconfigured -> default blocked
			{TableName: "users", ColumnName: "status", DataType: "varchar(16)"},
		}, false, 1, nil
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Non-admin rejected cleanly.
	if _, err := svc.Discover(context.Background(), editor, model.DisclosureDiscoveryRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor Discover returned %v, want ErrQueryCredentialForbidden", err)
	}

	// PG missing schema rejected cleanly (zero silent public fallback).
	if _, err := svc.Discover(context.Background(), admin, model.DisclosureDiscoveryRequest{
		TargetResourceID: 22, DatabaseName: "orders",
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("PG missing schema returned %v, want ErrValidationFailed", err)
	}

	disc, err := svc.Discover(context.Background(), admin, model.DisclosureDiscoveryRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
	})
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if disc.Summary.ExposedRawCount != 2 || disc.Summary.UnconfiguredBlocked != 1 || disc.Summary.AlreadyMaskedCount != 1 {
		t.Fatalf("unexpected summary: %+v", disc.Summary)
	}
	if disc.Items[0].PolicyState != model.DisclosureDiscoveryStateExposedRaw || disc.Items[0].CurrentPolicyID == nil {
		t.Fatalf("expected exposed_raw first with policyId, got %+v", disc.Items[0])
	}
	for _, it := range disc.Items {
		if it.ColumnName == "api_secret" && it.RecommendedAction != model.DisclosureTightenDeleteRow {
			t.Fatalf("expected credential_secret recommendedAction=%q, got %+v", model.DisclosureTightenDeleteRow, it)
		}
		if it.ColumnName == "national_id" && (!it.Actionable || len(it.AllowedActions) != 1 || it.AllowedActions[0] != model.DisclosureTightenToMasked) {
			t.Fatalf("unconfigured_blocked sensitive column must be actionable with tighten_to_masked: %+v", it)
		}
	}

	// Attempting to apply on an unconfigured_blocked column with a bogus non-zero policyId is refused!
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items:              []model.DisclosureDiscoveryApplyItem{{PolicyID: 999, ObjectName: "users", ColumnName: "national_id", Action: model.DisclosureTightenToMasked}},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("apply on unconfigured_blocked with bogus policyId returned %v, want ErrValidationFailed", err)
	}
	// Attempting delete_policy on an unconfigured_blocked column is also refused!
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items:              []model.DisclosureDiscoveryApplyItem{{ObjectName: "users", ColumnName: "national_id", Action: model.DisclosureTightenDeleteRow}},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("delete_policy on unconfigured_blocked returned %v, want ErrValidationFailed", err)
	}

	// Stale expectedScanSha256 is refused with ErrDisclosureDiscoveryStale!
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
		ExpectedScanSHA256: strings.Repeat("e", 64),
		Items:              []model.DisclosureDiscoveryApplyItem{{PolicyID: 11, ObjectName: "users", ColumnName: "email", Action: model.DisclosureTightenToMasked}},
	}); !errors.Is(err, ErrDisclosureDiscoveryStale) {
		t.Fatalf("stale scan digest returned %v, want ErrDisclosureDiscoveryStale", err)
	}

	// Scan audit MUST be strictly counts-only (no databaseName, schemaName, digest, or column names).
	wantScanKeys := map[string]bool{
		"scannedTables": true, "scannedColumns": true, "sensitiveColumns": true,
		"exposedRawCount": true, "unconfiguredBlockedCount": true, "alreadyMaskedCount": true, "truncated": true,
	}
	if len(store.lastScanChanges) != len(wantScanKeys) {
		t.Fatalf("unexpected scan audit fields: %+v", store.lastScanChanges)
	}
	for _, ch := range store.lastScanChanges {
		if !wantScanKeys[ch.Field] {
			t.Fatalf("unexpected non-count field %q in discovery scan audit", ch.Field)
		}
	}

	// Whitespace-padded action MUST be rejected strictly at validation (never miscounted as delete).
	if _, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items:              []model.DisclosureDiscoveryApplyItem{{PolicyID: 11, ObjectName: "users", ColumnName: "email", Action: "tighten_to_masked "}},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("whitespace-padded action returned %v, want ErrValidationFailed", err)
	}

	// Valid tightening: mask email (ID 11) + delete api_secret raw policy (ID 12).
	applied, err := svc.ApplySuggestions(context.Background(), admin, model.DisclosureDiscoveryApplyRequest{
		TargetResourceID: 22, DatabaseName: "orders", SchemaName: "app",
		ExpectedScanSHA256: disc.ScanSHA256,
		Items: []model.DisclosureDiscoveryApplyItem{
			{PolicyID: 11, ObjectName: "users", ColumnName: "email", Action: model.DisclosureTightenToMasked},
			{PolicyID: 12, ObjectName: "users", ColumnName: "api_secret", Action: model.DisclosureTightenDeleteRow},
		},
	})
	if err != nil {
		t.Fatalf("ApplySuggestions failed: %v", err)
	}
	if applied.UpdatedToMaskedCount != 1 || applied.DeletedPolicyCount != 1 || applied.TotalTightenedCount != 2 {
		t.Fatalf("unexpected apply counts: %+v", applied)
	}
}

func TestClassifyMySQLDefault_MySQLVsMariaDBAndGeneratedExtra(t *testing.T) {
	cases := []struct {
		name      string
		def       sql.NullString
		dataType  string
		extra     string
		nullable  bool
		isMariaDB bool
		wantKind  string
		wantVal   string
	}{
		{"mysql bare literal", sql.NullString{String: "open", Valid: true}, "varchar", "", false, false, schemadiff.DefaultLiteral, "open"},
		{"mysql literal quotes preserved", sql.NullString{String: "'quoted'", Valid: true}, "varchar", "", false, false, schemadiff.DefaultLiteral, "'quoted'"},
		{"mysql literal NULL string", sql.NullString{String: "NULL", Valid: true}, "varchar", "", false, false, schemadiff.DefaultLiteral, "NULL"},
		{"mysql literal empty string", sql.NullString{String: "", Valid: true}, "varchar", "", false, false, schemadiff.DefaultLiteral, ""},
		{"mysql sql null", sql.NullString{Valid: false}, "varchar", "", true, false, schemadiff.DefaultNull, ""},
		{"mysql varchar CURRENT_TIMESTAMP literal", sql.NullString{String: "CURRENT_TIMESTAMP", Valid: true}, "varchar", "", false, false, schemadiff.DefaultLiteral, "CURRENT_TIMESTAMP"},
		{"mysql timestamp CURRENT_TIMESTAMP expr", sql.NullString{String: "CURRENT_TIMESTAMP", Valid: true}, "timestamp", "default_generated on update current_timestamp", false, false, schemadiff.DefaultExpression, "CURRENT_TIMESTAMP"},
		{"mariadb quoted literal", sql.NullString{String: "'open'", Valid: true}, "varchar", "", false, true, schemadiff.DefaultLiteral, "open"},
		{"mariadb textual NULL means sql null", sql.NullString{String: "NULL", Valid: true}, "varchar", "", true, true, schemadiff.DefaultNull, ""},
		{"mariadb quoted NULL means 4-char literal", sql.NullString{String: "'NULL'", Valid: true}, "varchar", "", false, true, schemadiff.DefaultLiteral, "NULL"},
		{"mariadb empty string literal", sql.NullString{String: "''", Valid: true}, "varchar", "", false, true, schemadiff.DefaultLiteral, ""},
		{"mariadb apostrophe escape", sql.NullString{String: `'O''Brien'`, Valid: true}, "varchar", "", false, true, schemadiff.DefaultLiteral, "O'Brien"},
		{"mariadb backslash escape", sql.NullString{String: `'A\\B'`, Valid: true}, "varchar", "", false, true, schemadiff.DefaultLiteral, `A\B`},
		{"mariadb current_timestamp normalized", sql.NullString{String: "current_timestamp()", Valid: true}, "timestamp", "", false, true, schemadiff.DefaultExpression, "CURRENT_TIMESTAMP"},
		{"mariadb numeric default", sql.NullString{String: "42", Valid: true}, "int", "", false, true, schemadiff.DefaultLiteral, "42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, val := classifyMySQLDefault(tc.def, tc.dataType, strings.ToLower(tc.extra), tc.nullable, tc.isMariaDB)
			if kind != tc.wantKind || val != tc.wantVal {
				t.Fatalf("classifyMySQLDefault = (%q, %q), want (%q, %q)", kind, val, tc.wantKind, tc.wantVal)
			}
		})
	}
	if isMySQLGeneratedExtra("default_generated on update current_timestamp") {
		t.Fatal("DEFAULT_GENERATED must NOT be classified as a virtual/stored generated column")
	}
	if !isMySQLGeneratedExtra("virtual generated") || !isMySQLGeneratedExtra("stored generated") || !isMySQLGeneratedExtra("persistent generated") {
		t.Fatal("virtual/stored/persistent generated columns must be detected")
	}
}
