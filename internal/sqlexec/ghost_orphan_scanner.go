package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ActiveGhostExecution identifies an active or unreconciled ControlHub
// mysql_ghost execution across the cluster component (Layer 1 exclusion).
type ActiveGhostExecution struct {
	ExecutionKey string
	DatabaseName string
	TableName    string
}

// GhostOrphanScanOptions controls MySQL gh-ost orphan discovery and 3-layer
// active migration exclusion.
type GhostOrphanScanOptions struct {
	MinCooldownHours          int
	Now                       time.Time
	ActiveGhostExecutions     []ActiveGhostExecution
	DatabaseFilter            []string // optional case-insensitive database allowlist filter
	PreDrainRowThreshold      uint64   // 0 => production default model.GhostOrphanPreDrainRows (100000)
	IgnoreOwnCooldownForTable string   // exact ghostExactTableKey(db, tbl) whose own UPDATE_TIME was bumped by pre-drain
	PreDrainGHCHeartbeatFloor *time.Time
}

// GhostOrphanProbeSummary reports non-silent probe outcomes from a live scan
// so destructive callers can fail closed when any required probe fails.
type GhostOrphanProbeSummary struct {
	SessionProbeErr error
	MDLProbeErr     error
	GHCProbeErrs    map[string]error     // keyed by exact ghostExactTableKey(db, baseTable)
	GHCHeartbeats   map[string]time.Time // keyed by exact ghostExactTableKey(db, ghcTable)
}

// HasAnyProbeError reports whether the session, MDL, or any _ghc heartbeat
// probe failed during the scan.
func (s GhostOrphanProbeSummary) HasAnyProbeError() bool {
	return s.SessionProbeErr != nil || s.MDLProbeErr != nil || len(s.GHCProbeErrs) > 0
}

type rawGhostOrphanRow struct {
	databaseName  string
	tableName     string
	baseTableName string
	suffix        string
	estimatedRows uint64
	sizeBytes     uint64
	createdAt     *time.Time
	updatedAt     *time.Time
}

// ScanMySQLGhostOrphans connects read-only to the pinned MySQL instance, scans
// information_schema.TABLES for ^_(.+)_(gho|ghc|del)$ base tables across
// non-system schemas, and evaluates all 3 active-migration exclusion layers +
// mandatory >= 24h cooldown.
func ScanMySQLGhostOrphans(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	opts GhostOrphanScanOptions,
) ([]model.DBGhostOrphanItem, error) {
	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()

	db, err := openDedicatedMySQLDB(probeCtx, rawDSN, "", policy, &pin, defaultDriverTimeout)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	conn, err := db.Conn(probeCtx)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	defer conn.Close()

	return ScanMySQLGhostOrphansOnConn(probeCtx, conn, opts)
}

// ScanMySQLGhostOrphansOnConn executes the 3-layer gh-ost orphan scan on an
// existing MySQL connection (reused by both the read-only discovery endpoint
// and the pre-drop safety re-verification in ExecuteGhostOrphanCleanup).
func ScanMySQLGhostOrphansOnConn(
	ctx context.Context,
	conn *sql.Conn,
	opts GhostOrphanScanOptions,
) ([]model.DBGhostOrphanItem, error) {
	items, _, err := ScanMySQLGhostOrphansDetailedOnConn(ctx, conn, opts)
	return items, err
}

// ScanMySQLGhostOrphansDetailedOnConn runs the fail-honest 3-layer gh-ost
// orphan scan and also returns detailed probe errors and observed _ghc
// heartbeats so destructive pre-drop checks can fail closed on indeterminate
// activity evidence.
func ScanMySQLGhostOrphansDetailedOnConn(
	ctx context.Context,
	conn *sql.Conn,
	opts GhostOrphanScanOptions,
) ([]model.DBGhostOrphanItem, GhostOrphanProbeSummary, error) {
	var summary GhostOrphanProbeSummary
	minCooldown := opts.MinCooldownHours
	if minCooldown < model.MinGhostOrphanCooldownHours {
		minCooldown = model.MinGhostOrphanCooldownHours
	}
	if minCooldown > model.MaxGhostOrphanCooldownHours {
		minCooldown = model.MaxGhostOrphanCooldownHours
	}

	now := opts.Now.UTC()
	if now.IsZero() {
		var dbNow time.Time
		if err := conn.QueryRowContext(ctx, `SELECT UTC_TIMESTAMP(6)`).Scan(&dbNow); err == nil && !dbNow.IsZero() {
			now = dbNow.UTC()
		} else {
			now = time.Now().UTC()
		}
	}

	dbFilterSet := make(map[string]struct{}, len(opts.DatabaseFilter))
	for _, d := range opts.DatabaseFilter {
		if trimmed := strings.ToLower(strings.TrimSpace(d)); trimmed != "" {
			dbFilterSet[trimmed] = struct{}{}
		}
	}

	rows, err := conn.QueryContext(ctx, `
		SELECT TABLE_SCHEMA, TABLE_NAME,
		       COALESCE(TABLE_ROWS, 0),
		       COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0),
		       CREATE_TIME, UPDATE_TIME
		FROM information_schema.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'
		  AND TABLE_SCHEMA NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		  AND TABLE_NAME LIKE '\_%'
		ORDER BY TABLE_SCHEMA ASC, TABLE_NAME ASC
	`)
	if err != nil {
		return nil, summary, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}

	rawItems := make([]rawGhostOrphanRow, 0)
	for rows.Next() {
		var (
			dbName, tblName string
			estRows, sz     uint64
			createT, updT   sql.NullTime
		)
		if sErr := rows.Scan(&dbName, &tblName, &estRows, &sz, &createT, &updT); sErr != nil {
			_ = rows.Close()
			return nil, summary, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
		}
		baseName, suffix, ok := model.ParseGhostOrphanTableName(tblName)
		if !ok {
			continue
		}
		if len(dbFilterSet) > 0 {
			if _, allowed := dbFilterSet[strings.ToLower(dbName)]; !allowed {
				continue
			}
		}
		item := rawGhostOrphanRow{
			databaseName:  dbName,
			tableName:     tblName,
			baseTableName: baseName,
			suffix:        suffix,
			estimatedRows: estRows,
			sizeBytes:     sz,
		}
		if createT.Valid {
			t := createT.Time.UTC()
			item.createdAt = &t
		}
		if updT.Valid {
			t := updT.Time.UTC()
			item.updatedAt = &t
		}
		rawItems = append(rawItems, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, summary, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	_ = rows.Close()

	if len(rawItems) == 0 {
		return []model.DBGhostOrphanItem{}, summary, nil
	}

	// Layer 2: Live MySQL PROCESSLIST and performance_schema.metadata_locks probes.
	// Fail-honest: NEVER swallow probe query/scan/iteration failures into empty results!
	activeSessions, sessErr := probeMySQLActiveGhostSessions(ctx, conn)
	summary.SessionProbeErr = sessErr
	activeMDLs, mdlErr := probeMySQLActiveMetadataLocks(ctx, conn)
	summary.MDLProbeErr = mdlErr

	// Layer 3: Read-only heartbeat recency check on discovered _<base>_ghc changelog tables.
	ghcHeartbeatTimes := make(map[string]time.Time)
	ghcProbeFailedGroups := make(map[string]bool)
	for _, raw := range rawItems {
		if raw.suffix != model.GhostOrphanSuffixGHC {
			continue
		}
		hbTime, hasHB, hbErr := probeMySQLGHCHeartbeatTime(ctx, conn, raw.databaseName, raw.tableName)
		if hbErr != nil {
			groupKey := ghostExactTableKey(raw.databaseName, raw.baseTableName)
			ghcProbeFailedGroups[groupKey] = true
			if summary.GHCProbeErrs == nil {
				summary.GHCProbeErrs = make(map[string]error)
			}
			summary.GHCProbeErrs[groupKey] = hbErr
			continue
		}
		if hasHB {
			ghcHeartbeatTimes[ghostExactTableKey(raw.databaseName, raw.tableName)] = hbTime
		}
	}
	summary.GHCHeartbeats = ghcHeartbeatTimes

	items := EvaluateGhostOrphanItemsWithOptions(GhostOrphanEvalInput{
		RawItems:                  rawItems,
		ActiveSessions:            activeSessions,
		ActiveMDLs:                activeMDLs,
		GHCHeartbeatTimes:         ghcHeartbeatTimes,
		ActiveControlHub:          opts.ActiveGhostExecutions,
		MinCooldownHours:          minCooldown,
		Now:                       now,
		GlobalProbeFailed:         sessErr != nil || mdlErr != nil,
		GHCProbeFailedGroups:      ghcProbeFailedGroups,
		PreDrainRowThreshold:      opts.PreDrainRowThreshold,
		IgnoreOwnCooldownForTable: opts.IgnoreOwnCooldownForTable,
		PreDrainGHCHeartbeatFloor: opts.PreDrainGHCHeartbeatFloor,
	})
	return items, summary, nil
}

type mysqlProcessSnapshot struct {
	db    string
	state string
	info  string
}

func probeMySQLActiveGhostSessions(ctx context.Context, conn *sql.Conn) ([]mysqlProcessSnapshot, error) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(pCtx, `
		SELECT COALESCE(DB, ''), COALESCE(STATE, ''), COALESCE(INFO, '')
		FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID()
	`)
	if err != nil {
		return nil, fmt.Errorf("processlist activity probe failed: %w", err)
	}
	defer rows.Close()

	out := make([]mysqlProcessSnapshot, 0)
	for rows.Next() {
		var s mysqlProcessSnapshot
		if sErr := rows.Scan(&s.db, &s.state, &s.info); sErr != nil {
			return nil, fmt.Errorf("processlist activity probe scan failed: %w", sErr)
		}
		out = append(out, s)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("processlist activity probe iteration failed: %w", rErr)
	}
	return out, nil
}

func probeMySQLActiveMetadataLocks(ctx context.Context, conn *sql.Conn) (map[string]struct{}, error) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(pCtx, `
		SELECT OBJECT_SCHEMA, OBJECT_NAME
		FROM performance_schema.metadata_locks
		WHERE OBJECT_TYPE = 'TABLE'
		  AND OBJECT_SCHEMA IS NOT NULL
		  AND OBJECT_NAME IS NOT NULL
		  AND OBJECT_SCHEMA NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		  AND OWNER_THREAD_ID <> COALESCE(
		      (SELECT THREAD_ID FROM performance_schema.threads WHERE PROCESSLIST_ID = CONNECTION_ID() LIMIT 1),
		      0
		  )
	`)
	if err != nil {
		return nil, fmt.Errorf("metadata_locks activity probe failed: %w", err)
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var schema, name string
		if sErr := rows.Scan(&schema, &name); sErr != nil {
			return nil, fmt.Errorf("metadata_locks activity probe scan failed: %w", sErr)
		}
		if schema != "" && name != "" {
			out[ghostExactTableKey(schema, name)] = struct{}{}
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("metadata_locks activity probe iteration failed: %w", rErr)
	}
	return out, nil
}

func probeMySQLGHCHeartbeatTime(ctx context.Context, conn *sql.Conn, dbName, ghcTable string) (time.Time, bool, error) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Check whether the standard gh-ost changelog column `last_update` exists
	// on the exact case-sensitive (dbName, ghcTable) relation.
	rows, err := conn.QueryContext(pCtx, `
		SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
	`, dbName, ghcTable)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("inspect _ghc columns for %s.%s failed: %w", dbName, ghcTable, err)
	}
	hasLastUpdate := false
	for rows.Next() {
		var sch, tbl, col string
		if sErr := rows.Scan(&sch, &tbl, &col); sErr != nil {
			_ = rows.Close()
			return time.Time{}, false, fmt.Errorf("scan _ghc columns for %s.%s failed: %w", dbName, ghcTable, sErr)
		}
		if sch == dbName && tbl == ghcTable && strings.EqualFold(col, "last_update") {
			hasLastUpdate = true
		}
	}
	if rErr := rows.Err(); rErr != nil {
		_ = rows.Close()
		return time.Time{}, false, fmt.Errorf("iterate _ghc columns for %s.%s failed: %w", dbName, ghcTable, rErr)
	}
	_ = rows.Close()
	if !hasLastUpdate {
		return time.Time{}, false, nil
	}

	qTbl := quoteMySQLIdent(dbName) + "." + quoteMySQLIdent(ghcTable)
	var maxTS sql.NullTime
	if err := conn.QueryRowContext(pCtx, `SELECT MAX(last_update) FROM `+qTbl).Scan(&maxTS); err != nil {
		return time.Time{}, false, fmt.Errorf("read _ghc heartbeat for %s.%s failed: %w", dbName, ghcTable, err)
	}
	if !maxTS.Valid {
		return time.Time{}, false, nil
	}
	return maxTS.Time.UTC(), true, nil
}

// ghostExactTableKey preserves exact case-sensitive (databaseName, tableName)
// identity on case-sensitive MySQL installations (lower_case_table_names=0).
func ghostExactTableKey(dbName, tableName string) string {
	return strings.TrimSpace(dbName) + "\x00" + strings.TrimSpace(tableName)
}

// ghostFoldedTableKey is used strictly for ambiguity/case-variant detection,
// never as an overwriting map key for live objects.
func ghostFoldedTableKey(dbName, tableName string) string {
	return strings.ToLower(strings.TrimSpace(dbName)) + "\x00" + strings.ToLower(strings.TrimSpace(tableName))
}

// ghostTableMapKey aliases ghostExactTableKey for exact identity lookups.
func ghostTableMapKey(dbName, tableName string) string {
	return ghostExactTableKey(dbName, tableName)
}

// GhostOrphanEvalInput carries all inputs for deterministic gh-ost orphan evaluation.
type GhostOrphanEvalInput struct {
	RawItems                  []rawGhostOrphanRow
	ActiveSessions            []mysqlProcessSnapshot
	ActiveMDLs                map[string]struct{}
	GHCHeartbeatTimes         map[string]time.Time
	ActiveControlHub          []ActiveGhostExecution
	MinCooldownHours          int
	Now                       time.Time
	GlobalProbeFailed         bool
	GHCProbeFailedGroups      map[string]bool
	PreDrainRowThreshold      uint64
	IgnoreOwnCooldownForTable string
	PreDrainGHCHeartbeatFloor *time.Time
}

// EvaluateGhostOrphanItems deterministically evaluates all 3 active-migration
// exclusion layers, paired-sibling propagation, >= 24h cooldown, and pre-drain
// thresholds on discovered raw orphan metadata.
func EvaluateGhostOrphanItems(
	rawItems []rawGhostOrphanRow,
	activeSessions []mysqlProcessSnapshot,
	activeMDLs map[string]struct{},
	ghcHeartbeatTimes map[string]time.Time,
	activeControlHub []ActiveGhostExecution,
	minCooldownHours int,
	now time.Time,
) []model.DBGhostOrphanItem {
	return EvaluateGhostOrphanItemsWithOptions(GhostOrphanEvalInput{
		RawItems:          rawItems,
		ActiveSessions:    activeSessions,
		ActiveMDLs:        activeMDLs,
		GHCHeartbeatTimes: ghcHeartbeatTimes,
		ActiveControlHub:  activeControlHub,
		MinCooldownHours:  minCooldownHours,
		Now:               now,
	})
}

// EvaluateGhostOrphanItemsWithOptions evaluates 3-layer active migration
// exclusion, fail-honest probe failures, sibling propagation, cooldown, and
// pre-drain classification with exact case-sensitive identity preservation.
func EvaluateGhostOrphanItemsWithOptions(in GhostOrphanEvalInput) []model.DBGhostOrphanItem {
	minCooldownHours := in.MinCooldownHours
	if minCooldownHours < model.MinGhostOrphanCooldownHours {
		minCooldownHours = model.MinGhostOrphanCooldownHours
	}
	cooldownDur := time.Duration(minCooldownHours) * time.Hour
	rowThreshold := in.PreDrainRowThreshold
	if rowThreshold == 0 {
		rowThreshold = model.GhostOrphanPreDrainRows
	}

	items := make([]model.DBGhostOrphanItem, len(in.RawItems))
	activeBaseGroups := make(map[string]bool)

	for i, raw := range in.RawItems {
		exactTblKey := ghostExactTableKey(raw.databaseName, raw.tableName)
		groupKey := ghostExactTableKey(raw.databaseName, raw.baseTableName)
		isOwnDrainedTable := in.IgnoreOwnCooldownForTable != "" && exactTblKey == in.IgnoreOwnCooldownForTable

		item := model.DBGhostOrphanItem{
			DatabaseName:     raw.databaseName,
			TableName:        raw.tableName,
			BaseTableName:    raw.baseTableName,
			Suffix:           raw.suffix,
			EstimatedRows:    raw.estimatedRows,
			SizeBytes:        raw.sizeBytes,
			CreatedAt:        raw.createdAt,
			UpdatedAt:        raw.updatedAt,
			RequiresPreDrain: raw.sizeBytes >= model.GhostOrphanPreDrainSizeBytes || raw.estimatedRows >= rowThreshold,
		}

		// Determine effective last-activity timestamp.
		var lastActivity *time.Time
		if raw.updatedAt != nil {
			t := *raw.updatedAt
			lastActivity = &t
		} else if raw.createdAt != nil {
			t := *raw.createdAt
			lastActivity = &t
		}
		var observedGHCHB *time.Time
		if raw.suffix == model.GhostOrphanSuffixGHC {
			if hb, ok := in.GHCHeartbeatTimes[exactTblKey]; ok {
				hbCopy := hb
				observedGHCHB = &hbCopy
				if lastActivity == nil || hb.After(*lastActivity) {
					t := hb
					lastActivity = &t
					item.UpdatedAt = &t
				}
			}
		}

		if lastActivity != nil {
			idle := in.Now.Sub(*lastActivity)
			if idle < 0 {
				idle = 0
			}
			item.IdleHours = math.Round(idle.Hours()*10) / 10
			item.CooldownSatisfied = idle >= cooldownDur
		} else {
			item.IdleHours = 0
			item.CooldownSatisfied = false
		}

		// When evaluating post-drain pre-DROP safety for the drained table itself,
		// our own DELETE bumped UPDATE_TIME; cooldown was already verified before
		// draining, while active migration & sibling checks remain 100% enforced!
		if isOwnDrainedTable {
			item.CooldownSatisfied = true
		}

		// Layer 1: Active ControlHub mysql_ghost execution across cluster component.
		if matchesActiveControlHubGhost(in.ActiveControlHub, raw.databaseName, raw.baseTableName) {
			reason := model.GhostReasonActiveControlHubExec
			item.ActiveMigrationDetected = true
			item.ActiveMigrationReason = &reason
		}

		// Layer 2: Live MySQL PROCESSLIST or metadata_locks referencing the shadow table / gh-ost.
		if !item.ActiveMigrationDetected && matchesActiveMySQLSessionOrMDL(in.ActiveSessions, in.ActiveMDLs, raw.databaseName, raw.tableName, raw.baseTableName) {
			reason := model.GhostReasonActiveDBSessionOrMDL
			item.ActiveMigrationDetected = true
			item.ActiveMigrationReason = &reason
		}

		// Layer 3: Paired _<base>_ghc changelog freshness within cooldown window.
		if !item.ActiveMigrationDetected && raw.suffix == model.GhostOrphanSuffixGHC {
			if isOwnDrainedTable {
				// If draining _ghc itself, fail closed if a new heartbeat arrived past the pre-drain floor.
				if observedGHCHB != nil && (in.PreDrainGHCHeartbeatFloor == nil || observedGHCHB.After(*in.PreDrainGHCHeartbeatFloor)) {
					if in.Now.Sub(*observedGHCHB) < cooldownDur {
						reason := model.GhostReasonRecentGHCHeartbeat
						item.ActiveMigrationDetected = true
						item.ActiveMigrationReason = &reason
					}
				}
			} else if lastActivity != nil && in.Now.Sub(*lastActivity) < cooldownDur {
				reason := model.GhostReasonRecentGHCHeartbeat
				item.ActiveMigrationDetected = true
				item.ActiveMigrationReason = &reason
			}
		}

		// During post-drain re-check, any OTHER sibling (e.g. a newly created _gho/_del)
		// written inside the cooldown window signals a fresh migration on the same base table!
		if !item.ActiveMigrationDetected && in.IgnoreOwnCooldownForTable != "" && !isOwnDrainedTable && !item.CooldownSatisfied {
			reason := model.GhostReasonPairedTableActive
			item.ActiveMigrationDetected = true
			item.ActiveMigrationReason = &reason
		}

		if item.ActiveMigrationDetected {
			activeBaseGroups[groupKey] = true
		}
		items[i] = item
	}

	// Propagate active status and _ghc heartbeat probe failures across exact sibling groups.
	for i := range items {
		groupKey := ghostExactTableKey(items[i].DatabaseName, items[i].BaseTableName)
		if !items[i].ActiveMigrationDetected && activeBaseGroups[groupKey] {
			reason := model.GhostReasonPairedTableActive
			items[i].ActiveMigrationDetected = true
			items[i].ActiveMigrationReason = &reason
		}

		probeFailed := in.GlobalProbeFailed || in.GHCProbeFailedGroups[groupKey]
		switch {
		case items[i].ActiveMigrationDetected:
			items[i].EligibleForCleanup = false
			if items[i].ActiveMigrationReason != nil {
				r := *items[i].ActiveMigrationReason
				items[i].IneligibleReason = &r
			}
		case probeFailed:
			items[i].EligibleForCleanup = false
			r := model.GhostReasonActivityProbeFailed
			items[i].IneligibleReason = &r
		case items[i].UpdatedAt == nil && items[i].CreatedAt == nil:
			items[i].EligibleForCleanup = false
			r := model.GhostReasonUnknownUpdateTime
			items[i].IneligibleReason = &r
		case !items[i].CooldownSatisfied:
			items[i].EligibleForCleanup = false
			r := model.GhostReasonCooldownNotElapsed
			items[i].IneligibleReason = &r
		default:
			items[i].EligibleForCleanup = true
			items[i].IneligibleReason = nil
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].DatabaseName != items[j].DatabaseName {
			return items[i].DatabaseName < items[j].DatabaseName
		}
		if items[i].BaseTableName != items[j].BaseTableName {
			return items[i].BaseTableName < items[j].BaseTableName
		}
		return items[i].TableName < items[j].TableName
	})
	return items
}

func matchesActiveControlHubGhost(active []ActiveGhostExecution, dbName, baseTable string) bool {
	for _, a := range active {
		if a.DatabaseName != "" && !strings.EqualFold(a.DatabaseName, dbName) {
			continue
		}
		if strings.TrimSpace(a.TableName) == "" || strings.EqualFold(a.TableName, baseTable) {
			return true
		}
	}
	return false
}

func matchesActiveMySQLSessionOrMDL(
	sessions []mysqlProcessSnapshot,
	mdls map[string]struct{},
	dbName, shadowTable, baseTable string,
) bool {
	if _, held := mdls[ghostExactTableKey(dbName, shadowTable)]; held {
		return true
	}
	lowerShadow := strings.ToLower(shadowTable)
	lowerBase := strings.ToLower(baseTable)
	for _, s := range sessions {
		info := strings.ToLower(s.info)
		if info == "" {
			continue
		}
		if strings.Contains(info, lowerShadow) {
			return true
		}
		if strings.Contains(info, "gh-ost") && strings.Contains(info, lowerBase) {
			if s.db == "" || strings.EqualFold(s.db, dbName) {
				return true
			}
		}
	}
	return false
}
