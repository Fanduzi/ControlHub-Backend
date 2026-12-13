package sqlexec

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

var tidbExecKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// TiDBDDLJob represents one row read from information_schema.DDL_JOBS.
type TiDBDDLJob struct {
	JobID     int64
	DBName    string
	TableName string
	JobType   string
	State     string
	RowCount  int64
	StartTime time.Time
	Query     string
}

// TiDBJobCorrelation holds the strict correlation result for matching a live
// TiDB DDL job to the current execution.
type TiDBJobCorrelation struct {
	Unambiguous bool
	Ambiguous   bool
	JobID       int64
	State       string
	RowCount    int64
	MatchCount  int
	Reason      string
}

// BuildTiDBMarkedDDL embeds a unique non-secret execution marker comment
// (/* ch_exec:<executionKey> */) in the submitted TiDB DDL statement so
// information_schema.DDL_JOBS correlation is strictly marker-verified.
func BuildTiDBMarkedDDL(renderedSQL, executionKey string) (markedSQL, marker string, err error) {
	key := strings.TrimSpace(executionKey)
	if !tidbExecKeyRE.MatchString(key) {
		return "", "", fmt.Errorf("invalid execution key %q for TiDB DDL marker", executionKey)
	}
	sqlTrim := strings.TrimSpace(renderedSQL)
	if sqlTrim == "" {
		return "", "", fmt.Errorf("empty rendered TiDB DDL statement")
	}
	marker = "ch_exec:" + key
	markedSQL = fmt.Sprintf("/* %s */ %s", marker, sqlTrim)
	return markedSQL, marker, nil
}

// ParseTiDBExternalJobRef extracts the positive TiDB DDL JOB_ID from an
// external_job_ref formatted as "tidb:ddl_job:<id>".
func ParseTiDBExternalJobRef(ref string) (int64, bool) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return 0, false
	}
	if strings.HasPrefix(s, "tidb:ddl_job:") {
		s = strings.TrimPrefix(s, "tidb:ddl_job:")
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func isTiDBActiveJobState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "queueing", "running", "synced", "cancelling", "pausing", "paused":
		return true
	default:
		return false
	}
}

func isTiDBTerminalDoneState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "synced":
		return true
	default:
		return false
	}
}

func isTiDBTerminalCancelledState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "cancelled", "rollback done":
		return true
	default:
		return false
	}
}

// CorrelateTiDBDDLJob strictly correlates an active information_schema.DDL_JOBS
// row to the current execution by active STATE, exact (DBName, TableName), AND
// exact marker substring "ch_exec:<executionKey>". Completed or untagged rows
// are NEVER matched so ADMIN PAUSE/RESUME/CANCEL/ALTER DDL JOBS is never issued
// against the wrong job.
func CorrelateTiDBDDLJob(
	jobs []TiDBDDLJob,
	databaseName, tableName, executionKey string,
) TiDBJobCorrelation {
	key := strings.TrimSpace(executionKey)
	if !tidbExecKeyRE.MatchString(key) {
		return TiDBJobCorrelation{Reason: "missing valid execution key for TiDB DDL marker correlation"}
	}
	marker := "ch_exec:" + key

	var matches []TiDBDDLJob
	for _, j := range jobs {
		if j.JobID <= 0 || !isTiDBActiveJobState(j.State) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(j.DBName), strings.TrimSpace(databaseName)) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(j.TableName), strings.TrimSpace(tableName)) {
			continue
		}
		if !strings.Contains(j.Query, marker) {
			continue
		}
		matches = append(matches, j)
	}
	if len(matches) == 0 {
		return TiDBJobCorrelation{MatchCount: 0, Reason: "no active marker-verified TiDB DDL job found in information_schema.DDL_JOBS"}
	}
	if len(matches) > 1 {
		return TiDBJobCorrelation{
			Ambiguous:  true,
			MatchCount: len(matches),
			Reason:     fmt.Sprintf("ambiguous TiDB DDL_JOBS correlation (%d active marker matches on %s.%s)", len(matches), databaseName, tableName),
		}
	}
	m := matches[0]
	return TiDBJobCorrelation{
		Unambiguous: true,
		JobID:       m.JobID,
		State:       m.State,
		RowCount:    m.RowCount,
		MatchCount:  1,
	}
}

// HasTiDBAdminDDLPrivilege structurally parses SHOW GRANTS lines and returns
// true ONLY when a global (*.*) grant confers ALL PRIVILEGES, ALL, SUPER,
// RESTRICTED_DDL_ADMIN, or DDL_ADMIN (ignoring database names or usernames
// containing those substrings).
func HasTiDBAdminDDLPrivilege(grants []string) bool {
	for _, line := range grants {
		s := strings.TrimSpace(line)
		upper := strings.ToUpper(s)
		if !strings.HasPrefix(upper, "GRANT ") {
			continue
		}
		onIdx := strings.Index(upper, " ON ")
		if onIdx < 0 {
			continue
		}
		privPart := upper[len("GRANT "):onIdx]
		rest := upper[onIdx+4:]
		toIdx := strings.Index(rest, " TO ")
		if toIdx < 0 {
			continue
		}
		target := strings.TrimSpace(rest[:toIdx])
		target = strings.ReplaceAll(target, "`", "")
		if target != "*.*" {
			continue
		}
		for _, tok := range strings.Split(privPart, ",") {
			priv := strings.TrimSpace(strings.ReplaceAll(tok, "`", ""))
			switch priv {
			case "ALL PRIVILEGES", "ALL", "SUPER", "RESTRICTED_DDL_ADMIN", "DDL_ADMIN":
				return true
			}
		}
	}
	return false
}

// CheckTiDBAdminDDLGate enforces ALL 3 mandatory gates before issuing any
// TiDB ADMIN PAUSE/RESUME/CANCEL/ALTER DDL JOBS statement:
//
//	(a) Live TiDB version gate:
//	    - pause / resume / cancel: TiDB >= 7.5.0
//	    - throttle_update (ADMIN ALTER DDL JOBS): TiDB >= 8.5.0 (or >= 8.5.5 for DXF ADD INDEX)
//	(b) Structurally verified global credential privilege from SHOW GRANTS
//	(c) Exact unambiguous active marker-verified JOB_ID correlation.
func CheckTiDBAdminDDLGate(
	ident ServerIdentity,
	action string,
	isDXFAddIndex bool,
	hasAdminPrivilege bool,
	corr TiDBJobCorrelation,
) (allowed bool, refusalReason string) {
	if !ident.IsTiDB {
		return false, "target server is not TiDB"
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case model.SQLExecSignalPause, model.SQLExecSignalResume, model.SQLExecSignalCancel:
		if !ident.AtLeast(7, 5, 0) {
			return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN %s DDL JOBS (requires >= 7.5.0)", ident.Major, ident.Minor, ident.Patch, strings.ToUpper(action))
		}
	case model.SQLExecSignalThrottleUpdate:
		if isDXFAddIndex {
			if !ident.AtLeast(8, 5, 5) {
				return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN ALTER DDL JOBS on DXF ADD INDEX (requires >= 8.5.5)", ident.Major, ident.Minor, ident.Patch)
			}
		} else if !ident.AtLeast(8, 5, 0) {
			return false, fmt.Sprintf("TiDB %d.%d.%d does not support ADMIN ALTER DDL JOBS (requires >= 8.5.0)", ident.Major, ident.Minor, ident.Patch)
		}
	default:
		return false, fmt.Sprintf("unsupported TiDB ADMIN DDL action %q", action)
	}

	if !hasAdminPrivilege {
		return false, "execution credential lacks verified global TiDB DDL admin privilege"
	}
	if !corr.Unambiguous || corr.Ambiguous || corr.JobID <= 0 {
		if corr.Reason != "" {
			return false, corr.Reason
		}
		return false, "TiDB DDL JOB_ID correlation is not unambiguous"
	}
	return true, ""
}

func queryTiDBActiveDDLJobs(ctx context.Context, db *sql.DB, databaseName, tableName string) ([]TiDBDDLJob, error) {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(qCtx, `
		SELECT JOB_ID, DB_NAME, TABLE_NAME, JOB_TYPE, STATE, ROW_COUNT, START_TIME, QUERY
		FROM information_schema.DDL_JOBS
		WHERE LOWER(DB_NAME) = LOWER(?) AND LOWER(TABLE_NAME) = LOWER(?)
		  AND LOWER(STATE) IN ('queueing','running','synced','cancelling','pausing','paused')
		ORDER BY JOB_ID DESC
	`, databaseName, tableName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TiDBDDLJob
	for rows.Next() {
		var (
			j         TiDBDDLJob
			startTime sql.NullTime
			queryStr  sql.NullString
		)
		if err := rows.Scan(&j.JobID, &j.DBName, &j.TableName, &j.JobType, &j.State, &j.RowCount, &startTime, &queryStr); err != nil {
			return nil, err
		}
		if startTime.Valid {
			j.StartTime = startTime.Time.UTC()
		}
		j.Query = queryStr.String
		out = append(out, j)
	}
	return out, rows.Err()
}

func queryTiDBDDLJobByID(ctx context.Context, db *sql.DB, jobID int64) (*TiDBDDLJob, error) {
	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var (
		j         TiDBDDLJob
		startTime sql.NullTime
		queryStr  sql.NullString
	)
	err := db.QueryRowContext(qCtx, `
		SELECT JOB_ID, DB_NAME, TABLE_NAME, JOB_TYPE, STATE, ROW_COUNT, START_TIME, QUERY
		FROM information_schema.DDL_JOBS
		WHERE JOB_ID = ?
		LIMIT 1
	`, jobID).Scan(&j.JobID, &j.DBName, &j.TableName, &j.JobType, &j.State, &j.RowCount, &startTime, &queryStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if startTime.Valid {
		j.StartTime = startTime.Time.UTC()
	}
	j.Query = queryStr.String
	return &j, nil
}

func buildTiDBAdminDDLCommand(action string, jobID int64, batchSize *uint32) string {
	if jobID <= 0 {
		return ""
	}
	switch action {
	case model.SQLExecSignalPause:
		return fmt.Sprintf("ADMIN PAUSE DDL JOBS %d", jobID)
	case model.SQLExecSignalResume:
		return fmt.Sprintf("ADMIN RESUME DDL JOBS %d", jobID)
	case model.SQLExecSignalCancel:
		return fmt.Sprintf("ADMIN CANCEL DDL JOBS %d", jobID)
	case model.SQLExecSignalThrottleUpdate:
		if batchSize != nil && *batchSize >= model.MinSQLExecBatchSize && *batchSize <= model.MaxSQLExecBatchSize {
			return fmt.Sprintf("ADMIN ALTER DDL JOBS %d BATCH_SIZE = %d", jobID, *batchSize)
		}
		return ""
	default:
		return ""
	}
}
