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
	MinCooldownHours      int
	Now                   time.Time
	ActiveGhostExecutions []ActiveGhostExecution
	DatabaseFilter        []string // optional case-insensitive database allowlist filter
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
		return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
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
			return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(sErr))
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
		return nil, fmt.Errorf("%w: %s", ErrTargetUnreachable, sanitizeDriverError(err))
	}
	_ = rows.Close()

	if len(rawItems) == 0 {
		return []model.DBGhostOrphanItem{}, nil
	}

	// Layer 2: Live MySQL PROCESSLIST and performance_schema.metadata_locks probes.
	activeSessions := probeMySQLActiveGhostSessions(ctx, conn)
	activeMDLs := probeMySQLActiveMetadataLocks(ctx, conn)

	// Layer 3: Read-only heartbeat recency check on discovered _<base>_ghc changelog tables.
	ghcHeartbeatTimes := make(map[string]time.Time)
	for _, raw := range rawItems {
		if raw.suffix != model.GhostOrphanSuffixGHC {
			continue
		}
		if hbTime, ok := probeMySQLGHCHeartbeatTime(ctx, conn, raw.databaseName, raw.tableName); ok {
			ghcHeartbeatTimes[ghostTableMapKey(raw.databaseName, raw.tableName)] = hbTime
		}
	}

	return EvaluateGhostOrphanItems(rawItems, activeSessions, activeMDLs, ghcHeartbeatTimes, opts.ActiveGhostExecutions, minCooldown, now), nil
}

type mysqlProcessSnapshot struct {
	db    string
	state string
	info  string
}

func probeMySQLActiveGhostSessions(ctx context.Context, conn *sql.Conn) []mysqlProcessSnapshot {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(pCtx, `
		SELECT COALESCE(DB, ''), COALESCE(STATE, ''), COALESCE(INFO, '')
		FROM information_schema.PROCESSLIST
		WHERE ID <> CONNECTION_ID()
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make([]mysqlProcessSnapshot, 0)
	for rows.Next() {
		var s mysqlProcessSnapshot
		if rows.Scan(&s.db, &s.state, &s.info) == nil {
			out = append(out, s)
		}
	}
	return out
}

func probeMySQLActiveMetadataLocks(ctx context.Context, conn *sql.Conn) map[string]struct{} {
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
		return nil
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var schema, name string
		if rows.Scan(&schema, &name) == nil && schema != "" && name != "" {
			out[ghostTableMapKey(schema, name)] = struct{}{}
		}
	}
	return out
}

func probeMySQLGHCHeartbeatTime(ctx context.Context, conn *sql.Conn, dbName, ghcTable string) (time.Time, bool) {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Check whether the standard gh-ost changelog column `last_update` exists.
	var colCount int
	if err := conn.QueryRowContext(pCtx, `
		SELECT COUNT(*)
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND LOWER(COLUMN_NAME) = 'last_update'
	`, dbName, ghcTable).Scan(&colCount); err != nil || colCount == 0 {
		return time.Time{}, false
	}
	qTbl := quoteMySQLIdent(dbName) + "." + quoteMySQLIdent(ghcTable)
	var maxTS sql.NullTime
	if err := conn.QueryRowContext(pCtx, `SELECT MAX(last_update) FROM `+qTbl).Scan(&maxTS); err != nil || !maxTS.Valid {
		return time.Time{}, false
	}
	return maxTS.Time.UTC(), true
}

func ghostTableMapKey(dbName, tableName string) string {
	return strings.ToLower(strings.TrimSpace(dbName)) + "\x00" + strings.ToLower(strings.TrimSpace(tableName))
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
	if minCooldownHours < model.MinGhostOrphanCooldownHours {
		minCooldownHours = model.MinGhostOrphanCooldownHours
	}
	cooldownDur := time.Duration(minCooldownHours) * time.Hour

	items := make([]model.DBGhostOrphanItem, len(rawItems))
	activeBaseGroups := make(map[string]bool)

	for i, raw := range rawItems {
		item := model.DBGhostOrphanItem{
			DatabaseName:     raw.databaseName,
			TableName:        raw.tableName,
			BaseTableName:    raw.baseTableName,
			Suffix:           raw.suffix,
			EstimatedRows:    raw.estimatedRows,
			SizeBytes:        raw.sizeBytes,
			CreatedAt:        raw.createdAt,
			UpdatedAt:        raw.updatedAt,
			RequiresPreDrain: raw.sizeBytes >= model.GhostOrphanPreDrainSizeBytes || raw.estimatedRows >= model.GhostOrphanPreDrainRows,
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
		if raw.suffix == model.GhostOrphanSuffixGHC {
			if hb, ok := ghcHeartbeatTimes[ghostTableMapKey(raw.databaseName, raw.tableName)]; ok {
				if lastActivity == nil || hb.After(*lastActivity) {
					t := hb
					lastActivity = &t
					item.UpdatedAt = &t
				}
			}
		}

		if lastActivity != nil {
			idle := now.Sub(*lastActivity)
			if idle < 0 {
				idle = 0
			}
			item.IdleHours = math.Round(idle.Hours()*10) / 10
			item.CooldownSatisfied = idle >= cooldownDur
		} else {
			item.IdleHours = 0
			item.CooldownSatisfied = false
		}

		// Layer 1: Active ControlHub mysql_ghost execution across cluster component.
		if matchesActiveControlHubGhost(activeControlHub, raw.databaseName, raw.baseTableName) {
			reason := model.GhostReasonActiveControlHubExec
			item.ActiveMigrationDetected = true
			item.ActiveMigrationReason = &reason
		}

		// Layer 2: Live MySQL PROCESSLIST or metadata_locks referencing the shadow table / gh-ost.
		if !item.ActiveMigrationDetected && matchesActiveMySQLSessionOrMDL(activeSessions, activeMDLs, raw.databaseName, raw.tableName, raw.baseTableName) {
			reason := model.GhostReasonActiveDBSessionOrMDL
			item.ActiveMigrationDetected = true
			item.ActiveMigrationReason = &reason
		}

		// Layer 3: Paired _<base>_ghc changelog freshness within cooldown window.
		if !item.ActiveMigrationDetected && raw.suffix == model.GhostOrphanSuffixGHC {
			if lastActivity != nil && now.Sub(*lastActivity) < cooldownDur {
				reason := model.GhostReasonRecentGHCHeartbeat
				item.ActiveMigrationDetected = true
				item.ActiveMigrationReason = &reason
			}
		}

		if item.ActiveMigrationDetected {
			activeBaseGroups[ghostTableMapKey(raw.databaseName, raw.baseTableName)] = true
		}
		items[i] = item
	}

	// Propagate active status across all sibling _{base}_{gho,ghc,del} tables.
	for i := range items {
		groupKey := ghostTableMapKey(items[i].DatabaseName, items[i].BaseTableName)
		if !items[i].ActiveMigrationDetected && activeBaseGroups[groupKey] {
			reason := model.GhostReasonPairedTableActive
			items[i].ActiveMigrationDetected = true
			items[i].ActiveMigrationReason = &reason
		}

		switch {
		case items[i].ActiveMigrationDetected:
			items[i].EligibleForCleanup = false
			if items[i].ActiveMigrationReason != nil {
				r := *items[i].ActiveMigrationReason
				items[i].IneligibleReason = &r
			}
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
	if _, held := mdls[ghostTableMapKey(dbName, shadowTable)]; held {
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
