package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
)

type fakeBulkDisclosureWriter struct {
	fakeDisclosureWriter
	bulkCalled bool
	lastActor  uint64
	lastReq    model.ResultDisclosurePolicyBulkRequest
	upserted   int
	deleted    int
	bulkErr    error
}

func (f *fakeBulkDisclosureWriter) BulkUpsertWithAudit(_ context.Context, actorUserID uint64, req model.ResultDisclosurePolicyBulkRequest) (int, int, error) {
	f.bulkCalled = true
	f.lastActor = actorUserID
	f.lastReq = req
	if f.bulkErr != nil {
		return 0, 0, f.bulkErr
	}
	upserted, deleted := 0, 0
	for _, it := range req.Items {
		if it.Mode == model.ResultDisclosureBlocked {
			deleted++
		} else {
			upserted++
		}
	}
	return upserted, deleted, nil
}

func TestQueryDisclosureService_BulkUpsertValidationAndExecution(t *testing.T) {
	t.Parallel()

	targets := &fakeTargetRepo{
		targets: []model.QueryTarget{
			{ResourceID: 10, ConnectionContext: model.QueryTargetConnectionContext{Engine: "mysql"}},
			{ResourceID: 20, ConnectionContext: model.QueryTargetConnectionContext{Engine: "postgresql"}},
		},
	}
	writer := &fakeBulkDisclosureWriter{}
	svc := NewQueryDisclosureService(&fakeDisclosureReader{}, writer, &fakeSchemaInspector{}, targets)

	// Empty items rejected.
	if _, err := svc.BulkUpsertPoliciesWithAudit(context.Background(), 1, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: 10, DatabaseName: "appdb", Items: nil,
	}); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("empty items err = %v, want ErrQueryValidationFailed", err)
	}

	// Duplicate items (case-insensitive for MySQL) rejected.
	if _, err := svc.BulkUpsertPoliciesWithAudit(context.Background(), 1, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: 10, DatabaseName: "appdb",
		Items: []model.ResultDisclosurePolicyBulkItem{
			{ObjectName: "users", ColumnName: "Email", Mode: model.ResultDisclosureRawCopyAllowed},
			{ObjectName: "users", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy},
		},
	}); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("mysql duplicate err = %v, want ErrQueryValidationFailed", err)
	}

	// PG requires explicit schemaName; MySQL forbids schemaName.
	if _, err := svc.BulkUpsertPoliciesWithAudit(context.Background(), 1, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: 20, DatabaseName: "pgdb",
		Items: []model.ResultDisclosurePolicyBulkItem{
			{ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		},
	}); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("pg missing schema err = %v, want ErrQueryValidationFailed", err)
	}
	if _, err := svc.BulkUpsertPoliciesWithAudit(context.Background(), 1, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: 10, DatabaseName: "appdb", SchemaName: "public",
		Items: []model.ResultDisclosurePolicyBulkItem{
			{ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		},
	}); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("mysql non-empty schema err = %v, want ErrQueryValidationFailed", err)
	}

	// Valid MySQL mixed upsert + blocked delete.
	resp, err := svc.BulkUpsertPoliciesWithAudit(context.Background(), 42, model.ResultDisclosurePolicyBulkRequest{
		TargetResourceID: 10, DatabaseName: "appdb",
		Items: []model.ResultDisclosurePolicyBulkItem{
			{ObjectName: "users", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
			{ObjectName: "users", ColumnName: "phone", Mode: model.ResultDisclosureMaskedNoCopy},
			{ObjectName: "users", ColumnName: "id_card_no", Mode: model.ResultDisclosureBlocked},
		},
	})
	if err != nil {
		t.Fatalf("BulkUpsertPoliciesWithAudit err = %v", err)
	}
	if !writer.bulkCalled || writer.lastActor != 42 || resp.Upserted != 2 || resp.Deleted != 1 || resp.Total != 3 {
		t.Fatalf("unexpected bulk result: called=%v actor=%d resp=%+v", writer.bulkCalled, writer.lastActor, resp)
	}
}

type captureChangeCreateRepo struct {
	ChangeRequestRepository
	lastReq model.ChangeRequestCreateRequest
}

func (c *captureChangeCreateRepo) CreateChangeRequestWithAudit(_ context.Context, _ AuthenticatedUser, req model.ChangeRequestCreateRequest, now time.Time) (model.ChangeRequest, error) {
	c.lastReq = req
	return model.ChangeRequest{
		ID:            1,
		ChangeKey:     "CHG-000001",
		Title:         req.Title,
		Description:   req.Description,
		ChangeType:    req.ChangeType,
		ExecutionKind: req.ExecutionKind,
		RiskLevel:     req.RiskLevel,
		Status:        model.ChangeStatusDraft,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, nil
}

func TestChangeRequestService_CreateExecutionKindValidation(t *testing.T) {
	t.Parallel()

	repo := &captureChangeCreateRepo{}
	svc := NewChangeRequestService(repo, nil)
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Omitted executionKind defaults to manual.
	cr, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
		Title: "Deploy app", Description: "Roll out v2", ChangeType: model.ChangeTypeDeployment, RiskLevel: model.ChangeRiskLow,
	})
	if err != nil {
		t.Fatalf("default manual create err: %v", err)
	}
	if cr.ExecutionKind != model.ChangeExecutionKindManual || repo.lastReq.ExecutionKind != model.ChangeExecutionKindManual {
		t.Fatalf("executionKind = %q, want manual", cr.ExecutionKind)
	}

	// managed_sql allowed for database_dml and database_ddl.
	for _, ct := range []string{model.ChangeTypeDatabaseDML, model.ChangeTypeDatabaseDDL} {
		cr, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
			Title: "SQL change", Description: "Run governed SQL", ChangeType: ct,
			ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: model.ChangeRiskMedium,
		})
		if err != nil {
			t.Fatalf("managed_sql for %s err: %v", ct, err)
		}
		if cr.ExecutionKind != model.ChangeExecutionKindManagedSQL {
			t.Fatalf("executionKind = %q, want managed_sql", cr.ExecutionKind)
		}
	}

	// managed_sql rejected for non-SQL change types.
	if _, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
		Title: "Deploy app", Description: "Roll out v2", ChangeType: model.ChangeTypeDeployment,
		ExecutionKind: model.ChangeExecutionKindManagedSQL, RiskLevel: model.ChangeRiskLow,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("managed_sql + deployment err = %v, want ErrValidationFailed", err)
	}

	// Unknown executionKind rejected.
	if _, err := svc.Create(context.Background(), editor, model.ChangeRequestCreateRequest{
		Title: "Bad kind", Description: "Desc", ChangeType: model.ChangeTypeDatabaseDML,
		ExecutionKind: "auto_magic", RiskLevel: model.ChangeRiskLow,
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid executionKind err = %v, want ErrValidationFailed", err)
	}
}

func TestDBExecCredentialService_ListScopedCredentialsRBACAndFiltering(t *testing.T) {
	t.Parallel()

	repo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			1: {DBExecCredential: model.DBExecCredential{ID: 1, Name: "mysql-enabled", ResourceID: 10, ResourceName: "orders-db", Engine: "mysql", AllowedDatabases: []string{"appdb"}, AllowedModes: []string{"dml_single_tx"}, MaxDMLRowsPerChange: 1000, Enabled: true}},
			2: {DBExecCredential: model.DBExecCredential{ID: 2, Name: "mysql-disabled", ResourceID: 10, ResourceName: "orders-db", Engine: "mysql", Enabled: false}},
			3: {DBExecCredential: model.DBExecCredential{ID: 3, Name: "pg-enabled", ResourceID: 20, ResourceName: "billing-db", Engine: "postgresql", AllowedDatabases: []string{"billing"}, AllowedModes: []string{"dml_batched"}, MaxDMLRowsPerChange: 5000, Enabled: true}},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			10: {ResourceID: 10, Archived: false},
			20: {ResourceID: 20, Archived: false},
		},
	}
	svc := NewDBExecCredentialService(repo, nil, config.SQLExecConfig{}, nil)

	// Viewer rejected.
	if _, err := svc.ListScopedCredentials(context.Background(), AuthenticatedUser{ID: 3, Role: "viewer"}, nil); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer err = %v, want ErrQueryCredentialForbidden", err)
	}

	// resourceId=0 rejected.
	zero := uint64(0)
	if _, err := svc.ListScopedCredentials(context.Background(), AuthenticatedUser{ID: 2, Role: "editor"}, &zero); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("resourceId=0 err = %v, want ErrValidationFailed", err)
	}

	// Editor sees enabled items filtered by resourceId.
	rid := uint64(10)
	resp, err := svc.ListScopedCredentials(context.Background(), AuthenticatedUser{ID: 2, Role: "editor"}, &rid)
	if err != nil {
		t.Fatalf("editor ListScopedCredentials err: %v", err)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != 1 || !strings.EqualFold(resp.Items[0].Name, "mysql-enabled") {
		t.Fatalf("unexpected scoped items: %+v", resp.Items)
	}
}
