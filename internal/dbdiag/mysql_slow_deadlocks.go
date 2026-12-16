package dbdiag

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// CollectMySQLDeadlocks reads information_schema.INNODB_METRICS for
// lock_deadlocks without ever running SHOW ENGINE INNODB STATUS.
// It branches between MySQL/Percona's STATUS column and MariaDB's numeric
// ENABLED column. When disabled, it honestly reports Status=disabled and
// TotalCount=nil instead of fabricating 0.
func CollectMySQLDeadlocks(ctx context.Context, db *sql.DB, info ServerInfo) (model.DBDiagDeadlocksSummary, error) {
	out := model.DBDiagDeadlocksSummary{
		Status:          model.DBDiagCapUnknown,
		ObservationMode: model.DBDiagDeadlockModeCumulativeDelta,
	}

	var count sql.NullInt64
	var stateCol sql.NullString
	var measuredAt sql.NullTime
	query := `
		SELECT COUNT, STATUS, UTC_TIMESTAMP(6)
		FROM information_schema.INNODB_METRICS
		WHERE NAME = 'lock_deadlocks'
		LIMIT 1
	`
	if info.Flavor == model.DBDiagFlavorMariaDB {
		query = `
			SELECT COUNT, ENABLED, UTC_TIMESTAMP(6)
			FROM information_schema.INNODB_METRICS
			WHERE NAME = 'lock_deadlocks'
			LIMIT 1
		`
	}
	err := db.QueryRowContext(ctx, query).Scan(&count, &stateCol, &measuredAt)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		if err == sql.ErrNoRows || isMySQLTableOrSyntaxUnsupported(err) {
			out.Status = model.DBDiagCapUnsupported
			return out, nil
		}
		if isMySQLAccessDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		return out, nil
	}

	enabled := isInnoDBMetricEnabled(info.Flavor, stateCol)
	if !enabled {
		out.Status = model.DBDiagCapDisabled
		out.MetricEnabled = false
		return out, nil
	}

	out.Status = model.DBDiagCapAvailable
	out.MetricEnabled = true
	if count.Valid && count.Int64 >= 0 {
		v := uint64(count.Int64)
		out.TotalCount = &v
		if measuredAt.Valid {
			ts := measuredAt.Time.UTC().Truncate(time.Microsecond)
			out.MeasuredAt = &ts
		}
	}
	return out, nil
}

func isInnoDBMetricEnabled(flavor string, stateCol sql.NullString) bool {
	if !stateCol.Valid {
		return false
	}
	v := strings.TrimSpace(stateCol.String)
	if flavor == model.DBDiagFlavorMariaDB {
		return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on") || strings.EqualFold(v, "enabled")
	}
	return strings.EqualFold(v, "enabled")
}

// CollectMySQLSlowDigests queries the top 20 normalized business statement
// digests from performance_schema.events_statements_summary_by_digest ordered
// by total latency, filtering system schemas and non-business admin/DDL/probe
// statements, strictly omitting QUERY_SAMPLE_TEXT, and withholding DIGEST_TEXT
// if any comment or literal token appears.
func CollectMySQLSlowDigests(ctx context.Context, db *sql.DB) (model.DBDiagSlowDigestsSummary, error) {
	return CollectMySQLSlowDigestsWithOptions(ctx, db, SlowQueryCollectOptions{
		SortBy:        model.DBSlowQuerySortTotalLatency,
		Limit:         maxSlowDigestRows,
		IncludeSystem: false,
	})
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
