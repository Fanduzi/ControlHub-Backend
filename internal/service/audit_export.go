package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// AuditExportRecorder persists a self-auditing audit.exported event whenever an
// admin exports audit events. Repositories that implement this interface force
// Export to fail closed if the audit event cannot be written.
type AuditExportRecorder interface {
	RecordAuditExport(ctx context.Context, actorUserID uint64, changes []model.AuditChange) error
}

// Export fetches a bounded slice of matching audit events and records a
// self-auditing audit.exported event attributed to actorUserID. If recording the
// export event fails, Export fails closed without returning rows.
func (s *AuditService) Export(ctx context.Context, actorUserID uint64, q model.AuditExportQuery) (*model.AuditExportResult, error) {
	if actorUserID == 0 {
		return nil, fmt.Errorf("%w: verified operator actor is required", ErrValidationFailed)
	}
	format := q.Format
	if format == "" {
		format = model.AuditExportFormatCSV
	}
	if format != model.AuditExportFormatCSV && format != model.AuditExportFormatJSON {
		return nil, fmt.Errorf("%w: format must be csv or json", ErrValidationFailed)
	}

	limit := q.Limit
	if limit == 0 {
		limit = model.DefaultAuditExportLimit
	}
	if limit < 1 || limit > model.MaxAuditExportLimit {
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", ErrValidationFailed, model.MaxAuditExportLimit)
	}

	listQuery := model.AuditListQuery{
		TargetResourceID: q.TargetResourceID,
		EnvironmentID:    q.EnvironmentID,
		EventTypes:       model.DedupStrings(q.EventTypes),
		Results:          model.DedupStrings(q.Results),
		Query:            strings.TrimSpace(q.Query),
		Page:             1,
		PageSize:         limit,
	}

	items, total, err := s.repo.ListAuditEvents(ctx, listQuery)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []model.AuditEvent{}
	}
	truncated := total > len(items)

	changes := buildAuditExportChanges(format, limit, len(items), total, truncated, listQuery)
	if rec, ok := s.repo.(AuditExportRecorder); ok {
		if err := rec.RecordAuditExport(ctx, actorUserID, changes); err != nil {
			return nil, fmt.Errorf("record audit export event: %w", err)
		}
	}

	now := time.Now
	if s.now != nil {
		now = s.now
	}
	return &model.AuditExportResult{
		ExportedAt:    now().UTC(),
		Format:        format,
		Limit:         limit,
		TotalMatched:  total,
		ExportedCount: len(items),
		Truncated:     truncated,
		Items:         items,
	}, nil
}

func buildAuditExportChanges(
	format model.AuditExportFormat,
	limit int,
	exportedCount int,
	totalMatched int,
	truncated bool,
	q model.AuditListQuery,
) []model.AuditChange {
	changes := []model.AuditChange{
		{Field: "format", Operation: model.AuditChangeAdd, After: string(format)},
		{Field: "limit", Operation: model.AuditChangeAdd, After: limit},
		{Field: "exportedCount", Operation: model.AuditChangeAdd, After: exportedCount},
		{Field: "totalMatched", Operation: model.AuditChangeAdd, After: totalMatched},
		{Field: "truncated", Operation: model.AuditChangeAdd, After: truncated},
	}
	if q.TargetResourceID != nil {
		changes = append(changes, model.AuditChange{Field: "filter.targetResourceId", Operation: model.AuditChangeAdd, After: *q.TargetResourceID})
	}
	if q.EnvironmentID != nil {
		changes = append(changes, model.AuditChange{Field: "filter.environmentId", Operation: model.AuditChangeAdd, After: *q.EnvironmentID})
	}
	if len(q.EventTypes) > 0 {
		changes = append(changes, model.AuditChange{Field: "filter.eventTypes", Operation: model.AuditChangeAdd, After: q.EventTypes})
	}
	if len(q.Results) > 0 {
		changes = append(changes, model.AuditChange{Field: "filter.results", Operation: model.AuditChangeAdd, After: q.Results})
	}
	if q.Query != "" {
		changes = append(changes, model.AuditChange{Field: "filter.hasQuery", Operation: model.AuditChangeAdd, After: true})
	}
	return changes
}

// RenderAuditExportCSV serializes audit events as RFC 4180 CSV with spreadsheet
// formula-injection neutralization applied to text fields.
func RenderAuditExportCSV(items []model.AuditEvent) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := []string{
		"id",
		"created_at",
		"event_type",
		"result",
		"actor_type",
		"actor_id",
		"actor_name",
		"target_resource_id",
		"changes_json",
	}
	if err := w.Write(header); err != nil {
		return nil, fmt.Errorf("write audit csv header: %w", err)
	}
	for _, ev := range items {
		actorType := "anonymous"
		actorID := ""
		actorName := ""
		if ev.ActorUserID != nil {
			actorType = "user"
			actorID = strconv.FormatUint(*ev.ActorUserID, 10)
		} else if ev.ActorMachinePrincipalID != nil {
			actorType = "machine"
			actorID = strconv.FormatUint(*ev.ActorMachinePrincipalID, 10)
		}
		if ev.Actor != nil {
			actorName = ev.Actor.DisplayName
		}

		targetResourceID := ""
		if ev.TargetResourceID != nil {
			targetResourceID = strconv.FormatUint(*ev.TargetResourceID, 10)
		}

		changesJSON := ""
		if len(ev.Changes) > 0 {
			raw, err := json.Marshal(ev.Changes)
			if err != nil {
				return nil, fmt.Errorf("marshal audit changes for csv: %w", err)
			}
			changesJSON = string(raw)
		}

		row := []string{
			strconv.FormatUint(ev.ID, 10),
			ev.CreatedAt.UTC().Format(time.RFC3339),
			NeutralizeCSVFormula(ev.EventType),
			NeutralizeCSVFormula(ev.Result),
			actorType,
			actorID,
			NeutralizeCSVFormula(actorName),
			targetResourceID,
			NeutralizeCSVFormula(changesJSON),
		}
		if err := w.Write(row); err != nil {
			return nil, fmt.Errorf("write audit csv row: %w", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("flush audit csv: %w", err)
	}
	return buf.Bytes(), nil
}

// NeutralizeCSVFormula prefixes cells that spreadsheet applications could
// interpret as formulas (=, +, -, @, leading tab/CR, or whitespace followed by
// a formula trigger) with a single quote so exported CSV files cannot execute
// spreadsheet formulas.
func NeutralizeCSVFormula(value string) string {
	if value == "" {
		return value
	}
	first := value[0]
	if isCSVFormulaTrigger(first) || first == '\t' || first == '\r' {
		return "'" + value
	}
	trimmed := strings.TrimLeft(value, " \t\r\n")
	if trimmed != "" && isCSVFormulaTrigger(trimmed[0]) {
		return "'" + value
	}
	return value
}

func isCSVFormulaTrigger(b byte) bool {
	return b == '=' || b == '+' || b == '-' || b == '@'
}
