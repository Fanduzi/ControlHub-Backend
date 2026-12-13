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

// TiDBCollector collects safe-by-construction diagnostics from TiDB v7.5 LTS /
// v8.5+ clusters using go-sql-driver/mysql with strict SSRF/TLS/host pinning.
type TiDBCollector struct {
	openDB func(ctx context.Context, rawDSN string, policy DSNPolicy, pin *TargetPin) (*sql.DB, error)
	now    func() time.Time
}

// NewTiDBCollector constructs a hardened TiDB diagnostics collector.
func NewTiDBCollector() *TiDBCollector {
	return &TiDBCollector{
		openDB: openHardenedMySQLDB,
		now:    time.Now,
	}
}

// ProbeCredential opens one short-lived read-only TiDB connection and checks
// grants and per-panel capabilities without requiring SUPER.
func (c *TiDBCollector) ProbeCredential(
	ctx context.Context,
	rawDSN, credKind string,
	policy DSNPolicy,
) (ProbeResult, error) {
	db, err := c.openDB(ctx, rawDSN, policy, nil)
	if err != nil {
		return ProbeResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		info.Flavor = model.DBDiagFlavorTiDB
	}
	res, err := ProbeTiDBCapabilities(ctx, db, info, credKind)
	if err != nil || ctx.Err() != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction && res.Overprivileged {
		return res, ErrCredentialOverprivileged
	}
	return res, nil
}

// CollectOverview gathers TiDB cluster sessions/blocking tree, bounded
// CLUSTER_DEADLOCKS observations, top-20 slow digests, optional read-only
// DDL_JOBS, and optional TiCDC HTTP API v2 lag.
func (c *TiDBCollector) CollectOverview(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	thresholds model.DBDiagThresholds,
	opts CollectOptions,
) (OverviewResult, error) {
	now := c.now().UTC()
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return OverviewResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		info.Flavor = model.DBDiagFlavorTiDB
	}
	globalKill, gkErr := DetectTiDBGlobalKill(ctx, db)
	if gkErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	info.GlobalKill = globalKill

	grantLines, grantsErr := fetchMySQLGrants(ctx, db)
	if ctx.Err() != nil || (grantsErr != nil && isMySQLTransportOrTimeoutError(grantsErr)) {
		return OverviewResult{}, ErrTargetUnreachable
	}
	hasProcess := grantsErr == nil && HasProcessPrivilege(grantLines)

	locks, sessionsCap, err := CollectTiDBLocks(ctx, db, hasProcess, grantsErr)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	deadlocks, err := CollectTiDBDeadlocks(ctx, db)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	slowDigests, err := CollectTiDBSlowDigests(ctx, db)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	ddlJobs, err := CollectTiDBDDLJobs(ctx, db)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}

	replication := model.DBDiagReplicationSummary{
		Status:       model.DBDiagCapUnsupported,
		Role:         model.DBDiagRoleCluster,
		Channels:     []model.DBDiagReplicaChannel{},
		GroupMembers: []model.DBDiagGroupReplicationMember{},
	}
	ticdcCap := model.DBDiagExtStatusUnconfigured
	if len(opts.TiCDCConfig) > 0 {
		ticdc := CollectTiCDCLag(ctx, opts.TiCDCConfig, policy, opts.TiCDCBearerToken, now)
		replication.TiCDC = ticdc
		ticdcCap = ticdc.Status
		if ticdc.Status == model.DBDiagExtStatusAvailable {
			replication.Status = model.DBDiagCapAvailable
			replication.MaxLagMs = ticdc.MaxLagMs
		}
	}

	caps := model.DBDiagCapabilities{
		Sessions:    sessionsCap,
		Locks:       locks.Status,
		Replication: replication.Status,
		Deadlocks:   deadlocks.Status,
		SlowDigests: slowDigests.Status,
		Galera:      model.DBDiagCapUnsupported,
		DDLJobs:     ddlJobs.Status,
		TiCDC:       ticdcCap,
		GlobalKill:  globalKill,
	}
	status := EvaluateOverviewStatusFull(locks, replication, deadlocks, nil, nil, thresholds)
	return OverviewResult{
		Server:       info,
		Status:       status,
		CapturedAt:   now,
		Capabilities: caps,
		Locks:        locks,
		Replication:  replication,
		Deadlocks:    deadlocks,
		SlowDigests:  slowDigests,
		TiDBDDLJobs:  ddlJobs,
	}, nil
}

type tidbProcessRow struct {
	sessionID uint64
	dbUser    string
	host      string
	dbName    string
	command   string
	timeSec   uint64
	state     string
	instance  string
	txnStart  string
}

type tidbTrxRow struct {
	trxID     uint64
	sessionID uint64
	instance  string
	state     string
	trxAgeSec *uint64
}

type tidbLockWaitRow struct {
	trxID        uint64
	holdingTrxID uint64
	sqlDigest    string
}

// CollectTiDBLocks gathers TiDB cluster-wide sessions and blocking edges strictly
// without selecting CLUSTER_PROCESSLIST.INFO, DATA_LOCK_WAITS.KEY,
// DATA_LOCK_WAITS.KEY_INFO, or CLUSTER_TIDB_TRX.ALL_SQL_DIGESTS.
func CollectTiDBLocks(
	ctx context.Context,
	db *sql.DB,
	hasProcess bool,
	grantsErr error,
) (model.DBDiagLockSummary, string, error) {
	out := model.DBDiagLockSummary{
		Status:            model.DBDiagCapUnknown,
		Sessions:          []model.DBDiagSessionItem{},
		BlockingWaits:     []model.DBDiagLockWaitEdge{},
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}

	sessionsCap := model.DBDiagCapAvailable
	var procs []tidbProcessRow
	var procsTrunc bool
	var activeTotal *uint64

	if grantsErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(grantsErr) {
			return out, model.DBDiagCapUnknown, grantsErr
		}
		if isMySQLAccessDenied(grantsErr) {
			sessionsCap = model.DBDiagCapDenied
		} else {
			sessionsCap = model.DBDiagCapUnknown
		}
	} else if !hasProcess {
		sessionsCap = model.DBDiagCapDenied
	} else {
		var pErr error
		procs, procsTrunc, pErr = queryTiDBClusterProcesslistSafe(ctx, db)
		if pErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(pErr) {
				return out, model.DBDiagCapUnknown, pErr
			}
			if isMySQLAccessDenied(pErr) {
				sessionsCap = model.DBDiagCapDenied
			} else if isMySQLTableOrSyntaxUnsupported(pErr) {
				sessionsCap = model.DBDiagCapUnsupported
			} else {
				sessionsCap = model.DBDiagCapUnknown
			}
		} else {
			cnt, cErr := queryTiDBActiveSessionCountSafe(ctx, db)
			if cErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(cErr)) {
				return out, sessionsCap, cErr
			}
			if cErr == nil {
				activeTotal = &cnt
			}
		}
	}

	trxs, trxTrunc, trxErr := queryTiDBClusterTrxSafe(ctx, db)
	if trxErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(trxErr)) {
		return out, sessionsCap, trxErr
	}
	waits, waitTrunc, waitErr := queryTiDBDataLockWaitsSafe(ctx, db)
	if waitErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(waitErr)) {
		return out, sessionsCap, waitErr
	}

	lockStatus := model.DBDiagCapAvailable
	var aggMaxTrx *uint64
	var aggBlocked, aggRoots *uint64
	if trxErr != nil {
		lockStatus = classifyMySQLPanelErr(trxErr)
	} else if waitErr != nil {
		lockStatus = classifyMySQLPanelErr(waitErr)
	} else {
		mt, mErr := queryTiDBMaxTrxAgeSafe(ctx, db)
		if mErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(mErr)) {
			return out, sessionsCap, mErr
		}
		if mErr == nil {
			aggMaxTrx = mt
		}
		b, r, aErr := queryTiDBLockWaitAggSafe(ctx, db)
		if aErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(aErr)) {
			return out, sessionsCap, aErr
		}
		if aErr == nil {
			aggBlocked = &b
			aggRoots = &r
		}
	}

	out = BuildTiDBLockSummary(procs, trxs, waits)
	out.Status = lockStatus
	out.PartialTree = out.PartialTree || procsTrunc || trxTrunc || waitTrunc
	if sessionsCap == model.DBDiagCapAvailable {
		out.ActiveSessions = activeTotal
	} else {
		out.ActiveSessions = nil
	}
	if lockStatus != model.DBDiagCapAvailable {
		out.BlockedSessions = nil
		out.RootBlockerCount = nil
		out.MaxLockWaitMs = nil
		out.MaxTrxAgeSec = nil
	} else {
		if aggBlocked != nil {
			out.BlockedSessions = aggBlocked
		}
		if aggRoots != nil {
			out.RootBlockerCount = aggRoots
		}
		if aggMaxTrx != nil {
			out.MaxTrxAgeSec = aggMaxTrx
		}
	}
	return out, sessionsCap, nil
}

func queryTiDBClusterProcesslistSafe(ctx context.Context, db *sql.DB) ([]tidbProcessRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(DB, ''),
		       COALESCE(COMMAND, ''), COALESCE(TIME, 0), COALESCE(STATE, ''),
		       COALESCE(INSTANCE, ''), COALESCE(TXNSTART, '')
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE ID <> CONNECTION_ID()
		ORDER BY (LOWER(COALESCE(COMMAND, '')) = 'sleep') ASC, TIME DESC, ID ASC
		LIMIT ?
	`, maxSessionRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []tidbProcessRow
	for rows.Next() {
		var r tidbProcessRow
		var idStr string
		var timeSigned int64
		if scanErr := rows.Scan(&idStr, &r.dbUser, &r.host, &r.dbName, &r.command, &timeSigned, &r.state, &r.instance, &r.txnStart); scanErr != nil {
			return nil, false, scanErr
		}
		if parsed, pErr := strconv.ParseUint(strings.TrimSpace(idStr), 10, 64); pErr == nil {
			r.sessionID = parsed
		}
		if timeSigned > 0 {
			r.timeSec = uint64(timeSigned)
		}
		r.dbUser = sanitizeBoundedText(r.dbUser, maxSanitizedFieldLength)
		r.host = sanitizeBoundedText(r.host, maxSanitizedFieldLength)
		r.dbName = sanitizeBoundedText(r.dbName, maxSanitizedFieldLength)
		r.command = sanitizeBoundedText(r.command, 64)
		r.state = sanitizeBoundedText(r.state, maxSanitizedFieldLength)
		r.instance = sanitizeBoundedText(r.instance, maxSanitizedFieldLength)
		r.txnStart = sanitizeBoundedText(r.txnStart, 64)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	trunc := len(out) > maxSessionRows
	if trunc {
		out = out[:maxSessionRows]
	}
	return out, trunc, nil
}

func queryTiDBActiveSessionCountSafe(ctx context.Context, db *sql.DB) (uint64, error) {
	var cnt uint64
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE ID <> CONNECTION_ID()
		  AND LOWER(COALESCE(COMMAND, '')) NOT IN ('', 'sleep', 'daemon')
	`).Scan(&cnt)
	return cnt, err
}

func queryTiDBClusterTrxSafe(ctx context.Context, db *sql.DB) ([]tidbTrxRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ID, SESSION_ID, COALESCE(INSTANCE, ''), COALESCE(STATE, ''),
		       CASE
		           WHEN START_TIME IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(SECOND, START_TIME, NOW()))
		       END
		FROM INFORMATION_SCHEMA.CLUSTER_TIDB_TRX
		ORDER BY START_TIME ASC
		LIMIT ?
	`, maxSessionRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []tidbTrxRow
	for rows.Next() {
		var r tidbTrxRow
		var idStr, sessStr string
		var age sql.NullInt64
		if scanErr := rows.Scan(&idStr, &sessStr, &r.instance, &r.state, &age); scanErr != nil {
			return nil, false, scanErr
		}
		r.trxID, _ = strconv.ParseUint(strings.TrimSpace(idStr), 10, 64)
		r.sessionID, _ = strconv.ParseUint(strings.TrimSpace(sessStr), 10, 64)
		r.instance = sanitizeBoundedText(r.instance, maxSanitizedFieldLength)
		r.state = sanitizeBoundedText(r.state, 64)
		if age.Valid && age.Int64 >= 0 {
			v := uint64(age.Int64)
			r.trxAgeSec = &v
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	trunc := len(out) > maxSessionRows
	if trunc {
		out = out[:maxSessionRows]
	}
	return out, trunc, nil
}

func queryTiDBMaxTrxAgeSafe(ctx context.Context, db *sql.DB) (*uint64, error) {
	var maxAge sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT MAX(CASE
		           WHEN START_TIME IS NULL THEN NULL
		           ELSE GREATEST(0, TIMESTAMPDIFF(SECOND, START_TIME, NOW()))
		       END)
		FROM INFORMATION_SCHEMA.CLUSTER_TIDB_TRX
	`).Scan(&maxAge); err != nil {
		return nil, err
	}
	if maxAge.Valid && maxAge.Int64 >= 0 {
		v := uint64(maxAge.Int64)
		return &v, nil
	}
	return nil, nil
}

func queryTiDBDataLockWaitsSafe(ctx context.Context, db *sql.DB) ([]tidbLockWaitRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT TRX_ID, CURRENT_HOLDING_TRX_ID, COALESCE(SQL_DIGEST, '')
		FROM INFORMATION_SCHEMA.DATA_LOCK_WAITS
		LIMIT ?
	`, maxLockWaitRows+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var out []tidbLockWaitRow
	for rows.Next() {
		var r tidbLockWaitRow
		var tStr, hStr string
		if scanErr := rows.Scan(&tStr, &hStr, &r.sqlDigest); scanErr != nil {
			return nil, false, scanErr
		}
		r.trxID, _ = strconv.ParseUint(strings.TrimSpace(tStr), 10, 64)
		r.holdingTrxID, _ = strconv.ParseUint(strings.TrimSpace(hStr), 10, 64)
		r.sqlDigest = sanitizeBoundedText(r.sqlDigest, 64)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	trunc := len(out) > maxLockWaitRows
	if trunc {
		out = out[:maxLockWaitRows]
	}
	return out, trunc, nil
}

func queryTiDBLockWaitAggSafe(ctx context.Context, db *sql.DB) (uint64, uint64, error) {
	var blocked, roots uint64
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT w.TRX_ID),
		       COUNT(DISTINCT CASE
		           WHEN NOT EXISTS (
		               SELECT 1 FROM INFORMATION_SCHEMA.DATA_LOCK_WAITS w2
		               WHERE w2.TRX_ID = w.CURRENT_HOLDING_TRX_ID
		           ) THEN w.CURRENT_HOLDING_TRX_ID
		           ELSE NULL
		       END)
		FROM INFORMATION_SCHEMA.DATA_LOCK_WAITS w
	`).Scan(&blocked, &roots)
	return blocked, roots, err
}

// BuildTiDBLockSummary assembles a cycle-safe TiDB blocking tree joining
// DATA_LOCK_WAITS -> CLUSTER_TIDB_TRX -> CLUSTER_PROCESSLIST with 64-bit
// unsigned decimal session IDs.
func BuildTiDBLockSummary(procs []tidbProcessRow, trxs []tidbTrxRow, waits []tidbLockWaitRow) model.DBDiagLockSummary {
	bySession := make(map[uint64]*model.DBDiagSessionItem, len(procs))
	for _, p := range procs {
		sid := strconv.FormatUint(p.sessionID, 10)
		var instPtr *string
		if p.instance != "" {
			v := p.instance
			instPtr = &v
		}
		bySession[p.sessionID] = &model.DBDiagSessionItem{
			SessionID:  sid,
			DBUser:     p.dbUser,
			Host:       p.host,
			DBName:     p.dbName,
			Command:    p.command,
			State:      p.state,
			TimeSec:    p.timeSec,
			Instance:   instPtr,
			Actionable: isMySQLSessionActionable(p.sessionID, p.dbUser, p.command),
			TxnStart:   p.txnStart,
		}
	}

	trxToSession := make(map[uint64]uint64, len(trxs))
	var maxTrxAge *uint64
	for _, t := range trxs {
		if t.sessionID > 0 {
			trxToSession[t.trxID] = t.sessionID
		}
		if t.trxAgeSec != nil {
			if maxTrxAge == nil || *t.trxAgeSec > *maxTrxAge {
				v := *t.trxAgeSec
				maxTrxAge = &v
			}
		}
		if item, ok := bySession[t.sessionID]; ok {
			tid := strconv.FormatUint(t.trxID, 10)
			item.TrxID = &tid
			if t.trxAgeSec != nil {
				v := *t.trxAgeSec
				item.TrxAgeSec = &v
			}
			if item.Instance == nil && t.instance != "" {
				v := t.instance
				item.Instance = &v
			}
		}
	}

	waiterToBlockers := make(map[uint64]map[uint64]struct{})
	blockerToWaiters := make(map[uint64]map[uint64]struct{})
	edges := make([]model.DBDiagLockWaitEdge, 0, len(waits))
	partialTree := false

	for _, w := range waits {
		wSess, wOK := trxToSession[w.trxID]
		bSess, bOK := trxToSession[w.holdingTrxID]
		if !wOK || !bOK {
			partialTree = true
			continue
		}
		if _, ok := bySession[wSess]; !ok {
			partialTree = true
		}
		if _, ok := bySession[bSess]; !ok {
			partialTree = true
		}
		wStr := strconv.FormatUint(wSess, 10)
		bStr := strconv.FormatUint(bSess, 10)
		lockType := "ROW"
		edges = append(edges, model.DBDiagLockWaitEdge{
			WaiterSessionID:  wStr,
			BlockerSessionID: bStr,
			LockType:         &lockType,
		})
		if waiterToBlockers[wSess] == nil {
			waiterToBlockers[wSess] = make(map[uint64]struct{})
		}
		waiterToBlockers[wSess][bSess] = struct{}{}
		if blockerToWaiters[bSess] == nil {
			blockerToWaiters[bSess] = make(map[uint64]struct{})
		}
		blockerToWaiters[bSess][wSess] = struct{}{}

		if item, ok := bySession[wSess]; ok {
			if item.BlockingSessionID == nil {
				bc := bStr
				item.BlockingSessionID = &bc
			}
		}
	}

	if hasBlockingCycle(waiterToBlockers) {
		partialTree = true
	}

	blockedCount := uint64(len(waiterToBlockers))
	var rootCount uint64
	for bSess := range blockerToWaiters {
		if len(waiterToBlockers[bSess]) == 0 {
			rootCount++
		}
	}

	var activeCount uint64
	sessions := make([]model.DBDiagSessionItem, 0, len(bySession))
	for sid, item := range bySession {
		item.BlockedCount = len(blockerToWaiters[sid])
		isWaiting := len(waiterToBlockers[sid]) > 0
		if item.BlockedCount > 0 && !isWaiting {
			item.IsRootBlocker = true
		}
		if isSessionActive(*item, isWaiting) {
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
		MaxTrxAgeSec:      maxTrxAge,
		PartialTree:       partialTree,
		Sessions:          sessions,
		BlockingWaits:     edges,
		MetadataLockWaits: []model.DBDiagMetadataLockItem{},
	}
}
