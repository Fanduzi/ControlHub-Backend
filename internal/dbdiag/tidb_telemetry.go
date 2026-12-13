package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// CollectTiDBDeadlocks reads bounded recent deadlock events from
// INFORMATION_SCHEMA.CLUSTER_DEADLOCKS using exact real columns
// (DEADLOCK_ID, OCCUR_TIME, TRY_LOCK_TRX_ID, TRX_HOLDING_LOCK,
// CURRENT_SQL_DIGEST, INSTANCE — never KEY_INFO), grouped by
// (INSTANCE, DEADLOCK_ID, OCCUR_TIME) and reported as bounded observed events.
func CollectTiDBDeadlocks(ctx context.Context, db *sql.DB) (model.DBDiagDeadlocksSummary, error) {
	out := model.DBDiagDeadlocksSummary{
		Status:          model.DBDiagCapUnknown,
		ObservationMode: model.DBDiagDeadlockModeBoundedEvents,
		ObservedEvents:  []model.DBDiagDeadlockEvent{},
	}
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
		occurUnix  int64
	}
	grouped := make(map[groupKey]*model.DBDiagDeadlockEvent)
	order := make([]groupKey, 0)
	for rows.Next() {
		var (
			deadlockID                           uint64
			occurTime                            time.Time
			tryTrx, holdTrx, sqlDigest, instance string
		)
		if scanErr := rows.Scan(&deadlockID, &occurTime, &tryTrx, &holdTrx, &sqlDigest, &instance); scanErr != nil {
			return out, scanErr
		}
		inst := sanitizeBoundedText(instance, maxSanitizedFieldLength)
		ts := occurTime.UTC()
		k := groupKey{instance: inst, deadlockID: deadlockID, occurUnix: ts.UnixNano()}
		if ev, ok := grouped[k]; ok {
			ev.EdgeCount++
		} else {
			grouped[k] = &model.DBDiagDeadlockEvent{
				Instance:         inst,
				DeadlockID:       deadlockID,
				OccurTime:        ts,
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
			it                model.DBDiagTiDBDDLJobItem
			rowCnt            int64
			startTime, endTim sql.NullTime
		)
		if scanErr := rows.Scan(
			&it.JobID, &it.DBName, &it.TableName, &it.JobType,
			&it.SchemaState, &it.State, &rowCnt, &startTime, &endTim,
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
		if startTime.Valid {
			ts := startTime.Time.UTC()
			it.StartTime = &ts
		}
		if endTim.Valid {
			ts := endTim.Time.UTC()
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
