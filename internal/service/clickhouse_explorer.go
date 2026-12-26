package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/fan/controlhub/internal/model"
)

const (
	auditCHSchema            = "query.schema.clickhouse_schema.read"
	auditCHPartitions        = "query.schema.clickhouse_partitions.read"
	chPartitionsDefaultLimit = 30
	chPartitionsMaxLimit     = 100
	chSchemaCommentMaxRunes  = 256
	chMetadataMaxBatchSize   = 256
	chKeyExprMaxBytes        = 1024
)

// CHSchemaColumn describes one approved ClickHouse column enriched with type,
// default expression kind, sanitized comment, and live disclosure mode.
type CHSchemaColumn struct {
	Name           string `json:"name"`
	Type           string `json:"type"`
	DefaultKind    string `json:"defaultKind"`
	Comment        string `json:"comment"`
	DisclosureMode string `json:"disclosureMode"`
}

// CHSchemaTable describes one UUID-verified approved ClickHouse MergeTree table.
type CHSchemaTable struct {
	Name         string           `json:"name"`
	Engine       string           `json:"engine"`
	SortingKey   string           `json:"sortingKey"`
	PartitionKey string           `json:"partitionKey"`
	PrimaryKey   string           `json:"primaryKey"`
	TotalRows    uint64           `json:"totalRows"`
	TotalBytes   uint64           `json:"totalBytes"`
	Worksheet    bool             `json:"worksheet"`
	Columns      []CHSchemaColumn `json:"columns"`
}

// CHSchemaResponse is the response payload for GET /query-targets/{id}/clickhouse/schema.
type CHSchemaResponse struct {
	Generation string          `json:"generation"`
	Database   string          `json:"database"`
	Tables     []CHSchemaTable `json:"tables"`
}

// CHPartitionInfo summarizes one active ClickHouse MergeTree partition.
type CHPartitionInfo struct {
	PartitionID       string  `json:"partitionId"`
	Partition         string  `json:"partition"`
	PartCount         uint64  `json:"partCount"`
	Rows              uint64  `json:"rows"`
	BytesOnDisk       uint64  `json:"bytesOnDisk"`
	UncompressedBytes uint64  `json:"uncompressedBytes"`
	MinTime           *string `json:"minTime"`
	MaxTime           *string `json:"maxTime"`
}

// CHPartitionsResponse is the response payload for GET /query-targets/{id}/clickhouse/partitions.
type CHPartitionsResponse struct {
	Generation          string            `json:"generation"`
	Database            string            `json:"database"`
	Table               string            `json:"table"`
	PartitionsAvailable bool              `json:"partitionsAvailable"`
	Truncated           bool              `json:"truncated"`
	TotalActiveParts    uint64            `json:"totalActiveParts"`
	TotalActiveRows     uint64            `json:"totalActiveRows"`
	TotalActiveBytes    uint64            `json:"totalActiveBytes"`
	Partitions          []CHPartitionInfo `json:"partitions"`
}

// GetSchema returns deep MergeTree table metadata and approved column details
// for UUID-verified approved tables on a ClickHouse worksheet target.
func (s *CHPreview) GetSchema(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64) (*CHSchemaResponse, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, err
	}
	if s == nil || s.execution == nil || s.execution.access == nil {
		return nil, ErrQueryNotAllowed
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(attempt, targetID)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return nil, err
	}
	if identity.PersonalOwnerID != 0 {
		if !eligiblePersonalTarget(target, false) {
			return nil, ErrQueryNotAllowed
		}
		return readPersonalMetadata(attempt, s.execution, identity, target, auditCHSchema, func(ctx context.Context) (*CHSchemaResponse, error) {
			return s.readSchema(ctx, target, user)
		})
	}
	result, err := s.readSchema(attempt, target, user)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryResultTooLarge) || errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryDisclosureBlocked) {
			outcome = "rejected"
		}
	}
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.execution.executions.InsertAuditEvent(evidenceCtx, identity.ID, targetID, auditCHSchema, outcome); err != nil {
		return nil, ErrQueryBackendFailure
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *CHPreview) readSchema(ctx context.Context, target model.QueryTarget, user uint64) (*CHSchemaResponse, error) {
	lease, err := s.acquireTargetContext(ctx, target.ResourceID)
	if err != nil {
		return nil, err
	}
	defer lease.Close()

	var resp *CHSchemaResponse
	err = s.sessionWithLease(ctx, lease, target, user, func(conn ch.Conn, a chApproval, c chCatalog) error {
		releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
		if !ok {
			return ErrQueryRateLimited
		}
		defer releaseLimit()

		if len(c.tables) == 0 {
			resp = &CHSchemaResponse{
				Generation: a.generation,
				Database:   a.Database,
				Tables:     []CHSchemaTable{},
			}
			return nil
		}

		approvedNames := make([]string, 0, len(c.tables))
		for _, t := range c.tables {
			approvedNames = append(approvedNames, t.Name)
		}

		wire := chQueryContext{ctx}
		batchSize := chMetadataBatchSize(c.serverMaxResultRows)
		type chTableMeta struct {
			engine       string
			sortingKey   string
			partitionKey string
			primaryKey   string
			totalRows    uint64
			totalBytes   uint64
		}
		tableMeta := make(map[string]chTableMeta, len(approvedNames))
		for start := 0; start < len(approvedNames); start += batchSize {
			end := min(start+batchSize, len(approvedNames))
			chunk := approvedNames[start:end]
			tRows, err := conn.Query(wire,
				`SELECT name, toString(uuid), engine, sorting_key, partition_key, primary_key,
				        ifNull(total_rows, toUInt64(0)), ifNull(total_bytes, toUInt64(0))
				 FROM system.tables
				 WHERE database = ? AND name IN (?)
				 ORDER BY name`,
				a.Database, chunk)
			if err != nil {
				return chMetadataError(err)
			}
			for tRows.Next() {
				var name, id, engine, sortKey, partKey, primKey string
				var totalRows, totalBytes uint64
				if err := tRows.Scan(&name, &id, &engine, &sortKey, &partKey, &primKey, &totalRows, &totalBytes); err != nil {
					_ = tRows.Close()
					return ErrQueryBackendFailure
				}
				approved, ok := a.Tables[name]
				if !ok || approved.UUID != id || engine != "MergeTree" {
					_ = tRows.Close()
					return ErrQueryDisclosureBlocked
				}
				tableMeta[name] = chTableMeta{
					engine:       engine,
					sortingKey:   sortKey,
					partitionKey: partKey,
					primaryKey:   primKey,
					totalRows:    totalRows,
					totalBytes:   totalBytes,
				}
			}
			if err := tRows.Err(); err != nil {
				_ = tRows.Close()
				return chMetadataError(err)
			}
			_ = tRows.Close()
		}

		type chColExtra struct {
			defaultKind string
			comment     string
		}
		colExtras := make(map[string]map[string]chColExtra, len(approvedNames))
		for _, tbl := range c.tables {
			if _, ok := tableMeta[tbl.Name]; !ok || len(tbl.Columns) == 0 {
				continue
			}
			for start := 0; start < len(tbl.Columns); start += batchSize {
				end := min(start+batchSize, len(tbl.Columns))
				colChunk := tbl.Columns[start:end]
				cRows, err := conn.Query(wire,
					`SELECT name, default_kind, comment
					 FROM system.columns
					 WHERE database = ? AND table = ? AND name IN (?)
					 ORDER BY position`,
					a.Database, tbl.Name, colChunk)
				if err != nil {
					return chMetadataError(err)
				}
				for cRows.Next() {
					var colName, defKind, comment string
					if err := cRows.Scan(&colName, &defKind, &comment); err != nil {
						_ = cRows.Close()
						return ErrQueryBackendFailure
					}
					if c.types[tbl.Name][colName] == "" {
						continue
					}
					if colExtras[tbl.Name] == nil {
						colExtras[tbl.Name] = make(map[string]chColExtra)
					}
					colExtras[tbl.Name][colName] = chColExtra{
						defaultKind: defKind,
						comment:     sanitizeCHSchemaComment(comment),
					}
				}
				if err := cRows.Err(); err != nil {
					_ = cRows.Close()
					return chMetadataError(err)
				}
				_ = cRows.Close()
			}
		}

		tables := make([]CHSchemaTable, 0, len(c.tables))
		for _, tbl := range c.tables {
			meta, ok := tableMeta[tbl.Name]
			if !ok {
				continue
			}
			approvedCols := c.types[tbl.Name]
			cols := make([]CHSchemaColumn, 0, len(tbl.Columns))
			for _, colName := range tbl.Columns {
				extra := colExtras[tbl.Name][colName]
				cols = append(cols, CHSchemaColumn{
					Name:           colName,
					Type:           c.types[tbl.Name][colName],
					DefaultKind:    extra.defaultKind,
					Comment:        extra.comment,
					DisclosureMode: string(c.modes[tbl.Name][colName]),
				})
			}
			tables = append(tables, CHSchemaTable{
				Name:         tbl.Name,
				Engine:       meta.engine,
				SortingKey:   sanitizeCHKeyExpression(meta.sortingKey, approvedCols),
				PartitionKey: sanitizeCHKeyExpression(meta.partitionKey, approvedCols),
				PrimaryKey:   sanitizeCHKeyExpression(meta.primaryKey, approvedCols),
				TotalRows:    meta.totalRows,
				TotalBytes:   meta.totalBytes,
				Worksheet:    tbl.Worksheet,
				Columns:      cols,
			})
		}

		resp = &CHSchemaResponse{
			Generation: a.generation,
			Database:   a.Database,
			Tables:     tables,
		}
		return nil
	})
	return resp, err
}

// ListPartitions returns active MergeTree partition summaries from system.parts
// for one UUID-verified approved ClickHouse table, clamping LIMIT strictly
// below the server's max_result_rows ceiling and degrading cleanly on 497 ACCESS_DENIED.
func (s *CHPreview) ListPartitions(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, table string, limit int) (*CHPartitionsResponse, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, err
	}
	if len(table) < 1 || len(table) > 128 {
		return nil, ErrQueryValidationFailed
	}
	if limit == 0 {
		limit = chPartitionsDefaultLimit
	}
	if limit < 1 || limit > chPartitionsMaxLimit {
		return nil, ErrQueryValidationFailed
	}
	if s == nil || s.execution == nil || s.execution.access == nil {
		return nil, ErrQueryNotAllowed
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(attempt, targetID)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return nil, err
	}
	if identity.PersonalOwnerID != 0 {
		if !eligiblePersonalTarget(target, false) {
			return nil, ErrQueryNotAllowed
		}
		return readPersonalMetadata(attempt, s.execution, identity, target, auditCHPartitions, func(ctx context.Context) (*CHPartitionsResponse, error) {
			return s.readPartitions(ctx, target, user, table, limit)
		})
	}
	result, err := s.readPartitions(attempt, target, user, table, limit)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryResultTooLarge) || errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryDisclosureBlocked) {
			outcome = "rejected"
		}
	}
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.execution.executions.InsertAuditEvent(evidenceCtx, identity.ID, targetID, auditCHPartitions, outcome); err != nil {
		return nil, ErrQueryBackendFailure
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *CHPreview) readPartitions(ctx context.Context, target model.QueryTarget, user uint64, table string, limit int) (*CHPartitionsResponse, error) {
	lease, err := s.acquireTargetContext(ctx, target.ResourceID)
	if err != nil {
		return nil, err
	}
	defer lease.Close()

	var resp *CHPartitionsResponse
	err = s.sessionWithLease(ctx, lease, target, user, func(conn ch.Conn, a chApproval, c chCatalog) error {
		if _, approved := a.Tables[table]; !approved {
			return ErrQueryNotAllowed
		}
		verified := false
		for _, t := range c.tables {
			if t.Name == table {
				verified = true
				break
			}
		}
		if !verified {
			return ErrQueryNotAllowed
		}
		releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
		if !ok {
			return ErrQueryRateLimited
		}
		defer releaseLimit()

		wire := chQueryContext{ctx}
		suppressedPartitions := func() *CHPartitionsResponse {
			return &CHPartitionsResponse{
				Generation:          a.generation,
				Database:            a.Database,
				Table:               table,
				PartitionsAvailable: false,
				Truncated:           false,
				TotalActiveParts:    0,
				TotalActiveRows:     0,
				TotalActiveBytes:    0,
				Partitions:          []CHPartitionInfo{},
			}
		}

		// Verify table identity and partition_key disclosure eligibility BEFORE
		// reading system.parts so masked or unapproved partition sources can
		// never leak values through partition_id / any(partition).
		var tableUUID, tableEngine, partitionKey string
		if err := conn.QueryRow(wire,
			`SELECT toString(uuid), engine, partition_key
			 FROM system.tables
			 WHERE database = ? AND name = ?`,
			a.Database, table).Scan(&tableUUID, &tableEngine, &partitionKey); err != nil {
			return chMetadataError(err)
		}
		approvedTable := a.Tables[table]
		if approvedTable.UUID != tableUUID || tableEngine != "MergeTree" {
			return ErrQueryDisclosureBlocked
		}
		partKeyRawOK, hasPartKey := chPartitionKeyRawApproved(partitionKey, c.types[table], c.modes[table])
		if !partKeyRawOK {
			resp = suppressedPartitions()
			return nil
		}

		// Only emit minTime/maxTime when partitionKey is verified raw-approved
		// AND the table has no masked or unapproved temporal columns.
		allowTimeBounds := false
		if hasPartKey {
			rawApprovedCols := make([]string, 0, len(c.types[table]))
			for colName, typ := range c.types[table] {
				if typ != "" && c.modes[table][colName] == model.ResultDisclosureRawCopyAllowed {
					rawApprovedCols = append(rawApprovedCols, colName)
				}
			}
			var hiddenTemporalCount uint64
			var tempErr error
			if len(rawApprovedCols) > 0 {
				tempErr = conn.QueryRow(wire,
					`SELECT toUInt64(count())
					 FROM system.columns
					 WHERE database = ? AND table = ?
					   AND (positionCaseInsensitive(type, 'Date') > 0 OR positionCaseInsensitive(type, 'Time') > 0)
					   AND name NOT IN (?)`,
					a.Database, table, rawApprovedCols).Scan(&hiddenTemporalCount)
			} else {
				tempErr = conn.QueryRow(wire,
					`SELECT toUInt64(count())
					 FROM system.columns
					 WHERE database = ? AND table = ?
					   AND (positionCaseInsensitive(type, 'Date') > 0 OR positionCaseInsensitive(type, 'Time') > 0)`,
					a.Database, table).Scan(&hiddenTemporalCount)
			}
			if tempErr != nil {
				return chMetadataError(tempErr)
			}
			allowTimeBounds = hiddenTemporalCount == 0
		}

		var totalParts, totalRows, totalBytes uint64
		err := conn.QueryRow(wire,
			`SELECT toUInt64(count()), toUInt64(ifNull(sum(rows), 0)), toUInt64(ifNull(sum(bytes_on_disk), 0))
			 FROM system.parts
			 WHERE database = ? AND table = ? AND active = 1`,
			a.Database, table).Scan(&totalParts, &totalRows, &totalBytes)
		if err != nil {
			if isCHAccessDenied(err) {
				resp = suppressedPartitions()
				return nil
			}
			return chMetadataError(err)
		}

		effectiveLimit, queryLimit, probeExtra := clampCHPartitionLimit(limit, c.serverMaxResultRows)
		pRows, err := conn.Query(wire,
			`SELECT partition_id,
			        any(partition),
			        toUInt64(count()),
			        toUInt64(sum(rows)),
			        toUInt64(sum(bytes_on_disk)),
			        toUInt64(sum(data_uncompressed_bytes)),
			        min(min_time),
			        max(max_time)
			 FROM system.parts
			 WHERE database = ? AND table = ? AND active = 1
			 GROUP BY partition_id
			 ORDER BY partition_id DESC
			 LIMIT ?`,
			a.Database, table, uint64(queryLimit))
		if err != nil {
			if isCHAccessDenied(err) {
				resp = suppressedPartitions()
				return nil
			}
			return chMetadataError(err)
		}
		defer pRows.Close()

		partitions := make([]CHPartitionInfo, 0, effectiveLimit)
		for pRows.Next() {
			var partID, partExpr string
			var partCount, rowsCount, bytesOnDisk, uncompressed uint64
			var minT, maxT time.Time
			if err := pRows.Scan(&partID, &partExpr, &partCount, &rowsCount, &bytesOnDisk, &uncompressed, &minT, &maxT); err != nil {
				return ErrQueryBackendFailure
			}
			var minTimeStr, maxTimeStr *string
			if allowTimeBounds {
				minTimeStr = formatCHPartitionTime(minT)
				maxTimeStr = formatCHPartitionTime(maxT)
			}
			partitions = append(partitions, CHPartitionInfo{
				PartitionID:       partID,
				Partition:         partExpr,
				PartCount:         partCount,
				Rows:              rowsCount,
				BytesOnDisk:       bytesOnDisk,
				UncompressedBytes: uncompressed,
				MinTime:           minTimeStr,
				MaxTime:           maxTimeStr,
			})
		}
		if err := pRows.Err(); err != nil {
			if isCHAccessDenied(err) {
				resp = suppressedPartitions()
				return nil
			}
			return chMetadataError(err)
		}

		var truncated bool
		if probeExtra {
			if len(partitions) > effectiveLimit {
				partitions = partitions[:effectiveLimit]
				truncated = true
			}
		} else {
			truncated = len(partitions) == effectiveLimit
		}

		resp = &CHPartitionsResponse{
			Generation:          a.generation,
			Database:            a.Database,
			Table:               table,
			PartitionsAvailable: true,
			Truncated:           truncated,
			TotalActiveParts:    totalParts,
			TotalActiveRows:     totalRows,
			TotalActiveBytes:    totalBytes,
			Partitions:          partitions,
		}
		return nil
	})
	return resp, err
}

// clampCHPartitionLimit clamps a caller's requested limit strictly within the
// ClickHouse session's max_result_rows ceiling so result_overflow_mode='throw'
// never trips code 396. When effectiveLimit+1 fits under the ceiling, probeExtra
// is true so truncation is computed exactly.
func clampCHPartitionLimit(requested int, serverMaxResultRows uint64) (effectiveLimit int, queryLimit int, probeExtra bool) {
	effectiveLimit = requested
	if effectiveLimit < 1 {
		effectiveLimit = 1
	}
	if effectiveLimit > chPartitionsMaxLimit {
		effectiveLimit = chPartitionsMaxLimit
	}
	if serverMaxResultRows > 0 && uint64(effectiveLimit) > serverMaxResultRows {
		effectiveLimit = int(serverMaxResultRows)
	}
	if effectiveLimit < 1 {
		effectiveLimit = 1
	}
	if serverMaxResultRows == 0 || uint64(effectiveLimit+1) <= serverMaxResultRows {
		return effectiveLimit, effectiveLimit + 1, true
	}
	return effectiveLimit, effectiveLimit, false
}

// formatCHPartitionTime converts epoch-zero ClickHouse DateTime values (<= 1970-01-01T00:00:00Z)
// to nil so non-time-partitioned MergeTree tables emit null rather than 1970-01-01.
func formatCHPartitionTime(t time.Time) *string {
	if t.IsZero() || t.Unix() <= 0 {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func sanitizeCHSchemaComment(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), chSchemaCommentMaxRunes))
	runes := 0
	for i := 0; i < len(trimmed) && runes < chSchemaCommentMaxRunes; {
		r, size := utf8.DecodeRuneInString(trimmed[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		i += size
		if unicode.IsControl(r) && r != ' ' {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
				runes++
			}
			continue
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String())
}

func isCHAccessDenied(err error) bool {
	var ex *ch.Exception
	return errors.As(err, &ex) && ex.Code == 497
}

func chMetadataBatchSize(serverMaxResultRows uint64) int {
	if serverMaxResultRows == 0 || serverMaxResultRows > chMetadataMaxBatchSize {
		return chMetadataMaxBatchSize
	}
	return int(serverMaxResultRows)
}

// sanitizeCHKeyExpression returns expr unchanged (trimmed) ONLY when every
// column identifier referenced by the ClickHouse sorting/primary/partition key
// expression parses cleanly and exists in approvedCols. Any unapproved column
// reference or unverified syntax is suppressed to "" fail-closed.
func sanitizeCHKeyExpression(expr string, approvedCols map[string]string) string {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return ""
	}
	cols, ok := parseCHKeyExpressionColumns(trimmed)
	if !ok {
		return ""
	}
	for _, col := range cols {
		if approvedCols[col] == "" {
			return ""
		}
	}
	return trimmed
}

// chPartitionKeyRawApproved reports whether a table's partition_key expression
// can be safely exposed in GET /clickhouse/partitions. Empty expressions allow
// partition inspection without time bounds; non-empty expressions require every
// referenced column to be both approved and raw_copy_allowed.
func chPartitionKeyRawApproved(expr string, approvedCols map[string]string, modes map[string]model.ResultDisclosureMode) (ok bool, hasExpr bool) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return true, false
	}
	cols, parsed := parseCHKeyExpressionColumns(trimmed)
	if !parsed {
		return false, true
	}
	for _, col := range cols {
		if approvedCols[col] == "" || modes[col] != model.ResultDisclosureRawCopyAllowed {
			return false, true
		}
	}
	return true, true
}

type chKeyTokKind int

const (
	chTokEOF chKeyTokKind = iota
	chTokIdent
	chTokQuotedIdent
	chTokNumber
	chTokString
	chTokLParen
	chTokRParen
	chTokComma
	chTokOp
)

type chKeyTok struct {
	kind chKeyTokKind
	val  string
}

type chKeyExprParser struct {
	tokens []chKeyTok
	pos    int
	cols   []string
}

// parseCHKeyExpressionColumns strictly tokenizes and parses a ClickHouse
// MergeTree key expression (comma-separated expressions, tuples, pure function
// calls, literals, and simple arithmetic operators) and returns all referenced
// column identifiers. Any unrecognized syntax fails closed (ok=false).
func parseCHKeyExpressionColumns(expr string) ([]string, bool) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, true
	}
	if len(trimmed) > chKeyExprMaxBytes {
		return nil, false
	}
	tokens, ok := tokenizeCHKeyExpr(trimmed)
	if !ok || len(tokens) == 0 {
		return nil, false
	}
	p := chKeyExprParser{tokens: tokens}
	if !p.parseExprList(0) || p.peek().kind != chTokEOF {
		return nil, false
	}
	return p.cols, true
}

func tokenizeCHKeyExpr(s string) ([]chKeyTok, bool) {
	var out []chKeyTok
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		switch c {
		case '(':
			out = append(out, chKeyTok{kind: chTokLParen, val: "("})
			i++
		case ')':
			out = append(out, chKeyTok{kind: chTokRParen, val: ")"})
			i++
		case ',':
			out = append(out, chKeyTok{kind: chTokComma, val: ","})
			i++
		case '+', '-', '*', '/', '%':
			// Reject SQL comments like -- or /*.
			if c == '-' && i+1 < len(s) && s[i+1] == '-' {
				return nil, false
			}
			if c == '/' && i+1 < len(s) && s[i+1] == '*' {
				return nil, false
			}
			out = append(out, chKeyTok{kind: chTokOp, val: s[i : i+1]})
			i++
		case '\'':
			i++
			closed := false
			for i < len(s) {
				if s[i] == '\\' {
					if i+1 >= len(s) {
						return nil, false
					}
					i += 2
					continue
				}
				if s[i] == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			out = append(out, chKeyTok{kind: chTokString})
		case '`', '"':
			quote := c
			i++
			start := i
			for i < len(s) && s[i] != quote {
				if s[i] == '\\' {
					return nil, false
				}
				i++
			}
			if i >= len(s) || i == start {
				return nil, false
			}
			ident := s[start:i]
			if !chIdentifier.MatchString(ident) {
				return nil, false
			}
			i++
			out = append(out, chKeyTok{kind: chTokQuotedIdent, val: ident})
		default:
			if c >= '0' && c <= '9' {
				start := i
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
				if i < len(s) && s[i] == '.' {
					i++
					fracStart := i
					for i < len(s) && s[i] >= '0' && s[i] <= '9' {
						i++
					}
					if i == fracStart {
						return nil, false
					}
				}
				// Reject trailing identifier characters directly attached to numbers.
				if i < len(s) && ((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z') || s[i] == '_') {
					return nil, false
				}
				out = append(out, chKeyTok{kind: chTokNumber, val: s[start:i]})
				continue
			}
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' {
				start := i
				i++
				for i < len(s) && ((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_') {
					i++
				}
				ident := s[start:i]
				if !chIdentifier.MatchString(ident) {
					return nil, false
				}
				out = append(out, chKeyTok{kind: chTokIdent, val: ident})
				continue
			}
			return nil, false
		}
	}
	return out, true
}

func (p *chKeyExprParser) peek() chKeyTok {
	if p.pos >= len(p.tokens) {
		return chKeyTok{kind: chTokEOF}
	}
	return p.tokens[p.pos]
}

func (p *chKeyExprParser) parseExprList(depth int) bool {
	if depth > 16 {
		return false
	}
	if !p.parseExpr(depth) {
		return false
	}
	for p.peek().kind == chTokComma {
		p.pos++
		if !p.parseExpr(depth) {
			return false
		}
	}
	return true
}

func (p *chKeyExprParser) parseExpr(depth int) bool {
	if depth > 16 {
		return false
	}
	if !p.parseTerm(depth) {
		return false
	}
	for p.peek().kind == chTokOp {
		p.pos++
		if !p.parseTerm(depth) {
			return false
		}
	}
	return true
}

func (p *chKeyExprParser) parseTerm(depth int) bool {
	if depth > 16 {
		return false
	}
	if tok := p.peek(); tok.kind == chTokOp && (tok.val == "+" || tok.val == "-") {
		p.pos++
		return p.parseTerm(depth + 1)
	}
	return p.parsePrimary(depth)
}

func (p *chKeyExprParser) parsePrimary(depth int) bool {
	if depth > 16 {
		return false
	}
	tok := p.peek()
	switch tok.kind {
	case chTokNumber, chTokString:
		p.pos++
		return true
	case chTokQuotedIdent:
		p.pos++
		// Quoted identifiers are strictly column references, never function names.
		if p.peek().kind == chTokLParen {
			return false
		}
		p.cols = append(p.cols, tok.val)
		return true
	case chTokIdent:
		p.pos++
		if p.peek().kind == chTokLParen {
			// Function call: fnName(arg1, arg2, ...) or tuple()
			p.pos++ // consume '('
			if p.peek().kind == chTokRParen {
				p.pos++
				return true
			}
			if !p.parseExprList(depth + 1) {
				return false
			}
			if p.peek().kind != chTokRParen {
				return false
			}
			p.pos++
			return true
		}
		p.cols = append(p.cols, tok.val)
		return true
	case chTokLParen:
		p.pos++
		if p.peek().kind == chTokRParen {
			p.pos++
			return true
		}
		if !p.parseExprList(depth + 1) {
			return false
		}
		if p.peek().kind != chTokRParen {
			return false
		}
		p.pos++
		return true
	default:
		return false
	}
}

func chMetadataError(err error) error {
	var ex *ch.Exception
	if errors.As(err, &ex) {
		switch ex.Code {
		case 159:
			return context.DeadlineExceeded
		case 158, 396, 241:
			return ErrQueryResultTooLarge
		case 497:
			return ErrQueryNotAllowed
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return ErrQueryBackendFailure
}
