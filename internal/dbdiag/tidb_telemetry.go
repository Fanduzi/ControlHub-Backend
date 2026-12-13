package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// CollectTiDBDeadlocks reads bounded recent deadlock events from
// INFORMATION_SCHEMA.CLUSTER_DEADLOCKS without local-node timezone context.
func CollectTiDBDeadlocks(ctx context.Context, db *sql.DB) (model.DBDiagDeadlocksSummary, error) {
	return CollectTiDBDeadlocksWithConfig(ctx, db, TiDBConfigInfo{})
}

// CollectTiDBDeadlocksWithConfig reads bounded recent deadlock events from
// INFORMATION_SCHEMA.CLUSTER_DEADLOCKS using exact real columns
// (DEADLOCK_ID, OCCUR_TIME, TRY_LOCK_TRX_ID, TRX_HOLDING_LOCK,
// CURRENT_SQL_DIGEST, INSTANCE — never KEY_INFO), grouped by
// (INSTANCE, DEADLOCK_ID, OCCUR_TIME) and reported as bounded observed events.
//
// Because TiDB records CLUSTER_DEADLOCKS.OCCUR_TIME using the originating node's
// process-local wall clock without converting to session timezone, wall-clock
// timestamps are converted to UTC ONLY when an explicit offset is present or
// when the originating node matches the connected local node with an unambiguous
// @@system_time_zone; otherwise OccurTime stays nil (honestly unknown).
func CollectTiDBDeadlocksWithConfig(ctx context.Context, db *sql.DB, cfgInfo TiDBConfigInfo) (model.DBDiagDeadlocksSummary, error) {
	out := model.DBDiagDeadlocksSummary{
		Status:          model.DBDiagCapUnknown,
		ObservationMode: model.DBDiagDeadlockModeBoundedEvents,
		ObservedEvents:  []model.DBDiagDeadlockEvent{},
	}

	var sysTZ sql.NullString
	if tzErr := db.QueryRowContext(ctx, `SELECT COALESCE(@@system_time_zone, '')`).Scan(&sysTZ); tzErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(tzErr) {
			return out, tzErr
		}
	}
	localLoc := resolveTiDBUnambiguousLocation(sysTZ.String)

	rows, err := db.QueryContext(ctx, `
		SELECT DEADLOCK_ID, OCCUR_TIME,
		       COALESCE(CAST(TRY_LOCK_TRX_ID AS CHAR), ''),
		       COALESCE(CAST(TRX_HOLDING_LOCK AS CHAR), ''),
		       COALESCE(CURRENT_SQL_DIGEST, ''),
		       COALESCE(INSTANCE, '')
		FROM INFORMATION_SCHEMA.CLUSTER_DEADLOCKS
		ORDER BY OCCUR_TIME DESC, DEADLOCK_ID DESC
		LIMIT 100
	`)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		out.Status = classifyMySQLPanelErr(err)
		return out, nil
	}
	defer rows.Close()

	type groupKey struct {
		instance   string
		deadlockID uint64
		occurKey   string
	}
	grouped := make(map[groupKey]*model.DBDiagDeadlockEvent)
	order := make([]groupKey, 0)
	for rows.Next() {
		var (
			deadlockID                           uint64
			occurRaw                             any
			tryTrx, holdTrx, sqlDigest, instance string
		)
		if scanErr := rows.Scan(&deadlockID, &occurRaw, &tryTrx, &holdTrx, &sqlDigest, &instance); scanErr != nil {
			return out, scanErr
		}
		inst := sanitizeBoundedText(instance, maxSanitizedFieldLength)
		tsPtr, rawKey := parseTiDBDeadlockTimestamp(occurRaw, inst, cfgInfo.LocalInstance, localLoc)
		k := groupKey{instance: inst, deadlockID: deadlockID, occurKey: rawKey}
		if ev, ok := grouped[k]; ok {
			ev.EdgeCount++
		} else {
			grouped[k] = &model.DBDiagDeadlockEvent{
				Instance:         inst,
				DeadlockID:       deadlockID,
				OccurTime:        tsPtr,
				TryLockTrxID:     sanitizeBoundedText(tryTrx, 64),
				TrxHoldingLock:   sanitizeBoundedText(holdTrx, 64),
				CurrentSQLDigest: sanitizeBoundedText(sqlDigest, 64),
				EdgeCount:        1,
			}
			order = append(order, k)
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	events := make([]model.DBDiagDeadlockEvent, 0, len(order))
	for _, k := range order {
		events = append(events, *grouped[k])
		if len(events) >= 20 {
			break
		}
	}
	out.Status = model.DBDiagCapAvailable
	out.MetricEnabled = true
	// Deliberately leave TotalCount and Delta nil so bounded TiDB events are
	// never mislabeled as an exact cumulative counter delta.
	out.ObservedEvents = events
	return out, nil
}

// CollectTiDBSlowDigests queries top-20 digests from
// INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY (falling back to single-node
// STATEMENTS_SUMMARY only if the cluster table is unsupported) strictly
// without QUERY_SAMPLE_TEXT.
func CollectTiDBSlowDigests(ctx context.Context, db *sql.DB) (model.DBDiagSlowDigestsSummary, error) {
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}

	items, err := queryTiDBStatementsSummary(ctx, db, "INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY", "cluster")
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			items, err = queryTiDBStatementsSummary(ctx, db, "INFORMATION_SCHEMA.STATEMENTS_SUMMARY", "single_node")
			if err != nil {
				if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
					return out, err
				}
				out.Status = classifyMySQLPanelErr(err)
				return out, nil
			}
		} else {
			out.Status = classifyMySQLPanelErr(err)
			return out, nil
		}
	}
	out.Status = model.DBDiagCapAvailable
	out.Items = items
	return out, nil
}

func queryTiDBStatementsSummary(ctx context.Context, db *sql.DB, tableName, scope string) ([]model.DBDiagSlowDigestItem, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT COALESCE(SCHEMA_NAME, ''),
		       COALESCE(DIGEST, ''),
		       DIGEST_TEXT,
		       COALESCE(EXEC_COUNT, 0),
		       COALESCE(SUM_LATENCY, 0),
		       COALESCE(AVG_LATENCY, 0),
		       COALESCE(MAX_LATENCY, 0),
		       COALESCE(SUM_COP_TASK_NUM, 0),
		       COALESCE(AVG_PROCESSED_KEYS, 0)
		FROM %s
		WHERE DIGEST IS NOT NULL AND DIGEST <> ''
		ORDER BY SUM_LATENCY DESC
		LIMIT ?
	`, tableName), maxSlowDigestRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.DBDiagSlowDigestItem, 0, maxSlowDigestRows)
	for rows.Next() {
		var (
			schemaName, digest                   string
			digestText                           sql.NullString
			execCount, sumNs, avgNs, maxNs, copN uint64
			avgKeys                              float64
		)
		if scanErr := rows.Scan(&schemaName, &digest, &digestText, &execCount, &sumNs, &avgNs, &maxNs, &copN, &avgKeys); scanErr != nil {
			return nil, scanErr
		}
		safeText, unavailable := SanitizeNativeDigestText(digestText.String, digestText.Valid)
		copCopy := copN
		keysCopy := math.Round(avgKeys*100) / 100
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:       sanitizeBoundedText(schemaName, maxSanitizedFieldLength),
			Digest:           sanitizeBoundedText(digest, 64),
			DigestText:       safeText,
			TextUnavailable:  unavailable,
			CountStar:        execCount,
			TotalLatencyMs:   nanoToMs(sumNs),
			AvgLatencyMs:     nanoToMs(avgNs),
			MaxLatencyMs:     nanoToMs(maxNs),
			CopTaskCount:     &copCopy,
			AvgProcessedKeys: &keysCopy,
			Scope:            scope,
		})
	}
	return items, rows.Err()
}

// CollectTiDBDDLJobs reads the last 20 non-sensitive columns from
// INFORMATION_SCHEMA.DDL_JOBS strictly omitting QUERY text.
func CollectTiDBDDLJobs(ctx context.Context, db *sql.DB) (*model.DBDiagTiDBDDLJobs, error) {
	out := &model.DBDiagTiDBDDLJobs{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagTiDBDDLJobItem{},
	}
	rows, err := db.QueryContext(ctx, `
		SELECT JOB_ID, COALESCE(DB_NAME, ''), COALESCE(TABLE_NAME, ''),
		       COALESCE(JOB_TYPE, ''), COALESCE(SCHEMA_STATE, ''),
		       COALESCE(STATE, ''), COALESCE(ROW_COUNT, 0),
		       START_TIME, END_TIME
		FROM INFORMATION_SCHEMA.DDL_JOBS
		ORDER BY JOB_ID DESC
		LIMIT 20
	`)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		out.Status = classifyMySQLPanelErr(err)
		return out, nil
	}
	defer rows.Close()

	for rows.Next() {
		var (
			it               model.DBDiagTiDBDDLJobItem
			rowCnt           int64
			startRaw, endRaw any
		)
		if scanErr := rows.Scan(
			&it.JobID, &it.DBName, &it.TableName, &it.JobType,
			&it.SchemaState, &it.State, &rowCnt, &startRaw, &endRaw,
		); scanErr != nil {
			return out, scanErr
		}
		it.DBName = sanitizeBoundedText(it.DBName, maxSanitizedFieldLength)
		it.TableName = sanitizeBoundedText(it.TableName, maxSanitizedFieldLength)
		it.JobType = sanitizeBoundedText(it.JobType, 64)
		it.SchemaState = sanitizeBoundedText(it.SchemaState, 64)
		it.State = sanitizeBoundedText(it.State, 32)
		if rowCnt > 0 {
			it.RowCount = uint64(rowCnt)
		}
		if ts, ok := parseTiDBUTCTimestamp(startRaw); ok {
			it.StartTime = &ts
		}
		if ts, ok := parseTiDBUTCTimestamp(endRaw); ok {
			it.EndTime = &ts
		}
		out.Items = append(out.Items, it)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Status = model.DBDiagCapAvailable
	return out, nil
}

// resolveTiDBUnambiguousLocation maps @@system_time_zone into a *time.Location
// ONLY when the timezone identifier is unambiguous (UTC/GMT, explicit ±HH:MM
// offset, or canonical IANA Area/Location name). Ambiguous abbreviations such
// as "CST", "EST", "PST", "IST", or "Local" return nil so callers never guess
// an offset.
func resolveTiDBUnambiguousLocation(raw string) *time.Location {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	switch strings.ToUpper(s) {
	case "UTC", "ETC/UTC", "GMT", "ETC/GMT", "Z", "+00:00", "-00:00":
		return time.UTC
	case "LOCAL", "SYSTEM":
		return nil
	}
	if len(s) == 6 && (s[0] == '+' || s[0] == '-') && s[3] == ':' {
		hh, errH := strconv.Atoi(s[1:3])
		mm, errM := strconv.Atoi(s[4:6])
		if errH == nil && errM == nil && hh >= 0 && hh <= 14 && mm >= 0 && mm < 60 {
			sign := 1
			if s[0] == '-' {
				sign = -1
			}
			sec := sign * (hh*3600 + mm*60)
			if sec >= -12*3600 && sec <= 14*3600 {
				return time.FixedZone(s, sec)
			}
		}
		return nil
	}
	// Accept canonical IANA identifiers containing '/' (e.g., Asia/Shanghai,
	// America/New_York, Etc/GMT+5) while refusing ambiguous abbreviations.
	if strings.Contains(s, "/") {
		if loc, err := time.LoadLocation(s); err == nil {
			return loc
		}
	}
	return nil
}

// parseTiDBDeadlockTimestamp normalizes CLUSTER_DEADLOCKS.OCCUR_TIME into UTC
// ONLY when an explicit offset is carried in the value OR when the deadlock
// row came from the connected local TiDB node whose @@system_time_zone resolved
// to an unambiguous location. Returns (nil, rawKey) when ambiguous so grouping
// stays exact without fabricating shifted timestamps.
func parseTiDBDeadlockTimestamp(raw any, rowInstance, localInstance string, localLoc *time.Location) (*time.Time, string) {
	if raw == nil {
		return nil, ""
	}
	canTrustLocal := localLoc != nil &&
		(rowInstance == "" || (strings.TrimSpace(localInstance) != "" && strings.EqualFold(strings.TrimSpace(rowInstance), strings.TrimSpace(localInstance))))

	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return nil, ""
		}
		rawKey := v.Format("2006-01-02 15:04:05.999999")
		if loc := v.Location(); loc != nil && loc != time.UTC && loc != time.Local {
			ts := v.UTC()
			return &ts, ts.Format(time.RFC3339Nano)
		}
		if !canTrustLocal {
			return nil, rawKey
		}
		ts := time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), localLoc).UTC()
		return &ts, ts.Format(time.RFC3339Nano)
	case []byte:
		return parseTiDBDeadlockTimeString(string(v), canTrustLocal, localLoc)
	case string:
		return parseTiDBDeadlockTimeString(v, canTrustLocal, localLoc)
	default:
		return nil, ""
	}
}

func parseTiDBDeadlockTimeString(raw string, canTrustLocal bool, localLoc *time.Location) (*time.Time, string) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return nil, ""
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999 -0700 MST",
		"2006-01-02 15:04:05.999999 -0700",
		"2006-01-02 15:04:05 -0700",
	} {
		if ts, err := time.Parse(layout, s); err == nil {
			u := ts.UTC()
			return &u, u.Format(time.RFC3339Nano)
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	} {
		if _, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			if !canTrustLocal {
				return nil, s
			}
			ts, _ := time.ParseInLocation(layout, s, localLoc)
			u := ts.UTC()
			return &u, u.Format(time.RFC3339Nano)
		}
	}
	return nil, s
}

// parseTiDBUTCTimestamp normalizes TIMESTAMP, DATETIME, or VARCHAR time values
// returned on a session pinned to UTC ('+00:00') into UTC time.Time.
func parseTiDBUTCTimestamp(raw any) (time.Time, bool) {
	if raw == nil {
		return time.Time{}, false
	}
	switch v := raw.(type) {
	case time.Time:
		if v.IsZero() {
			return time.Time{}, false
		}
		return v.UTC(), true
	case []byte:
		return parseTiDBUTCTimeString(string(v))
	case string:
		return parseTiDBUTCTimeString(v)
	default:
		return time.Time{}, false
	}
}

func parseTiDBUTCTimeString(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "0000-00-00") {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999 -0700 MST",
		"2006-01-02 15:04:05.999999 -0700",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	} {
		if ts, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func classifyMySQLPanelErr(err error) string {
	switch {
	case isMySQLAccessDenied(err):
		return model.DBDiagCapDenied
	case isMySQLTableOrSyntaxUnsupported(err):
		return model.DBDiagCapUnsupported
	default:
		return model.DBDiagCapUnknown
	}
}

func nanoToMs(ns uint64) float64 {
	return math.Round((float64(ns)/1e6)*100) / 100
}
