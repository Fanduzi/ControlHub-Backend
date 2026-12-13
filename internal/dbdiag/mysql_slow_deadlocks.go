package dbdiag

import (
	"context"
	"database/sql"
	"math"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// CollectMySQLDeadlocks reads information_schema.INNODB_METRICS for
// lock_deadlocks without ever running SHOW ENGINE INNODB STATUS.
// When the metric is disabled, it honestly reports Status=disabled and
// TotalCount=nil instead of fabricating 0.
func CollectMySQLDeadlocks(ctx context.Context, db *sql.DB) model.DBDiagDeadlocksSummary {
	out := model.DBDiagDeadlocksSummary{
		Status: model.DBDiagCapUnknown,
	}

	var count sql.NullInt64
	var status sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT COUNT, STATUS
		FROM information_schema.INNODB_METRICS
		WHERE NAME = 'lock_deadlocks'
	`).Scan(&count, &status)
	if err != nil {
		if err == sql.ErrNoRows || isMySQLTableOrSyntaxUnsupported(err) {
			out.Status = model.DBDiagCapUnsupported
			return out
		}
		if isMySQLAccessDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out
		}
		return out
	}

	if !strings.EqualFold(strings.TrimSpace(status.String), "enabled") {
		out.Status = model.DBDiagCapDisabled
		out.MetricEnabled = false
		return out
	}

	out.Status = model.DBDiagCapAvailable
	out.MetricEnabled = true
	if count.Valid && count.Int64 >= 0 {
		v := uint64(count.Int64)
		out.TotalCount = &v
	}
	return out
}

// CollectMySQLSlowDigests queries the top 20 normalized statement digests from
// performance_schema.events_statements_summary_by_digest ordered by total
// latency, strictly omitting QUERY_SAMPLE_TEXT and withholding DIGEST_TEXT if
// any comment or literal token appears.
func CollectMySQLSlowDigests(ctx context.Context, db *sql.DB) model.DBDiagSlowDigestsSummary {
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}

	if !isPerformanceSchemaEnabled(ctx, db) {
		out.Status = model.DBDiagCapDisabled
		return out
	}

	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(SCHEMA_NAME, ''),
		       COALESCE(DIGEST, ''),
		       DIGEST_TEXT,
		       COALESCE(COUNT_STAR, 0),
		       COALESCE(SUM_TIMER_WAIT, 0),
		       COALESCE(AVG_TIMER_WAIT, 0),
		       COALESCE(MAX_TIMER_WAIT, 0),
		       COALESCE(SUM_ROWS_EXAMINED, 0),
		       COALESCE(SUM_ROWS_SENT, 0),
		       COALESCE(SUM_CREATED_TMP_DISK_TABLES, 0),
		       COALESCE(SUM_NO_INDEX_USED, 0) + COALESCE(SUM_NO_GOOD_INDEX_USED, 0)
		FROM performance_schema.events_statements_summary_by_digest
		WHERE DIGEST IS NOT NULL AND DIGEST <> ''
		ORDER BY SUM_TIMER_WAIT DESC
		LIMIT ?
	`, maxSlowDigestRows)
	if err != nil {
		if isMySQLAccessDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			out.Status = model.DBDiagCapUnsupported
			return out
		}
		return out
	}
	defer rows.Close()

	items := make([]model.DBDiagSlowDigestItem, 0, maxSlowDigestRows)
	for rows.Next() {
		var (
			schemaName, digest                                    string
			digestText                                            sql.NullString
			countStar, sumPico, avgPico, maxPico                  uint64
			rowsExamined, rowsSent, createdTmpDisk, fullScanCount uint64
		)
		if scanErr := rows.Scan(
			&schemaName, &digest, &digestText,
			&countStar, &sumPico, &avgPico, &maxPico,
			&rowsExamined, &rowsSent, &createdTmpDisk, &fullScanCount,
		); scanErr != nil {
			return out
		}
		safeText, unavailable := SanitizeNativeDigestText(digestText.String, digestText.Valid)
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:           sanitizeBoundedText(schemaName, maxSanitizedFieldLength),
			Digest:               sanitizeBoundedText(digest, 64),
			DigestText:           safeText,
			TextUnavailable:      unavailable,
			CountStar:            countStar,
			TotalLatencyMs:       picoToMs(sumPico),
			AvgLatencyMs:         picoToMs(avgPico),
			MaxLatencyMs:         picoToMs(maxPico),
			RowsExamined:         rowsExamined,
			RowsSent:             rowsSent,
			CreatedTmpDiskTables: createdTmpDisk,
			FullScanCount:        fullScanCount,
		})
	}
	if err := rows.Err(); err != nil {
		return out
	}
	out.Status = model.DBDiagCapAvailable
	out.Items = items
	return out
}

// SanitizeNativeDigestText validates engine-native DIGEST_TEXT from
// performance_schema. If the text is absent or contains any SQL comment marker
// or string quote (which could carry user-supplied literals), it withholds the
// text and sets unavailable=true.
func SanitizeNativeDigestText(raw string, valid bool) (*string, bool) {
	if !valid {
		return nil, true
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	if strings.Contains(trimmed, "/*") ||
		strings.Contains(trimmed, "*/") ||
		strings.Contains(trimmed, "--") ||
		strings.Contains(trimmed, "#") ||
		strings.Contains(trimmed, "'") ||
		strings.Contains(trimmed, `"`) {
		return nil, true
	}
	collapsed := strings.Join(strings.Fields(trimmed), " ")
	bounded := sanitizeBoundedText(collapsed, maxDigestTextLen)
	if bounded == "" {
		return nil, true
	}
	return &bounded, false
}

func picoToMs(pico uint64) float64 {
	ms := float64(pico) / 1e9
	return math.Round(ms*100) / 100
}
