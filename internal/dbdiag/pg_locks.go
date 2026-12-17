package dbdiag

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

type pgActivityRow struct {
	pid             int32
	datID           uint32
	datname         string
	useSysID        uint32
	usename         string
	applicationName string
	clientAddr      string
	state           string
	waitEventType   string
	waitEvent       string
	backendType     string
	backendStart    *time.Time
	xactStart       *time.Time
	queryStart      *time.Time
	leaderPID       int32
	trxAgeSec       *uint64
	waitAgeMs       *uint64
	blockingPIDs    []int32
}

type pgLockSummaryRow struct {
	pid          int32
	lockType     string
	mode         string
	granted      bool
	objectSchema string
	objectName   string
}

// CollectPGLocks collects PostgreSQL active sessions, blocking trees via
// pg_blocking_pids(pid), and summary pg_locks metadata strictly WITHOUT
// selecting pg_stat_activity.query.
//
// Server-side aggregates are computed independently of the 200-row sample cap,
// parallel query workers are deduplicated onto their leader PID, and prepared
// transactions (PID 0) and non-'client backend' rows are marked actionable=false.
func CollectPGLocks(
	ctx context.Context,
	conn *pgx.Conn,
	hasStatsRole bool,
) (model.DBDiagLockSummary, string, error) {
	out := model.DBDiagLockSummary{
		Status:            model.DBDiagCapUnknown,
		Sessions:          []model.DBDiagSessionItem{},
		BlockingWaits:     []model.DBDiagLockWaitEdge{},
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}
	if !hasStatsRole {
		out.Status = model.DBDiagCapDenied
		return out, model.DBDiagCapDenied, nil
	}

	// 1. Server-side aggregate counts (independent of detail row limit; zero timezone skew).
	// Canonical waiter leaders (COALESCE(leader_pid, pid)) prevent parallel worker groups
	// from multiplying blockedSessions, and lock wait duration comes strictly from
	// ungranted pg_locks.waitstart (available in PostgreSQL 14-17), never state_change.
	var (
		aggActive, aggBlocked, aggRoots uint64
		aggMaxTrx, aggMaxWait           sql.NullInt64
	)
	aggErr := conn.QueryRow(ctx, `
		WITH act AS (
			SELECT a.pid,
			       COALESCE(a.leader_pid, a.pid) AS canonical_pid,
			       a.backend_type,
			       a.state,
			       a.xact_start,
			       pg_blocking_pids(a.pid) AS blockers
			FROM pg_catalog.pg_stat_activity a
			WHERE a.pid <> pg_backend_pid()
		),
		pid_map AS (
			SELECT pid, canonical_pid FROM act
		),
		ungranted_waits AS (
			SELECT COALESCE(pm.canonical_pid, l.pid) AS canonical_waiter,
			       MIN(l.waitstart) AS wait_start
			FROM pg_catalog.pg_locks l
			LEFT JOIN pid_map pm ON pm.pid = l.pid
			WHERE NOT l.granted AND l.pid IS NOT NULL AND l.waitstart IS NOT NULL
			GROUP BY COALESCE(pm.canonical_pid, l.pid)
		),
		edges AS (
			SELECT DISTINCT
			       a.canonical_pid AS waiter_pid,
			       CASE
			           WHEN b.blocker_pid = 0 THEN 0
			           ELSE COALESCE(bpm.canonical_pid, b.blocker_pid)
			       END AS blocker_pid
			FROM act a,
			     LATERAL unnest(a.blockers) AS b(blocker_pid)
			LEFT JOIN pid_map bpm ON bpm.pid = b.blocker_pid
			WHERE CASE
			          WHEN b.blocker_pid = 0 THEN 0
			          ELSE COALESCE(bpm.canonical_pid, b.blocker_pid)
			      END <> a.canonical_pid
		)
		SELECT COALESCE(COUNT(DISTINCT canonical_pid) FILTER (
		           WHERE backend_type = 'client backend'
		             AND state IN ('active', 'idle in transaction', 'idle in transaction (aborted)', 'fastpath function call')
		       ), 0)::bigint,
		       COALESCE((SELECT COUNT(DISTINCT waiter_pid) FROM edges), 0)::bigint,
		       COALESCE((
		           SELECT COUNT(DISTINCT e.blocker_pid)
		           FROM edges e
		           WHERE NOT EXISTS (SELECT 1 FROM edges e2 WHERE e2.waiter_pid = e.blocker_pid)
		       ), 0)::bigint,
		       MAX(CASE
		           WHEN xact_start IS NULL THEN NULL
		           ELSE GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - xact_start)))::bigint)
		       END),
		       (
		           SELECT MAX(GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - uw.wait_start)) * 1000)::bigint))
		           FROM ungranted_waits uw
		           WHERE EXISTS (SELECT 1 FROM edges e WHERE e.waiter_pid = uw.canonical_waiter)
		       )
		FROM act
	`).Scan(&aggActive, &aggBlocked, &aggRoots, &aggMaxTrx, &aggMaxWait)
	if aggErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(aggErr) {
			return out, model.DBDiagCapUnknown, aggErr
		}
		if isPGPermissionDenied(aggErr) {
			out.Status = model.DBDiagCapDenied
			return out, model.DBDiagCapDenied, nil
		}
		return out, model.DBDiagCapUnknown, nil
	}

	// 2. Bounded detail sample from pg_stat_activity (NEVER selecting .query!).
	actRows, actTrunc, actErr := queryPGActivitySafe(ctx, conn)
	if actErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(actErr) {
			return out, model.DBDiagCapUnknown, actErr
		}
		if isPGPermissionDenied(actErr) {
			out.Status = model.DBDiagCapDenied
			return out, model.DBDiagCapDenied, nil
		}
		return out, model.DBDiagCapUnknown, nil
	}

	// 3. Bounded summary pg_locks metadata (locktype, mode, relation schema/name only).
	lockRows, lockTrunc, lockErr := queryPGLocksSummarySafe(ctx, conn)
	if lockErr != nil && (ctx.Err() != nil || isPGTransportOrTimeoutError(lockErr)) {
		return out, model.DBDiagCapAvailable, lockErr
	}
	lockStatus := model.DBDiagCapAvailable
	if lockErr != nil {
		if isPGPermissionDenied(lockErr) {
			lockStatus = model.DBDiagCapDenied
		} else {
			lockStatus = model.DBDiagCapUnknown
		}
	}

	out = BuildPGLockSummary(actRows, lockRows)
	out.Status = lockStatus
	out.PartialTree = out.PartialTree || actTrunc || lockTrunc
	out.ActiveSessions = &aggActive
	if lockStatus == model.DBDiagCapAvailable {
		out.BlockedSessions = &aggBlocked
		out.RootBlockerCount = &aggRoots
		if aggMaxTrx.Valid && aggMaxTrx.Int64 >= 0 {
			v := uint64(aggMaxTrx.Int64)
			out.MaxTrxAgeSec = &v
		}
		if aggMaxWait.Valid && aggMaxWait.Int64 >= 0 {
			v := uint64(aggMaxWait.Int64)
			out.MaxLockWaitMs = &v
		}
	} else {
		out.BlockedSessions = nil
		out.RootBlockerCount = nil
		out.MaxLockWaitMs = nil
	}

	idleSummary, idleErr := CollectPGIdleInTx(ctx, conn, hasStatsRole)
	if idleErr != nil && (ctx.Err() != nil || isPGTransportOrTimeoutError(idleErr)) {
		return out, model.DBDiagCapAvailable, idleErr
	}
	if idleSummary != nil {
		out.PGIdleInTx = idleSummary
	}
	return out, model.DBDiagCapAvailable, nil
}

func queryPGActivitySafe(ctx context.Context, conn *pgx.Conn) ([]pgActivityRow, bool, error) {
	rows, err := conn.Query(ctx, `
		WITH ungranted_waits AS (
			SELECT l.pid, MIN(l.waitstart) AS wait_start
			FROM pg_catalog.pg_locks l
			WHERE NOT l.granted AND l.pid IS NOT NULL AND l.waitstart IS NOT NULL
			GROUP BY l.pid
		)
		SELECT a.pid,
		       COALESCE(a.datid, 0)::bigint,
		       COALESCE(a.datname, ''),
		       COALESCE(a.usesysid, 0)::bigint,
		       COALESCE(a.usename, ''),
		       COALESCE(a.application_name, ''),
		       COALESCE(host(a.client_addr), ''),
		       COALESCE(a.state, ''),
		       COALESCE(a.wait_event_type, ''),
		       COALESCE(a.wait_event, ''),
		       COALESCE(a.backend_type, ''),
		       a.backend_start,
		       a.xact_start,
		       a.query_start,
		       COALESCE(a.leader_pid, 0),
		       CASE
		           WHEN a.xact_start IS NULL THEN NULL
		           ELSE GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - a.xact_start)))::bigint)
		       END,
		       CASE
		           WHEN uw.wait_start IS NOT NULL THEN
		               GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - uw.wait_start)) * 1000)::bigint)
		           ELSE NULL
		       END,
		       pg_blocking_pids(a.pid)
		FROM pg_catalog.pg_stat_activity a
		LEFT JOIN ungranted_waits uw ON uw.pid = a.pid
		WHERE a.pid <> pg_backend_pid()
		ORDER BY (cardinality(pg_blocking_pids(a.pid)) > 0) DESC,
		         (COALESCE(a.state, '') = 'active') DESC,
		         (a.xact_start IS NOT NULL) DESC,
		         a.xact_start ASC NULLS LAST,
		         a.pid ASC
		LIMIT $1
	`, maxSessionRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []pgActivityRow
	for rows.Next() {
		var (
			r                   pgActivityRow
			datID64, useSysID64 int64
			backendStart        sql.NullTime
			xactStart           sql.NullTime
			queryStart          sql.NullTime
			trxAge, waitMs      sql.NullInt64
			blockers            []int32
		)
		if scanErr := rows.Scan(
			&r.pid, &datID64, &r.datname, &useSysID64, &r.usename,
			&r.applicationName, &r.clientAddr, &r.state,
			&r.waitEventType, &r.waitEvent, &r.backendType,
			&backendStart, &xactStart, &queryStart, &r.leaderPID,
			&trxAge, &waitMs, &blockers,
		); scanErr != nil {
			return nil, false, scanErr
		}
		if datID64 >= 0 {
			r.datID = uint32(datID64)
		}
		if useSysID64 >= 0 {
			r.useSysID = uint32(useSysID64)
		}
		r.datname = sanitizeBoundedText(r.datname, maxSanitizedFieldLength)
		r.usename = sanitizeBoundedText(r.usename, maxSanitizedFieldLength)
		r.applicationName = sanitizeBoundedText(r.applicationName, maxSanitizedFieldLength)
		r.clientAddr = sanitizeBoundedText(r.clientAddr, maxSanitizedFieldLength)
		r.state = sanitizeBoundedText(r.state, 64)
		r.waitEventType = sanitizeBoundedText(r.waitEventType, 64)
		r.waitEvent = sanitizeBoundedText(r.waitEvent, 64)
		r.backendType = sanitizeBoundedText(r.backendType, 64)
		if backendStart.Valid {
			ts := backendStart.Time.UTC()
			r.backendStart = &ts
		}
		if xactStart.Valid {
			ts := xactStart.Time.UTC()
			r.xactStart = &ts
		}
		if queryStart.Valid {
			ts := queryStart.Time.UTC()
			r.queryStart = &ts
		}
		if trxAge.Valid && trxAge.Int64 >= 0 {
			v := uint64(trxAge.Int64)
			r.trxAgeSec = &v
		}
		if waitMs.Valid && waitMs.Int64 >= 0 {
			v := uint64(waitMs.Int64)
			r.waitAgeMs = &v
		}
		r.blockingPIDs = blockers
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

func queryPGLocksSummarySafe(ctx context.Context, conn *pgx.Conn) ([]pgLockSummaryRow, bool, error) {
	rows, err := conn.Query(ctx, `
		SELECT COALESCE(l.pid, 0),
		       COALESCE(l.locktype, ''),
		       COALESCE(l.mode, ''),
		       COALESCE(l.granted, false),
		       COALESCE(n.nspname, ''),
		       COALESCE(c.relname, '')
		FROM pg_catalog.pg_locks l
		LEFT JOIN pg_catalog.pg_class c
		  ON c.oid = l.relation
		 AND (l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()) OR l.database = 0)
		LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT l.granted OR l.pid IS NULL
		ORDER BY l.granted ASC, l.pid ASC NULLS FIRST
		LIMIT $1
	`, maxLockWaitRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []pgLockSummaryRow
	for rows.Next() {
		var r pgLockSummaryRow
		if scanErr := rows.Scan(&r.pid, &r.lockType, &r.mode, &r.granted, &r.objectSchema, &r.objectName); scanErr != nil {
			return nil, false, scanErr
		}
		r.lockType = sanitizeBoundedText(r.lockType, 32)
		r.mode = sanitizeBoundedText(r.mode, 64)
		r.objectSchema = sanitizeBoundedText(r.objectSchema, maxSanitizedFieldLength)
		r.objectName = sanitizeBoundedText(r.objectName, maxSanitizedFieldLength)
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

// BuildPGLockSummary constructs a deterministic, cycle-safe PostgreSQL blocking
// tree from sanitized pg_stat_activity and pg_locks rows, folding parallel
// workers onto their leader PID and marking prepared transactions (PID 0) and
// non-'client backend' rows as actionable=false.
func BuildPGLockSummary(rows []pgActivityRow, lockRows []pgLockSummaryRow) model.DBDiagLockSummary {
	workerToLeader := make(map[int32]int32)
	for _, r := range rows {
		if r.leaderPID > 0 && r.leaderPID != r.pid {
			workerToLeader[r.pid] = r.leaderPID
		}
	}
	canonicalPID := func(pid int32) int32 {
		if pid <= 0 {
			return 0
		}
		if ldr, ok := workerToLeader[pid]; ok {
			return ldr
		}
		return pid
	}

	lockByPID := make(map[int32]pgLockSummaryRow)
	for _, lr := range lockRows {
		cpid := canonicalPID(lr.pid)
		if _, exists := lockByPID[cpid]; !exists || !lr.granted {
			lockByPID[cpid] = lr
		}
	}

	byPID := make(map[int32]*model.DBDiagSessionItem, len(rows))
	waitAgeByPID := make(map[int32]uint64)
	var maxTrxAge, maxWaitMs *uint64

	for _, r := range rows {
		// Skip parallel worker duplicates when their leader is present; their
		// blocking edges are still folded onto the leader below.
		if r.leaderPID > 0 && r.leaderPID != r.pid {
			continue
		}
		sid := strconv.FormatInt(int64(r.pid), 10)
		datID := r.datID
		useSysID := r.useSysID
		appName := r.applicationName
		backendType := r.backendType
		var waitEvType, waitEv *string
		if r.waitEventType != "" {
			v := r.waitEventType
			waitEvType = &v
		}
		if r.waitEvent != "" {
			v := r.waitEvent
			waitEv = &v
		}
		var timeSec uint64
		if r.trxAgeSec != nil {
			timeSec = *r.trxAgeSec
			if maxTrxAge == nil || *r.trxAgeSec > *maxTrxAge {
				v := *r.trxAgeSec
				maxTrxAge = &v
			}
		}
		if r.waitAgeMs != nil {
			waitAgeByPID[r.pid] = *r.waitAgeMs
			if maxWaitMs == nil || *r.waitAgeMs > *maxWaitMs {
				v := *r.waitAgeMs
				maxWaitMs = &v
			}
		}

		actionable := r.pid > 0 && strings.EqualFold(r.backendType, "client backend")
		item := &model.DBDiagSessionItem{
			SessionID:       sid,
			DBUser:          r.usename,
			Host:            r.clientAddr,
			DBName:          r.datname,
			Command:         r.backendType,
			State:           r.state,
			TimeSec:         timeSec,
			TrxAgeSec:       r.trxAgeSec,
			WaitAgeMs:       r.waitAgeMs,
			Actionable:      actionable,
			DatID:           &datID,
			UseSysID:        &useSysID,
			ApplicationName: &appName,
			WaitEventType:   waitEvType,
			WaitEvent:       waitEv,
			BackendType:     &backendType,
			BackendStart:    r.backendStart,
			XactStart:       r.xactStart,
			QueryStart:      r.queryStart,
		}
		if lr, ok := lockByPID[r.pid]; ok {
			applyPGLockFields(item, lr)
		}
		byPID[r.pid] = item
	}

	waiterToBlockers := make(map[uint64]map[uint64]struct{})
	blockerToWaiters := make(map[uint64]map[uint64]struct{})
	seenEdge := make(map[string]struct{})
	edges := make([]model.DBDiagLockWaitEdge, 0)
	partialTree := false

	for _, r := range rows {
		wPID := canonicalPID(r.pid)
		if r.waitAgeMs != nil {
			if prev, ok := waitAgeByPID[wPID]; !ok || *r.waitAgeMs > prev {
				waitAgeByPID[wPID] = *r.waitAgeMs
			}
			if maxWaitMs == nil || *r.waitAgeMs > *maxWaitMs {
				v := *r.waitAgeMs
				maxWaitMs = &v
			}
			if item, ok := byPID[wPID]; ok && (item.WaitAgeMs == nil || *r.waitAgeMs > *item.WaitAgeMs) {
				v := *r.waitAgeMs
				item.WaitAgeMs = &v
			}
		}
		for _, rawBlocker := range r.blockingPIDs {
			bPID := canonicalPID(rawBlocker)
			if bPID == wPID {
				continue
			}
			// Prepared transactions appear in pg_blocking_pids() as PID 0.
			if bPID == 0 {
				if _, exists := byPID[0]; !exists {
					bt := "prepared transaction"
					byPID[0] = &model.DBDiagSessionItem{
						SessionID:   "0",
						Command:     bt,
						State:       "prepared",
						BackendType: &bt,
						Actionable:  false,
					}
					if lr, ok := lockByPID[0]; ok {
						applyPGLockFields(byPID[0], lr)
					}
				}
			} else if _, exists := byPID[bPID]; !exists {
				partialTree = true
			}
			if _, exists := byPID[wPID]; !exists {
				partialTree = true
			}

			wStr := strconv.FormatInt(int64(wPID), 10)
			bStr := strconv.FormatInt(int64(bPID), 10)
			edgeKey := wStr + "->" + bStr
			if _, dup := seenEdge[edgeKey]; dup {
				continue
			}
			seenEdge[edgeKey] = struct{}{}

			var waitMs *uint64
			if ms, ok := waitAgeByPID[wPID]; ok {
				v := ms
				waitMs = &v
			}
			var lockType, lockMode, objSchema, objName *string
			if lr, ok := lockByPID[wPID]; ok {
				if lr.lockType != "" {
					v := lr.lockType
					lockType = &v
				}
				if lr.mode != "" {
					v := lr.mode
					lockMode = &v
				}
				if lr.objectSchema != "" {
					v := lr.objectSchema
					objSchema = &v
				}
				if lr.objectName != "" {
					v := lr.objectName
					objName = &v
				}
			}

			edges = append(edges, model.DBDiagLockWaitEdge{
				WaiterSessionID:  wStr,
				BlockerSessionID: bStr,
				LockType:         lockType,
				LockMode:         lockMode,
				ObjectSchema:     objSchema,
				ObjectName:       objName,
				WaitAgeMs:        waitMs,
			})

			wU := uint64(wPID)
			bU := uint64(bPID)
			if waiterToBlockers[wU] == nil {
				waiterToBlockers[wU] = make(map[uint64]struct{})
			}
			waiterToBlockers[wU][bU] = struct{}{}
			if blockerToWaiters[bU] == nil {
				blockerToWaiters[bU] = make(map[uint64]struct{})
			}
			blockerToWaiters[bU][wU] = struct{}{}

			if item, ok := byPID[wPID]; ok {
				if item.BlockingSessionID == nil {
					bc := bStr
					item.BlockingSessionID = &bc
				}
				item.BlockingPids = append(item.BlockingPids, bStr)
			}
		}
	}

	if hasBlockingCycle(waiterToBlockers) {
		partialTree = true
	}

	blockedCount := uint64(len(waiterToBlockers))
	var rootCount uint64
	for bU := range blockerToWaiters {
		if len(waiterToBlockers[bU]) == 0 {
			rootCount++
		}
	}

	var activeCount uint64
	sessions := make([]model.DBDiagSessionItem, 0, len(byPID))
	for pid, item := range byPID {
		u := uint64(pid)
		item.BlockedCount = len(blockerToWaiters[u])
		isWaiting := len(waiterToBlockers[u]) > 0
		if item.BlockedCount > 0 && !isWaiting {
			item.IsRootBlocker = true
		}
		if len(item.BlockingPids) > 1 {
			sort.Strings(item.BlockingPids)
		}
		if item.Actionable && (item.State == "active" || strings.HasPrefix(item.State, "idle in transaction") || isWaiting || item.IsRootBlocker) {
			activeCount++
		}
		sessions = append(sessions, *item)
	}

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
		MaxLockWaitMs:     maxWaitMs,
		MaxTrxAgeSec:      maxTrxAge,
		PartialTree:       partialTree,
		Sessions:          sessions,
		BlockingWaits:     edges,
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}
}

func applyPGLockFields(item *model.DBDiagSessionItem, lr pgLockSummaryRow) {
	if lr.lockType != "" && item.LockType == nil {
		v := lr.lockType
		item.LockType = &v
	}
	if lr.mode != "" && item.LockMode == nil {
		v := lr.mode
		item.LockMode = &v
	}
	status := "WAITING"
	if lr.granted {
		status = "GRANTED"
	}
	if item.LockStatus == nil {
		item.LockStatus = &status
	}
	if lr.objectSchema != "" && item.ObjectSchema == nil {
		v := lr.objectSchema
		item.ObjectSchema = &v
	}
	if lr.objectName != "" && item.ObjectName == nil {
		v := lr.objectName
		item.ObjectName = &v
	}
}

const (
	maxIdleInTxQueryPreviewRunes = 160

	pgIdleInTxAggQuery = `
		SELECT COALESCE(COUNT(*), 0)::bigint,
		       COALESCE(MAX(GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - COALESCE(state_change, xact_start, backend_start))))::bigint)), 0)::bigint,
		       COALESCE(MAX(CASE
		           WHEN backend_xmin IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - COALESCE(xact_start, state_change, backend_start))))::bigint)
		           ELSE 0
		       END), 0)::bigint,
		       COALESCE(BOOL_OR(backend_xmin IS NOT NULL), false),
		       COALESCE(MAX(CASE
		           WHEN backend_xmin IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - COALESCE(state_change, xact_start, backend_start))))::bigint)
		           ELSE 0
		       END), 0)::bigint
		FROM pg_catalog.pg_stat_activity
		WHERE pid <> pg_backend_pid()
		  AND state IN ('idle in transaction', 'idle in transaction (aborted)')
	`

	pgIdleInTxSessionsQuery = `
		SELECT a.pid,
		       a.backend_start,
		       COALESCE(a.datname, ''),
		       COALESCE(a.usename, ''),
		       COALESCE(a.application_name, ''),
		       COALESCE(a.state, ''),
		       CASE
		           WHEN a.xact_start IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - a.xact_start)))::bigint)
		           ELSE 0
		       END AS xact_duration_sec,
		       GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - COALESCE(a.state_change, a.xact_start, a.backend_start))))::bigint) AS idle_duration_sec,
		       (a.backend_xmin IS NOT NULL) AS holding_backend_xmin,
		       COALESCE(LEFT(a.query, 512), ''),
		       COALESCE(a.datid, 0)::bigint,
		       COALESCE(a.usesysid, 0)::bigint,
		       COALESCE(a.backend_type, ''),
		       a.xact_start,
		       a.query_start
		FROM pg_catalog.pg_stat_activity a
		WHERE a.pid <> pg_backend_pid()
		  AND a.state IN ('idle in transaction', 'idle in transaction (aborted)')
		ORDER BY idle_duration_sec DESC, a.pid ASC
		LIMIT $1
	`
)

type pgIdleQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// CollectPGIdleInTx gathers aggregate idle-in-transaction counts, oldest xmin
// horizon age, and up to 15 longest-idle sessions with literal-redacted query
// previews and exact (pid, backendStart) identity. Returns nil when cluster-wide
// pg_stat_activity visibility (pg_monitor / pg_read_all_stats / superuser) is
// unavailable so missing privileges are never misreported as healthy zeroes.
func CollectPGIdleInTx(ctx context.Context, q pgIdleQuerier, hasStatsRole bool) (*model.PGIdleInTxSummary, error) {
	if !hasStatsRole {
		return nil, nil
	}

	out := &model.PGIdleInTxSummary{
		Status:   model.DBDiagStatusHealthy,
		Sessions: []model.PGIdleInTxSessionItem{},
	}

	var (
		countVal, maxIdleVal, oldestXminVal, maxIdleHoldingXminVal int64
		hasHoldingXmin                                             bool
	)
	if err := q.QueryRow(ctx, pgIdleInTxAggQuery).Scan(
		&countVal, &maxIdleVal, &oldestXminVal, &hasHoldingXmin, &maxIdleHoldingXminVal,
	); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		if isPGPermissionDenied(err) {
			return nil, nil
		}
		return nil, nil
	}

	out.IdleInTxCount = nonNegUint64(countVal)
	out.MaxIdleInTxSec = nonNegUint64(maxIdleVal)
	out.OldestXminAgeSec = nonNegUint64(oldestXminVal)
	out.HasHoldingBackendXmin = hasHoldingXmin
	out.MaxIdleHoldingXminSec = nonNegUint64(maxIdleHoldingXminVal)

	rows, err := q.Query(ctx, pgIdleInTxSessionsQuery, model.PGAdvisorMaxIdleInTxSessions)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		out.Status = EvaluatePGIdleInTxStatus(out)
		return out, nil
	}
	defer rows.Close()

	for rows.Next() {
		var (
			pid                              int32
			backendStart                     sql.NullTime
			datname, usename, appName, state string
			xactDur, idleDur                 int64
			holdingXmin                      bool
			rawQuery                         string
			datID64, useSysID64              int64
			backendType                      string
			xactStart, queryStart            sql.NullTime
		)
		if scanErr := rows.Scan(
			&pid, &backendStart, &datname, &usename, &appName, &state,
			&xactDur, &idleDur, &holdingXmin, &rawQuery,
			&datID64, &useSysID64, &backendType, &xactStart, &queryStart,
		); scanErr != nil {
			return nil, scanErr
		}
		item := model.PGIdleInTxSessionItem{
			PID:                pid,
			DBName:             sanitizeBoundedText(datname, maxSanitizedFieldLength),
			Usename:            sanitizeBoundedText(usename, maxSanitizedFieldLength),
			ApplicationName:    sanitizeBoundedText(appName, maxSanitizedFieldLength),
			State:              sanitizeBoundedText(state, 64),
			XactDurationSec:    nonNegUint64(xactDur),
			IdleDurationSec:    nonNegUint64(idleDur),
			HoldingBackendXmin: holdingXmin,
			QueryPreview:       RedactPGQueryPreview(rawQuery),
			BackendType:        sanitizeBoundedText(backendType, 64),
		}
		if backendStart.Valid {
			ts := backendStart.Time.UTC()
			item.BackendStart = ts.Format(time.RFC3339Nano)
			item.BackendStartTime = &ts
		}
		if datID64 > 0 {
			v := uint32(datID64)
			item.DatID = &v
		}
		if useSysID64 > 0 {
			v := uint32(useSysID64)
			item.UseSysID = &v
		}
		if xactStart.Valid {
			ts := xactStart.Time.UTC()
			item.XactStart = &ts
		}
		if queryStart.Valid {
			ts := queryStart.Time.UTC()
			item.QueryStart = &ts
		}
		out.Sessions = append(out.Sessions, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out.Status = EvaluatePGIdleInTxStatus(out)
	return out, nil
}

// RedactPGQueryPreview performs PostgreSQL-aware redaction of string literals
// (including E'...' backslash escapes), dollar-quoted strings ($$...$$ and
// $tag$...$tag$), numeric literals, and SQL comments (-- line comments and
// nested /* ... */ block comments). It fails closed (returning "") whenever
// input ends inside an unterminated string literal, dollar-quoted literal,
// double-quoted identifier, or block comment so truncated previews never leak
// literal fragments.
func RedactPGQueryPreview(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "<insufficient privilege>") {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxIdleInTxQueryPreviewRunes+8))
	n := len(trimmed)
	lastSpace := false
	writeSpace := func() {
		if b.Len() > 0 && !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	isPGIdentByte := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c >= 0x80
	}
	for i := 0; i < n; {
		ch := trimmed[i]
		// Collapse whitespace & control characters.
		if ch <= 0x20 || ch == 0x7f {
			writeSpace()
			i++
			continue
		}
		// Strip SQL line comments (-- ... until newline or EOF).
		if ch == '-' && i+1 < n && trimmed[i+1] == '-' {
			i += 2
			for i < n && trimmed[i] != '\n' && trimmed[i] != '\r' {
				i++
			}
			writeSpace()
			continue
		}
		// Strip nested PostgreSQL block comments (/* ... /* ... */ ... */).
		// Fail closed on unterminated block comment.
		if ch == '/' && i+1 < n && trimmed[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if i+1 < n && trimmed[i] == '/' && trimmed[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if i+1 < n && trimmed[i] == '*' && trimmed[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return ""
			}
			writeSpace()
			continue
		}
		// PostgreSQL escape string literal E'...' / e'...' supporting both
		// backslash escapes (\', \\, etc.) and doubled single quotes ('').
		// Fail closed on unterminated escape string.
		if (ch == 'E' || ch == 'e') && i+1 < n && trimmed[i+1] == '\'' && (i == 0 || !isPGIdentByte(trimmed[i-1])) {
			i += 2
			closed := false
			for i < n {
				if trimmed[i] == '\\' {
					if i+1 >= n {
						return ""
					}
					i += 2
					continue
				}
				if trimmed[i] == '\'' {
					if i+1 < n && trimmed[i+1] == '\'' {
						i += 2
						continue
					}
					closed = true
					i++
					break
				}
				i++
			}
			if !closed {
				return ""
			}
			b.WriteString("'?'")
			lastSpace = false
			continue
		}
		// Standard single-quoted string literal -> '?' (fail closed if unterminated).
		if ch == '\'' {
			i++
			closed := false
			for i < n {
				if trimmed[i] == '\'' {
					if i+1 < n && trimmed[i+1] == '\'' {
						i += 2
						continue
					}
					closed = true
					i++
					break
				}
				i++
			}
			if !closed {
				return ""
			}
			b.WriteString("'?'")
			lastSpace = false
			continue
		}
		// Double-quoted identifier "..." preserved verbatim so embedded quotes,
		// digits, or comment delimiters inside identifiers are not misparsed;
		// fail closed if unterminated.
		if ch == '"' {
			start := i
			i++
			closed := false
			for i < n {
				if trimmed[i] == '"' {
					if i+1 < n && trimmed[i+1] == '"' {
						i += 2
						continue
					}
					closed = true
					i++
					break
				}
				i++
			}
			if !closed {
				return ""
			}
			b.WriteString(trimmed[start:i])
			lastSpace = false
			continue
		}
		// Dollar-quoted literal $$...$$ or $tag$...$tag$ -> '?' (valid PG tag
		// cannot start with a digit so $1 positional params stay intact; fail
		// closed if unterminated).
		if ch == '$' {
			j := i + 1
			if j < n && trimmed[j] == '$' {
				// Empty tag $$
				endIdx := strings.Index(trimmed[j+1:], "$$")
				if endIdx < 0 {
					return ""
				}
				i = j + 1 + endIdx + 2
				b.WriteString("'?'")
				lastSpace = false
				continue
			}
			if j < n && ((trimmed[j] >= 'a' && trimmed[j] <= 'z') || (trimmed[j] >= 'A' && trimmed[j] <= 'Z') || trimmed[j] == '_' || trimmed[j] >= 0x80) {
				j++
				for j < n && ((trimmed[j] >= 'a' && trimmed[j] <= 'z') || (trimmed[j] >= 'A' && trimmed[j] <= 'Z') || (trimmed[j] >= '0' && trimmed[j] <= '9') || trimmed[j] == '_' || trimmed[j] >= 0x80) {
					j++
				}
				if j < n && trimmed[j] == '$' {
					tag := trimmed[i : j+1]
					endIdx := strings.Index(trimmed[j+1:], tag)
					if endIdx < 0 {
						return ""
					}
					i = j + 1 + endIdx + len(tag)
					b.WriteString("'?'")
					lastSpace = false
					continue
				}
			}
		}
		// Standalone numeric literal -> ? (preserve identifiers like tbl_2 or $1).
		if (ch >= '0' && ch <= '9') || (ch == '.' && i+1 < n && trimmed[i+1] >= '0' && trimmed[i+1] <= '9') {
			prevIsIdent := i > 0 && isPGIdentByte(trimmed[i-1])
			if !prevIsIdent {
				j := i + 1
				if ch == '0' && j < n && (trimmed[j] == 'x' || trimmed[j] == 'X') {
					j++
					for j < n && ((trimmed[j] >= '0' && trimmed[j] <= '9') || (trimmed[j] >= 'a' && trimmed[j] <= 'f') || (trimmed[j] >= 'A' && trimmed[j] <= 'F')) {
						j++
					}
				} else {
					for j < n && ((trimmed[j] >= '0' && trimmed[j] <= '9') || trimmed[j] == '.') {
						j++
					}
					if j < n && (trimmed[j] == 'e' || trimmed[j] == 'E') {
						k := j + 1
						if k < n && (trimmed[k] == '+' || trimmed[k] == '-') {
							k++
						}
						if k < n && trimmed[k] >= '0' && trimmed[k] <= '9' {
							j = k + 1
							for j < n && trimmed[j] >= '0' && trimmed[j] <= '9' {
								j++
							}
						}
					}
				}
				b.WriteByte('?')
				lastSpace = false
				i = j
				continue
			}
		}
		b.WriteByte(ch)
		lastSpace = false
		i++
	}
	res := strings.TrimSpace(b.String())
	runes := []rune(res)
	if len(runes) > maxIdleInTxQueryPreviewRunes {
		return string(runes[:maxIdleInTxQueryPreviewRunes-3]) + "..."
	}
	return res
}
