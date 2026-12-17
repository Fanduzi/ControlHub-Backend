package dbdiag

import (
	"context"
	"database/sql"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const pgMaxXIDWraparound = 2147483648.0 // 2^31

// CollectPGReplication collects primary pg_stat_replication or standby
// pg_stat_wal_receiver status plus pg_replication_slots (max single-slot
// retained WAL bytes — never summing overlapping slots).
func CollectPGReplication(
	ctx context.Context,
	conn *pgx.Conn,
	hasStatsRole bool,
) (model.DBDiagReplicationSummary, string, error) {
	out := model.DBDiagReplicationSummary{
		Status:       model.DBDiagCapUnknown,
		Role:         model.DBDiagRoleUnknown,
		Channels:     []model.DBDiagReplicaChannel{},
		GroupMembers: []model.DBDiagGroupReplicationMember{},
		PGReplicas:   []model.DBDiagPGReplicaItem{},
		PGSlots:      []model.DBDiagPGSlotItem{},
	}
	if !hasStatsRole {
		out.Status = model.DBDiagCapDenied
		return out, model.DBDiagCapDenied, nil
	}

	var inRecovery bool
	if err := conn.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&inRecovery); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return out, model.DBDiagCapUnknown, err
		}
		if isPGPermissionDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out, model.DBDiagCapDenied, nil
		}
		return out, model.DBDiagCapUnknown, nil
	}

	if !inRecovery {
		replicas, totalReplicas, maxLagMs, err := collectPGPrimaryReplication(ctx, conn)
		if err != nil {
			if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
				return out, model.DBDiagCapUnknown, err
			}
			if isPGPermissionDenied(err) {
				out.Status = model.DBDiagCapDenied
			}
		} else {
			out.Status = model.DBDiagCapAvailable
			out.PGReplicas = replicas
			out.MaxLagMs = maxLagMs
			if totalReplicas > 0 {
				out.Role = model.DBDiagRolePrimary
			} else {
				out.Role = model.DBDiagRoleStandalone
			}
		}
	} else {
		out.Role = model.DBDiagRoleStandby
		walRecv, lagMs, err := collectPGStandbyReplication(ctx, conn)
		if err != nil {
			if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
				return out, model.DBDiagCapUnknown, err
			}
			if isPGPermissionDenied(err) {
				out.Status = model.DBDiagCapDenied
			}
		} else {
			out.Status = model.DBDiagCapAvailable
			out.PGWalReceiver = walRecv
			out.MaxLagMs = lagMs
		}
	}

	slots, inactiveCount, criticalInactiveCount, maxRetained, slotCap, slotErr := collectPGSlots(ctx, conn, inRecovery)
	if slotErr != nil {
		return out, slotCap, slotErr
	}
	if slotCap == model.DBDiagCapAvailable {
		out.PGSlots = slots
		out.PGInactiveSlotCount = &inactiveCount
		out.PGCriticalInactiveSlotCount = &criticalInactiveCount
		out.PGMaxSlotRetainedBytes = maxRetained
	}
	return out, slotCap, nil
}

func collectPGPrimaryReplication(ctx context.Context, conn *pgx.Conn) ([]model.DBDiagPGReplicaItem, int64, *int64, error) {
	// Compute full-fleet replica count and worst lag BEFORE truncating detail rows to 64.
	var (
		totalReplicas int64
		aggMaxLag     sql.NullInt64
	)
	if err := conn.QueryRow(ctx, `
		SELECT COUNT(*)::bigint,
		       MAX(CASE
		           WHEN replay_lag IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM replay_lag) * 1000)::bigint)
		           WHEN LOWER(COALESCE(state, '')) = 'streaming'
		                AND replay_lsn IS NOT NULL
		                AND GREATEST(0, pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)::bigint) = 0 THEN 0
		           ELSE NULL
		       END)
		FROM pg_catalog.pg_stat_replication
	`).Scan(&totalReplicas, &aggMaxLag); err != nil {
		return nil, 0, nil, err
	}

	rows, err := conn.Query(ctx, `
		SELECT COALESCE(application_name, ''),
		       COALESCE(state, ''),
		       COALESCE(sync_state, ''),
		       COALESCE(sync_priority, 0),
		       CASE
		           WHEN replay_lsn IS NOT NULL THEN GREATEST(0, pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn)::bigint)
		           ELSE NULL
		       END,
		       CASE
		           WHEN write_lag IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM write_lag) * 1000)::bigint)
		           ELSE NULL
		       END,
		       CASE
		           WHEN flush_lag IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM flush_lag) * 1000)::bigint)
		           ELSE NULL
		       END,
		       CASE
		           WHEN replay_lag IS NOT NULL THEN GREATEST(0, FLOOR(EXTRACT(EPOCH FROM replay_lag) * 1000)::bigint)
		           ELSE NULL
		       END
		FROM pg_catalog.pg_stat_replication
		ORDER BY replay_lag DESC NULLS LAST, application_name ASC
		LIMIT 64
	`)
	if err != nil {
		return nil, 0, nil, err
	}
	defer rows.Close()

	items := make([]model.DBDiagPGReplicaItem, 0)
	var maxLag *int64
	if aggMaxLag.Valid && aggMaxLag.Int64 >= 0 {
		v := aggMaxLag.Int64
		maxLag = &v
	}
	for rows.Next() {
		var (
			it                                              model.DBDiagPGReplicaItem
			replayBytes, writeLagMs, flushLagMs, replayLagM sql.NullInt64
		)
		if scanErr := rows.Scan(
			&it.ApplicationName, &it.State, &it.SyncState, &it.SyncPriority,
			&replayBytes, &writeLagMs, &flushLagMs, &replayLagM,
		); scanErr != nil {
			return nil, 0, nil, scanErr
		}
		it.ApplicationName = sanitizeBoundedText(it.ApplicationName, maxSanitizedFieldLength)
		it.State = sanitizeBoundedText(it.State, 32)
		it.SyncState = sanitizeBoundedText(it.SyncState, 32)
		if replayBytes.Valid {
			v := replayBytes.Int64
			it.ReplayLagBytes = &v
		}
		if writeLagMs.Valid {
			v := writeLagMs.Int64
			it.WriteLagMs = &v
		}
		if flushLagMs.Valid {
			v := flushLagMs.Int64
			it.FlushLagMs = &v
		}
		if replayLagM.Valid {
			v := replayLagM.Int64
			it.ReplayLagMs = &v
		}

		// Explicitly distinguish idle caught-up streaming standby (replay_lag IS NULL
		// and replay_lsn == pg_current_wal_lsn()) from lagging or disconnected standbys.
		if strings.EqualFold(it.State, "streaming") && it.ReplayLagMs == nil && it.ReplayLagBytes != nil && *it.ReplayLagBytes == 0 {
			it.CaughtUpIdle = true
			if maxLag == nil {
				zero := int64(0)
				maxLag = &zero
			}
		} else if it.ReplayLagMs != nil {
			if maxLag == nil || *it.ReplayLagMs > *maxLag {
				v := *it.ReplayLagMs
				maxLag = &v
			}
		}
		items = append(items, it)
	}
	if int64(len(items)) > totalReplicas {
		totalReplicas = int64(len(items))
	}
	return items, totalReplicas, maxLag, rows.Err()
}

func collectPGStandbyReplication(ctx context.Context, conn *pgx.Conn) (*model.DBDiagPGWalReceiver, *int64, error) {
	recv := &model.DBDiagPGWalReceiver{Status: "disconnected"}

	var (
		status, senderHost string
		senderPort         sql.NullInt64
	)
	err := conn.QueryRow(ctx, `
		SELECT COALESCE(status, ''), COALESCE(sender_host, ''), sender_port
		FROM pg_catalog.pg_stat_wal_receiver
		LIMIT 1
	`).Scan(&status, &senderHost, &senderPort)
	if err != nil && err != pgx.ErrNoRows {
		return nil, nil, err
	}
	if err == nil {
		recv.Status = sanitizeBoundedText(status, 32)
		recv.SenderHost = sanitizeBoundedText(senderHost, maxSanitizedFieldLength)
		if senderPort.Valid && senderPort.Int64 > 0 && senderPort.Int64 <= 65535 {
			p := int(senderPort.Int64)
			recv.SenderPort = &p
		}
	}

	var (
		replayBytes sql.NullInt64
		lastReplay  sql.NullTime
		replayAgeMs sql.NullInt64
	)
	if lErr := conn.QueryRow(ctx, `
		SELECT CASE
		           WHEN pg_last_wal_receive_lsn() IS NOT NULL AND pg_last_wal_replay_lsn() IS NOT NULL THEN
		               GREATEST(0, pg_wal_lsn_diff(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn())::bigint)
		           ELSE NULL
		       END,
		       pg_last_xact_replay_timestamp(),
		       CASE
		           WHEN pg_last_xact_replay_timestamp() IS NOT NULL THEN
		               GREATEST(0, FLOOR(EXTRACT(EPOCH FROM (clock_timestamp() - pg_last_xact_replay_timestamp())) * 1000)::bigint)
		           ELSE NULL
		       END
	`).Scan(&replayBytes, &lastReplay, &replayAgeMs); lErr != nil {
		return nil, nil, lErr
	}

	// ReceiveLagBytes stays nil on a standby because the standby cannot locally
	// know the primary's current WAL LSN. ReplayLagBytes is strictly the local
	// receive-to-replay delta, and ReplayAgeMs is informational context only.
	if replayBytes.Valid {
		v := replayBytes.Int64
		recv.ReplayLagBytes = &v
	}
	if lastReplay.Valid {
		ts := lastReplay.Time.UTC()
		recv.LastXactReplayAt = &ts
	}
	if replayAgeMs.Valid {
		v := replayAgeMs.Int64
		recv.ReplayAgeMs = &v
	}

	// Local apply status: streaming and caught up to last received LSN.
	// Never return ReplayAgeMs (or fabricated 0) as authoritative MaxLagMs on a
	// standby, so quiet or briefly disconnected standbys never fabricate hours of
	// lag or false replication_lag incidents.
	if strings.EqualFold(recv.Status, "streaming") && recv.ReplayLagBytes != nil && *recv.ReplayLagBytes == 0 {
		recv.CaughtUpIdle = true
	}
	return recv, nil, nil
}

func collectPGSlots(ctx context.Context, conn *pgx.Conn, inRecovery bool) ([]model.DBDiagPGSlotItem, uint64, uint64, *uint64, string, error) {
	refLSNExpr := "pg_current_wal_lsn()"
	if inRecovery {
		refLSNExpr = "COALESCE(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn())"
	}

	// Compute exact inactive counts and MAX single-slot retained WAL bytes
	// across ALL slots BEFORE truncating detail rows to 100.
	var (
		aggInactive, aggCriticalInactive uint64
		aggMaxRetained                   sql.NullInt64
	)
	aggErr := conn.QueryRow(ctx, `
		SELECT COALESCE(COUNT(*) FILTER (WHERE NOT COALESCE(active, false)), 0)::bigint,
		       COALESCE(COUNT(*) FILTER (
		           WHERE NOT COALESCE(active, false)
		             AND LOWER(COALESCE(wal_status, '')) IN ('lost', 'unreserved')
		       ), 0)::bigint,
		       MAX(CASE
		           WHEN restart_lsn IS NOT NULL AND `+refLSNExpr+` IS NOT NULL THEN
		               GREATEST(0, pg_wal_lsn_diff(`+refLSNExpr+`, restart_lsn)::bigint)
		           ELSE NULL
		       END)
		FROM pg_catalog.pg_replication_slots
	`).Scan(&aggInactive, &aggCriticalInactive, &aggMaxRetained)
	if aggErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(aggErr) {
			return nil, 0, 0, nil, model.DBDiagCapUnknown, aggErr
		}
		if isPGPermissionDenied(aggErr) {
			return nil, 0, 0, nil, model.DBDiagCapDenied, nil
		}
		return nil, 0, 0, nil, model.DBDiagCapUnknown, nil
	}

	rows, err := conn.Query(ctx, `
		SELECT COALESCE(slot_name, ''),
		       COALESCE(slot_type, ''),
		       COALESCE(active, false),
		       COALESCE(wal_status, ''),
		       CASE
		           WHEN restart_lsn IS NOT NULL AND `+refLSNExpr+` IS NOT NULL THEN
		               GREATEST(0, pg_wal_lsn_diff(`+refLSNExpr+`, restart_lsn)::bigint)
		           ELSE NULL
		       END
		FROM pg_catalog.pg_replication_slots
		ORDER BY active ASC,
		         (LOWER(COALESCE(wal_status, '')) IN ('lost', 'unreserved')) DESC,
		         slot_name ASC
		LIMIT 100
	`)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, 0, 0, nil, model.DBDiagCapUnknown, err
		}
		if isPGPermissionDenied(err) {
			return nil, 0, 0, nil, model.DBDiagCapDenied, nil
		}
		return nil, 0, 0, nil, model.DBDiagCapUnknown, nil
	}
	defer rows.Close()

	slots := make([]model.DBDiagPGSlotItem, 0)
	var maxRetained *uint64
	if aggMaxRetained.Valid && aggMaxRetained.Int64 >= 0 {
		v := uint64(aggMaxRetained.Int64)
		maxRetained = &v
	}
	for rows.Next() {
		var (
			it       model.DBDiagPGSlotItem
			retained sql.NullInt64
		)
		if scanErr := rows.Scan(&it.SlotName, &it.SlotType, &it.Active, &it.WalStatus, &retained); scanErr != nil {
			return nil, 0, 0, nil, model.DBDiagCapUnknown, scanErr
		}
		it.SlotName = sanitizeBoundedText(it.SlotName, maxSanitizedFieldLength)
		it.SlotType = sanitizeBoundedText(it.SlotType, 32)
		it.WalStatus = sanitizeBoundedText(it.WalStatus, 32)
		if retained.Valid && retained.Int64 >= 0 {
			v := uint64(retained.Int64)
			it.RetainedWalBytes = &v
			// Track MAX single-slot retained bytes — NEVER sum overlapping slots!
			if maxRetained == nil || v > *maxRetained {
				cp := v
				maxRetained = &cp
			}
		}
		slots = append(slots, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, nil, model.DBDiagCapUnknown, err
	}
	return slots, aggInactive, aggCriticalInactive, maxRetained, model.DBDiagCapAvailable, nil
}

// CollectPGDeadlocks reads cluster-wide pg_stat_database deadlock count,
// stats_reset timestamp, and clock_timestamp() for stats_reset-aware deltas.
func CollectPGDeadlocks(ctx context.Context, conn *pgx.Conn) (model.DBDiagDeadlocksSummary, error) {
	out := model.DBDiagDeadlocksSummary{
		Status:          model.DBDiagCapUnknown,
		ObservationMode: model.DBDiagDeadlockModeCumulativeDelta,
	}
	var (
		total      sql.NullInt64
		statsReset sql.NullTime
		measuredAt sql.NullTime
	)
	err := conn.QueryRow(ctx, `
		SELECT COALESCE(SUM(deadlocks), 0)::bigint,
		       MAX(stats_reset),
		       clock_timestamp()
		FROM pg_catalog.pg_stat_database
	`).Scan(&total, &statsReset, &measuredAt)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return out, err
		}
		if isPGPermissionDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		return out, nil
	}
	out.Status = model.DBDiagCapAvailable
	out.MetricEnabled = true
	if total.Valid && total.Int64 >= 0 {
		v := uint64(total.Int64)
		out.TotalCount = &v
	}
	if statsReset.Valid {
		ts := statsReset.Time.UTC()
		out.StatsResetAt = &ts
	}
	if measuredAt.Valid {
		ts := measuredAt.Time.UTC()
		out.MeasuredAt = &ts
	}
	return out, nil
}

// CollectPGBloatAndXID collects top-10 estimated dead-tuple tables from
// pg_stat_user_tables, dual-denominator XID & MultiXact headroom (against both
// autovacuum freeze limits and 2^31) from pg_database, and top-10 per-table
// freeze-age offenders from pg_class/pg_namespace.
func CollectPGBloatAndXID(ctx context.Context, conn *pgx.Conn) (*model.DBDiagPGBloatXIDSummary, error) {
	out := &model.DBDiagPGBloatXIDSummary{
		Status:              model.DBDiagCapUnknown,
		DeadTuplesEstimated: true,
		TopDeadTupleTables:  []model.DBDiagPGTableBloatItem{},
		Databases:           []model.DBDiagPGDatabaseXIDItem{},
		TopFreezeAgeTables:  []model.DBDiagPGFreezeAgeTableItem{},
	}

	// 1. Top 10 estimated dead tuples.
	tRows, tErr := conn.Query(ctx, `
		SELECT COALESCE(schemaname, ''),
		       COALESCE(relname, ''),
		       COALESCE(n_dead_tup, 0)::bigint,
		       COALESCE(n_live_tup, 0)::bigint,
		       last_autovacuum,
		       last_vacuum
		FROM pg_catalog.pg_stat_user_tables
		ORDER BY n_dead_tup DESC, relname ASC
		LIMIT 10
	`)
	if tErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(tErr) {
			return out, tErr
		}
		if isPGPermissionDenied(tErr) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		return out, nil
	}
	defer tRows.Close()

	for tRows.Next() {
		var (
			it                model.DBDiagPGTableBloatItem
			dead, live        int64
			lastAuto, lastVac sql.NullTime
		)
		if scanErr := tRows.Scan(&it.SchemaName, &it.TableName, &dead, &live, &lastAuto, &lastVac); scanErr != nil {
			return out, scanErr
		}
		it.SchemaName = sanitizeBoundedText(it.SchemaName, maxSanitizedFieldLength)
		it.TableName = sanitizeBoundedText(it.TableName, maxSanitizedFieldLength)
		if dead > 0 {
			it.DeadTuples = uint64(dead)
		}
		if live > 0 {
			it.LiveTuples = uint64(live)
		}
		if it.DeadTuples+it.LiveTuples > 0 {
			it.DeadRatioPct = roundPct(float64(it.DeadTuples) / float64(it.DeadTuples+it.LiveTuples) * 100.0)
		}
		if lastAuto.Valid {
			ts := lastAuto.Time.UTC()
			it.LastAutovacuum = &ts
		}
		if lastVac.Valid {
			ts := lastVac.Time.UTC()
			it.LastVacuum = &ts
		}
		out.TopDeadTupleTables = append(out.TopDeadTupleTables, it)
	}
	if err := tRows.Err(); err != nil {
		return out, err
	}

	// 2. Dual-denominator XID & MultiXact age per database with cluster-wide
	// maxima computed BEFORE LIMIT 50 so an XID or MXID leader outside the top
	// 50 rows can never be missed.
	if dErr := collectPGDatabaseXIDAndMXID(ctx, conn, out); dErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(dErr) {
			return out, dErr
		}
		if isPGPermissionDenied(dErr) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		return out, nil
	}
	out.MXIDStatus = EvaluatePGMXIDStatus(out.MXIDWraparoundPct)

	// 3. Top 10 per-table freeze-age offenders (relkind IN ('r','m'), user schemas only).
	freezeTables, fErr := collectPGTopFreezeAgeTables(ctx, conn)
	if fErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(fErr) {
			return out, fErr
		}
	} else {
		out.TopFreezeAgeTables = freezeTables
	}

	out.Status = model.DBDiagCapAvailable
	return out, nil
}

const (
	pgDatabaseXIDMXIDQuery = `
		WITH db_ages AS (
			SELECT datname,
			       CASE WHEN datfrozenxid::text <> '0' THEN GREATEST(pg_catalog.age(datfrozenxid)::bigint, 0) ELSE 0 END AS xid_age,
			       CASE WHEN datminmxid::text <> '0' THEN GREATEST(pg_catalog.mxid_age(datminmxid)::bigint, 0) ELSE 0 END AS mxid_age
			FROM pg_catalog.pg_database
			WHERE datallowconn
		),
		cluster_max AS (
			SELECT COALESCE(MAX(xid_age), 0)::bigint AS max_xid_age,
			       COALESCE(MAX(mxid_age), 0)::bigint AS max_mxid_age
			FROM db_ages
		)
		SELECT d.datname,
		       d.xid_age,
		       pg_catalog.current_setting('autovacuum_freeze_max_age')::bigint,
		       d.mxid_age,
		       pg_catalog.current_setting('autovacuum_multixact_freeze_max_age')::bigint,
		       c.max_xid_age,
		       c.max_mxid_age
		FROM db_ages d
		CROSS JOIN cluster_max c
		ORDER BY GREATEST(d.xid_age, d.mxid_age) DESC,
		         d.datname ASC
		LIMIT 50
	`

	pgTopFreezeAgeTablesQuery = `
		SELECT COALESCE(n.nspname::text, ''),
		       COALESCE(c.relname::text, ''),
		       CASE WHEN c.relfrozenxid::text <> '0' THEN GREATEST(pg_catalog.age(c.relfrozenxid)::bigint, 0) ELSE 0 END,
		       CASE WHEN c.relminmxid::text <> '0' THEN GREATEST(pg_catalog.mxid_age(c.relminmxid)::bigint, 0) ELSE 0 END,
		       GREATEST(COALESCE(pg_catalog.pg_total_relation_size(c.oid), 0), 0)::bigint
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'm')
		  AND COALESCE(n.nspname::text, '') NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(COALESCE(n.nspname::text, ''), 'pg_toast')
		  AND NOT pg_catalog.starts_with(COALESCE(n.nspname::text, ''), 'pg_temp')
		ORDER BY GREATEST(
		             CASE WHEN c.relfrozenxid::text <> '0' THEN GREATEST(pg_catalog.age(c.relfrozenxid)::bigint, 0) ELSE 0 END,
		             CASE WHEN c.relminmxid::text <> '0' THEN GREATEST(pg_catalog.mxid_age(c.relminmxid)::bigint, 0) ELSE 0 END
		         ) DESC,
		         GREATEST(COALESCE(pg_catalog.pg_total_relation_size(c.oid), 0), 0) DESC,
		         COALESCE(n.nspname::text, '') COLLATE "C" ASC,
		         COALESCE(c.relname::text, '') COLLATE "C" ASC
		LIMIT $1
	`
)

type pgQueryRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func collectPGDatabaseXIDAndMXID(ctx context.Context, q pgQueryRunner, out *model.DBDiagPGBloatXIDSummary) error {
	dRows, err := q.Query(ctx, pgDatabaseXIDMXIDQuery)
	if err != nil {
		return err
	}
	defer dRows.Close()

	for dRows.Next() {
		var (
			datname                                   string
			xidAge, freezeMax, mxidAge, mxidFreezeMax int64
			clusterMaxXIDAge, clusterMaxMXIDAge       int64
		)
		if scanErr := dRows.Scan(
			&datname, &xidAge, &freezeMax, &mxidAge, &mxidFreezeMax,
			&clusterMaxXIDAge, &clusterMaxMXIDAge,
		); scanErr != nil {
			return scanErr
		}
		if xidAge < 0 {
			xidAge = 0
		}
		if freezeMax <= 0 {
			freezeMax = 200000000
		}
		if mxidAge < 0 {
			mxidAge = 0
		}
		if mxidFreezeMax <= 0 {
			mxidFreezeMax = 400000000
		}
		if clusterMaxXIDAge < xidAge {
			clusterMaxXIDAge = xidAge
		}
		if clusterMaxMXIDAge < mxidAge {
			clusterMaxMXIDAge = mxidAge
		}

		freezePct := roundPct(float64(xidAge) / float64(freezeMax) * 100.0)
		wrapPct := roundPct(float64(xidAge) / pgMaxXIDWraparound * 100.0)
		mxidFreezePct := roundPct(float64(mxidAge) / float64(mxidFreezeMax) * 100.0)
		mxidWrapPct := roundPct(float64(mxidAge) / pgMaxXIDWraparound * 100.0)

		clusterFreezePct := roundPct(float64(clusterMaxXIDAge) / float64(freezeMax) * 100.0)
		clusterWrapPct := roundPct(float64(clusterMaxXIDAge) / pgMaxXIDWraparound * 100.0)
		clusterMXIDWrapPct := roundPct(float64(clusterMaxMXIDAge) / pgMaxXIDWraparound * 100.0)

		item := model.DBDiagPGDatabaseXIDItem{
			Datname:                sanitizeBoundedText(datname, maxSanitizedFieldLength),
			XIDAge:                 uint64(xidAge),
			AutovacuumFreezeMaxAge: uint64(freezeMax),
			XIDFreezeRatioPct:      freezePct,
			XIDWraparoundPct:       wrapPct,
			MXIDAge:                uint64(mxidAge),
			MXIDFreezeMaxAge:       uint64(mxidFreezeMax),
			MXIDFreezeRatioPct:     mxidFreezePct,
			MXIDWraparoundPct:      mxidWrapPct,
		}
		if out.MaxXIDFreezeRatioPct == nil || clusterFreezePct > *out.MaxXIDFreezeRatioPct {
			v := clusterFreezePct
			out.MaxXIDFreezeRatioPct = &v
		}
		if out.MaxXIDWraparoundPct == nil || clusterWrapPct > *out.MaxXIDWraparoundPct {
			v := clusterWrapPct
			out.MaxXIDWraparoundPct = &v
		}
		if out.MXIDAge == nil || uint64(clusterMaxMXIDAge) > *out.MXIDAge {
			v := uint64(clusterMaxMXIDAge)
			out.MXIDAge = &v
		}
		if out.MXIDWraparoundPct == nil || clusterMXIDWrapPct > *out.MXIDWraparoundPct {
			v := clusterMXIDWrapPct
			out.MXIDWraparoundPct = &v
		}
		if out.MXIDFreezeMaxAge == nil {
			v := uint64(mxidFreezeMax)
			out.MXIDFreezeMaxAge = &v
		}
		out.Databases = append(out.Databases, item)
	}
	return dRows.Err()
}

func collectPGTopFreezeAgeTables(ctx context.Context, q pgQueryRunner) ([]model.DBDiagPGFreezeAgeTableItem, error) {
	rows, err := q.Query(ctx, pgTopFreezeAgeTablesQuery, model.PGAdvisorMaxFreezeAgeTables)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		if isPGPermissionDenied(err) {
			return []model.DBDiagPGFreezeAgeTableItem{}, nil
		}
		return []model.DBDiagPGFreezeAgeTableItem{}, nil
	}
	defer rows.Close()

	out := make([]model.DBDiagPGFreezeAgeTableItem, 0, model.PGAdvisorMaxFreezeAgeTables)
	for rows.Next() {
		var (
			schemaName, tableName      string
			xidAge, mxidAge, sizeBytes int64
		)
		if scanErr := rows.Scan(&schemaName, &tableName, &xidAge, &mxidAge, &sizeBytes); scanErr != nil {
			return nil, scanErr
		}
		schemaName = clampPGIdentLen(schemaName)
		tableName = clampPGIdentLen(tableName)
		if isPGSystemSchemaName(schemaName) {
			continue
		}
		out = append(out, model.DBDiagPGFreezeAgeTableItem{
			SchemaName:     schemaName,
			TableName:      tableName,
			XIDAge:         nonNegUint64(xidAge),
			MXIDAge:        nonNegUint64(mxidAge),
			TableSizeBytes: nonNegUint64(sizeBytes),
			SuggestedSQL:   model.FormatPGVacuumFreezeAnalyzeSQL(schemaName, tableName),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CollectPGSlowDigests queries ONLY non-SQL numeric/ID columns from
// pg_stat_statements (strictly NEVER selecting the query column!).
// CollectPGSlowDigests delegates to the shared grouped pg_stat_statements
// queryid-only collector so overview, scheduled sweeps, and /slow-queries/top
// emit identical monotonic counters without false resets.
func CollectPGSlowDigests(ctx context.Context, conn *pgx.Conn) (model.DBDiagSlowDigestsSummary, error) {
	return CollectPGSlowDigestsWithOptions(ctx, conn, SlowQueryCollectOptions{
		SortBy: model.DBSlowQuerySortTotalLatency,
		Limit:  maxSlowDigestRows,
	})
}

func roundPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return math.Round(v*100) / 100
}
