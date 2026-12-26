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
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryDisclosureBlocked) {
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
		type chTableMeta struct {
			engine       string
			sortingKey   string
			partitionKey string
			primaryKey   string
			totalRows    uint64
			totalBytes   uint64
		}
		tableMeta := make(map[string]chTableMeta, len(approvedNames))
		tRows, err := conn.Query(wire,
			`SELECT name, toString(uuid), engine, sorting_key, partition_key, primary_key,
			        ifNull(total_rows, toUInt64(0)), ifNull(total_bytes, toUInt64(0))
			 FROM system.tables
			 WHERE database = ? AND name IN (?)
			 ORDER BY name`,
			a.Database, approvedNames)
		if err != nil {
			return chMetadataError(err)
		}
		defer tRows.Close()
		for tRows.Next() {
			var name, id, engine, sortKey, partKey, primKey string
			var totalRows, totalBytes uint64
			if err := tRows.Scan(&name, &id, &engine, &sortKey, &partKey, &primKey, &totalRows, &totalBytes); err != nil {
				return ErrQueryBackendFailure
			}
			approved, ok := a.Tables[name]
			if !ok || approved.UUID != id || engine != "MergeTree" {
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
			return chMetadataError(err)
		}

		type chColExtra struct {
			defaultKind string
			comment     string
		}
		colExtras := make(map[string]map[string]chColExtra, len(approvedNames))
		cRows, err := conn.Query(wire,
			`SELECT table, name, default_kind, comment
			 FROM system.columns
			 WHERE database = ? AND table IN (?)
			 ORDER BY table, position`,
			a.Database, approvedNames)
		if err != nil {
			return chMetadataError(err)
		}
		defer cRows.Close()
		for cRows.Next() {
			var tblName, colName, defKind, comment string
			if err := cRows.Scan(&tblName, &colName, &defKind, &comment); err != nil {
				return ErrQueryBackendFailure
			}
			if c.types[tblName][colName] == "" {
				continue
			}
			if colExtras[tblName] == nil {
				colExtras[tblName] = make(map[string]chColExtra)
			}
			colExtras[tblName][colName] = chColExtra{
				defaultKind: defKind,
				comment:     sanitizeCHSchemaComment(comment),
			}
		}
		if err := cRows.Err(); err != nil {
			return chMetadataError(err)
		}

		tables := make([]CHSchemaTable, 0, len(c.tables))
		for _, tbl := range c.tables {
			meta, ok := tableMeta[tbl.Name]
			if !ok {
				continue
			}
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
				SortingKey:   meta.sortingKey,
				PartitionKey: meta.partitionKey,
				PrimaryKey:   meta.primaryKey,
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
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryDisclosureBlocked) {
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
		var totalParts, totalRows, totalBytes uint64
		err := conn.QueryRow(wire,
			`SELECT toUInt64(count()), toUInt64(ifNull(sum(rows), 0)), toUInt64(ifNull(sum(bytes_on_disk), 0))
			 FROM system.parts
			 WHERE database = ? AND table = ? AND active = 1`,
			a.Database, table).Scan(&totalParts, &totalRows, &totalBytes)
		if err != nil {
			if isCHAccessDenied(err) {
				resp = &CHPartitionsResponse{
					Generation:          a.generation,
					Database:            a.Database,
					Table:               table,
					PartitionsAvailable: false,
					Truncated:           false,
					Partitions:          []CHPartitionInfo{},
				}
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
				resp = &CHPartitionsResponse{
					Generation:          a.generation,
					Database:            a.Database,
					Table:               table,
					PartitionsAvailable: false,
					Truncated:           false,
					Partitions:          []CHPartitionInfo{},
				}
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
			partitions = append(partitions, CHPartitionInfo{
				PartitionID:       partID,
				Partition:         partExpr,
				PartCount:         partCount,
				Rows:              rowsCount,
				BytesOnDisk:       bytesOnDisk,
				UncompressedBytes: uncompressed,
				MinTime:           formatCHPartitionTime(minT),
				MaxTime:           formatCHPartitionTime(maxT),
			})
		}
		if err := pRows.Err(); err != nil {
			if isCHAccessDenied(err) {
				resp = &CHPartitionsResponse{
					Generation:          a.generation,
					Database:            a.Database,
					Table:               table,
					PartitionsAvailable: false,
					Truncated:           false,
					Partitions:          []CHPartitionInfo{},
				}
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
