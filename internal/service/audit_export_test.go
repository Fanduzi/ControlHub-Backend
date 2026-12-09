package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type stubExportAuditRepo struct {
	items           []model.AuditEvent
	total           int
	listErr         error
	recordErr       error
	lastQuery       model.AuditListQuery
	recordedActorID uint64
	recordedChanges []model.AuditChange
	recordCalls     int
}

func (r *stubExportAuditRepo) ListAuditEvents(_ context.Context, q model.AuditListQuery) ([]model.AuditEvent, int, error) {
	r.lastQuery = q
	if r.listErr != nil {
		return nil, 0, r.listErr
	}
	return r.items, r.total, nil
}

func (r *stubExportAuditRepo) ListByResourceID(uint64) ([]model.AuditEvent, error) {
	return nil, nil
}

func (r *stubExportAuditRepo) RecordAuditExport(_ context.Context, actorUserID uint64, changes []model.AuditChange) error {
	r.recordCalls++
	r.recordedActorID = actorUserID
	r.recordedChanges = changes
	return r.recordErr
}

func TestAuditServiceExport_DefaultsAndSelfAudit(t *testing.T) {
	actorID := uint64(42)
	targetID := uint64(9)
	repo := &stubExportAuditRepo{
		items: []model.AuditEvent{
			{
				ID:               101,
				ActorUserID:      &actorID,
				Actor:            &model.QueryExecutionActor{Kind: model.QueryExecutionActorUser, DisplayName: "Alice"},
				TargetResourceID: &targetID,
				EventType:        "resource.updated",
				Result:           "succeeded",
				CreatedAt:        time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC),
			},
		},
		total: 25,
	}
	fixedNow := time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
	svc := NewAuditService(repo).WithClock(func() time.Time { return fixedNow })

	res, err := svc.Export(context.Background(), 7, model.AuditExportQuery{
		EventTypes: []string{"resource.updated", "resource.updated"},
		Query:      "  alice  ",
	})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if res.Format != model.AuditExportFormatCSV {
		t.Fatalf("format = %q, want csv", res.Format)
	}
	if res.Limit != model.DefaultAuditExportLimit {
		t.Fatalf("limit = %d, want %d", res.Limit, model.DefaultAuditExportLimit)
	}
	if !res.Truncated || res.ExportedCount != 1 || res.TotalMatched != 25 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if !res.ExportedAt.Equal(fixedNow) {
		t.Fatalf("exportedAt = %v, want %v", res.ExportedAt, fixedNow)
	}
	if repo.lastQuery.Page != 1 || repo.lastQuery.PageSize != model.DefaultAuditExportLimit {
		t.Fatalf("list query paging = %d/%d, want 1/%d", repo.lastQuery.Page, repo.lastQuery.PageSize, model.DefaultAuditExportLimit)
	}
	if repo.recordCalls != 1 || repo.recordedActorID != 7 {
		t.Fatalf("recordCalls=%d actor=%d, want 1/7", repo.recordCalls, repo.recordedActorID)
	}
	if len(repo.recordedChanges) < 5 {
		t.Fatalf("expected structured audit.exported metadata, got %+v", repo.recordedChanges)
	}
}

func TestAuditServiceExport_ValidationAndFailClosedAudit(t *testing.T) {
	repo := &stubExportAuditRepo{recordErr: errors.New("db write blocked")}
	svc := NewAuditService(repo)

	if _, err := svc.Export(context.Background(), 0, model.AuditExportQuery{}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("zero actor err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Export(context.Background(), 1, model.AuditExportQuery{Format: "xml"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("bad format err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Export(context.Background(), 1, model.AuditExportQuery{Limit: model.MaxAuditExportLimit + 1}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("over-cap limit err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.Export(context.Background(), 1, model.AuditExportQuery{Limit: -1}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("negative limit err = %v, want ErrValidationFailed", err)
	}
	if res, err := svc.Export(context.Background(), 1, model.AuditExportQuery{Format: model.AuditExportFormatJSON, Limit: 10}); err == nil || res != nil {
		t.Fatalf("expected fail-closed error when RecordAuditExport fails, got res=%+v err=%v", res, err)
	}
}

func TestRenderAuditExportCSV_FormulaNeutralizationAndRFC4180(t *testing.T) {
	actorID := uint64(5)
	items := []model.AuditEvent{
		{
			ID:          1,
			ActorUserID: &actorID,
			Actor:       &model.QueryExecutionActor{Kind: model.QueryExecutionActorUser, DisplayName: `=CMD|' /C calc'!A0`},
			EventType:   `+evil,event`,
			Result:      `  -1+1`,
			Changes: []model.AuditChange{
				{Field: "name", Operation: model.AuditChangeUpdate, Before: "@SUM(A1)", After: "safe"},
			},
			CreatedAt: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		},
		{
			ID:        2,
			EventType: "auth.login",
			Result:    "rejected",
			CreatedAt: time.Date(2026, 12, 10, 0, 1, 0, 0, time.UTC),
		},
	}

	raw, err := RenderAuditExportCSV(items)
	if err != nil {
		t.Fatalf("RenderAuditExportCSV: %v", err)
	}
	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatalf("parse generated CSV: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3 (header + 2 events)", len(rows))
	}
	if rows[0][0] != "id" || rows[0][8] != "changes_json" {
		t.Fatalf("unexpected header: %+v", rows[0])
	}
	// Formula cells must be neutralized with leading single quote.
	if !strings.HasPrefix(rows[1][2], "'+evil,event") {
		t.Fatalf("event_type not neutralized: %q", rows[1][2])
	}
	if !strings.HasPrefix(rows[1][3], "'  -1+1") {
		t.Fatalf("leading-space formula not neutralized: %q", rows[1][3])
	}
	if !strings.HasPrefix(rows[1][6], "'=CMD") {
		t.Fatalf("actor_name not neutralized: %q", rows[1][6])
	}
	// Normal cells stay untouched.
	if rows[2][0] != "2" || rows[2][2] != "auth.login" || rows[2][4] != "anonymous" || rows[2][5] != "" {
		t.Fatalf("unexpected normal row: %+v", rows[2])
	}
}
