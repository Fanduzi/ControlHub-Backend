package sqlexec

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// captureMySQLPreExecCoords collects ZERO-PII recovery coordinates before a
// batched DML or online DDL run on MySQL, Percona, MariaDB, or TiDB:
//   - MySQL/Percona/MariaDB: SHOW CREATE TABLE snapshot (needed by Wave 3
//     binlogviz flashback --schema-file), pre-exec GTID (flavor-aware),
//     pre-exec binlog file/pos (flavor-aware), binlog_format & binlog_row_image.
//   - TiDB: start_tso, UTC timestamp, tikv_gc_life_time (best-effort), and
//     sanitized AS OF TIMESTAMP guidance (zero row values).
func captureMySQLPreExecCoords(
	ctx context.Context,
	conn *sql.Conn,
	ident ServerIdentity,
	databaseName, tableName string,
) *model.SQLExecRecoveryCoords {
	coords := &model.SQLExecRecoveryCoords{
		Engine:        ident.Engine,
		ServerFlavor:  ident.Flavor,
		CapturedAtUTC: nowUTCISO(),
	}

	if ident.IsTiDB {
		tsoVal := queryTiDBStartTSO(ctx, conn)
		coords.TiDBStartTimeUTC = coords.CapturedAtUTC
		var gcLife sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT VARIABLE_VALUE FROM mysql.tidb WHERE VARIABLE_NAME = 'tikv_gc_life_time'`).Scan(&gcLife); err == nil && gcLife.Valid {
			coords.TiDBGCLifeTime = sanitizeBoundedASCII(gcLife.String, 64)
		} else if err := conn.QueryRowContext(ctx, `SELECT @@global.tidb_gc_life_time`).Scan(&gcLife); err == nil && gcLife.Valid {
			coords.TiDBGCLifeTime = sanitizeBoundedASCII(gcLife.String, 64)
		}
		if tsoVal > 0 {
			coords.TiDBStartTSO = strconv.FormatUint(tsoVal, 10)
			coords.TiDBRecoveryHint = sanitizeBoundedText(
				fmt.Sprintf("SET @@tidb_snapshot = '%s'; -- AS OF TIMESTAMP '%s' on %s.%s", coords.TiDBStartTSO, coords.TiDBStartTimeUTC, databaseName, tableName),
				512,
			)
		} else {
			coords.CoordinatesIncomplete = true
		}
		return coords
	}

	// Capture bounded sanitized SHOW CREATE TABLE DDL snapshot (zero row values).
	if databaseName != "" && tableName != "" {
		ddl := captureMySQLShowCreateTable(ctx, conn, databaseName, tableName)
		if ddl != "" {
			coords.PreSchemaDDL = ddl
		}
	}

	// Capture binlog_format & binlog_row_image best-effort.
	var bf, bri sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT @@global.binlog_format, @@global.binlog_row_image`).Scan(&bf, &bri); err == nil {
		if bf.Valid {
			coords.BinlogFormat = sanitizeBoundedASCII(bf.String, 32)
		}
		if bri.Valid {
			coords.BinlogRowImage = sanitizeBoundedASCII(bri.String, 32)
		}
	}

	// Capture flavor-aware pre-execution GTID (up to 16 KiB, explicitly marking truncation & scope).
	if preGTID, trunc := queryMySQLGTID(ctx, conn, ident); preGTID != "" {
		coords.PreMySQLGTID = preGTID
		coords.GTIDScope = "server_global"
		if trunc {
			coords.GTIDTruncated = true
		}
	}
	// Capture flavor-aware pre-execution binlog file & position.
	coords.PreBinlogFile, coords.PreBinlogPos = queryMySQLBinlogPos(ctx, conn, ident)

	return coords
}

// enrichMySQLPostExecCoords merges post-execution GTID and binlog coordinates
// into prev while preserving all pre-execution coordinates and schema DDL.
func enrichMySQLPostExecCoords(
	conn *sql.Conn,
	ident ServerIdentity,
	prev *model.SQLExecRecoveryCoords,
) *model.SQLExecRecoveryCoords {
	out := &model.SQLExecRecoveryCoords{
		Engine:       ident.Engine,
		ServerFlavor: ident.Flavor,
	}
	if prev != nil {
		*out = *prev
	}
	out.CapturedAtUTC = nowUTCISO()
	if ident.IsTiDB {
		return out
	}

	cCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if gtid, trunc := queryMySQLGTID(cCtx, conn, ident); gtid != "" {
		out.MySQLGTID = gtid
		out.GTIDScope = "server_global"
		if trunc {
			out.GTIDTruncated = true
		}
	}
	if file, pos := queryMySQLBinlogPos(cCtx, conn, ident); file != "" {
		out.BinlogFile = file
		out.BinlogPos = pos
	}
	return out
}

func queryMySQLGTID(ctx context.Context, conn *sql.Conn, ident ServerIdentity) (string, bool) {
	var queries []string
	if ident.IsMariaDB {
		queries = []string{`SELECT @@global.gtid_current_pos`, `SELECT @@global.gtid_binlog_pos`}
	} else {
		queries = []string{`SELECT @@global.gtid_executed`}
	}
	for _, q := range queries {
		var val sql.NullString
		if err := conn.QueryRowContext(ctx, q).Scan(&val); err == nil && val.Valid && strings.TrimSpace(val.String) != "" {
			return sanitizeBoundedASCIIWithFlag(val.String, maxMySQLGTIDBytes)
		}
	}
	return "", false
}

func queryTiDBStartTSO(ctx context.Context, conn *sql.Conn) uint64 {
	var tso sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT @@tidb_current_ts`).Scan(&tso); err == nil && tso.Valid {
		if v, ok := parsePositiveTiDBTSO(tso.String); ok {
			return v
		}
	}
	// Outside an explicit transaction, TiDB may return 0 for @@tidb_current_ts;
	// probe inside a short read-only transaction to capture a real positive TSO.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0
	}
	defer func() { _ = tx.Rollback() }()
	var txTSO sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT @@tidb_current_ts`).Scan(&txTSO); err == nil && txTSO.Valid {
		if v, ok := parsePositiveTiDBTSO(txTSO.String); ok {
			return v
		}
	}
	return 0
}

func parsePositiveTiDBTSO(raw string) (uint64, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return v, true
}

func sanitizeBoundedASCIIWithFlag(raw string, maxLen int) (string, bool) {
	var b strings.Builder
	truncated := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < 0x20 || c > 0x7e {
			continue
		}
		if b.Len() >= maxLen {
			truncated = true
			break
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String()), truncated
}

func queryMySQLBinlogPos(ctx context.Context, conn *sql.Conn, ident ServerIdentity) (string, uint64) {
	var stmts []string
	if ident.UsesShowBinaryLogStatus() {
		stmts = []string{`SHOW BINARY LOG STATUS`, `SHOW MASTER STATUS`}
	} else {
		stmts = []string{`SHOW MASTER STATUS`, `SHOW BINARY LOG STATUS`}
	}
	for _, stmt := range stmts {
		rows, err := conn.QueryContext(ctx, stmt)
		if err != nil {
			continue
		}
		cols, cErr := rows.Columns()
		var file string
		var pos uint64
		if cErr == nil && len(cols) >= 2 && rows.Next() {
			rawVals := make([]sql.RawBytes, len(cols))
			scanArgs := make([]any, len(cols))
			for i := range rawVals {
				scanArgs[i] = &rawVals[i]
			}
			if rows.Scan(scanArgs...) == nil {
				file = sanitizeBoundedASCII(string(rawVals[0]), 128)
				if parsed, pErr := strconv.ParseUint(strings.TrimSpace(string(rawVals[1])), 10, 64); pErr == nil {
					pos = parsed
				}
			}
		}
		_ = rows.Close()
		if file != "" {
			return file, pos
		}
	}
	return "", 0
}

func captureMySQLShowCreateTable(ctx context.Context, conn *sql.Conn, databaseName, tableName string) string {
	q := fmt.Sprintf("SHOW CREATE TABLE %s.%s", quoteMySQLIdent(databaseName), quoteMySQLIdent(tableName))
	var tbl, ddl sql.NullString
	if err := conn.QueryRowContext(ctx, q).Scan(&tbl, &ddl); err != nil || !ddl.Valid {
		return ""
	}
	return sanitizeDDLText(ddl.String, maxPreSchemaDDLBytes)
}

func sanitizeDDLText(raw string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(raw), maxBytes))
	for i := 0; i < len(raw) && b.Len() < maxBytes; i++ {
		c := raw[i]
		if c == 0 || (c < 0x20 && c != '\n' && c != '\r' && c != '\t') || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

// capturePGPreExecCoords captures pre-execution PG WAL LSN and current txid.
func capturePGPreExecCoords(ctx context.Context, conn *pgx.Conn) *model.SQLExecRecoveryCoords {
	coords := &model.SQLExecRecoveryCoords{
		Engine:        model.DBExecEnginePostgreSQL,
		ServerFlavor:  "postgresql",
		CapturedAtUTC: nowUTCISO(),
	}
	var lsn, txid string
	if err := conn.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text, pg_current_xact_id()::text`).Scan(&lsn, &txid); err == nil {
		coords.PrePGWALLSN = sanitizeBoundedASCII(lsn, 64)
		coords.PGTxID = sanitizeBoundedASCII(txid, 64)
	} else if err := conn.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text, txid_current()::text`).Scan(&lsn, &txid); err == nil {
		coords.PrePGWALLSN = sanitizeBoundedASCII(lsn, 64)
		coords.PGTxID = sanitizeBoundedASCII(txid, 64)
	}
	return coords
}

// enrichPGPostExecCoords captures post-execution PG WAL LSN while preserving
// pre-execution LSN and local rollback metadata.
func enrichPGPostExecCoords(conn *pgx.Conn, prev *model.SQLExecRecoveryCoords) *model.SQLExecRecoveryCoords {
	out := &model.SQLExecRecoveryCoords{
		Engine:       model.DBExecEnginePostgreSQL,
		ServerFlavor: "postgresql",
	}
	if prev != nil {
		*out = *prev
	}
	out.CapturedAtUTC = nowUTCISO()
	cCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var lsn string
	if err := conn.QueryRow(cCtx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn); err == nil {
		out.PGWALLSN = sanitizeBoundedASCII(lsn, 64)
	}
	return out
}

// probeMySQLReplicaLag inspects replication lag on MySQL, Percona, MariaDB, or
// TiDB without ever fabricating lag=0 for NULL/unmeasured replicas or synthetic
// MGR queue heuristics. When replicas exist but exact millisecond lag cannot be
// measured, it returns HasReplica=true, Measured=false so lagCheckMode="required"
// holds until measurable or lagHoldTimeoutSec expires.
func probeMySQLReplicaLag(ctx context.Context, conn *sql.Conn, ident ServerIdentity) (ReplicaLagProbe, error) {
	if ident.IsTiDB {
		return ReplicaLagProbe{HasReplica: false, Measured: false}, nil
	}
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// 1. Check MySQL Group Replication (MGR): never fabricate queue*10ms lag!
	if !ident.IsMariaDB {
		var memberCount int
		if qErr := conn.QueryRowContext(pCtx, `
			SELECT COUNT(*)
			FROM performance_schema.replication_group_member_stats
		`).Scan(&memberCount); qErr == nil && memberCount > 1 {
			return ReplicaLagProbe{HasReplica: true, Measured: false}, nil
		}
	}

	// 2. Check if this node itself is an active replica (SHOW REPLICA/SLAVE STATUS).
	for _, stmt := range []string{`SHOW REPLICA STATUS`, `SHOW SLAVE STATUS`} {
		rows, qErr := conn.QueryContext(pCtx, stmt)
		if qErr != nil {
			continue
		}
		cols, cErr := rows.Columns()
		if cErr == nil && rows.Next() {
			rawVals := make([]sql.RawBytes, len(cols))
			scanArgs := make([]any, len(cols))
			for i := range rawVals {
				scanArgs[i] = &rawVals[i]
			}
			if rows.Scan(scanArgs...) == nil {
				for i, c := range cols {
					lc := strings.ToLower(c)
					if lc == "seconds_behind_source" || lc == "seconds_behind_master" {
						s := strings.TrimSpace(string(rawVals[i]))
						if s != "" {
							if sec, pErr := strconv.ParseInt(s, 10, 64); pErr == nil && sec >= 0 {
								_ = rows.Close()
								return ReplicaLagProbe{HasReplica: true, Measured: true, LagMs: sec * 1000}, nil
							}
						}
						_ = rows.Close()
						return ReplicaLagProbe{HasReplica: true, Measured: false}, nil
					}
				}
			}
			_ = rows.Close()
			return ReplicaLagProbe{HasReplica: true, Measured: false}, nil
		}
		_ = rows.Close()
	}

	// 3. Check connected downstream replicas on primary via SHOW REPLICAS / SHOW SLAVE HOSTS.
	// Never invent lag=0 when exact replica lag is not observable on the primary!
	for _, stmt := range []string{`SHOW REPLICAS`, `SHOW SLAVE HOSTS`} {
		rows, qErr := conn.QueryContext(pCtx, stmt)
		if qErr != nil {
			continue
		}
		count := 0
		for rows.Next() {
			count++
		}
		_ = rows.Close()
		if count > 0 {
			return ReplicaLagProbe{HasReplica: true, Measured: false}, nil
		}
		break
	}

	return ReplicaLagProbe{HasReplica: false, Measured: false}, nil
}

// probePGReplicaLag inspects streaming standby replay lag from pg_stat_replication.
// If any connected streaming standby reports NULL replay/write/flush lag, returns
// HasReplica=true, Measured=false (never inventing 0ms lag!).
func probePGReplicaLag(ctx context.Context, conn *pgx.Conn) (ReplicaLagProbe, error) {
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var count, measuredCount, maxLagMs int64
	err := conn.QueryRow(pCtx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE COALESCE(replay_lag, write_lag, flush_lag) IS NOT NULL),
		       COALESCE(MAX(EXTRACT(EPOCH FROM COALESCE(replay_lag, write_lag, flush_lag)) * 1000)::bigint, 0)
		FROM pg_catalog.pg_stat_replication
		WHERE state = 'streaming'
	`).Scan(&count, &measuredCount, &maxLagMs)
	if err != nil {
		return ReplicaLagProbe{}, err
	}
	if count == 0 {
		return ReplicaLagProbe{HasReplica: false, Measured: false}, nil
	}
	if measuredCount < count {
		return ReplicaLagProbe{HasReplica: true, Measured: false}, nil
	}
	if maxLagMs < 0 {
		maxLagMs = 0
	}
	return ReplicaLagProbe{HasReplica: true, Measured: true, LagMs: maxLagMs}, nil
}
