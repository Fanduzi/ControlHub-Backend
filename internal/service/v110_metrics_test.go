package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/dataclassification"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

func TestV110Wave4ServiceMetricsObservers(t *testing.T) {
	// 1. SchemaDiffService observer records succeeded, truncated, and denied outcomes.
	var diffCalls []string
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
	diffSvc := NewSchemaDiffService(newWave3TestAccessResolver([]model.QueryTarget{stgTarget, devTarget}, creds), &stubManagedDraftStore{}, &stubDiffAuditWriter{}, nil).
		WithMetricsObserver(func(fam, outcome string) {
			diffCalls = append(diffCalls, fam+":"+outcome)
		})
	diffSvc.snapshotFn = func(_ context.Context, bound BoundTargetAccess, database, _ string) (schemadiff.Snapshot, error) {
		return schemadiff.Snapshot{
			Endpoint: schemadiff.Endpoint{TargetResourceID: bound.Target.ResourceID, Engine: "mysql", Database: database},
			Tables:   []schemadiff.TableMeta{{Name: "orders", Columns: []schemadiff.ColumnMeta{{Name: "id", OrdinalPosition: 1, DataType: "bigint", ColumnType: "bigint"}}}},
		}, nil
	}
	if _, err := diffSvc.Compare(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg", TargetTargetID: 11, TargetDatabase: "orders_dev",
	}); err != nil {
		t.Fatalf("Compare failed: %v", err)
	}
	_, _ = diffSvc.Compare(context.Background(), AuthenticatedUser{ID: 9, Role: "viewer"}, model.SchemaDiffRequest{
		SourceTargetID: 10, SourceDatabase: "orders_stg", TargetTargetID: 11, TargetDatabase: "orders_dev",
	})
	if len(diffCalls) != 2 || diffCalls[0] != "mysql:succeeded" || diffCalls[1] != "unknown:denied" {
		t.Fatalf("diff observer calls = %v, want [mysql:succeeded unknown:denied]", diffCalls)
	}

	// 2. DisclosureDiscoveryService observer records scanned.
	var discCalls []string
	discStore := &stubDiscoveryStore{}
	discSvc := NewDisclosureDiscoveryService(newWave3TestAccessResolver([]model.QueryTarget{stgTarget}, creds), discStore, nil).
		WithMetricsObserver(func(eng, act string) {
			discCalls = append(discCalls, eng+":"+act)
		})
	discSvc.catalogFn = func(context.Context, BoundTargetAccess, string, string) ([]dataclassification.ColumnMetadata, bool, int, error) {
		return []dataclassification.ColumnMetadata{{TableName: "customers", ColumnName: "email", DataType: "varchar(128)"}}, false, 1, nil
	}
	if _, err := discSvc.Discover(context.Background(), AuthenticatedUser{ID: 1, Role: "admin"}, model.DisclosureDiscoveryRequest{
		TargetResourceID: 10, DatabaseName: "orders_stg",
	}); err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	if len(discCalls) != 1 || discCalls[0] != "mysql:scanned" {
		t.Fatalf("discovery observer calls = %v, want [mysql:scanned]", discCalls)
	}

	// 3. SQLRolloutService observer records created, paused, completed (on resume), and cancelled.
	var rolloutCalls []string
	rRepo := &stubRolloutMetricsRepo{}
	rSvc := NewSQLRolloutService(rRepo, nil, nil, nil).WithMetricsObserver(func(outcome string) {
		rolloutCalls = append(rolloutCalls, outcome)
	})
	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	if _, err := rSvc.CreateRun(context.Background(), editor, model.SQLRolloutCreateRequest{
		PipelineID: 1, Title: "Metrics Rollout", ChangeType: model.ChangeTypeDatabaseDDL, SQL: "ALTER TABLE t ADD COLUMN x INT NULL",
	}); err != nil {
		t.Fatalf("CreateRun failed: %v", err)
	}
	if _, err := rSvc.PauseRun(context.Background(), editor, 1, model.SQLRolloutPauseRequest{Reason: "check"}); err != nil {
		t.Fatalf("PauseRun failed: %v", err)
	}
	if _, err := rSvc.ResumeRun(context.Background(), editor, 1); err != nil {
		t.Fatalf("ResumeRun failed: %v", err)
	}
	if _, err := rSvc.CancelRun(context.Background(), editor, 1); err != nil {
		t.Fatalf("CancelRun failed: %v", err)
	}
	if got := strings.Join(rolloutCalls, ","); got != "created,paused,completed,cancelled" {
		t.Fatalf("rollout observer calls = %q, want created,paused,completed,cancelled", got)
	}
}

type stubRolloutMetricsRepo struct{}

func (*stubRolloutMetricsRepo) ListPipelines(context.Context, uint64) ([]model.SQLRolloutPipeline, error) {
	return nil, nil
}
func (*stubRolloutMetricsRepo) GetPipelineByID(context.Context, uint64) (*model.SQLRolloutPipeline, error) {
	return nil, ErrSQLRolloutPipelineNotFound
}
func (*stubRolloutMetricsRepo) CreatePipelineWithAudit(context.Context, AuthenticatedUser, model.SQLRolloutPipelineCreateRequest, time.Time) (model.SQLRolloutPipeline, error) {
	return model.SQLRolloutPipeline{}, nil
}
func (*stubRolloutMetricsRepo) UpdatePipelineWithAudit(context.Context, AuthenticatedUser, uint64, model.SQLRolloutPipelineUpdateRequest, time.Time) (model.SQLRolloutPipeline, error) {
	return model.SQLRolloutPipeline{}, nil
}
func (*stubRolloutMetricsRepo) DeletePipelineWithAudit(context.Context, AuthenticatedUser, uint64) error {
	return nil
}
func (*stubRolloutMetricsRepo) ListRuns(context.Context, string, uint64, int) ([]model.SQLRolloutRun, error) {
	return nil, nil
}
func (*stubRolloutMetricsRepo) GetRunDetail(context.Context, uint64) (*model.SQLRolloutRun, error) {
	return nil, ErrSQLRolloutRunNotFound
}
func (*stubRolloutMetricsRepo) CreateRunWithChildrenTx(context.Context, AuthenticatedUser, model.SQLRolloutCreateRequest, string, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1, Status: model.SQLRolloutStatusDraft}, nil
}
func (*stubRolloutMetricsRepo) SubmitStageTx(context.Context, AuthenticatedUser, uint64, uint32, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1}, nil
}
func (*stubRolloutMetricsRepo) ApproveStageTx(context.Context, AuthenticatedUser, uint64, uint32, model.SQLRolloutStageApproveRequest, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1}, nil
}
func (*stubRolloutMetricsRepo) PauseRunTx(context.Context, AuthenticatedUser, uint64, string, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1, Status: model.SQLRolloutStatusPaused}, nil
}
func (*stubRolloutMetricsRepo) ResumeRunTx(context.Context, AuthenticatedUser, uint64, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1, Status: model.SQLRolloutStatusCompleted}, nil
}
func (*stubRolloutMetricsRepo) CancelRunTx(context.Context, AuthenticatedUser, uint64, time.Time) (model.SQLRolloutRun, error) {
	return model.SQLRolloutRun{ID: 1, Status: model.SQLRolloutStatusCancelled}, nil
}
