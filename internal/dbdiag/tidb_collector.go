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

// NewTiDBCollector constructs a hardened TiDB diagnostics collector pinned to
// UTC session time_zone ('+00:00').
func NewTiDBCollector() *TiDBCollector {
	return &TiDBCollector{
		openDB: openHardenedTiDB,
		now:    time.Now,
	}
}

// ProbeCredential opens one short-lived read-only TiDB connection and checks
// grants and per-panel capabilities without requiring SUPER. Non-TiDB servers
// return ErrUnsupportedEngine instead of being mislabeled as TiDB.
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
		return ProbeResult{}, ErrUnsupportedEngine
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
		return OverviewResult{}, ErrUnsupportedEngine
	}

	var (
		grantLines []string
		grantsErr  error
	)
	if policy.IsProduction {
		grantLines, err = enforceMySQLProductionLeastPrivilege(ctx, db, policy)
		if err != nil {
			return OverviewResult{}, err
		}
	}

	cfgInfo, gkErr := InspectTiDBConfig(ctx, db)
	if gkErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	globalKill := cfgInfo.GlobalKill
	info.GlobalKill = globalKill

	if !policy.IsProduction {
		grantLines, grantsErr = fetchMySQLGrants(ctx, db)
		if ctx.Err() != nil || (grantsErr != nil && isMySQLTransportOrTimeoutError(grantsErr)) {
			return OverviewResult{}, ErrTargetUnreachable
		}
	}
	hasProcess := grantsErr == nil && HasProcessPrivilege(grantLines)

	locks, sessionsCap, err := CollectTiDBLocksWithConfig(ctx, db, hasProcess, grantsErr, cfgInfo)
	if err != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	deadlocks, err := CollectTiDBDeadlocksWithConfig(ctx, db, cfgInfo)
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
	return CollectTiDBLocksWithConfig(ctx, db, hasProcess, grantsErr, TiDBConfigInfo{})
}

// CollectTiDBLocksWithConfig gathers TiDB cluster-wide sessions and blocking
// edges preserving (INSTANCE, ID) identity even when enable-global-kill is OFF
// and local connection IDs collide across nodes.
func CollectTiDBLocksWithConfig(
	ctx context.Context,
	db *sql.DB,
	hasProcess bool,
	grantsErr error,
	cfgInfo TiDBConfigInfo,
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
		procs, procsTrunc, pErr = queryTiDBClusterProcesslistSafe(ctx, db, cfgInfo)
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
			cnt, cErr := queryTiDBActiveSessionCountSafe(ctx, db, cfgInfo)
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

func tidbSelfFilterClause(cfgInfo TiDBConfigInfo) (string, []any) {
	if cfgInfo.GlobalKill != nil && *cfgInfo.GlobalKill {
		return "ID <> CONNECTION_ID()", nil
	}
	if strings.TrimSpace(cfgInfo.LocalInstance) != "" {
		return "NOT (ID = CONNECTION_ID() AND COALESCE(INSTANCE, '') = ?)", []any{strings.TrimSpace(cfgInfo.LocalInstance)}
	}
	// When enable-global-kill is OFF/unknown and local instance is unknown,
	// do not hide another node's colliding connection ID.
	return "1 = 1", nil
}

func queryTiDBClusterProcesslistSafe(ctx context.Context, db *sql.DB, cfgInfo TiDBConfigInfo) ([]tidbProcessRow, bool, error) {
	selfFilter, args := tidbSelfFilterClause(cfgInfo)
	args = append(args, maxSessionRows+1)
	rows, err := db.QueryContext(ctx, `
		SELECT ID, COALESCE(USER, ''), COALESCE(HOST, ''), COALESCE(DB, ''),
		       COALESCE(COMMAND, ''), COALESCE(TIME, 0), COALESCE(STATE, ''),
		       COALESCE(INSTANCE, ''), COALESCE(TXNSTART, '')
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE `+selfFilter+`
		ORDER BY (LOWER(COALESCE(COMMAND, '')) = 'sleep') ASC, TIME DESC, INSTANCE ASC, ID ASC
		LIMIT ?
	`, args...)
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

func queryTiDBActiveSessionCountSafe(ctx context.Context, db *sql.DB, cfgInfo TiDBConfigInfo) (uint64, error) {
	selfFilter, args := tidbSelfFilterClause(cfgInfo)
	var cnt uint64
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM INFORMATION_SCHEMA.CLUSTER_PROCESSLIST
		WHERE `+selfFilter+`
		  AND LOWER(COALESCE(COMMAND, '')) NOT IN ('', 'sleep', 'daemon')
	`, args...).Scan(&cnt)
	return cnt, err
}

const minValidTiDBTSOPhysicalMs int64 = 946684800000 // 2000-01-01T00:00:00Z

// tidbTrxAgeSecFromStartTS derives transaction age in seconds strictly from
// TiDB's 64-bit StartTS TSO (physical UTC epoch ms = trxID >> 18) against a
// UTC epoch millisecond clock, making age completely immune to TiDB node
// process timezones (positive or negative UTC offsets under a UTC session).
func tidbTrxAgeSecFromStartTS(trxID uint64, nowEpochMs int64) *uint64 {
	if trxID == 0 || nowEpochMs <= 0 {
		return nil
	}
	physMs := int64(trxID >> 18)
	if physMs < minValidTiDBTSOPhysicalMs {
		return nil
	}
	deltaMs := nowEpochMs - physMs
	if deltaMs < 0 {
		// Minor PD-vs-server clock jitter clamps to 0s; large future skew is unknown.
		if -deltaMs > 60_000 {
			return nil
		}
		deltaMs = 0
	}
	sec := uint64(deltaMs / 1000)
	return &sec
}

func queryTiDBClusterTrxSafe(ctx context.Context, db *sql.DB) ([]tidbTrxRow, bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT ID, SESSION_ID, COALESCE(INSTANCE, ''), COALESCE(STATE, ''),
		       CAST(FLOOR(UNIX_TIMESTAMP(NOW(6)) * 1000) AS SIGNED)
		FROM INFORMATION_SCHEMA.CLUSTER_TIDB_TRX
		WHERE ID > 0
		ORDER BY ID ASC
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
		var nowEpochMs sql.NullInt64
		if scanErr := rows.Scan(&idStr, &sessStr, &r.instance, &r.state, &nowEpochMs); scanErr != nil {
			return nil, false, scanErr
		}
		r.trxID, _ = strconv.ParseUint(strings.TrimSpace(idStr), 10, 64)
		r.sessionID, _ = strconv.ParseUint(strings.TrimSpace(sessStr), 10, 64)
		r.instance = sanitizeBoundedText(r.instance, maxSanitizedFieldLength)
		r.state = sanitizeBoundedText(r.state, 64)
		if nowEpochMs.Valid {
			r.trxAgeSec = tidbTrxAgeSecFromStartTS(r.trxID, nowEpochMs.Int64)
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
	var minID sql.NullString
	var nowEpochMs sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT CAST(MIN(ID) AS CHAR), CAST(FLOOR(UNIX_TIMESTAMP(NOW(6)) * 1000) AS SIGNED)
		FROM INFORMATION_SCHEMA.CLUSTER_TIDB_TRX
		WHERE ID > 0
	`).Scan(&minID, &nowEpochMs); err != nil {
		return nil, err
	}
	if !minID.Valid || !nowEpochMs.Valid {
		return nil, nil
	}
	trxID, pErr := strconv.ParseUint(strings.TrimSpace(minID.String), 10, 64)
	if pErr != nil || trxID == 0 {
		return nil, nil
	}
	return tidbTrxAgeSecFromStartTS(trxID, nowEpochMs.Int64), nil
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

type tidbSessionKey struct {
	instance  string
	sessionID uint64
}

// BuildTiDBLockSummary assembles a cycle-safe TiDB blocking tree joining
// DATA_LOCK_WAITS -> CLUSTER_TIDB_TRX -> CLUSTER_PROCESSLIST keyed strictly by
// (INSTANCE, ID) so node-local session IDs never collide across TiDB nodes.
func BuildTiDBLockSummary(procs []tidbProcessRow, trxs []tidbTrxRow, waits []tidbLockWaitRow) model.DBDiagLockSummary {
	bySession := make(map[tidbSessionKey]*model.DBDiagSessionItem, len(procs))
	for _, p := range procs {
		sid := strconv.FormatUint(p.sessionID, 10)
		inst := strings.TrimSpace(p.instance)
		var instPtr *string
		if inst != "" {
			v := inst
			instPtr = &v
		}
		key := tidbSessionKey{instance: inst, sessionID: p.sessionID}
		bySession[key] = &model.DBDiagSessionItem{
			SessionID:  sid,
			DBUser:     p.dbUser,
			Host:       p.host,
			DBName:     p.dbName,
			Command:    p.command,
			State:      p.state,
			TimeSec:    p.timeSec,
			Instance:   instPtr,
			Actionable: isMySQLSessionActionable(p.sessionID, p.dbUser, p.command) && inst != "",
			TxnStart:   p.txnStart,
		}
	}

	trxToSession := make(map[uint64]tidbSessionKey, len(trxs))
	var maxTrxAge *uint64
	for _, t := range trxs {
		key := tidbSessionKey{instance: strings.TrimSpace(t.instance), sessionID: t.sessionID}
		if t.sessionID > 0 {
			trxToSession[t.trxID] = key
		}
		if t.trxAgeSec != nil {
			if maxTrxAge == nil || *t.trxAgeSec > *maxTrxAge {
				v := *t.trxAgeSec
				maxTrxAge = &v
			}
		}
		if item, ok := bySession[key]; ok {
			tid := strconv.FormatUint(t.trxID, 10)
			item.TrxID = &tid
			if t.trxAgeSec != nil {
				v := *t.trxAgeSec
				item.TrxAgeSec = &v
			}
			if item.Instance == nil && key.instance != "" {
				v := key.instance
				item.Instance = &v
			}
		}
	}

	waiterToBlockers := make(map[tidbSessionKey]map[tidbSessionKey]struct{})
	blockerToWaiters := make(map[tidbSessionKey]map[tidbSessionKey]struct{})
	edges := make([]model.DBDiagLockWaitEdge, 0, len(waits))
	partialTree := false

	for _, w := range waits {
		wKey, wOK := trxToSession[w.trxID]
		bKey, bOK := trxToSession[w.holdingTrxID]
		if !wOK || !bOK {
			partialTree = true
			continue
		}
		if _, ok := bySession[wKey]; !ok {
			partialTree = true
		}
		if _, ok := bySession[bKey]; !ok {
			partialTree = true
		}
		wStr := strconv.FormatUint(wKey.sessionID, 10)
		bStr := strconv.FormatUint(bKey.sessionID, 10)
		var wInstPtr, bInstPtr *string
		if wKey.instance != "" {
			v := wKey.instance
			wInstPtr = &v
		}
		if bKey.instance != "" {
			v := bKey.instance
			bInstPtr = &v
		}
		lockType := "ROW"
		edges = append(edges, model.DBDiagLockWaitEdge{
			WaiterSessionID:  wStr,
			BlockerSessionID: bStr,
			WaiterInstance:   wInstPtr,
			BlockerInstance:  bInstPtr,
			LockType:         &lockType,
		})
		if waiterToBlockers[wKey] == nil {
			waiterToBlockers[wKey] = make(map[tidbSessionKey]struct{})
		}
		waiterToBlockers[wKey][bKey] = struct{}{}
		if blockerToWaiters[bKey] == nil {
			blockerToWaiters[bKey] = make(map[tidbSessionKey]struct{})
		}
		blockerToWaiters[bKey][wKey] = struct{}{}

		if item, ok := bySession[wKey]; ok {
			if item.BlockingSessionID == nil {
				bc := bStr
				item.BlockingSessionID = &bc
				if bInstPtr != nil {
					bi := *bInstPtr
					item.BlockingInstance = &bi
				}
			}
		}
	}

	if hasBlockingCycleKey(waiterToBlockers) {
		partialTree = true
	}

	blockedCount := uint64(len(waiterToBlockers))
	var rootCount uint64
	for bKey := range blockerToWaiters {
		if len(waiterToBlockers[bKey]) == 0 {
			rootCount++
		}
	}

	var activeCount uint64
	sessions := make([]model.DBDiagSessionItem, 0, len(bySession))
	for key, item := range bySession {
		item.BlockedCount = len(blockerToWaiters[key])
		isWaiting := len(waiterToBlockers[key]) > 0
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
		iInst, jInst := "", ""
		if sessions[i].Instance != nil {
			iInst = *sessions[i].Instance
		}
		if sessions[j].Instance != nil {
			jInst = *sessions[j].Instance
		}
		if iInst != jInst {
			return iInst < jInst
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
