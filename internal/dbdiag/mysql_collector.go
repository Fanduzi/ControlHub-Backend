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

	var (
		grantLines []string
		grantsErr  error
	)
	if policy.IsProduction {
		grantLines, err = enforceMySQLProductionLeastPrivilege(ctx, db, policy)
		if err != nil {
			return OverviewResult{}, err
		}
	} else {
		grantLines, grantsErr = fetchMySQLGrants(ctx, db)
		if ctx.Err() != nil || (grantsErr != nil && isMySQLTransportOrTimeoutError(grantsErr)) {
			return OverviewResult{}, ErrTargetUnreachable
		}
	}
	hasProcess := grantsErr == nil && HasProcessPrivilege(grantLines)

	locks, sessionsCap, lockTransportErr := CollectMySQLLocks(ctx, db, info, hasProcess, grantsErr)
	if lockTransportErr != nil || ctx.Err() != nil {
		return OverviewResult{}, ErrTargetUnreachable
	}
	if len(locks.Sessions) > 0 {
		if enrichErr := enrichMySQLActiveStatementEvents(ctx, db, &locks); enrichErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(enrichErr)) {
			return OverviewResult{}, ErrTargetUnreachable
		}
		// Any session whose performance_schema thread identity could not be
		// observed cannot be safely verified before signaling; mark it
		// non-actionable so operators are never given unverifiable handles.
		for i := range locks.Sessions {
			if locks.Sessions[i].ThreadID == nil || *locks.Sessions[i].ThreadID == 0 {
				locks.Sessions[i].Actionable = false
			}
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

// enrichMySQLActiveStatementEvents attaches (ThreadID, EventID) from
// performance_schema.threads + events_statements_current strictly filtered to
// the exact sampled PROCESSLIST_IDs (never an unordered LIMIT scan that could
// miss sampled sessions on busy servers, and strictly omitting SQL_TEXT /
// DIGEST_TEXT). Sleeping sessions never receive an active EventID.
func enrichMySQLActiveStatementEvents(ctx context.Context, db *sql.DB, locks *model.DBDiagLockSummary) error {
	if locks == nil || len(locks.Sessions) == 0 {
		return nil
	}
	pids := make([]any, 0, len(locks.Sessions))
	placeholders := make([]string, 0, len(locks.Sessions))
	seen := make(map[uint64]struct{}, len(locks.Sessions))
	for _, s := range locks.Sessions {
		pid, err := strconv.ParseUint(strings.TrimSpace(s.SessionID), 10, 64)
		if err != nil || pid == 0 {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		pids = append(pids, pid)
		placeholders = append(placeholders, "?")
	}
	if len(pids) == 0 {
		return nil
	}

	query := `
		SELECT t.PROCESSLIST_ID, t.THREAD_ID, esc.EVENT_ID
		FROM performance_schema.threads t
		LEFT JOIN performance_schema.events_statements_current esc
		  ON esc.THREAD_ID = t.THREAD_ID AND esc.END_EVENT_ID IS NULL
		WHERE t.PROCESSLIST_ID IN (` + strings.Join(placeholders, ",") + `)
	`
	rows, err := db.QueryContext(ctx, query, pids...)
	if err != nil {
		return err
	}
	defer rows.Close()

	type threadEvent struct {
		threadID uint64
		eventID  *uint64
	}
	byPID := make(map[string]threadEvent, len(pids))
	for rows.Next() {
		var (
			pid, tid uint64
			evID     sql.Null[uint64]
		)
		if scanErr := rows.Scan(&pid, &tid, &evID); scanErr != nil {
			return scanErr
		}
		te := threadEvent{threadID: tid}
		if evID.Valid && evID.V > 0 {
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
			if !strings.EqualFold(strings.TrimSpace(locks.Sessions[i].Command), "sleep") {
				locks.Sessions[i].EventID = te.eventID
			} else {
				locks.Sessions[i].EventID = nil
			}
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
