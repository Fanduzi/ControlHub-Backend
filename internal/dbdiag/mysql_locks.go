package dbdiag

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"strings"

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
	trxAgeSec    *uint64
	waitAgeMs    *uint64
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
//
// It requires verified instance-wide PROCESS visibility before reporting a
// numeric ActiveSessions count, computes aggregate counts independently of the
// 200-row detail sample caps, and returns any transport/timeout error so the
// collector can classify a mid-collection timeout as unreachable.
func CollectMySQLLocks(
	ctx context.Context,
	db *sql.DB,
	info ServerInfo,
	hasProcessPriv bool,
	grantsErr error,
) (model.DBDiagLockSummary, string, error) {
	out := model.DBDiagLockSummary{
		Status:            model.DBDiagCapUnknown,
		Sessions:          []model.DBDiagSessionItem{},
		BlockingWaits:     []model.DBDiagLockWaitEdge{},
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}

	// Verify instance-wide session visibility before reading PROCESSLIST so an
	// account without global PROCESS never publishes a misleading self-only 0.
	sessionsCap := model.DBDiagCapAvailable
	var procs []rawProcessRow
	var procsTruncated bool
	if grantsErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(grantsErr) {
			return out, model.DBDiagCapUnknown, grantsErr
		}
		if isMySQLAccessDenied(grantsErr) {
			sessionsCap = model.DBDiagCapDenied
		} else {
			sessionsCap = model.DBDiagCapUnknown
		}
	} else if !hasProcessPriv {
		sessionsCap = model.DBDiagCapDenied
	} else {
		var procErr error
		procs, procsTruncated, procErr = queryMySQLProcesslistSafe(ctx, db)
		if procErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(procErr) {
				return out, model.DBDiagCapUnknown, procErr
			}
			if isMySQLAccessDenied(procErr) {
				sessionsCap = model.DBDiagCapDenied
			} else if isMySQLTableOrSyntaxUnsupported(procErr) {
				sessionsCap = model.DBDiagCapUnsupported
			} else {
				sessionsCap = model.DBDiagCapUnknown
			}
		}
	}

	trxRows, trxsTruncated, trxErr := queryMySQLInnoDBTrxSafe(ctx, db)
	if trxErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(trxErr)) {
		return out, sessionsCap, trxErr
	}

	// Compute instance-wide active session total independently of the 200-row sample.
	var activeTotal *uint64
	if sessionsCap == model.DBDiagCapAvailable {
		cnt, cntErr := queryMySQLActiveSessionCountSafe(ctx, db, trxErr == nil)
		if cntErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(cntErr) {
				return out, sessionsCap, cntErr
			}
		} else {
			activeTotal = &cnt
		}
	}

	if trxErr != nil {
		summary := BuildLockSummary(procs, nil, nil)
		if sessionsCap == model.DBDiagCapAvailable {
			summary.ActiveSessions = activeTotal
		} else {
			summary.ActiveSessions = nil
		}
		summary.PartialTree = summary.PartialTree || procsTruncated
		switch {
		case isMySQLAccessDenied(trxErr):
			summary.Status = model.DBDiagCapDenied
		case isMySQLTableOrSyntaxUnsupported(trxErr):
			summary.Status = model.DBDiagCapUnsupported
		default:
			summary.Status = model.DBDiagCapUnknown
		}
		summary.BlockedSessions = nil
		summary.RootBlockerCount = nil
		summary.MaxLockWaitMs = nil
		summary.MaxTrxAgeSec = nil
		return summary, sessionsCap, nil
	}

	aggMaxTrxAge, aggMaxWaitMs, trxAggErr := queryMySQLInnoDBTrxMaxAgesSafe(ctx, db)
	if trxAggErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(trxAggErr)) {
		return out, sessionsCap, trxAggErr
	}

	var waitRows []rawLockWaitRow
	var waitsTruncated bool
	var waitErr error
	var aggBlocked, aggRoots *uint64
	lockStatus := model.DBDiagCapAvailable
	if info.SupportsDataLocks() {
		psEnabled, psErr := isPerformanceSchemaEnabled(ctx, db)
		if psErr != nil {
			return out, sessionsCap, psErr
		}
		if !psEnabled {
			lockStatus = model.DBDiagCapDisabled
		} else {
			waitRows, waitsTruncated, waitErr = queryMySQL8DataLockWaitsSafe(ctx, db)
			if waitErr == nil {
				b, r, aggErr := queryMySQL8LockWaitAggregateSafe(ctx, db)
				if aggErr != nil {
					waitErr = aggErr
				} else {
					aggBlocked = &b
					aggRoots = &r
				}
			}
		}
	} else {
		waitRows, waitsTruncated, waitErr = queryMySQL57InnoDBLockWaitsSafe(ctx, db)
		if waitErr == nil {
			b, r, aggErr := queryMySQL57LockWaitAggregateSafe(ctx, db)
			if aggErr != nil {
				waitErr = aggErr
			} else {
				aggBlocked = &b
				aggRoots = &r
			}
		}
	}
	if waitErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(waitErr) {
			return out, sessionsCap, waitErr
		}
		switch {
		case isMySQLAccessDenied(waitErr):
			lockStatus = model.DBDiagCapDenied
		case isMySQLTableOrSyntaxUnsupported(waitErr):
			lockStatus = model.DBDiagCapUnsupported
		default:
			lockStatus = model.DBDiagCapUnknown
		}
	}

	out = BuildLockSummary(procs, trxRows, waitRows)
	out.Status = lockStatus
	out.PartialTree = out.PartialTree || procsTruncated || trxsTruncated || waitsTruncated

	if sessionsCap == model.DBDiagCapAvailable {
		out.ActiveSessions = activeTotal
	} else {
		out.ActiveSessions = nil
	}
	if trxAggErr == nil {
		out.MaxTrxAgeSec = aggMaxTrxAge
	}

	if lockStatus != model.DBDiagCapAvailable {
		// Never fabricate 0 blocked sessions when lock-wait tables were denied/disabled.
		out.BlockedSessions = nil
		out.RootBlockerCount = nil
		out.MaxLockWaitMs = nil
	} else {
		if aggBlocked != nil {
			out.BlockedSessions = aggBlocked
		}
		if aggRoots != nil {
			out.RootBlockerCount = aggRoots
		}
		if trxAggErr == nil && aggMaxWaitMs != nil {
			if out.MaxLockWaitMs == nil || *aggMaxWaitMs > *out.MaxLockWaitMs {
				v := *aggMaxWaitMs
				out.MaxLockWaitMs = &v
			}
		}
	}

	if info.SupportsDataLocks() && lockStatus == model.DBDiagCapAvailable {
		mdl, mdlTruncated, mdlErr := queryMySQLMetadataLockWaitsSafe(ctx, db)
		if mdlErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(mdlErr)) {
			return out, sessionsCap, mdlErr
		}
		if mdlErr == nil {
			out.MetadataLockWaits = mdl
			if mdlTruncated {
				out.PartialTree = true
			}
		}
	}
	return out, sessionsCap, nil
}

// BuildLockSummary builds a deterministic, cycle-safe blocking tree and summary
// metrics from sanitized processlist, InnoDB transaction, and lock-wait rows.
// Waiter and root-blocker totals are derived directly from the wait graph so
// waiters excluded from the processlist sample are never dropped to zero.
func BuildLockSummary(procs []rawProcessRow, trxs []rawTrxRow, waits []rawLockWaitRow) model.DBDiagLockSummary {
	bySession := make(map[uint64]*model.DBDiagSessionItem, len(procs))
	for _, p := range procs {
		sid := strconv.FormatUint(p.sessionID, 10)
		bySession[p.sessionID] = &model.DBDiagSessionItem{
			SessionID:  sid,
			DBUser:     p.dbUser,
			Host:       p.host,
			DBName:     p.dbName,
			Command:    p.command,
			State:      p.state,
			TimeSec:    p.timeSec,
			Actionable: isMySQLSessionActionable(p.sessionID, p.dbUser, p.command),
		}
	}

	var maxTrxAge *uint64
	waitAgeBySession := make(map[uint64]uint64)
	for _, trx := range trxs {
		if trx.trxAgeSec != nil {
			if maxTrxAge == nil || *trx.trxAgeSec > *maxTrxAge {
				v := *trx.trxAgeSec
				maxTrxAge = &v
			}
		}
		if trx.waitAgeMs != nil {
			if prev, exists := waitAgeBySession[trx.sessionID]; !exists || *trx.waitAgeMs > prev {
				waitAgeBySession[trx.sessionID] = *trx.waitAgeMs
			}
		}
		item, exists := bySession[trx.sessionID]
		if !exists {
			continue
		}
		idCopy := trx.trxID
		rlCopy := trx.rowsLocked
		rmCopy := trx.rowsModified
		item.TrxID = &idCopy
		if trx.trxAgeSec != nil {
			v := *trx.trxAgeSec
			item.TrxAgeSec = &v
		}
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
		if msVal, ok := waitAgeBySession[w.waiterSessionID]; ok {
			v := msVal
			waitMs = &v
			if maxLockWaitMs == nil || v > *maxLockWaitMs {
				cp := v
				maxLockWaitMs = &cp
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

	// Derive distinct waiter and root-blocker counts directly from the wait graph,
	// independent of whether every endpoint appeared in the processlist sample.
	blockedCount := uint64(len(waiterToBlockers))
	var rootCount uint64
	for blockerID := range blockerToWaiters {
		if len(waiterToBlockers[blockerID]) == 0 {
			rootCount++
		}
	}

	var activeCount uint64
	sessions := make([]model.DBDiagSessionItem, 0, len(bySession))
	for sid, item := range bySession {
		blockedSet := blockerToWaiters[sid]
		item.BlockedCount = len(blockedSet)
		isWaiting := len(waiterToBlockers[sid]) > 0
		if item.BlockedCount > 0 && !isWaiting {
			item.IsRootBlocker = true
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

func isMySQLSessionActionable(sessionID uint64, dbUser, command string) bool {
	if sessionID == 0 {
		return false
	}
	u := strings.ToLower(strings.TrimSpace(dbUser))
	if u == "system user" || u == "event_scheduler" {
		return false
	}
	cmd := strings.ToLower(strings.TrimSpace(command))
	if cmd == "daemon" || cmd == "connect" || cmd == "connect out" ||
		strings.HasPrefix(cmd, "binlog dump") ||
		strings.HasPrefix(cmd, "replica") ||
		strings.HasPrefix(cmd, "slave") {
		return false
	}
	return true
}

func isSessionActive(item model.DBDiagSessionItem, isWaiting bool) bool {
	if isWaiting || item.IsRootBlocker || item.TrxID != nil {
		return true
	}
	cmd := strings.ToLower(strings.TrimSpace(item.Command))
	return cmd != "" && cmd != "sleep" && cmd != "daemon" && cmd != "binlog dump" && cmd != "binlog dump gtid"
}

func hasBlockingCycle(adj map[uint64]map[uint64]struct{}) bool {
	return hasBlockingCycleKey(adj)
}

func hasBlockingCycleKey[K comparable](adj map[K]map[K]struct{}) bool {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[K]int, len(adj))
	var dfs func(u K) bool
	dfs = func(u K) bool {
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
