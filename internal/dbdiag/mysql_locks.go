package dbdiag

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type rawProcessRow struct {
	sessionID uint64
	dbUser    string
	host      string
	dbName    string
	command   string
	state     string
	timeSec   uint64
}

type rawTrxRow struct {
	trxID        string
	sessionID    uint64
	startedAt    *time.Time
	waitStartAt  *time.Time
	rowsLocked   uint64
	rowsModified uint64
}

type rawLockWaitRow struct {
	waiterSessionID  uint64
	blockerSessionID uint64
	waiterThreadID   *uint64
	lockType         *string
	lockMode         *string
	lockStatus       *string
	objectSchema     *string
	objectName       *string
	indexName        *string
	blockerLockType  *string
	blockerLockMode  *string
	blockerStatus    *string
}

// CollectMySQLLocks collects active sessions, InnoDB lock waits, blocking tree
// root blockers, and optional metadata lock waits strictly without selecting
// PROCESSLIST.INFO, INNODB_TRX.trx_query, data_locks.LOCK_DATA,
// INNODB_LOCKS.lock_data, or SHOW ENGINE INNODB STATUS.
// It returns both the lock summary (with Status reflecting lock-table access)
// and the independent sessions capability status.
func CollectMySQLLocks(ctx context.Context, db *sql.DB, info ServerInfo, now time.Time) (model.DBDiagLockSummary, string) {
	out := model.DBDiagLockSummary{
		Status:            model.DBDiagCapUnknown,
		Sessions:          []model.DBDiagSessionItem{},
		BlockingWaits:     []model.DBDiagLockWaitEdge{},
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}

	procs, procErr := queryMySQLProcesslistSafe(ctx, db)
	if procErr != nil {
		if isMySQLAccessDenied(procErr) {
			out.Status = model.DBDiagCapDenied
			return out, model.DBDiagCapDenied
		}
		if isMySQLTableOrSyntaxUnsupported(procErr) {
			out.Status = model.DBDiagCapUnsupported
			return out, model.DBDiagCapUnsupported
		}
		return out, model.DBDiagCapUnknown
	}
	sessionsCap := model.DBDiagCapAvailable

	trxRows, trxErr := queryMySQLInnoDBTrxSafe(ctx, db)
	if trxErr != nil && isMySQLAccessDenied(trxErr) {
		summary := BuildLockSummary(procs, nil, nil, now)
		summary.Status = model.DBDiagCapDenied
		summary.BlockedSessions = nil
		summary.RootBlockerCount = nil
		summary.MaxLockWaitMs = nil
		summary.MaxTrxAgeSec = nil
		return summary, sessionsCap
	}

	var waitRows []rawLockWaitRow
	var waitErr error
	lockStatus := model.DBDiagCapAvailable
	if info.SupportsDataLocks() {
		if !isPerformanceSchemaEnabled(ctx, db) {
			lockStatus = model.DBDiagCapDisabled
		} else {
			waitRows, waitErr = queryMySQL8DataLockWaitsSafe(ctx, db)
		}
	} else {
		waitRows, waitErr = queryMySQL57InnoDBLockWaitsSafe(ctx, db)
	}
	if waitErr != nil {
		switch {
		case isMySQLAccessDenied(waitErr):
			lockStatus = model.DBDiagCapDenied
		case isMySQLTableOrSyntaxUnsupported(waitErr):
			lockStatus = model.DBDiagCapUnsupported
		default:
			lockStatus = model.DBDiagCapUnknown
		}
	}

	out = BuildLockSummary(procs, trxRows, waitRows, now)
	out.Status = lockStatus
	if lockStatus != model.DBDiagCapAvailable {
		// Never fabricate 0 blocked sessions when lock-wait tables were denied/disabled.
		out.BlockedSessions = nil
		out.RootBlockerCount = nil
		out.MaxLockWaitMs = nil
	}
	if info.SupportsDataLocks() && lockStatus == model.DBDiagCapAvailable {
		if mdl, err := queryMySQLMetadataLockWaitsSafe(ctx, db); err == nil {
			out.MetadataLockWaits = mdl
		}
	}
	return out, sessionsCap
}

// BuildLockSummary builds a deterministic, cycle-safe blocking tree and summary
// metrics from sanitized processlist, InnoDB transaction, and lock-wait rows.
func BuildLockSummary(procs []rawProcessRow, trxs []rawTrxRow, waits []rawLockWaitRow, now time.Time) model.DBDiagLockSummary {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()

	bySession := make(map[uint64]*model.DBDiagSessionItem, len(procs))
	for _, p := range procs {
		sid := strconv.FormatUint(p.sessionID, 10)
		bySession[p.sessionID] = &model.DBDiagSessionItem{
			SessionID: sid,
			DBUser:    p.dbUser,
			Host:      p.host,
			DBName:    p.dbName,
			Command:   p.command,
			State:     p.state,
			TimeSec:   p.timeSec,
		}
	}

	var maxTrxAge *uint64
	waitStartBySession := make(map[uint64]time.Time)
	for _, trx := range trxs {
		var ageSec *uint64
		if trx.startedAt != nil {
			diff := nowUTC.Sub(trx.startedAt.UTC())
			if diff < 0 {
				diff = 0
			}
			sec := uint64(diff / time.Second)
			ageSec = &sec
			if maxTrxAge == nil || sec > *maxTrxAge {
				v := sec
				maxTrxAge = &v
			}
		}
		if trx.waitStartAt != nil {
			waitStartBySession[trx.sessionID] = trx.waitStartAt.UTC()
		}
		item, exists := bySession[trx.sessionID]
		if !exists {
			continue
		}
		idCopy := trx.trxID
		rlCopy := trx.rowsLocked
		rmCopy := trx.rowsModified
		item.TrxID = &idCopy
		item.TrxAgeSec = ageSec
		item.RowsLocked = &rlCopy
		item.RowsModified = &rmCopy
	}

	edges := make([]model.DBDiagLockWaitEdge, 0, len(waits))
	waiterToBlockers := make(map[uint64]map[uint64]struct{})
	blockerToWaiters := make(map[uint64]map[uint64]struct{})
	partialTree := false
	var maxLockWaitMs *uint64

	for _, w := range waits {
		waiterStr := strconv.FormatUint(w.waiterSessionID, 10)
		blockerStr := strconv.FormatUint(w.blockerSessionID, 10)
		if _, ok := bySession[w.blockerSessionID]; !ok {
			partialTree = true
		}
		if _, ok := bySession[w.waiterSessionID]; !ok {
			partialTree = true
		}

		var waitMs *uint64
		if ws, ok := waitStartBySession[w.waiterSessionID]; ok {
			diff := nowUTC.Sub(ws)
			if diff < 0 {
				diff = 0
			}
			ms := uint64(diff / time.Millisecond)
			waitMs = &ms
			if maxLockWaitMs == nil || ms > *maxLockWaitMs {
				v := ms
				maxLockWaitMs = &v
			}
		}

		edges = append(edges, model.DBDiagLockWaitEdge{
			WaiterSessionID:  waiterStr,
			BlockerSessionID: blockerStr,
			LockType:         w.lockType,
			LockMode:         w.lockMode,
			ObjectSchema:     w.objectSchema,
			ObjectName:       w.objectName,
			IndexName:        w.indexName,
			WaitAgeMs:        waitMs,
		})

		if waiterToBlockers[w.waiterSessionID] == nil {
			waiterToBlockers[w.waiterSessionID] = make(map[uint64]struct{})
		}
		waiterToBlockers[w.waiterSessionID][w.blockerSessionID] = struct{}{}

		if blockerToWaiters[w.blockerSessionID] == nil {
			blockerToWaiters[w.blockerSessionID] = make(map[uint64]struct{})
		}
		blockerToWaiters[w.blockerSessionID][w.waiterSessionID] = struct{}{}

		if item, ok := bySession[w.waiterSessionID]; ok {
			if item.ThreadID == nil && w.waiterThreadID != nil {
				v := *w.waiterThreadID
				item.ThreadID = &v
			}
			if item.BlockingSessionID == nil {
				bCopy := blockerStr
				item.BlockingSessionID = &bCopy
			}
			if item.LockType == nil {
				item.LockType = w.lockType
			}
			if item.LockMode == nil {
				item.LockMode = w.lockMode
			}
			if item.LockStatus == nil {
				item.LockStatus = w.lockStatus
			}
			if item.ObjectSchema == nil {
				item.ObjectSchema = w.objectSchema
			}
			if item.ObjectName == nil {
				item.ObjectName = w.objectName
			}
			if item.IndexName == nil {
				item.IndexName = w.indexName
			}
			if item.WaitAgeMs == nil && waitMs != nil {
				v := *waitMs
				item.WaitAgeMs = &v
			}
		}
		if blockerItem, ok := bySession[w.blockerSessionID]; ok {
			if blockerItem.LockType == nil {
				blockerItem.LockType = w.blockerLockType
			}
			if blockerItem.LockMode == nil {
				blockerItem.LockMode = w.blockerLockMode
			}
			if blockerItem.LockStatus == nil {
				blockerItem.LockStatus = w.blockerStatus
			}
		}
	}

	// Detect cycles safely across waiter -> blocker graph.
	if hasBlockingCycle(waiterToBlockers) {
		partialTree = true
	}

	var activeCount, blockedCount, rootCount uint64
	sessions := make([]model.DBDiagSessionItem, 0, len(bySession))
	for sid, item := range bySession {
		blockedSet := blockerToWaiters[sid]
		item.BlockedCount = len(blockedSet)
		isWaiting := len(waiterToBlockers[sid]) > 0
		if isWaiting {
			blockedCount++
		}
		if item.BlockedCount > 0 && !isWaiting {
			item.IsRootBlocker = true
			rootCount++
		}
		if isSessionActive(*item, isWaiting) {
			activeCount++
		}
		sessions = append(sessions, *item)
	}

	// Deterministic ordering: root blockers first, then blocked waiters, then
	// longest running time, then numeric session ID.
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].IsRootBlocker != sessions[j].IsRootBlocker {
			return sessions[i].IsRootBlocker
		}
		iBlocked := sessions[i].BlockingSessionID != nil
		jBlocked := sessions[j].BlockingSessionID != nil
		if iBlocked != jBlocked {
			return iBlocked
		}
		if sessions[i].BlockedCount != sessions[j].BlockedCount {
			return sessions[i].BlockedCount > sessions[j].BlockedCount
		}
		if sessions[i].TimeSec != sessions[j].TimeSec {
			return sessions[i].TimeSec > sessions[j].TimeSec
		}
		return sessions[i].SessionID < sessions[j].SessionID
	})

	sort.Slice(edges, func(i, j int) bool {
		if edges[i].BlockerSessionID != edges[j].BlockerSessionID {
			return edges[i].BlockerSessionID < edges[j].BlockerSessionID
		}
		return edges[i].WaiterSessionID < edges[j].WaiterSessionID
	})

	return model.DBDiagLockSummary{
		Status:            model.DBDiagCapAvailable,
		ActiveSessions:    &activeCount,
		BlockedSessions:   &blockedCount,
		RootBlockerCount:  &rootCount,
		MaxLockWaitMs:     maxLockWaitMs,
		MaxTrxAgeSec:      maxTrxAge,
		PartialTree:       partialTree,
		Sessions:          sessions,
		BlockingWaits:     edges,
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}
}

func isSessionActive(item model.DBDiagSessionItem, isWaiting bool) bool {
	if isWaiting || item.IsRootBlocker || item.TrxID != nil {
		return true
	}
	cmd := strings.ToLower(strings.TrimSpace(item.Command))
	return cmd != "" && cmd != "sleep" && cmd != "daemon" && cmd != "binlog dump" && cmd != "binlog dump gtid"
}

func hasBlockingCycle(adj map[uint64]map[uint64]struct{}) bool {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[uint64]int, len(adj))
	var dfs func(u uint64) bool
	dfs = func(u uint64) bool {
		state[u] = visiting
		for v := range adj[u] {
			if state[v] == visiting {
				return true
			}
			if state[v] == unvisited {
				if dfs(v) {
					return true
				}
			}
		}
		state[u] = visited
		return false
	}
	for u := range adj {
		if state[u] == unvisited && dfs(u) {
			return true
		}
	}
	return false
}

// queryMySQLProcesslistSafe NEVER selects the INFO column (raw SQL).
func queryMySQLProcesslistSafe(ctx context.Context, db *sql.DB) ([]rawProcessRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(DB, ''),
		       COALESCE(COMMAND, ''), COALESCE(STATE, ''), COALESCE(TIME, 0)
		FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID()
		ORDER BY TIME DESC, ID ASC
		LIMIT ?
	`, maxSessionRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []rawProcessRow
	for rows.Next() {
		var r rawProcessRow
		var timeSigned int64
		if scanErr := rows.Scan(&r.sessionID, &r.dbUser, &r.host, &r.dbName, &r.command, &r.state, &timeSigned); scanErr != nil {
			return nil, scanErr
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
	return out, rows.Err()
}

// queryMySQLInnoDBTrxSafe NEVER selects trx_query (raw SQL).
func queryMySQLInnoDBTrxSafe(ctx context.Context, db *sql.DB) ([]rawTrxRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT trx_id, trx_mysql_thread_id, trx_started, trx_wait_started,
		       COALESCE(trx_rows_locked, 0), COALESCE(trx_rows_modified, 0)
		FROM information_schema.INNODB_TRX
		ORDER BY trx_started ASC
		LIMIT ?
	`, maxSessionRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []rawTrxRow
	for rows.Next() {
		var r rawTrxRow
		var started, waitStarted sql.NullTime
		if scanErr := rows.Scan(&r.trxID, &r.sessionID, &started, &waitStarted, &r.rowsLocked, &r.rowsModified); scanErr != nil {
			return nil, scanErr
		}
		r.trxID = sanitizeBoundedText(r.trxID, 64)
		if started.Valid {
			t := started.Time.UTC()
			r.startedAt = &t
		}
		if waitStarted.Valid {
			t := waitStarted.Time.UTC()
			r.waitStartAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// queryMySQL8DataLockWaitsSafe joins performance_schema.data_lock_waits to
// performance_schema.data_locks by (ENGINE, ENGINE_LOCK_ID) and strictly omits
// LOCK_DATA (which contains raw indexed key/row values).
func queryMySQL8DataLockWaitsSafe(ctx context.Context, db *sql.DB) ([]rawLockWaitRow, error) {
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
	`, maxLockWaitRows)
	if err != nil {
		return nil, err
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
			return nil, scanErr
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
	return out, rows.Err()
}

// queryMySQL57InnoDBLockWaitsSafe routes MySQL/Percona 5.7 and MariaDB
// 10.6-11.8 to information_schema.INNODB_LOCK_WAITS + INNODB_LOCKS while
// strictly omitting lock_data and trx_query.
func queryMySQL57InnoDBLockWaitsSafe(ctx context.Context, db *sql.DB) ([]rawLockWaitRow, error) {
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
	`, maxLockWaitRows)
	if err != nil {
		return nil, err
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
			return nil, scanErr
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
	return out, rows.Err()
}

func queryMySQLMetadataLockWaitsSafe(ctx context.Context, db *sql.DB) ([]model.DBDiagMetadataLockItem, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT t.PROCESSLIST_ID, COALESCE(ml.OBJECT_TYPE, ''), COALESCE(ml.OBJECT_SCHEMA, ''),
		       COALESCE(ml.OBJECT_NAME, ''), COALESCE(ml.LOCK_TYPE, ''),
		       COALESCE(ml.LOCK_DURATION, ''), COALESCE(ml.LOCK_STATUS, '')
		FROM performance_schema.metadata_locks ml
		JOIN performance_schema.threads t ON t.THREAD_ID = ml.OWNER_THREAD_ID
		WHERE ml.LOCK_STATUS = 'PENDING' AND t.PROCESSLIST_ID IS NOT NULL
		LIMIT ?
	`, maxMetadataLockRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.DBDiagMetadataLockItem, 0)
	for rows.Next() {
		var pid uint64
		var item model.DBDiagMetadataLockItem
		if scanErr := rows.Scan(&pid, &item.ObjectType, &item.ObjectSchema, &item.ObjectName, &item.LockType, &item.LockDuration, &item.LockStatus); scanErr != nil {
			return nil, scanErr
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
	return out, rows.Err()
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
