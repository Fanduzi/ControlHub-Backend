package dbdiag

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// CollectMySQLReplication collects replication channel status (MySQL 5.7 /
// 8.0 / 8.4, Percona, MariaDB multi-source), optional Group Replication member
// state (8.x and 5.7 projections), and optional Galera wsrep status variables
// independently of asynchronous channel availability.
//
// It selects SHOW REPLICA STATUS vs SHOW SLAVE STATUS vs SHOW ALL REPLICAS
// STATUS strictly by detected ServerInfo and NEVER retries an access-denied
// error (1227) as legacy syntax.
func CollectMySQLReplication(ctx context.Context, db *sql.DB, info ServerInfo) (model.DBDiagReplicationSummary, string, error) {
	out := model.DBDiagReplicationSummary{
		Status:       model.DBDiagCapUnknown,
		Role:         model.DBDiagRoleUnknown,
		Channels:     []model.DBDiagReplicaChannel{},
		GroupMembers: []model.DBDiagGroupReplicationMember{},
	}
	galeraCap := model.DBDiagCapUnsupported

	stmt := selectReplicationStatusSQL(info)
	channels, err := queryReplicationChannels(ctx, db, stmt)
	if err != nil {
		// Only fallback syntax for MariaDB multi-source if 1064 syntax error (NEVER 1227 auth error!).
		if info.Flavor == model.DBDiagFlavorMariaDB && stmt == "SHOW ALL REPLICAS STATUS" && isMySQLSyntaxError(err) {
			channels, err = queryReplicationChannels(ctx, db, "SHOW ALL SLAVES STATUS")
		}
	}
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, galeraCap, err
		}
		if isMySQLAccessDenied(err) {
			out.Status = model.DBDiagCapDenied
		} else if isMySQLTableOrSyntaxUnsupported(err) {
			out.Status = model.DBDiagCapUnsupported
		}
	} else {
		out.Status = model.DBDiagCapAvailable
		out.Channels = channels
		var maxLag *int64
		for _, ch := range channels {
			if ch.LagMs != nil {
				if maxLag == nil || *ch.LagMs > *maxLag {
					v := *ch.LagMs
					maxLag = &v
				}
			}
		}
		out.MaxLagMs = maxLag
	}

	if info.SupportsDataLocks() {
		grMembers, grErr := queryGroupReplicationMembers8x(ctx, db)
		if grErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(grErr) {
				return out, galeraCap, grErr
			}
		} else if len(grMembers) > 0 {
			out.GroupMembers = grMembers
		}
	} else if info.SupportsGroupReplication57() {
		grMembers, grErr := queryGroupReplicationMembers57(ctx, db)
		if grErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(grErr) {
				return out, galeraCap, grErr
			}
		} else if len(grMembers) > 0 {
			out.GroupMembers = grMembers
		}
	}

	// Collect Galera wsrep status independently of asynchronous channel status
	// so Galera-only nodes never appear standalone or unsupported.
	if info.GaleraActive {
		galera, gErr := queryGaleraStatus(ctx, db)
		if gErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(gErr) {
				return out, model.DBDiagCapUnknown, gErr
			}
			if isMySQLAccessDenied(gErr) {
				galeraCap = model.DBDiagCapDenied
			} else if isMySQLTableOrSyntaxUnsupported(gErr) {
				galeraCap = model.DBDiagCapUnsupported
			} else {
				galeraCap = model.DBDiagCapUnknown
			}
		} else {
			galeraCap = model.DBDiagCapAvailable
			out.Galera = &galera
		}
	}

	switch {
	case out.Galera != nil && out.Galera.Active:
		out.Role = model.DBDiagRoleGalera
		if out.Status == model.DBDiagCapUnsupported {
			out.Status = model.DBDiagCapAvailable
		}
	case len(out.GroupMembers) > 0:
		out.Role = model.DBDiagRoleGroupReplication
	case len(out.Channels) > 0:
		out.Role = model.DBDiagRoleReplica
	case out.Status == model.DBDiagCapAvailable:
		out.Role = model.DBDiagRoleStandalone
	default:
		out.Role = model.DBDiagRoleUnknown
	}
	return out, galeraCap, nil
}

func selectReplicationStatusSQL(info ServerInfo) string {
	switch {
	case info.SupportsShowAllReplicasStatus():
		return "SHOW ALL REPLICAS STATUS"
	case info.Flavor == model.DBDiagFlavorMariaDB:
		return "SHOW ALL SLAVES STATUS"
	case info.SupportsReplicaStatusSyntax():
		return "SHOW REPLICA STATUS"
	default:
		return "SHOW SLAVE STATUS"
	}
}

func queryReplicationChannels(ctx context.Context, db *sql.DB, stmt string) ([]model.DBDiagReplicaChannel, error) {
	rows, err := db.QueryContext(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	colIndex := make(map[string]int, len(cols))
	for i, c := range cols {
		colIndex[strings.ToLower(strings.TrimSpace(c))] = i
	}

	channels := make([]model.DBDiagReplicaChannel, 0)
	for rows.Next() {
		rawVals := make([]sql.RawBytes, len(cols))
		scanArgs := make([]any, len(cols))
		for i := range rawVals {
			scanArgs[i] = &rawVals[i]
		}
		if scanErr := rows.Scan(scanArgs...); scanErr != nil {
			return nil, scanErr
		}
		channels = append(channels, mapReplicationChannelRow(colIndex, rawVals))
	}
	return channels, rows.Err()
}

// mapReplicationChannelRow maps dynamic SHOW REPLICA/SLAVE STATUS columns by
// name, strictly preserving NULL/unknown lag instead of collapsing to 0ms and
// never exposing raw SQL error text.
func mapReplicationChannelRow(colIndex map[string]int, rawVals []sql.RawBytes) model.DBDiagReplicaChannel {
	getStr := func(keys ...string) (string, bool) {
		for _, k := range keys {
			if idx, ok := colIndex[k]; ok {
				if rawVals[idx] == nil {
					return "", false
				}
				return string(rawVals[idx]), true
			}
		}
		return "", false
	}

	channelName, _ := getStr("channel_name", "connection_name")
	sourceHost, _ := getStr("source_host", "master_host")
	var sourcePort *int
	if portRaw, ok := getStr("source_port", "master_port"); ok {
		if p, err := strconv.Atoi(strings.TrimSpace(portRaw)); err == nil && p > 0 {
			sourcePort = &p
		}
	}

	ioRaw, _ := getStr("replica_io_running", "slave_io_running")
	sqlRaw, _ := getStr("replica_sql_running", "slave_sql_running")
	ioRunning := normalizeReplicaThreadState(ioRaw)
	sqlRunning := normalizeReplicaThreadState(sqlRaw)

	lastIOErrno := 0
	if raw, ok := getStr("last_io_errno"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			lastIOErrno = n
		}
	}
	lastSQLErrno := 0
	if raw, ok := getStr("last_sql_errno"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			lastSQLErrno = n
		}
	}

	var lagMs *int64
	if ioRunning == "yes" && sqlRunning == "yes" {
		if secRaw, ok := getStr("seconds_behind_source", "seconds_behind_master"); ok {
			trimmed := strings.TrimSpace(secRaw)
			if trimmed != "" && !strings.EqualFold(trimmed, "null") {
				if sec, err := strconv.ParseInt(trimmed, 10, 64); err == nil && sec >= 0 {
					ms := sec * 1000
					lagMs = &ms
				}
			}
		}
	}

	state := "unknown"
	switch {
	case lastIOErrno != 0 || lastSQLErrno != 0:
		state = "error"
	case ioRunning == "no" || sqlRunning == "no":
		state = "stopped"
	case ioRunning == "yes" && sqlRunning == "yes":
		if lagMs == nil {
			state = "unknown"
		} else if *lagMs > 0 {
			state = "lagging"
		} else {
			state = "healthy"
		}
	}

	return model.DBDiagReplicaChannel{
		ChannelName:  sanitizeBoundedText(channelName, 64),
		SourceHost:   sanitizeBoundedText(sourceHost, maxSanitizedFieldLength),
		SourcePort:   sourcePort,
		IORunning:    ioRunning,
		SQLRunning:   sqlRunning,
		LagMs:        lagMs,
		LastIOErrno:  lastIOErrno,
		LastSQLErrno: lastSQLErrno,
		State:        state,
	}
}

func normalizeReplicaThreadState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "yes":
		return "yes"
	case "no":
		return "no"
	case "connecting":
		return "connecting"
	default:
		return "unknown"
	}
}

func queryGroupReplicationMembers8x(ctx context.Context, db *sql.DB) ([]model.DBDiagGroupReplicationMember, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(m.MEMBER_HOST, ''), COALESCE(m.MEMBER_PORT, 0),
		       COALESCE(m.MEMBER_ROLE, ''), COALESCE(m.MEMBER_STATE, ''),
		       s.COUNT_TRANSACTIONS_IN_QUEUE, s.COUNT_TRANSACTIONS_REMOTE_APPLIED
		FROM performance_schema.replication_group_members m
		LEFT JOIN performance_schema.replication_group_member_stats s
		  ON s.MEMBER_ID = m.MEMBER_ID AND s.CHANNEL_NAME = m.CHANNEL_NAME
		ORDER BY m.MEMBER_HOST ASC, m.MEMBER_PORT ASC
		LIMIT 32
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.DBDiagGroupReplicationMember, 0)
	for rows.Next() {
		var m model.DBDiagGroupReplicationMember
		var txQueue, txRemoteApplied sql.NullInt64
		if scanErr := rows.Scan(&m.MemberHost, &m.MemberPort, &m.MemberRole, &m.MemberState, &txQueue, &txRemoteApplied); scanErr != nil {
			return nil, scanErr
		}
		m.MemberHost = sanitizeBoundedText(m.MemberHost, maxSanitizedFieldLength)
		m.MemberRole = sanitizeBoundedText(m.MemberRole, 32)
		m.MemberState = sanitizeBoundedText(m.MemberState, 32)
		if txQueue.Valid && txQueue.Int64 >= 0 {
			v := uint64(txQueue.Int64)
			m.TxInQueue = &v
		}
		if txRemoteApplied.Valid && txRemoteApplied.Int64 >= 0 {
			v := uint64(txRemoteApplied.Int64)
			m.TxRemoteApplied = &v
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// queryGroupReplicationMembers57 uses the MySQL 5.7 Group Replication
// projection, which omits MEMBER_ROLE and COUNT_TRANSACTIONS_REMOTE_APPLIED.
func queryGroupReplicationMembers57(ctx context.Context, db *sql.DB) ([]model.DBDiagGroupReplicationMember, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(m.MEMBER_HOST, ''), COALESCE(m.MEMBER_PORT, 0),
		       COALESCE(m.MEMBER_STATE, ''),
		       s.COUNT_TRANSACTIONS_IN_QUEUE
		FROM performance_schema.replication_group_members m
		LEFT JOIN performance_schema.replication_group_member_stats s
		  ON s.MEMBER_ID = m.MEMBER_ID AND s.CHANNEL_NAME = m.CHANNEL_NAME
		ORDER BY m.MEMBER_HOST ASC, m.MEMBER_PORT ASC
		LIMIT 32
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.DBDiagGroupReplicationMember, 0)
	for rows.Next() {
		var m model.DBDiagGroupReplicationMember
		var txQueue sql.NullInt64
		if scanErr := rows.Scan(&m.MemberHost, &m.MemberPort, &m.MemberState, &txQueue); scanErr != nil {
			return nil, scanErr
		}
		m.MemberHost = sanitizeBoundedText(m.MemberHost, maxSanitizedFieldLength)
		m.MemberRole = "unknown"
		m.MemberState = sanitizeBoundedText(m.MemberState, 32)
		if txQueue.Valid && txQueue.Int64 >= 0 {
			v := uint64(txQueue.Int64)
			m.TxInQueue = &v
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func queryGaleraStatus(ctx context.Context, db *sql.DB) (model.DBDiagGaleraStatus, error) {
	rows, err := db.QueryContext(ctx, `SHOW STATUS LIKE 'wsrep_%'`)
	if err != nil {
		return model.DBDiagGaleraStatus{}, err
	}
	defer rows.Close()

	out := model.DBDiagGaleraStatus{Active: true}
	for rows.Next() {
		var k, v sql.NullString
		if scanErr := rows.Scan(&k, &v); scanErr != nil {
			return model.DBDiagGaleraStatus{}, scanErr
		}
		key := strings.ToLower(strings.TrimSpace(k.String))
		val := strings.TrimSpace(v.String)
		switch key {
		case "wsrep_cluster_size":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				out.ClusterSize = &n
			}
		case "wsrep_local_state_comment":
			out.LocalStateComment = sanitizeBoundedText(val, 64)
		case "wsrep_flow_control_paused":
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				out.FlowControlPaused = &f
			}
		case "wsrep_local_recv_queue":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				out.LocalRecvQueue = &n
			}
		case "wsrep_local_send_queue":
			if n, err := strconv.ParseUint(val, 10, 64); err == nil {
				out.LocalSendQueue = &n
			}
		}
	}
	return out, rows.Err()
}
