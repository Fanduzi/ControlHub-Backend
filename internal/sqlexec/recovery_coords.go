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
		var tso sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT @@tidb_current_ts`).Scan(&tso); err == nil && tso.Valid {
			coords.TiDBStartTSO = sanitizeBoundedASCII(tso.String, 64)
		}
		coords.TiDBStartTimeUTC = coords.CapturedAtUTC
		var gcLife sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT VARIABLE_VALUE FROM mysql.tidb WHERE VARIABLE_NAME = 'tikv_gc_life_time'`).Scan(&gcLife); err == nil && gcLife.Valid {
			coords.TiDBGCLifeTime = sanitizeBoundedASCII(gcLife.String, 64)
		} else if err := conn.QueryRowContext(ctx, `SELECT @@global.tidb_gc_life_time`).Scan(&gcLife); err == nil && gcLife.Valid {
			coords.TiDBGCLifeTime = sanitizeBoundedASCII(gcLife.String, 64)
		}
		if coords.TiDBStartTSO != "" {
			coords.TiDBRecoveryHint = sanitizeBoundedText(
				fmt.Sprintf("SET @@tidb_snapshot = '%s'; -- AS OF TIMESTAMP '%s' on %s.%s", coords.TiDBStartTSO, coords.TiDBStartTimeUTC, databaseName, tableName),
				512,
			)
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

	// Capture flavor-aware pre-execution GTID.
	coords.PreMySQLGTID = queryMySQLGTID(ctx, conn, ident)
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

	if gtid := queryMySQLGTID(cCtx, conn, ident); gtid != "" {
		out.MySQLGTID = gtid
	}
	if file, pos := queryMySQLBinlogPos(cCtx, conn, ident); file != "" {
		out.BinlogFile = file
		out.BinlogPos = pos
	}
	return out
}

func queryMySQLGTID(ctx context.Context, conn *sql.Conn, ident ServerIdentity) string {
	var queries []string
	if ident.IsMariaDB {
		queries = []string{`SELECT @@global.gtid_current_pos`, `SELECT @@global.gtid_binlog_pos`}
	} else {
		queries = []string{`SELECT @@global.gtid_executed`}
	}
	for _, q := range queries {
		var val sql.NullString
		if err := conn.QueryRowContext(ctx, q).Scan(&val); err == nil && val.Valid && strings.TrimSpace(val.String) != "" {
			return sanitizeBoundedASCII(val.String, 512)
		}
	}
	return ""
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

// probeMySQLReplicaLag inspects best-effort replication / MGR lag on MySQL,
// Percona, MariaDB, or TiDB. Standalone primaries with zero replicas report
// (0, false, nil) so lagCheckMode="auto" proceeds immediately while
// lagCheckMode="required" holds/fails closed.
func probeMySQLReplicaLag(ctx context.Context, conn *sql.Conn, ident ServerIdentity) (lagMs int64, hasReplica bool, err error) {
	if ident.IsTiDB {
		return 0, false, nil
	}
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// 1. Check MySQL Group Replication (MGR) applier queue / lag if active.
	if !ident.IsMariaDB {
		var memberCount int
		var maxQueue int64
		if qErr := conn.QueryRowContext(pCtx, `
			SELECT COUNT(*), COALESCE(MAX(COUNT_TRANSACTIONS_IN_QUEUE), 0)
			FROM performance_schema.replication_group_member_stats
		`).Scan(&memberCount, &maxQueue); qErr == nil && memberCount > 1 {
			// Approximate ms heuristic when MGR queue is non-zero; 0 queue = 0ms lag.
			return maxQueue * 10, true, nil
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
								return sec * 1000, true, nil
							}
						}
					}
				}
			}
		}
		_ = rows.Close()
	}

	// 3. Check connected downstream replicas on primary via SHOW REPLICAS / SHOW SLAVE HOSTS.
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
			// Connected replicas exist; if semi-sync or heartbeat lag isn't directly
			// visible on primary, report 0ms observable lag with hasReplica=true.
			return 0, true, nil
		}
		break
	}

	return 0, false, nil
}

// probePGReplicaLag inspects streaming standby replay lag from pg_stat_replication.
func probePGReplicaLag(ctx context.Context, conn *pgx.Conn) (lagMs int64, hasReplica bool, err error) {
	pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var count int64
	var maxLagMs int64
	err = conn.QueryRow(pCtx, `
		SELECT COUNT(*),
		       COALESCE(MAX(EXTRACT(EPOCH FROM COALESCE(replay_lag, write_lag, flush_lag, INTERVAL '0')) * 1000)::bigint, 0)
		FROM pg_catalog.pg_stat_replication
		WHERE state = 'streaming'
	`).Scan(&count, &maxLagMs)
	if err != nil {
		return 0, false, err
	}
	if count == 0 {
		return 0, false, nil
	}
	if maxLagMs < 0 {
		maxLagMs = 0
	}
	return maxLagMs, true, nil
}
