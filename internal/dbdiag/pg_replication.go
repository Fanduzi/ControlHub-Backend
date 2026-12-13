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
// pg_stat_user_tables and dual-denominator XID headroom (against both
// autovacuum_freeze_max_age and 2^31) from pg_database.
func CollectPGBloatAndXID(ctx context.Context, conn *pgx.Conn) (*model.DBDiagPGBloatXIDSummary, error) {
	out := &model.DBDiagPGBloatXIDSummary{
		Status:              model.DBDiagCapUnknown,
		DeadTuplesEstimated: true,
		TopDeadTupleTables:  []model.DBDiagPGTableBloatItem{},
		Databases:           []model.DBDiagPGDatabaseXIDItem{},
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

	// 2. Dual-denominator XID age per database.
	dRows, dErr := conn.Query(ctx, `
		SELECT datname,
		       age(datfrozenxid)::bigint,
		       current_setting('autovacuum_freeze_max_age')::bigint
		FROM pg_catalog.pg_database
		WHERE datallowconn
		ORDER BY age(datfrozenxid) DESC, datname ASC
		LIMIT 50
	`)
	if dErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(dErr) {
			return out, dErr
		}
		if isPGPermissionDenied(dErr) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		return out, nil
	}
	defer dRows.Close()

	for dRows.Next() {
		var (
			datname           string
			xidAge, freezeMax int64
		)
		if scanErr := dRows.Scan(&datname, &xidAge, &freezeMax); scanErr != nil {
			return out, scanErr
		}
		if xidAge < 0 {
			xidAge = 0
		}
		if freezeMax <= 0 {
			freezeMax = 200000000
		}
		freezePct := roundPct(float64(xidAge) / float64(freezeMax) * 100.0)
		wrapPct := roundPct(float64(xidAge) / pgMaxXIDWraparound * 100.0)
		item := model.DBDiagPGDatabaseXIDItem{
			Datname:                sanitizeBoundedText(datname, maxSanitizedFieldLength),
			XIDAge:                 uint64(xidAge),
			AutovacuumFreezeMaxAge: uint64(freezeMax),
			XIDFreezeRatioPct:      freezePct,
			XIDWraparoundPct:       wrapPct,
		}
		if out.MaxXIDFreezeRatioPct == nil || freezePct > *out.MaxXIDFreezeRatioPct {
			v := freezePct
			out.MaxXIDFreezeRatioPct = &v
		}
		if out.MaxXIDWraparoundPct == nil || wrapPct > *out.MaxXIDWraparoundPct {
			v := wrapPct
			out.MaxXIDWraparoundPct = &v
		}
		out.Databases = append(out.Databases, item)
	}
	if err := dRows.Err(); err != nil {
		return out, err
	}
	out.Status = model.DBDiagCapAvailable
	return out, nil
}

// CollectPGSlowDigests queries ONLY non-SQL numeric/ID columns from
// pg_stat_statements (strictly NEVER selecting the query column!).
func CollectPGSlowDigests(ctx context.Context, conn *pgx.Conn) (model.DBDiagSlowDigestsSummary, error) {
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}
	capStatus, _, err := probePGStatStatementsCapability(ctx, conn)
	if err != nil {
		return out, err
	}
	if capStatus != model.DBDiagCapAvailable {
		out.Status = capStatus
		return out, nil
	}
	extSchema, found, err := lookupPGStatStatementsSchema(ctx, conn)
	if err != nil || !found {
		out.Status = model.DBDiagCapUnsupported
		return out, err
	}
	ident := pgx.Identifier{extSchema, "pg_stat_statements"}.Sanitize()
	rows, qErr := conn.Query(ctx, `
		SELECT COALESCE(d.datname, s.dbid::text),
		       COALESCE(s.queryid::text, ''),
		       COALESCE(s.calls, 0)::bigint,
		       COALESCE(s.total_exec_time, 0),
		       COALESCE(s.mean_exec_time, 0),
		       COALESCE(s.max_exec_time, 0),
		       COALESCE(s.rows, 0)::bigint,
		       COALESCE(s.shared_blks_read, 0)::bigint,
		       COALESCE(s.shared_blks_hit, 0)::bigint
		FROM `+ident+` s
		LEFT JOIN pg_catalog.pg_database d ON d.oid = s.dbid
		WHERE s.queryid IS NOT NULL
		ORDER BY s.total_exec_time DESC
		LIMIT $1
	`, maxSlowDigestRows)
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return out, qErr
		}
		if isPGPermissionDenied(qErr) {
			out.Status = model.DBDiagCapDenied
		} else if isPGPrerequisiteState(qErr) {
			out.Status = model.DBDiagCapDisabled
		} else if isPGUndefinedObject(qErr) {
			out.Status = model.DBDiagCapUnsupported
		}
		return out, nil
	}
	defer rows.Close()

	for rows.Next() {
		var (
			datname, queryID                 string
			calls, rowCnt, blksRead, blksHit int64
			totalMs, meanMs, maxMs           float64
		)
		if scanErr := rows.Scan(&datname, &queryID, &calls, &totalMs, &meanMs, &maxMs, &rowCnt, &blksRead, &blksHit); scanErr != nil {
			return out, scanErr
		}
		var callsU, rowsU, readU, hitU uint64
		if calls > 0 {
			callsU = uint64(calls)
		}
		if rowCnt > 0 {
			rowsU = uint64(rowCnt)
		}
		if blksRead > 0 {
			readU = uint64(blksRead)
		}
		if blksHit > 0 {
			hitU = uint64(blksHit)
		}
		out.Items = append(out.Items, model.DBDiagSlowDigestItem{
			SchemaName:      sanitizeBoundedText(datname, maxSanitizedFieldLength),
			Digest:          sanitizeBoundedText(queryID, 64),
			DigestText:      nil,
			TextUnavailable: true,
			CountStar:       callsU,
			TotalLatencyMs:  roundPct(totalMs),
			AvgLatencyMs:    roundPct(meanMs),
			MaxLatencyMs:    roundPct(maxMs),
			RowsSent:        rowsU,
			SharedBlksRead:  &readU,
			SharedBlksHit:   &hitU,
		})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.Status = model.DBDiagCapAvailable
	return out, nil
}

func roundPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return math.Round(v*100) / 100
}
