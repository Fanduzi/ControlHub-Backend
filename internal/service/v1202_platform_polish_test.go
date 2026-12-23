package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

type stubV1202ChangeRepo struct {
	createdReq      model.ChangeRequestCreateRequest
	createdPrecheck *AttachSQLPrecheckInput
	patchedReq      model.ChangeRequestPatchRequest
	withdrawnID     uint64
	submitErr       error
}

func (r *stubV1202ChangeRepo) ListChangeRequests(context.Context, model.ChangeRequestListQuery) ([]model.ChangeRequest, int, error) {
	return nil, 0, nil
}
func (r *stubV1202ChangeRepo) GetChangeRequestByID(context.Context, uint64) (*model.ChangeRequest, error) {
	return &model.ChangeRequest{ID: 1, Status: model.ChangeStatusDraft}, nil
}
func (r *stubV1202ChangeRepo) CreateChangeRequestWithAudit(_ context.Context, _ AuthenticatedUser, req model.ChangeRequestCreateRequest, _ time.Time) (model.ChangeRequest, error) {
	r.createdReq = req
	return model.ChangeRequest{ID: 10, Title: req.Title, ChangeType: req.ChangeType, Status: model.ChangeStatusDraft}, nil
}
func (r *stubV1202ChangeRepo) CreateChangeRequestWithPrecheckAndAudit(_ context.Context, _ AuthenticatedUser, req model.ChangeRequestCreateRequest, precheck *AttachSQLPrecheckInput, _ time.Time) (model.ChangeRequest, error) {
	r.createdReq = req
	r.createdPrecheck = precheck
	var summary *model.ChangeSQLPrecheckSummary
	if precheck != nil {
		summary = &model.ChangeSQLPrecheckSummary{
			ID:        501,
			Engine:    precheck.Engine,
			SQLSHA256: precheck.SQLSHA256,
			SQLText:   precheck.SQLText,
		}
	}
	return model.ChangeRequest{
		ID:                11,
		Title:             req.Title,
		ChangeType:        req.ChangeType,
		Status:            model.ChangeStatusDraft,
		LatestSQLPrecheck: summary,
	}, nil
}
func (r *stubV1202ChangeRepo) PatchChangeRequestWithAudit(_ context.Context, _ AuthenticatedUser, id uint64, req model.ChangeRequestPatchRequest, _ time.Time) (model.ChangeRequest, error) {
	r.patchedReq = req
	return model.ChangeRequest{ID: id, Status: model.ChangeStatusDraft}, nil
}
func (r *stubV1202ChangeRepo) SubmitChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, time.Time) (model.ChangeRequest, error) {
	if r.submitErr != nil {
		return model.ChangeRequest{}, r.submitErr
	}
	return model.ChangeRequest{ID: 1, Status: model.ChangeStatusPendingApproval}, nil
}
func (r *stubV1202ChangeRepo) WithdrawChangeRequestWithAudit(_ context.Context, _ AuthenticatedUser, id uint64, _ time.Time) (model.ChangeRequest, error) {
	r.withdrawnID = id
	return model.ChangeRequest{ID: id, Status: model.ChangeStatusDraft}, nil
}
func (r *stubV1202ChangeRepo) ApproveChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, time.Duration, model.ChangeRequestApproveRequest, time.Time) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, nil
}
func (r *stubV1202ChangeRepo) RejectChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, string, time.Time) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, nil
}
func (r *stubV1202ChangeRepo) StartChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, model.ChangeRequestStartRequest) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, nil
}
func (r *stubV1202ChangeRepo) CompleteChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, string, string, time.Time) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, nil
}
func (r *stubV1202ChangeRepo) CancelChangeRequestWithAudit(context.Context, AuthenticatedUser, uint64, string, time.Time) (model.ChangeRequest, error) {
	return model.ChangeRequest{}, nil
}

type stubV1202PrecheckPreparer struct {
	called         bool
	parentResID    *uint64
	explicitTarget bool
	req            model.ChangeSQLPrecheckCreateRequest
}

func (p *stubV1202PrecheckPreparer) PrepareInitialPrecheck(
	_ context.Context,
	_ AuthenticatedUser,
	_, _, parentResourceID *uint64,
	req model.ChangeSQLPrecheckCreateRequest,
	explicitTarget bool,
) (AttachSQLPrecheckInput, error) {
	p.called = true
	p.parentResID = parentResourceID
	p.explicitTarget = explicitTarget
	p.req = req
	return AttachSQLPrecheckInput{
		Engine:    req.Engine,
		SQLText:   req.SQL,
		SQLSHA256: strings.Repeat("a", 64),
	}, nil
}

func TestV1202ChangeRequestService_AtomicSQLPrecheckPatchAndWithdraw(t *testing.T) {
	repo := &stubV1202ChangeRepo{}
	prep := &stubV1202PrecheckPreparer{}
	svc := NewChangeRequestService(repo, nil).WithSQLPrecheckPreparer(prep)
	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	resID := uint64(42)

	// 1. sqlPrecheck rejected on non-SQL change types.
	_, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
		Title:       "Config tweak",
		Description: "desc",
		ChangeType:  model.ChangeTypeConfig,
		RiskLevel:   model.ChangeRiskLow,
		SQLPrecheck: &model.ChangeSQLPrecheckCreateRequest{
			Engine: "mysql",
			SQL:    "ALTER TABLE orders ADD COLUMN note VARCHAR(32) NULL",
		},
	})
	if !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Create config with sqlPrecheck err = %v, want ErrValidationFailed", err)
	}
	if prep.called {
		t.Fatal("preparer must not run for invalid changeType")
	}

	// 2. Atomic Create with sqlPrecheck inherits parent resourceId when targetResourceId omitted.
	dbName := "shop_demo"
	created, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
		Title:       "Add discount column",
		Description: "desc",
		ChangeType:  model.ChangeTypeDatabaseDDL,
		RiskLevel:   model.ChangeRiskMedium,
		ResourceID:  &resID,
		SQLPrecheck: &model.ChangeSQLPrecheckCreateRequest{
			Engine:   "tidb",
			SQL:      "ALTER TABLE orders ADD COLUMN discount_cents BIGINT NOT NULL DEFAULT 0",
			Database: &dbName,
		},
	})
	if err != nil {
		t.Fatalf("Create DDL with sqlPrecheck failed: %v", err)
	}
	if !prep.called || prep.explicitTarget || prep.req.TargetResourceID == nil || *prep.req.TargetResourceID != 42 {
		t.Fatalf("unexpected preparer call: called=%v explicit=%v target=%v", prep.called, prep.explicitTarget, prep.req.TargetResourceID)
	}
	if created.LatestSQLPrecheck == nil || created.LatestSQLPrecheck.Engine != "tidb" {
		t.Fatalf("expected LatestSQLPrecheck hydrated with tidb, got %+v", created.LatestSQLPrecheck)
	}

	// 3. Draft Patch validates executionKind and resourceId / clearResourceId conflicts.
	badKind := "invalid_kind"
	if _, err := svc.Patch(context.Background(), editor, 11, model.ChangeRequestPatchRequest{ExecutionKind: &badKind}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Patch bad executionKind err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Patch(context.Background(), editor, 11, model.ChangeRequestPatchRequest{ResourceID: &resID, ClearResourceID: true}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("Patch resourceId + clearResourceId err = %v, want ErrValidationFailed", err)
	}
	managedKind := model.ChangeExecutionKindManagedSQL
	if _, err := svc.Patch(context.Background(), editor, 11, model.ChangeRequestPatchRequest{ExecutionKind: &managedKind, ResourceID: &resID}); err != nil {
		t.Fatalf("Patch valid draft executionKind + resourceId failed: %v", err)
	}

	// 4. Withdraw transitions pending_approval -> draft via repo.
	withdrawn, err := svc.Withdraw(context.Background(), editor, 11)
	if err != nil {
		t.Fatalf("Withdraw failed: %v", err)
	}
	if repo.withdrawnID != 11 || withdrawn.Status != model.ChangeStatusDraft {
		t.Fatalf("Withdraw = (%d, %s), want (11, draft)", repo.withdrawnID, withdrawn.Status)
	}
}

type stubV1202PolicyResolver struct {
	envSeen []uint64
	policy  sqllint.EffectivePolicy
}

func (r *stubV1202PolicyResolver) ResolveEffectivePolicy(_ context.Context, envID uint64) (sqllint.EffectivePolicy, error) {
	r.envSeen = append(r.envSeen, envID)
	return r.policy, nil
}

func TestV1202SQLAuditPolicyResolverWiredInMCPAndGitOps(t *testing.T) {
	// Custom policy disables DDL_LOCK_RISK so ALTER TABLE without ALGORITHM/LOCK produces 0 warnings.
	customPolicy := sqllint.BuildEffectivePolicy(nil, []sqllint.RuleOverride{
		{RuleCode: sqllint.RuleDDLLockRisk, Enabled: false},
	})

	// 1. MCPGovernanceService honors SQLAuditRulePolicyResolver scoped to target.EnvironmentID.
	policyResolver := &stubV1202PolicyResolver{policy: customPolicy}
	stgTarget := model.QueryTarget{
		ResourceID: 10, ResourceName: "orders-stg", DisplayName: "Orders Staging", ResourceType: model.ResourceTypeDatabaseInstance,
		EnvironmentID:     99,
		EnvironmentTier:   model.EnvironmentTierStaging,
		ConnectionContext: model.QueryTargetConnectionContext{Environment: "Staging", Engine: "mysql", Host: "127.0.0.1", Port: 3306},
	}
	resolver := newWave3TestAccessResolver([]model.QueryTarget{stgTarget}, nil)
	draftStore := &stubManagedDraftStore{}
	mcpSvc := NewMCPGovernanceService(resolver, draftStore, &stubWave3DisclosurePolicyReader{}, nil).
		WithSQLAuditRuleService(policyResolver)

	_, err := mcpSvc.CreateSQLDraft(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, model.ChangeSQLDraftCreateRequest{
		TargetResourceID: 10,
		DatabaseName:     "orders_stg",
		Engine:           "mysql",
		Title:            "Policy-aware ALTER",
		ChangeType:       model.ChangeTypeDatabaseDDL,
		SQL:              "ALTER TABLE orders ADD INDEX idx_note (note)",
	})
	if err != nil {
		t.Fatalf("MCP CreateSQLDraft failed: %v", err)
	}
	if len(policyResolver.envSeen) != 1 || policyResolver.envSeen[0] != 99 {
		t.Fatalf("MCP policy envSeen = %v, want [99]", policyResolver.envSeen)
	}
	if string(draftStore.last.Precheck.FindingsJSON) != "[]" {
		t.Fatalf("expected empty findings when DDL_LOCK_RISK disabled via policy, got %s", string(draftStore.last.Precheck.FindingsJSON))
	}

	// 2. GitOpsSQLService honors SQLAuditRulePolicyResolver (global envID=0) AND preserves findings array.
	gitPolicyResolver := &stubV1202PolicyResolver{policy: sqllint.DefaultEffectivePolicy()}
	kr, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789ABCDEF"), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	const (
		intKey = "chgo_v1202_unit_key"
		secret = "chgo_sec_v1202_unit_secret_0123456789"
	)
	ct, _, err := kr.Encrypt(GitOpsSQLSecretAAD(intKey), secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	repo := &fakeGitOpsRepo{
		rec: &model.GitOpsSQLIntegrationRecord{
			GitOpsSQLIntegration: model.GitOpsSQLIntegration{
				ID:             1,
				IntegrationKey: intKey,
				Provider:       model.GitOpsSQLProviderGitHubActions,
				RepoFullName:   "acme/orders-sql",
				SQLPathPrefix:  "migrations/",
				DefaultTeamID:  1,
				Enabled:        true,
			},
			SecretCiphertext: ct,
		},
	}
	gitSvc := NewGitOpsSQLService(repo, nil, kr, nil, fixedTestClock{now: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)}).
		WithSQLAuditRuleService(gitPolicyResolver)
	body := []byte(`{"repoFullName":"acme/orders-sql","branch":"main","commitSha":"0123456789abcdef0123456789abcdef01234567","filePath":"migrations/001_add_col.sql","sqlDialect":"mysql","sql":"ALTER TABLE orders ADD INDEX idx_status (status)"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	rev, err := gitSvc.ProcessWebhook(context.Background(), "127.0.0.1", intKey, GitOpsSQLWebhookHeaders{
		DeliveryID:      "del-v1202-1",
		GitHubSignature: sig,
	}, body)
	if err != nil {
		t.Fatalf("GitOps ProcessWebhook failed: %v", err)
	}
	if len(gitPolicyResolver.envSeen) != 1 || gitPolicyResolver.envSeen[0] != 0 {
		t.Fatalf("GitOps policy envSeen = %v, want [0]", gitPolicyResolver.envSeen)
	}
	if len(rev.LintSummary.Findings) == 0 || rev.LintSummary.Findings[0].RuleCode != sqllint.RuleDDLLockRisk {
		t.Fatalf("expected GitOps LintSummary.Findings populated with %s, got %+v", sqllint.RuleDDLLockRisk, rev.LintSummary.Findings)
	}
}

func TestV1202QueryAccessRequest_RevealEngineGuardGetAndProductionMFA(t *testing.T) {
	clock := &fakeQueryAccessClock{now: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	store := newFakeRevealAccessStore()
	store.targets[25] = struct{ displayName, engine string }{displayName: "Ledger TiDB", engine: "tidb"}
	store.targets[26] = struct{ displayName, engine string }{displayName: "Cache Redis", engine: "redis"}
	stg := model.EnvironmentTierStaging
	store.tiers[25] = &stg
	store.tiers[26] = &stg

	policies := &fakeRevealPolicyReader{
		policies: map[DisclosurePolicyScope]model.ResultDisclosurePolicy{
			{Database: "telemetry_demo", Schema: "", Object: "http_events", Column: "caller_email"}: {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "orders", Schema: "", Object: "customers", Column: "email"}:                  {Mode: model.ResultDisclosureMaskedNoCopy},
			{Database: "ledger", Schema: "", Object: "accounts", Column: "owner_email"}:             {Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}
	svc := NewQueryAccessRequestService(store, &fakeQueryAccessAuditWriter{}, clock).WithDisclosurePolicyReader(policies)

	editor := AuthenticatedUser{ID: 7, Role: "editor", Email: "editor@example.com"}
	otherEditor := AuthenticatedUser{ID: 11, Role: "viewer", Email: "viewer@example.com"}
	admin := AuthenticatedUser{ID: 1, Role: "admin", Email: "admin1@example.com"}

	// 1. Reject disclosure_reveal on ClickHouse (22) and Redis (26).
	for _, targetID := range []uint64{22, 26} {
		_, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
			Kind:                     model.QueryAccessRequestKindDisclosureReveal,
			TargetResourceID:         targetID,
			DatabaseName:             "telemetry_demo",
			ObjectName:               "http_events",
			ColumnName:               "caller_email",
			Reason:                   "Should be rejected for unsupported engine",
			RequestedDurationMinutes: 30,
		})
		if !errors.Is(err, ErrValidationFailed) || !strings.Contains(err.Error(), "MySQL, TiDB, and PostgreSQL") {
			t.Fatalf("target %d disclosure_reveal err = %v, want ErrValidationFailed mentioning MySQL, TiDB, and PostgreSQL", targetID, err)
		}
	}

	// 2. Allow disclosure_reveal on TiDB (25) and MySQL Prod (23).
	tidbReq, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         25,
		DatabaseName:             "ledger",
		ObjectName:               "accounts",
		ColumnName:               "owner_email",
		Reason:                   "TiDB reveal check",
		RequestedDurationMinutes: 15,
	})
	if err != nil {
		t.Fatalf("TiDB disclosure_reveal submit failed: %v", err)
	}

	prodReq, err := svc.Submit(context.Background(), editor, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Prod MySQL reveal check",
		RequestedDurationMinutes: 30,
	})
	if err != nil {
		t.Fatalf("MySQL prod disclosure_reveal submit failed: %v", err)
	}

	// 3. Get scoping: owner sees own, foreign non-admin gets 404, admin sees any.
	gotOwn, err := svc.Get(context.Background(), editor, tidbReq.ID)
	if err != nil || gotOwn.ID != tidbReq.ID || gotOwn.EffectiveStatus != model.QueryAccessRequestEffectiveStatusPending {
		t.Fatalf("owner Get = (%+v, %v)", gotOwn, err)
	}
	if _, err := svc.Get(context.Background(), otherEditor, tidbReq.ID); !errors.Is(err, ErrQueryAccessRequestNotFound) {
		t.Fatalf("foreign editor Get err = %v, want ErrQueryAccessRequestNotFound", err)
	}
	gotAdmin, err := svc.Get(context.Background(), admin, prodReq.ID)
	if err != nil || gotAdmin.ID != prodReq.ID {
		t.Fatalf("admin Get = (%+v, %v)", gotAdmin, err)
	}

	// 4. Reject and Revoke enforce RequireMFAForProductionTier consistently with Approve.
	unEnrolledProdCtx := WithActorMFAState(context.Background(), false, true)
	enrolledProdCtx := WithActorMFAState(context.Background(), true, true)

	if _, err := svc.Reject(unEnrolledProdCtx, admin, prodReq.ID, model.QueryAccessRequestRejectInput{DecisionNote: "deny"}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("Reject prod without MFA err = %v, want ErrMFAEnrollmentRequired", err)
	}
	// Approve with enrolled MFA succeeds.
	if _, err := svc.Approve(enrolledProdCtx, admin, prodReq.ID, model.QueryAccessRequestApproveInput{DecisionNote: "approved"}); err != nil {
		t.Fatalf("Approve prod with MFA failed: %v", err)
	}
	// Revoke without enrolled MFA must fail closed with ErrMFAEnrollmentRequired.
	if _, err := svc.Revoke(unEnrolledProdCtx, admin, prodReq.ID, model.QueryAccessRequestRevokeInput{DecisionNote: "revoke"}); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("Revoke prod without MFA err = %v, want ErrMFAEnrollmentRequired", err)
	}
	// Revoke with enrolled MFA succeeds.
	if _, err := svc.Revoke(enrolledProdCtx, admin, prodReq.ID, model.QueryAccessRequestRevokeInput{DecisionNote: "revoked"}); err != nil {
		t.Fatalf("Revoke prod with MFA failed: %v", err)
	}
}

func TestV1202ClickHouseSQLGuardActionableReasons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sql        string
		wantSubstr string
	}{
		{"select_star", "SELECT * FROM http_events LIMIT 10", "SELECT * is forbidden"},
		{"disallowed_function_version", "SELECT version() FROM http_events LIMIT 1", "function version() is not allowed"},
		{"db_qualified_table", "SELECT route FROM telemetry_demo.http_events LIMIT 5", "omit database prefix"},
		{"offset_in_sql", "SELECT route FROM http_events LIMIT 5 OFFSET 10", "OFFSET is not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseCHSelect(tc.sql)
			if !errors.Is(err, ErrQueryValidationFailed) {
				t.Fatalf("%q: err = %v, want ErrQueryValidationFailed", tc.sql, err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("%q: err = %q, want substring %q", tc.sql, err.Error(), tc.wantSubstr)
			}
		})
	}

	// Unapproved table returns ErrQueryNotAllowed with actionable table hint.
	approval := chApproval{
		generation: "gen-1",
		Database:   "telemetry_demo",
		Tables: map[string]struct {
			UUID              string
			Columns           []string
			DailyCountColumns []string
			Worksheet         bool
		}{
			"http_events": {Worksheet: true},
		},
	}
	catalog := chCatalog{
		types: map[string]map[string]string{"http_events": {"route": "String"}},
		modes: map[string]map[string]model.ResultDisclosureMode{"http_events": {"route": model.ResultDisclosureRawCopyAllowed}},
	}
	_, err := compileCHWorksheet(approval, catalog, "gen-1", "SELECT route FROM other_table LIMIT 5", 10, nil, nil)
	if !errors.Is(err, ErrQueryNotAllowed) || !strings.Contains(err.Error(), "not approved") {
		t.Fatalf("unapproved table err = %v, want ErrQueryNotAllowed with actionable hint", err)
	}
}

func TestV1202TopologyNodeRole_StandalonePrimaryNotMisclassifiedAsReplica(t *testing.T) {
	primaryDB := &model.Resource{
		ID:             10,
		ResourceType:   model.ResourceTypeDatabaseInstance,
		ProfileSummary: &model.ProfileSummary{Role: "primary"},
	}
	unlabeledStandaloneDB := &model.Resource{
		ID:           11,
		ResourceType: model.ResourceTypeDatabaseInstance,
	}
	explicitReplicaDB := &model.Resource{
		ID:             12,
		ResourceType:   model.ResourceTypeDatabaseInstance,
		ProfileSummary: &model.ProfileSummary{Role: "replica"},
	}
	labelStandbyDB := &model.Resource{
		ID:           13,
		ResourceType: model.ResourceTypeDatabaseInstance,
		Labels:       map[string]string{"role": "standby"},
	}

	// With zero replicates_to edges, primary/standalone DBs MUST be primary, while explicit replica/standby stays replica.
	if got := classifyNodeRole(primaryDB, nil); got != model.TopologyRolePrimary {
		t.Fatalf("standalone primaryDB role = %q, want %q", got, model.TopologyRolePrimary)
	}
	if got := classifyNodeRole(unlabeledStandaloneDB, nil); got != model.TopologyRolePrimary {
		t.Fatalf("unlabeled standalone DB role = %q, want %q", got, model.TopologyRolePrimary)
	}
	if got := classifyNodeRole(explicitReplicaDB, nil); got != model.TopologyRoleReplica {
		t.Fatalf("explicit replica DB role = %q, want %q", got, model.TopologyRoleReplica)
	}
	if got := classifyNodeRole(labelStandbyDB, nil); got != model.TopologyRoleReplica {
		t.Fatalf("label standby DB role = %q, want %q", got, model.TopologyRoleReplica)
	}

	// With replicates_to chain (10 -> 11 -> 12), graph topology still classifies primary / replica_intermediate / replica.
	edges := map[uint64]model.ResourceRelation{
		1: {ID: 1, FromResourceID: 10, ToResourceID: 11, RelationType: model.RelationTypeReplicatesTo},
		2: {ID: 2, FromResourceID: 11, ToResourceID: 12, RelationType: model.RelationTypeReplicatesTo},
	}
	if got := classifyNodeRole(primaryDB, edges); got != model.TopologyRolePrimary {
		t.Fatalf("chain head role = %q, want primary", got)
	}
	if got := classifyNodeRole(unlabeledStandaloneDB, edges); got != model.TopologyRoleReplicaIntermediate {
		t.Fatalf("chain middle role = %q, want replica_intermediate", got)
	}
	if got := classifyNodeRole(explicitReplicaDB, edges); got != model.TopologyRoleReplica {
		t.Fatalf("chain leaf role = %q, want replica", got)
	}
}
