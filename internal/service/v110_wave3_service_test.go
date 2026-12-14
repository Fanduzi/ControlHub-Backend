package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

type stubWave3DisclosurePolicyReader struct {
	policies map[uint64][]model.ResultDisclosurePolicy
}

func (s *stubWave3DisclosurePolicyReader) ListPoliciesByScope(_ context.Context, targetResourceID uint64, database, schema string) ([]model.ResultDisclosurePolicy, error) {
	var out []model.ResultDisclosurePolicy
	for _, p := range s.policies[targetResourceID] {
		if p.DatabaseName == database && p.SchemaName == schema {
			out = append(out, p)
		}
	}
	return out, nil
}

func newWave3TestAccessResolver(targets []model.QueryTarget, creds map[uint64]model.QueryCredentialMetadata) *TargetAccessResolver {
	return NewTargetAccessResolver(
		&stubDiffTargetRepo{targets: targets},
		&stubDiffCredStore{creds: creds},
		&stubDiffSecretResolver{secrets: map[string]string{
			"STG_RO":  "ro:pw@tcp(127.0.0.1:3306)/orders_stg",
			"DEV_RO":  "ro:pw@tcp(127.0.0.1:3306)/orders_dev",
			"PROD_RO": "ro:pw@tcp(127.0.0.1:3306)/orders_prod",
		}},
	)
}

func TestV110Wave3MCPGovernanceCreateSQLDraft(t *testing.T) {
	stgTarget := model.QueryTarget{
		ResourceID: 10, ResourceName: "orders-stg", DisplayName: "Orders Staging", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	prodTarget := model.QueryTarget{
		ResourceID: 20, ResourceName: "orders-prod", DisplayName: "Orders Prod", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierProduction,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	resolver := newWave3TestAccessResolver([]model.QueryTarget{stgTarget, prodTarget}, nil)
	draftStore := &stubManagedDraftStore{}
	svc := NewMCPGovernanceService(resolver, draftStore, &stubWave3DisclosurePolicyReader{}, nil)

	personalCtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 7, 88), true, false)

	// 1. Personal token on non-prod single-statement SQL succeeds and stamps machine principal + requesterUserId audit.
	resp, err := svc.CreateSQLDraft(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 10,
		DatabaseName:     "orders_stg",
		Engine:           "mysql",
		Title:            "Add audit index",
		ChangeType:       model.ChangeTypeDatabaseDDL,
		SQL:              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
	})
	if err != nil {
		t.Fatalf("personal non-prod CreateSQLDraft failed: %v", err)
	}
	if resp.ReviewPath != "/changes/101" {
		t.Fatalf("reviewPath = %q, want /changes/101", resp.ReviewPath)
	}
	if draftStore.last.AuditMachineID == nil || *draftStore.last.AuditMachineID != 88 {
		t.Fatalf("AuditMachineID = %v, want 88", draftStore.last.AuditMachineID)
	}
	if draftStore.last.Precheck.ActorMachinePrincipalID == nil || *draftStore.last.Precheck.ActorMachinePrincipalID != 88 {
		t.Fatalf("Precheck.ActorMachinePrincipalID = %v, want 88", draftStore.last.Precheck.ActorMachinePrincipalID)
	}
	foundReqChange := false
	for _, ch := range draftStore.last.ExtraAuditChanges {
		if ch.Field == "change.requesterUserId" && ch.After == uint64(7) {
			foundReqChange = true
		}
	}
	if !foundReqChange {
		t.Fatalf("expected change.requesterUserId=7 in ExtraAuditChanges, got %+v", draftStore.last.ExtraAuditChanges)
	}

	// 2. Personal token on production target is blocked (ErrQueryNotAllowed).
	_, err = svc.CreateSQLDraft(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 20,
		DatabaseName:     "orders_prod",
		Engine:           "mysql",
		Title:            "Attempt prod draft",
		ChangeType:       model.ChangeTypeDatabaseDDL,
		SQL:              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
	})
	if !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("personal prod CreateSQLDraft err = %v, want ErrQueryNotAllowed", err)
	}

	// 3. Multi-statement SQL rejected (P0-2 single-statement managed drafts).
	_, err = svc.CreateSQLDraft(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 10,
		DatabaseName:     "orders_stg",
		Engine:           "mysql",
		Title:            "Multi statement draft",
		ChangeType:       model.ChangeTypeDatabaseDDL,
		SQL:              "ALTER TABLE orders ADD COLUMN a INT NULL; ALTER TABLE orders ADD COLUMN b INT NULL;",
	})
	if !errors.Is(err, ErrValidationFailed) || !strings.Contains(err.Error(), "exactly 1 statement") {
		t.Fatalf("multi-statement CreateSQLDraft err = %v, want ErrValidationFailed(exactly 1 statement)", err)
	}

	// 4. Viewer human actor rejected.
	_, err = svc.CreateSQLDraft(context.Background(), AuthenticatedUser{ID: 9, Role: "viewer"}, model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 10,
		DatabaseName:     "orders_stg",
		Engine:           "mysql",
		Title:            "Viewer draft",
		ChangeType:       model.ChangeTypeDatabaseDDL,
		SQL:              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
	})
	if !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer CreateSQLDraft err = %v, want ErrQueryCredentialForbidden", err)
	}
}

func TestV110Wave3MCPGovernanceExplainDisclosureZeroLeakage(t *testing.T) {
	stgTarget := model.QueryTarget{
		ResourceID: 10, ResourceName: "orders-stg", DisplayName: "Orders Staging", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	prodTarget := model.QueryTarget{
		ResourceID: 20, ResourceName: "orders-prod", DisplayName: "Orders Prod", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierProduction,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	creds := map[uint64]model.QueryCredentialMetadata{
		10: {ResourceID: 10, Engine: "mysql", CredentialRef: "STG_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
	}
	policies := &stubWave3DisclosurePolicyReader{
		policies: map[uint64][]model.ResultDisclosurePolicy{
			10: {
				{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: "customers", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
				{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: "customers", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy},
			},
		},
	}
	svc := NewMCPGovernanceService(newWave3TestAccessResolver([]model.QueryTarget{stgTarget, prodTarget}, creds), &stubManagedDraftStore{}, policies, nil)
	svc.tableColsFn = func(context.Context, BoundTargetAccess, string, string, string) ([]string, error) {
		return []string{"id", "email", "ssn_secret"}, nil
	}

	personalCtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 1, 88), true, false)

	// 1. Personal token receives ONLY raw_copy_allowed columns (zero masked/blocked hidden column leakage).
	resp, err := svc.ExplainDisclosure(personalCtx, AuthenticatedUser{ID: 1, Role: "admin"}, 10, "orders_stg", "", "customers")
	if err != nil {
		t.Fatalf("personal ExplainDisclosure failed: %v", err)
	}
	if resp.VisibilityScope != model.DisclosureExplainVisibilityShareableOnly {
		t.Fatalf("visibilityScope = %q, want shareable_only", resp.VisibilityScope)
	}
	if len(resp.Columns) != 1 || resp.Columns[0].ColumnName != "id" || !resp.Columns[0].CopyAllowed {
		t.Fatalf("personal columns = %+v, want strictly [id]", resp.Columns)
	}
	if resp.HiddenColumnsNotice == "" {
		t.Fatal("expected generic hiddenColumnsNotice for shareable_only")
	}

	// 2. Personal token blocked on production target.
	_, err = svc.ExplainDisclosure(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, 20, "orders_prod", "", "customers")
	if !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("personal prod ExplainDisclosure err = %v, want ErrQueryNotAllowed", err)
	}

	// 3. Human non-admin receives shareable_only (never touches live target catalog).
	editorResp, err := svc.ExplainDisclosure(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, 10, "orders_stg", "", "customers")
	if err != nil {
		t.Fatalf("editor ExplainDisclosure failed: %v", err)
	}
	if editorResp.VisibilityScope != model.DisclosureExplainVisibilityShareableOnly || len(editorResp.Columns) != 1 {
		t.Fatalf("editor ExplainDisclosure = %+v, want shareable_only [id]", editorResp)
	}

	// 4. Human admin receives full_admin 3-mode inventory (raw_copy_allowed, masked_no_copy, blocked).
	adminResp, err := svc.ExplainDisclosure(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, 10, "orders_stg", "", "customers")
	if err != nil {
		t.Fatalf("admin ExplainDisclosure failed: %v", err)
	}
	if adminResp.VisibilityScope != model.DisclosureExplainVisibilityFullAdmin || len(adminResp.Columns) != 3 {
		t.Fatalf("admin ExplainDisclosure = %+v, want full_admin with 3 columns", adminResp)
	}
	if adminResp.Columns[0].Mode != "raw_copy_allowed" || adminResp.Columns[1].Mode != "masked_no_copy" || adminResp.Columns[2].Mode != "blocked" || adminResp.Columns[2].Reason != model.DisclosureExplainReasonFailClosedDefault {
		t.Fatalf("unexpected admin column modes: %+v", adminResp.Columns)
	}
}

func TestV110Wave3SchemaDiffPersonalVisibilityFilterAndNonProdGate(t *testing.T) {
	stgTarget := model.QueryTarget{
		ResourceID: 10, ResourceName: "orders-stg", DisplayName: "Orders Staging", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	devTarget := model.QueryTarget{
		ResourceID: 11, ResourceName: "orders-dev", DisplayName: "Orders Dev", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	prodTarget := model.QueryTarget{
		ResourceID: 20, ResourceName: "orders-prod", DisplayName: "Orders Prod", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierProduction,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Production", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	creds := map[uint64]model.QueryCredentialMetadata{
		10: {ResourceID: 10, Engine: "mysql", CredentialRef: "STG_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
		11: {ResourceID: 11, Engine: "mysql", CredentialRef: "DEV_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
		20: {ResourceID: 20, Engine: "mysql", CredentialRef: "PROD_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyAllEnvironments},
	}
	policies := &stubWave3DisclosurePolicyReader{
		policies: map[uint64][]model.ResultDisclosurePolicy{
			10: {
				{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
				{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: "orders", ColumnName: "status", Mode: model.ResultDisclosureRawCopyAllowed},
				{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: "orders", ColumnName: "secret_token", Mode: model.ResultDisclosureMaskedNoCopy},
			},
			11: {
				{TargetResourceID: 11, DatabaseName: "orders_dev", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
			},
		},
	}

	svc := NewSchemaDiffService(newWave3TestAccessResolver([]model.QueryTarget{stgTarget, devTarget, prodTarget}, creds), &stubManagedDraftStore{}, &stubDiffAuditWriter{}, nil).
		WithDisclosurePolicyReader(policies)
	svc.snapshotFn = func(_ context.Context, bound BoundTargetAccess, database, _ string) (schemadiff.Snapshot, error) {
		if bound.Target.ResourceID == 10 {
			return schemadiff.Snapshot{
				Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "mysql", Database: database},
				Tables: []schemadiff.TableMeta{
					{
						Name: "orders",
						Columns: []schemadiff.ColumnMeta{
							{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint", Nullable: false},
							{Name: "status", OrdinalPosition: 2, DataType: "varchar", ColumnType: "varchar(32)", Nullable: false},
							{Name: "secret_token", OrdinalPosition: 3, DataType: "varchar", ColumnType: "varchar(64)", Nullable: true},
						},
						Indexes: []schemadiff.IndexMeta{
							{Name: "idx_secret", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "secret_token"}}, Valid: true},
							{Name: "idx_expr", Columns: []schemadiff.IndexColumnMeta{{Expression: "(lower(secret_token))"}}, Valid: true},
							{Name: "idx_status", Columns: []schemadiff.IndexColumnMeta{{ColumnName: "status"}}, Valid: true},
						},
					},
					{
						Name: "hidden_secrets_table",
						Columns: []schemadiff.ColumnMeta{
							{Name: "vault_key", OrdinalPosition: 1, DataType: "text", ColumnType: "text", Nullable: false},
						},
					},
				},
			}, nil
		}
		return schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: 11, Engine: "mysql", Database: database},
			Tables: []schemadiff.TableMeta{
				{
					Name: "orders",
					Columns: []schemadiff.ColumnMeta{
						{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint", Nullable: false},
					},
				},
			},
		}, nil
	}

	personalCtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 7, 77), true, false)

	// 1. Personal token comparing two non-prod targets gets visibilityFiltered=true and ZERO leaked hidden tables/cols/indexes.
	resp, err := svc.Compare(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg",
		TargetTargetID: 11, TargetDatabase: "orders_dev",
	})
	if err != nil {
		t.Fatalf("personal Compare failed: %v", err)
	}
	if !resp.VisibilityFiltered {
		t.Fatal("expected VisibilityFiltered=true for personal machine caller")
	}
	for _, td := range resp.TableDiffs {
		if td.TableName == "hidden_secrets_table" {
			t.Fatalf("hidden_secrets_table leaked into personal schema diff: %+v", td)
		}
		if td.SourceCreateSQL == "" || td.TargetCreateSQL == "" || td.CombinedAlter == nil {
			t.Fatalf("expected populated sourceCreateSql, targetCreateSql, and combinedAlter on visible personal tableDiff: %+v", td)
		}
		for _, field := range []string{td.SourceCreateSQL, td.TargetCreateSQL, td.CombinedAlter.SQL} {
			if strings.Contains(field, "secret_token") || strings.Contains(field, "hidden_secrets_table") || strings.Contains(field, "idx_secret") || strings.Contains(field, "idx_expr") {
				t.Fatalf("hidden metadata leaked into v1.10.1 preview/combined SQL: %s", field)
			}
		}
	}
	for _, st := range resp.Statements {
		if strings.Contains(st.SQL, "secret_token") || strings.Contains(st.SQL, "hidden_secrets_table") || strings.Contains(st.SQL, "idx_secret") || strings.Contains(st.SQL, "idx_expr") {
			t.Fatalf("hidden metadata leaked into synthesized SQL: %s", st.SQL)
		}
	}

	// 2. Personal token touching production on either side fails closed (ErrQueryNotAllowed).
	_, err = svc.Compare(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg",
		TargetTargetID: 20, TargetDatabase: "orders_prod",
	})
	if !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("personal Compare touching prod err = %v, want ErrQueryNotAllowed", err)
	}
}

type wave3MemoryAccessReqStore struct {
	nextID uint64
	tier   string
	items  []model.QueryAccessRequest
}

func (s *wave3MemoryAccessReqStore) HasQueryTarget(context.Context, uint64) (bool, error) {
	return true, nil
}
func (s *wave3MemoryAccessReqStore) Create(_ context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
	s.nextID++
	row := model.QueryAccessRequest{
		ID:                       s.nextID,
		Kind:                     input.Kind,
		TargetResourceID:         input.TargetResourceID,
		DatabaseName:             input.DatabaseName,
		RequesterUserID:          requesterUserID,
		Reason:                   input.Reason,
		RequestedDurationMinutes: input.RequestedDurationMinutes,
		Status:                   model.QueryAccessRequestStatusPending,
		EffectiveStatus:          model.QueryAccessRequestEffectiveStatusPending,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	s.items = append(s.items, row)
	return row, nil
}
func (s *wave3MemoryAccessReqStore) List(_ context.Context, filter model.QueryAccessRequestListFilter, _ time.Time) ([]model.QueryAccessRequest, error) {
	var out []model.QueryAccessRequest
	for _, item := range s.items {
		if filter.RequesterUserID != nil && item.RequesterUserID != *filter.RequesterUserID {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}
func (s *wave3MemoryAccessReqStore) GetByID(context.Context, uint64) (model.QueryAccessRequest, error) {
	return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
}
func (s *wave3MemoryAccessReqStore) Cancel(context.Context, uint64, uint64, time.Time) (model.QueryAccessRequest, error) {
	return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
}
func (s *wave3MemoryAccessReqStore) Approve(context.Context, uint64, uint64, int, string, time.Time, time.Time) (model.QueryAccessRequest, error) {
	return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
}
func (s *wave3MemoryAccessReqStore) Reject(context.Context, uint64, uint64, string, time.Time) (model.QueryAccessRequest, error) {
	return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
}
func (s *wave3MemoryAccessReqStore) Revoke(context.Context, uint64, uint64, string, time.Time) (model.QueryAccessRequest, error) {
	return model.QueryAccessRequest{}, ErrQueryAccessRequestNotFound
}
func (s *wave3MemoryAccessReqStore) ListActiveGrantsForTargets(context.Context, uint64, []uint64, time.Time) (map[uint64][]model.QueryAccessGrantSummary, error) {
	return map[uint64][]model.QueryAccessGrantSummary{}, nil
}
func (s *wave3MemoryAccessReqStore) GetQueryTargetTier(context.Context, uint64) (bool, *string, error) {
	tier := s.tier
	return true, &tier, nil
}

func TestV110Wave3QueryAccessRequestPersonalBoundaries(t *testing.T) {
	store := &wave3MemoryAccessReqStore{
		tier: model.EnvironmentTierProduction,
		items: []model.QueryAccessRequest{
			{ID: 1, RequesterUserID: 7, Status: model.QueryAccessRequestStatusPending},
			{ID: 2, RequesterUserID: 99, Status: model.QueryAccessRequestStatusPending},
		},
		nextID: 2,
	}
	svc := NewQueryAccessRequestService(store, nil, nil)

	// 1. export_exception denied for personal tokens.
	personalCtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 7, 55), true, false)
	_, err := svc.Submit(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindExportException,
		TargetResourceID:         22,
		Reason:                   "try export exception via agent",
		RequestedDurationMinutes: 60,
	})
	if !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("personal export_exception err = %v, want ErrMachineScopeDenied", err)
	}

	// 2. Unenrolled personal token fails closed on prod Submit AND on aggregate List when RequireMFAProdAccess=true.
	noMFACtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 7, 55), false, true)
	_, err = svc.Submit(noMFACtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindTargetAccess,
		TargetResourceID:         22,
		Reason:                   "need prod access without mfa",
		RequestedDurationMinutes: 60,
	})
	if !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("unenrolled personal prod Submit err = %v, want ErrMFAEnrollmentRequired", err)
	}
	_, err = svc.List(noMFACtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.QueryAccessRequestListFilter{Scope: "all"})
	if !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("unenrolled personal List err = %v, want ErrMFAEnrollmentRequired", err)
	}

	// 3. Enrolled personal token (even owned by admin) forces scope=mine and never sees user 99's request.
	listed, err := svc.List(personalCtx, AuthenticatedUser{ID: 7, Role: "admin"}, model.QueryAccessRequestListFilter{Scope: "all"})
	if err != nil {
		t.Fatalf("personal List failed: %v", err)
	}
	if len(listed) != 1 || listed[0].RequesterUserID != 7 {
		t.Fatalf("personal List leaked other user rows: %+v", listed)
	}
}

func TestV110Wave3Regression_CapabilitiesAllNineScopes(t *testing.T) {
	allScopes := []model.MachineScope{
		model.MachineScopeInventoryRead,
		model.MachineScopeRelationsRead,
		model.MachineScopeGovernedSelect,
		model.MachineScopeInvestigationsRead,
		model.MachineScopeInvestigationsDraft,
		model.MachineScopeOpsRead,
		model.MachineScopePostmortemDraft,
		model.MachineScopeSQLChangeDraft,
		model.MachineScopeQueryAccessRequest,
	}
	for _, sc := range allScopes {
		resp := model.BuildMCPCapabilities(10, "agent", 7, []model.MachineScope{sc})
		enabledNonCap := 0
		for _, item := range resp.AllowedActions {
			if item.Action != "mcp.capabilities.read" && item.Enabled {
				enabledNonCap++
			}
		}
		if enabledNonCap == 0 {
			t.Fatalf("scope %q enabled zero non-capability actions in BuildMCPCapabilities: %+v", sc, resp.AllowedActions)
		}
	}
}

func TestV110Wave3Regression_PersonalSchemaDiffOversizedCappedAndTablePrefix(t *testing.T) {
	stgTarget := model.QueryTarget{
		ResourceID: 10, ResourceName: "orders-stg", DisplayName: "Orders Staging", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	devTarget := model.QueryTarget{
		ResourceID: 11, ResourceName: "orders-dev", DisplayName: "Orders Dev", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentTier:   model.EnvironmentTierDevelopment,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Development", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	creds := map[uint64]model.QueryCredentialMetadata{
		10: {ResourceID: 10, Engine: "mysql", CredentialRef: "STG_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
		11: {ResourceID: 11, Engine: "mysql", CredentialRef: "DEV_RO", Enabled: true, EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly},
	}

	// Reproduce reviewer's 30 tables x 80 visible int->bigint columns (>1.4 MiB un-capped).
	var srcTables, dstTables []schemadiff.TableMeta
	var stgPols, devPols []model.ResultDisclosurePolicy
	for ti := 0; ti < 30; ti++ {
		tName := "tbl_" + strings.Repeat("0", 2-len(string(rune('0'+ti/10)))) + string(rune('a'+ti%26)) + "_" + string(rune('0'+ti/10)) + string(rune('0'+ti%10))
		var sCols, dCols []schemadiff.ColumnMeta
		for ci := 0; ci < 80; ci++ {
			cName := "col_" + string(rune('a'+ci/26)) + string(rune('a'+ci%26))
			sCols = append(sCols, schemadiff.ColumnMeta{Name: cName, OrdinalPosition: ci + 1, DataType: "bigint", ColumnType: "bigint"})
			dCols = append(dCols, schemadiff.ColumnMeta{Name: cName, OrdinalPosition: ci + 1, DataType: "int", ColumnType: "int"})
			stgPols = append(stgPols, model.ResultDisclosurePolicy{TargetResourceID: 10, DatabaseName: "orders_stg", ObjectName: tName, ColumnName: cName, Mode: model.ResultDisclosureRawCopyAllowed})
			devPols = append(devPols, model.ResultDisclosurePolicy{TargetResourceID: 11, DatabaseName: "orders_dev", ObjectName: tName, ColumnName: cName, Mode: model.ResultDisclosureRawCopyAllowed})
		}
		srcTables = append(srcTables, schemadiff.TableMeta{Name: tName, Columns: sCols})
		dstTables = append(dstTables, schemadiff.TableMeta{Name: tName, Columns: dCols})
	}
	policies := &stubWave3DisclosurePolicyReader{policies: map[uint64][]model.ResultDisclosurePolicy{10: stgPols, 11: devPols}}
	svc := NewSchemaDiffService(newWave3TestAccessResolver([]model.QueryTarget{stgTarget, devTarget}, creds), &stubManagedDraftStore{}, &stubDiffAuditWriter{}, nil).
		WithDisclosurePolicyReader(policies)
	svc.snapshotFn = func(_ context.Context, bound BoundTargetAccess, database, _ string) (schemadiff.Snapshot, error) {
		if bound.Target.ResourceID == 10 {
			return schemadiff.Snapshot{Endpoint: schemadiff.Endpoint{TargetResourceID: 10, Engine: "mysql", Database: database}, Tables: srcTables}, nil
		}
		return schemadiff.Snapshot{Endpoint: schemadiff.Endpoint{TargetResourceID: 11, Engine: "mysql", Database: database}, Tables: dstTables}, nil
	}

	personalCtx := WithActorMFAState(WithPersonalMachineCaller(context.Background(), 7, 77), true, false)
	resp, err := svc.Compare(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg",
		TargetTargetID: 11, TargetDatabase: "orders_dev",
	})
	if err != nil {
		t.Fatalf("large personal Compare failed: %v", err)
	}
	if !resp.Truncated || resp.TruncationReason != "response_size_limit_exceeded_use_table_prefix" {
		t.Fatalf("expected truncated=true with size reason, got truncated=%v reason=%q", resp.Truncated, resp.TruncationReason)
	}
	if len(resp.TableDiffs) == 0 || len(resp.Statements) == 0 || len(resp.DiffSHA256) != 64 {
		t.Fatalf("expected non-empty bounded result and 64-hex digest, got tables=%d stmts=%d sha=%q", len(resp.TableDiffs), len(resp.Statements), resp.DiffSHA256)
	}
	if raw, mErr := json.Marshal(resp); mErr != nil || len(raw) > maxPersonalSchemaDiffBytes {
		t.Fatalf("marshaled size = %d (err=%v), want <= %d", len(raw), mErr, maxPersonalSchemaDiffBytes)
	}
	// P2 #8: truncated personal projection must clear compileEligible/suggestedExecutionMode on retained combinedAlter & statements.
	for _, td := range resp.TableDiffs {
		if td.CombinedAlter != nil && (td.CombinedAlter.CompileEligible || td.CombinedAlter.SuggestedExecutionMode != "") {
			t.Fatalf("truncated personal combinedAlter must clear compileEligible and suggestedExecutionMode: %+v", td.CombinedAlter)
		}
	}
	for _, st := range resp.Statements {
		if st.CompileEligible || st.SuggestedExecutionMode != "" {
			t.Fatalf("truncated personal statement must clear compileEligible and suggestedExecutionMode: %+v", st)
		}
	}

	// P2 #8: two different oversized scopes that truncate to the same retained prefix must produce distinct diffSha256 digests.
	prefixedResp, err := svc.Compare(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg",
		TargetTargetID: 11, TargetDatabase: "orders_dev",
		TablePrefix: "tbl_",
	})
	if err != nil {
		t.Fatalf("prefixed large personal Compare failed: %v", err)
	}
	if !prefixedResp.Truncated || prefixedResp.DiffSHA256 == resp.DiffSHA256 {
		t.Fatalf("different oversized scopes must not collide on bounded diffSha256 (a=%s b=%s)", resp.DiffSHA256, prefixedResp.DiffSHA256)
	}

	// Narrowing via tablePrefix returns exact single table without truncation.
	narrowResp, err := svc.Compare(personalCtx, AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg",
		TargetTargetID: 11, TargetDatabase: "orders_dev",
		TablePrefix: srcTables[0].Name,
	})
	if err != nil {
		t.Fatalf("narrowed Compare failed: %v", err)
	}
	if narrowResp.Truncated || len(narrowResp.TableDiffs) != 1 || narrowResp.TableDiffs[0].TableName != srcTables[0].Name {
		t.Fatalf("narrowed Compare unexpected: truncated=%v tables=%d", narrowResp.Truncated, len(narrowResp.TableDiffs))
	}
}

func TestV110Wave3Regression_DraftLengthBoundsMatchOpenAPI(t *testing.T) {
	base := model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 10, DatabaseName: "orders_stg", Engine: "mysql",
		Title: strings.Repeat("a", 240), Description: strings.Repeat("b", 8000),
		ChangeType: model.ChangeTypeDatabaseDDL, SQL: "ALTER TABLE orders ADD COLUMN x INT NULL",
	}
	rb := strings.Repeat("c", 4000)
	base.RollbackPlan = &rb
	if err := base.Validate(); err != nil {
		t.Fatalf("max-length draft should pass: %v", err)
	}
	overTitle := base
	overTitle.Title = strings.Repeat("a", 241)
	if err := overTitle.Validate(); err == nil {
		t.Fatal("241-char title should fail")
	}
	overDesc := base
	overDesc.Description = strings.Repeat("b", 8001)
	if err := overDesc.Validate(); err == nil {
		t.Fatal("8001-char description should fail")
	}
	overRB := strings.Repeat("c", 4001)
	overRBReq := base
	overRBReq.RollbackPlan = &overRB
	if err := overRBReq.Validate(); err == nil {
		t.Fatal("4001-char rollbackPlan should fail")
	}
}
