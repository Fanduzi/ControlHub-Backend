package dbdiag

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// ProbeCredential opens one short-lived read-only connection using rawDSN,
// detects server flavor/version, inspects least-privilege grants, and probes
// per-panel diagnostic capabilities.
func (c *MySQLCollector) ProbeCredential(
	ctx context.Context,
	rawDSN string,
	credKind string,
	policy DSNPolicy,
) (ProbeResult, error) {
	db, err := c.openDB(ctx, rawDSN, policy, nil)
	if err != nil {
		return ProbeResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	res, err := ProbeMySQLCapabilities(ctx, db, info, credKind)
	if err != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	if ctx.Err() != nil {
		return ProbeResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction && res.Overprivileged {
		return res, ErrCredentialOverprivileged
	}
	return res, nil
}

// CollectOverview opens one short-lived host/port-pinned read-only connection
// and gathers safe-by-construction sessions/locks, replication/Galera,
// deadlocks, and slow digests.
func (c *MySQLCollector) CollectOverview(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	thresholds model.DBDiagThresholds,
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
	if info.Flavor == model.DBDiagFlavorTiDB {
		return OverviewResult{}, ErrUnsupportedEngine
	}

	grantLines, grantsErr := fetchMySQLGrants(ctx, db)
	if ctx.Err() != nil || (grantsErr != nil && isMySQLTransportOrTimeoutError(grantsErr)) {
		return OverviewResult{}, ErrTargetUnreachable
	}
	hasProcess := grantsErr == nil && HasProcessPrivilege(grantLines)

	locks, sessionsCap, lockTransportErr := CollectMySQLLocks(ctx, db, info, hasProcess, grantsErr)
	if lockTransportErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	if info.SupportsDataLocks() && locks.Status == model.DBDiagCapAvailable && len(locks.Sessions) > 0 {
		if enrichErr := enrichMySQL8ActiveStatementEvents(ctx, db, &locks); enrichErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(enrichErr)) {
			return OverviewResult{}, ErrTargetUnreachable
		}
	}
	replication, galeraCap, repTransportErr := CollectMySQLReplication(ctx, db, info)
	if repTransportErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	deadlocks, dlTransportErr := CollectMySQLDeadlocks(ctx, db, info)
	if dlTransportErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	slowDigests, sdTransportErr := CollectMySQLSlowDigests(ctx, db)
	if sdTransportErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}

	caps := model.DBDiagCapabilities{
		Sessions:    sessionsCap,
		Locks:       locks.Status,
		Replication: replication.Status,
		Deadlocks:   deadlocks.Status,
		SlowDigests: slowDigests.Status,
		Galera:      galeraCap,
	}

	status := EvaluateOverviewStatus(locks, replication, deadlocks, thresholds)
	return OverviewResult{
		Server:       info,
		Status:       status,
		CapturedAt:   now,
		Capabilities: caps,
		Locks:        locks,
		Replication:  replication,
		Deadlocks:    deadlocks,
		SlowDigests:  slowDigests,
	}, nil
}

// EvaluateOverviewStatus computes healthy|warning|critical strictly from
// observed non-nil metrics and explicit channel failures without collapsing
// nil/unknown metrics into 0.
func EvaluateOverviewStatus(
	locks model.DBDiagLockSummary,
	replication model.DBDiagReplicationSummary,
	deadlocks model.DBDiagDeadlocksSummary,
	thresholds model.DBDiagThresholds,
) string {
	return EvaluateOverviewStatusFull(locks, replication, deadlocks, nil, nil, thresholds)
}

// EvaluateOverviewStatusFull extends EvaluateOverviewStatus with Wave 2
// PostgreSQL slot/XID headroom, TiCDC state/lag, and BinlogServer backup health.
func EvaluateOverviewStatusFull(
	locks model.DBDiagLockSummary,
	replication model.DBDiagReplicationSummary,
	deadlocks model.DBDiagDeadlocksSummary,
	pgBloat *model.DBDiagPGBloatXIDSummary,
	binlogBackup *model.DBDiagBinlogBackup,
	thresholds model.DBDiagThresholds,
) string {
	status := model.DBDiagStatusHealthy
	promote := func(next string) {
		if next == model.DBDiagStatusCritical {
			status = model.DBDiagStatusCritical
		} else if next == model.DBDiagStatusWarning && status == model.DBDiagStatusHealthy {
			status = model.DBDiagStatusWarning
		}
	}

	if locks.BlockedSessions != nil {
		if thresholds.BlockedSessionsCritical > 0 && *locks.BlockedSessions >= thresholds.BlockedSessionsCritical {
			promote(model.DBDiagStatusCritical)
		} else if thresholds.BlockedSessionsWarning > 0 && *locks.BlockedSessions >= thresholds.BlockedSessionsWarning {
			promote(model.DBDiagStatusWarning)
		}
	}
	if locks.MaxLockWaitMs != nil {
		if thresholds.LockWaitCriticalMs > 0 && *locks.MaxLockWaitMs >= thresholds.LockWaitCriticalMs {
			promote(model.DBDiagStatusCritical)
		} else if thresholds.LockWaitWarningMs > 0 && *locks.MaxLockWaitMs >= thresholds.LockWaitWarningMs {
			promote(model.DBDiagStatusWarning)
		}
	}
	if locks.MaxTrxAgeSec != nil {
		if thresholds.TrxAgeCriticalSec > 0 && *locks.MaxTrxAgeSec >= thresholds.TrxAgeCriticalSec {
			promote(model.DBDiagStatusCritical)
		} else if thresholds.TrxAgeWarningSec > 0 && *locks.MaxTrxAgeSec >= thresholds.TrxAgeWarningSec {
			promote(model.DBDiagStatusWarning)
		}
	}

	for _, ch := range replication.Channels {
		if ch.State == "error" || ch.State == "stopped" {
			promote(model.DBDiagStatusCritical)
		}
	}
	if replication.PGInactiveSlotCount != nil && *replication.PGInactiveSlotCount > 0 {
		promote(model.DBDiagStatusWarning)
		for _, sl := range replication.PGSlots {
			if !sl.Active && (sl.WalStatus == "lost" || sl.WalStatus == "unreserved") {
				promote(model.DBDiagStatusCritical)
			}
		}
	}
	if replication.TiCDC != nil && replication.TiCDC.Status == model.DBDiagExtStatusAvailable {
		for _, cf := range replication.TiCDC.Changefeeds {
			if cf.State == "failed" || cf.State == "stopped" {
				promote(model.DBDiagStatusCritical)
			} else if cf.State == "warning" {
				promote(model.DBDiagStatusWarning)
			}
		}
	}
	if replication.MaxLagMs != nil {
		if thresholds.ReplicationLagCriticalMs > 0 && *replication.MaxLagMs >= thresholds.ReplicationLagCriticalMs {
			promote(model.DBDiagStatusCritical)
		} else if thresholds.ReplicationLagWarningMs > 0 && *replication.MaxLagMs >= thresholds.ReplicationLagWarningMs {
			promote(model.DBDiagStatusWarning)
		}
	}
	if deadlocks.Delta != nil {
		if thresholds.DeadlockDeltaCritical > 0 && *deadlocks.Delta >= thresholds.DeadlockDeltaCritical {
			promote(model.DBDiagStatusCritical)
		} else if thresholds.DeadlockDeltaWarning > 0 && *deadlocks.Delta >= thresholds.DeadlockDeltaWarning {
			promote(model.DBDiagStatusWarning)
		}
	}
	if pgBloat != nil && pgBloat.Status == model.DBDiagCapAvailable {
		if pgBloat.MaxXIDWraparoundPct != nil {
			if *pgBloat.MaxXIDWraparoundPct >= 75 {
				promote(model.DBDiagStatusCritical)
			} else if *pgBloat.MaxXIDWraparoundPct >= 50 {
				promote(model.DBDiagStatusWarning)
			}
		}
		if pgBloat.MaxXIDFreezeRatioPct != nil {
			if *pgBloat.MaxXIDFreezeRatioPct >= 95 {
				promote(model.DBDiagStatusCritical)
			} else if *pgBloat.MaxXIDFreezeRatioPct >= 80 {
				promote(model.DBDiagStatusWarning)
			}
		}
	}
	if binlogBackup != nil && binlogBackup.Status == model.DBDiagExtStatusAvailable {
		if binlogBackup.TaskState == "failed" || binlogBackup.TaskState == "stopped" || binlogBackup.CriticalFindingsCount > 0 {
			promote(model.DBDiagStatusCritical)
		} else if binlogBackup.OpenFindingsCount > 0 || binlogBackup.UploadFailureCount > 0 {
			promote(model.DBDiagStatusWarning)
		}
	}

	return status
}

// enrichMySQL8ActiveStatementEvents attaches (ThreadID, EventID) from
// performance_schema.threads + events_statements_current (strictly omitting
// SQL_TEXT/DIGEST_TEXT) so governed mysql_kill_query can verify the exact
// active statement instance before issuing KILL QUERY.
func enrichMySQL8ActiveStatementEvents(ctx context.Context, db *sql.DB, locks *model.DBDiagLockSummary) error {
	rows, err := db.QueryContext(ctx, `
		SELECT t.PROCESSLIST_ID, t.THREAD_ID, esc.EVENT_ID
		FROM performance_schema.threads t
		LEFT JOIN performance_schema.events_statements_current esc
		  ON esc.THREAD_ID = t.THREAD_ID AND esc.END_EVENT_ID IS NULL
		WHERE t.PROCESSLIST_ID IS NOT NULL
		  AND t.PROCESSLIST_ID <> CONNECTION_ID()
		LIMIT ?
	`, maxSessionRows*2)
	if err != nil {
		return err
	}
	defer rows.Close()

	type threadEvent struct {
		threadID uint64
		eventID  *uint64
	}
	byPID := make(map[string]threadEvent, len(locks.Sessions))
	for rows.Next() {
		var (
			pid, tid uint64
			evID     sql.Null[uint64]
		)
		if scanErr := rows.Scan(&pid, &tid, &evID); scanErr != nil {
			return scanErr
		}
		te := threadEvent{threadID: tid}
		if evID.Valid {
			v := evID.V
			te.eventID = &v
		}
		byPID[strconv.FormatUint(pid, 10)] = te
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range locks.Sessions {
		if te, ok := byPID[locks.Sessions[i].SessionID]; ok {
			tCopy := te.threadID
			locks.Sessions[i].ThreadID = &tCopy
			locks.Sessions[i].EventID = te.eventID
		}
	}
	return nil
}

func isMySQLTransportOrTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if errors.Is(err, mysqldriver.ErrInvalidConn) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func isMySQLAccessDenied(err error) bool {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return false
	}
	switch me.Number {
	case 1044, 1045, 1142, 1143, 1227, 1370:
		return true
	default:
		return false
	}
}

func isMySQLSyntaxError(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1064
}

func isMySQLTableOrSyntaxUnsupported(err error) bool {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return false
	}
	switch me.Number {
	case 1064, 1109, 1146, 1193, 1235, 3167:
		return true
	default:
		return false
	}
}

func sanitizeMySQLDriverError(err error) string {
	if err == nil {
		return ""
	}
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1045:
			return "authentication failed"
		case 1044, 1142, 1227:
			return "privilege denied"
		case 1040:
			return "too many connections"
		default:
			return "mysql error"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "connection timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "request canceled"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "ssrf"):
		return "target blocked by SSRF policy"
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate"):
		return "TLS verification failed"
	case strings.Contains(lower, "refused"):
		return "connection refused"
	case strings.Contains(lower, "timeout"):
		return "connection timed out"
	default:
		return "connection failed"
	}
}
