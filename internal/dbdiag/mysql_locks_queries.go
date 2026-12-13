package dbdiag

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// queryMySQLProcesslistSafe NEVER selects the INFO column (raw SQL).
// It ranks active/non-sleeping sessions ahead of long-lived sleepers and fetches
// maxSessionRows+1 rows so callers detect sample truncation honestly.
func queryMySQLProcesslistSafe(ctx context.Context, db *sql.DB) ([]rawProcessRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(DB, ''),
		       COALESCE(COMMAND, ''), COALESCE(STATE, ''), COALESCE(TIME, 0)
		FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID()
		ORDER BY (LOWER(COALESCE(COMMAND, '')) = 'sleep') ASC, TIME DESC, ID ASC
		LIMIT ?
	`, maxSessionRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []rawProcessRow
	for rows.Next() {
		var r rawProcessRow
		var timeSigned int64
		if scanErr := rows.Scan(&r.sessionID, &r.dbUser, &r.host, &r.dbName, &r.command, &r.state, &timeSigned); scanErr != nil {
			return nil, false, scanErr
		}
		if timeSigned > 0 {
			r.timeSec = uint64(timeSigned)
		}
		r.dbUser = sanitizeBoundedText(r.dbUser, maxSanitizedFieldLength)
		r.host = sanitizeBoundedText(r.host, maxSanitizedFieldLength)
		r.dbName = sanitizeBoundedText(r.dbName, maxSanitizedFieldLength)
		r.command = sanitizeBoundedText(r.command, 64)
		r.state = sanitizeBoundedText(r.state, maxSanitizedFieldLength)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > maxSessionRows
	if truncated {
		out = out[:maxSessionRows]
	}
	return out, truncated, nil
}

// queryMySQLActiveSessionCountSafe computes the instance-wide active session
// count independently of the 200-row detail sample cap.
func queryMySQLActiveSessionCountSafe(ctx context.Context, db *sql.DB, includeInnoDBTrx bool) (uint64, error) {
	query := `
		SELECT COUNT(*)
		FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID()
		  AND LOWER(COALESCE(COMMAND, '')) NOT IN ('', 'sleep', 'daemon', 'binlog dump', 'binlog dump gtid')
	`
	if includeInnoDBTrx {
		query = `
			SELECT COUNT(*)
			FROM information_schema.PROCESSLIST p
			LEFT JOIN (SELECT DISTINCT trx_mysql_thread_id FROM information_schema.INNODB_TRX) t
			  ON t.trx_mysql_thread_id = p.ID
			WHERE p.ID <> CONNECTION_ID()
			  AND (
			    t.trx_mysql_thread_id IS NOT NULL
			    OR LOWER(COALESCE(p.COMMAND, '')) NOT IN ('', 'sleep', 'daemon', 'binlog dump', 'binlog dump gtid')
			  )
		`
	}
	var count uint64
	if err := db.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// queryMySQLInnoDBTrxSafe NEVER selects trx_query (raw SQL).
// Elapsed transaction age and wait duration are computed directly on the target
// server using NOW()/NOW(6) under session time_zone='SYSTEM' so InnoDB's
// zone-less SYSTEM-local DATETIME values stay exact on non-UTC hosts.
func queryMySQLInnoDBTrxSafe(ctx context.Context, db *sql.DB) ([]rawTrxRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT trx_id,
		       trx_mysql_thread_id,
		       CASE
		           WHEN trx_started IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(SECOND, trx_started, NOW()))
		       END,
		       CASE
		           WHEN trx_wait_started IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(MICROSECOND, trx_wait_started, NOW(6)) DIV 1000)
		       END,
		       COALESCE(trx_rows_locked, 0),
		       COALESCE(trx_rows_modified, 0)
		FROM information_schema.INNODB_TRX
		ORDER BY trx_started ASC
		LIMIT ?
	`, maxSessionRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []rawTrxRow
	for rows.Next() {
		var r rawTrxRow
		var ageSec, waitMs sql.NullInt64
		if scanErr := rows.Scan(&r.trxID, &r.sessionID, &ageSec, &waitMs, &r.rowsLocked, &r.rowsModified); scanErr != nil {
			return nil, false, scanErr
		}
		r.trxID = sanitizeBoundedText(r.trxID, 64)
		if ageSec.Valid && ageSec.Int64 >= 0 {
			v := uint64(ageSec.Int64)
			r.trxAgeSec = &v
		}
		if waitMs.Valid && waitMs.Int64 >= 0 {
			v := uint64(waitMs.Int64)
			r.waitAgeMs = &v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > maxSessionRows
	if truncated {
		out = out[:maxSessionRows]
	}
	return out, truncated, nil
}

// queryMySQLInnoDBTrxMaxAgesSafe computes exact instance-wide max transaction
// age and max wait age in InnoDB's host SYSTEM time basis independently of the
// detail sample limit.
func queryMySQLInnoDBTrxMaxAgesSafe(ctx context.Context, db *sql.DB) (*uint64, *uint64, error) {
	var maxAgeSec, maxWaitMs sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT MAX(CASE
		           WHEN trx_started IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(SECOND, trx_started, NOW()))
		       END),
		       MAX(CASE
		           WHEN trx_wait_started IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(MICROSECOND, trx_wait_started, NOW(6)) DIV 1000)
		       END)
		FROM information_schema.INNODB_TRX
	`).Scan(&maxAgeSec, &maxWaitMs)
	if err != nil {
		return nil, nil, err
	}
	var agePtr, waitPtr *uint64
	if maxAgeSec.Valid && maxAgeSec.Int64 >= 0 {
		v := uint64(maxAgeSec.Int64)
		agePtr = &v
	}
	if maxWaitMs.Valid && maxWaitMs.Int64 >= 0 {
		v := uint64(maxWaitMs.Int64)
		waitPtr = &v
	}
	return agePtr, waitPtr, nil
}

// queryMySQL8DataLockWaitsSafe joins performance_schema.data_lock_waits to
// performance_schema.data_locks by (ENGINE, ENGINE_LOCK_ID) and strictly omits
// LOCK_DATA (which contains raw indexed key/row values).
func queryMySQL8DataLockWaitsSafe(ctx context.Context, db *sql.DB) ([]rawLockWaitRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT wt.PROCESSLIST_ID, bt.PROCESSLIST_ID, dlw.REQUESTING_THREAD_ID,
		       wl.LOCK_TYPE, wl.LOCK_MODE, wl.LOCK_STATUS,
		       wl.OBJECT_SCHEMA, wl.OBJECT_NAME, wl.INDEX_NAME,
		       bl.LOCK_TYPE, bl.LOCK_MODE, bl.LOCK_STATUS
		FROM performance_schema.data_lock_waits dlw
		JOIN performance_schema.data_locks wl
		  ON wl.ENGINE = dlw.ENGINE AND wl.ENGINE_LOCK_ID = dlw.REQUESTING_ENGINE_LOCK_ID
		JOIN performance_schema.data_locks bl
		  ON bl.ENGINE = dlw.ENGINE AND bl.ENGINE_LOCK_ID = dlw.BLOCKING_ENGINE_LOCK_ID
		JOIN performance_schema.threads wt ON wt.THREAD_ID = dlw.REQUESTING_THREAD_ID
		JOIN performance_schema.threads bt ON bt.THREAD_ID = dlw.BLOCKING_THREAD_ID
		WHERE wt.PROCESSLIST_ID IS NOT NULL AND bt.PROCESSLIST_ID IS NOT NULL
		LIMIT ?
	`, maxLockWaitRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []rawLockWaitRow
	for rows.Next() {
		var r rawLockWaitRow
		var wThread uint64
		var wType, wMode, wStatus, schema, obj, idx, bType, bMode, bStatus sql.NullString
		if scanErr := rows.Scan(
			&r.waiterSessionID, &r.blockerSessionID, &wThread,
			&wType, &wMode, &wStatus, &schema, &obj, &idx,
			&bType, &bMode, &bStatus,
		); scanErr != nil {
			return nil, false, scanErr
		}
		r.waiterThreadID = &wThread
		r.lockType = nullSanitizedStrPtr(wType, 32)
		r.lockMode = nullSanitizedStrPtr(wMode, 32)
		r.lockStatus = nullSanitizedStrPtr(wStatus, 32)
		r.objectSchema = nullSanitizedStrPtr(schema, maxSanitizedFieldLength)
		r.objectName = nullSanitizedStrPtr(obj, maxSanitizedFieldLength)
		r.indexName = nullSanitizedStrPtr(idx, maxSanitizedFieldLength)
		r.blockerLockType = nullSanitizedStrPtr(bType, 32)
		r.blockerLockMode = nullSanitizedStrPtr(bMode, 32)
		r.blockerStatus = nullSanitizedStrPtr(bStatus, 32)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > maxLockWaitRows
	if truncated {
		out = out[:maxLockWaitRows]
	}
	return out, truncated, nil
}

// queryMySQL8LockWaitAggregateSafe counts distinct waiting sessions and root
// blockers directly from performance_schema.data_lock_waits independently of
// the 200-row sample limit.
func queryMySQL8LockWaitAggregateSafe(ctx context.Context, db *sql.DB) (uint64, uint64, error) {
	var blocked, roots uint64
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT wt.PROCESSLIST_ID),
		       COUNT(DISTINCT CASE
		           WHEN NOT EXISTS (
		               SELECT 1 FROM performance_schema.data_lock_waits w2
		               WHERE w2.REQUESTING_THREAD_ID = dlw.BLOCKING_THREAD_ID
		           ) THEN bt.PROCESSLIST_ID
		           ELSE NULL
		       END)
		FROM performance_schema.data_lock_waits dlw
		JOIN performance_schema.threads wt ON wt.THREAD_ID = dlw.REQUESTING_THREAD_ID
		JOIN performance_schema.threads bt ON bt.THREAD_ID = dlw.BLOCKING_THREAD_ID
		WHERE wt.PROCESSLIST_ID IS NOT NULL AND bt.PROCESSLIST_ID IS NOT NULL
	`).Scan(&blocked, &roots)
	return blocked, roots, err
}

// queryMySQL57InnoDBLockWaitsSafe routes MySQL/Percona 5.7 and MariaDB
// 10.6-11.8 to information_schema.INNODB_LOCK_WAITS + INNODB_LOCKS while
// strictly omitting lock_data and trx_query.
func queryMySQL57InnoDBLockWaitsSafe(ctx context.Context, db *sql.DB) ([]rawLockWaitRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT r.trx_mysql_thread_id, b.trx_mysql_thread_id,
		       rl.lock_type, rl.lock_mode, rl.lock_table, rl.lock_index,
		       bl.lock_type, bl.lock_mode
		FROM information_schema.INNODB_LOCK_WAITS w
		JOIN information_schema.INNODB_TRX r ON r.trx_id = w.requesting_trx_id
		JOIN information_schema.INNODB_TRX b ON b.trx_id = w.blocking_trx_id
		JOIN information_schema.INNODB_LOCKS rl ON rl.lock_id = w.requested_lock_id
		JOIN information_schema.INNODB_LOCKS bl ON bl.lock_id = w.blocking_lock_id
		LIMIT ?
	`, maxLockWaitRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	waiting := "WAITING"
	granted := "GRANTED"
	var out []rawLockWaitRow
	for rows.Next() {
		var r rawLockWaitRow
		var wType, wMode, lockTable, lockIdx, bType, bMode sql.NullString
		if scanErr := rows.Scan(
			&r.waiterSessionID, &r.blockerSessionID,
			&wType, &wMode, &lockTable, &lockIdx,
			&bType, &bMode,
		); scanErr != nil {
			return nil, false, scanErr
		}
		r.lockType = nullSanitizedStrPtr(wType, 32)
		r.lockMode = nullSanitizedStrPtr(wMode, 32)
		wCopy := waiting
		r.lockStatus = &wCopy
		schema, tbl := splitInnoDBLockTable(lockTable.String)
		if schema != "" {
			r.objectSchema = &schema
		}
		if tbl != "" {
			r.objectName = &tbl
		}
		r.indexName = nullSanitizedStrPtr(lockIdx, maxSanitizedFieldLength)
		r.blockerLockType = nullSanitizedStrPtr(bType, 32)
		r.blockerLockMode = nullSanitizedStrPtr(bMode, 32)
		gCopy := granted
		r.blockerStatus = &gCopy
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > maxLockWaitRows
	if truncated {
		out = out[:maxLockWaitRows]
	}
	return out, truncated, nil
}

// queryMySQL57LockWaitAggregateSafe counts distinct waiting sessions and root
// blockers directly from information_schema.INNODB_LOCK_WAITS independently of
// the 200-row sample limit.
func queryMySQL57LockWaitAggregateSafe(ctx context.Context, db *sql.DB) (uint64, uint64, error) {
	var blocked, roots uint64
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT r.trx_mysql_thread_id),
		       COUNT(DISTINCT CASE
		           WHEN NOT EXISTS (
		               SELECT 1 FROM information_schema.INNODB_LOCK_WAITS w2
		               WHERE w2.requesting_trx_id = w.blocking_trx_id
		           ) THEN b.trx_mysql_thread_id
		           ELSE NULL
		       END)
		FROM information_schema.INNODB_LOCK_WAITS w
		JOIN information_schema.INNODB_TRX r ON r.trx_id = w.requesting_trx_id
		JOIN information_schema.INNODB_TRX b ON b.trx_id = w.blocking_trx_id
	`).Scan(&blocked, &roots)
	return blocked, roots, err
}

func queryMySQLMetadataLockWaitsSafe(ctx context.Context, db *sql.DB) ([]model.DBDiagMetadataLockItem, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT t.PROCESSLIST_ID, COALESCE(ml.OBJECT_TYPE, ''), COALESCE(ml.OBJECT_SCHEMA, ''),
		       COALESCE(ml.OBJECT_NAME, ''), COALESCE(ml.LOCK_TYPE, ''),
		       COALESCE(ml.LOCK_DURATION, ''), COALESCE(ml.LOCK_STATUS, '')
		FROM performance_schema.metadata_locks ml
		JOIN performance_schema.threads t ON t.THREAD_ID = ml.OWNER_THREAD_ID
		WHERE ml.LOCK_STATUS = 'PENDING' AND t.PROCESSLIST_ID IS NOT NULL
		LIMIT ?
	`, maxMetadataLockRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]model.DBDiagMetadataLockItem, 0)
	for rows.Next() {
		var pid uint64
		var item model.DBDiagMetadataLockItem
		if scanErr := rows.Scan(&pid, &item.ObjectType, &item.ObjectSchema, &item.ObjectName, &item.LockType, &item.LockDuration, &item.LockStatus); scanErr != nil {
			return nil, false, scanErr
		}
		item.SessionID = strconv.FormatUint(pid, 10)
		item.ObjectType = sanitizeBoundedText(item.ObjectType, 64)
		item.ObjectSchema = sanitizeBoundedText(item.ObjectSchema, maxSanitizedFieldLength)
		item.ObjectName = sanitizeBoundedText(item.ObjectName, maxSanitizedFieldLength)
		item.LockType = sanitizeBoundedText(item.LockType, 64)
		item.LockDuration = sanitizeBoundedText(item.LockDuration, 64)
		item.LockStatus = sanitizeBoundedText(item.LockStatus, 32)
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > maxMetadataLockRows
	if truncated {
		out = out[:maxMetadataLockRows]
	}
	return out, truncated, nil
}

func splitInnoDBLockTable(raw string) (string, string) {
	clean := strings.ReplaceAll(strings.TrimSpace(raw), "`", "")
	if clean == "" {
		return "", ""
	}
	schema, table, ok := strings.Cut(clean, ".")
	if !ok {
		return "", sanitizeBoundedText(clean, maxSanitizedFieldLength)
	}
	return sanitizeBoundedText(schema, maxSanitizedFieldLength), sanitizeBoundedText(table, maxSanitizedFieldLength)
}

func nullSanitizedStrPtr(v sql.NullString, maxLen int) *string {
	if !v.Valid {
		return nil
	}
	clean := sanitizeBoundedText(v.String, maxLen)
	if clean == "" {
		return nil
	}
	return &clean
}
