package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/fan/controlhub/internal/model"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

// auditCHCatalog attributes a personal token's catalog read; the human path
// keeps its existing behavior and writes no catalog audit.
const auditCHCatalog = "query.schema.clickhouse_catalog.read"

// CHPreview governs one (single-target directory) or up to 32 (multi-target
// root directory) non-production ClickHouse targets sealed by maintenance
// controllers with independent per-target lease locks and CA bundles.
type CHPreview struct {
	dir          string
	execution    *QueryExecutionService
	policies     QueryDisclosureReader
	poolCache    *TargetPoolCache
	managedStore WorkbookEngineManagedStore
	limiter      *worksheetRunLimiter
	warnings     workbookWarningLog
	mu           sync.Mutex
	closed       bool
	activeLocks  map[*flock.Flock]struct{}
}

func NewCHPreview(dir string, execution *QueryExecutionService, policies QueryDisclosureReader) *CHPreview {
	preview := &CHPreview{
		dir:         dir,
		execution:   execution,
		policies:    policies,
		limiter:     newWorksheetRunLimiter(time.Now),
		activeLocks: make(map[*flock.Flock]struct{}),
	}
	if execution != nil {
		execution.clickHouse = preview
	}
	return preview
}

// Close stops new ClickHouse lease acquisitions and releases any currently held
// shared lease locks across all loaded target directories without leaking FDs.
func (s *CHPreview) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	locks := make([]*flock.Flock, 0, len(s.activeLocks))
	for lock := range s.activeLocks {
		locks = append(locks, lock)
		delete(s.activeLocks, lock)
	}
	s.mu.Unlock()
	var firstErr error
	for _, lock := range locks {
		if err := lock.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *CHPreview) runLimiter() *worksheetRunLimiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limiter == nil {
		s.limiter = newWorksheetRunLimiter(time.Now)
	}
	return s.limiter
}

func (s *CHPreview) trackLock(lock *flock.Flock) (func(), bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = lock.Close()
		return nil, false
	}
	if s.activeLocks == nil {
		s.activeLocks = make(map[*flock.Flock]struct{})
	}
	s.activeLocks[lock] = struct{}{}
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			_, stillTracked := s.activeLocks[lock]
			if stillTracked {
				delete(s.activeLocks, lock)
			}
			s.mu.Unlock()
			if stillTracked {
				_ = lock.Close()
			}
		})
	}, true
}

func (s *CHPreview) acquireRunLimit(targetID, userID uint64, a chApproval) (func(), bool) {
	if a.Limits == nil && !a.managed {
		return func() {}, true
	}
	return s.runLimiter().acquire(targetID, userID, a.limits)
}

// WithTargetPoolCache enables bounded ClickHouse connection pool reuse keyed
// by endpoint, credential, TLS server name, and CA bundle fingerprint.
func (s *CHPreview) WithTargetPoolCache(cache *TargetPoolCache) *CHPreview {
	s.poolCache = cache
	return s
}

// WithManagedConfigStore attaches the DB-managed workbook engine configuration
// store so ClickHouse targets configured in MySQL merge with file-based configs.
func (s *CHPreview) WithManagedConfigStore(store WorkbookEngineManagedStore) *CHPreview {
	s.managedStore = store
	return s
}

type CHPreviewRequest struct {
	Generation       string   `json:"generation"`
	Table            string   `json:"table"`
	Columns          []string `json:"columns"`
	Limit            int      `json:"limit"`
	DailyCountColumn string   `json:"dailyCountColumn,omitempty"`
}

type CHPreviewTable struct {
	Worksheet         bool     `json:"worksheet,omitempty"`
	Name              string   `json:"name"`
	Columns           []string `json:"columns"`
	DailyCountColumns []string `json:"dailyCountColumns,omitempty"`
}

type CHPreviewCatalog struct {
	Generation string           `json:"generation"`
	Tables     []CHPreviewTable `json:"tables"`
}

type chPreviewResult struct {
	Columns []model.QueryResultColumn `json:"columns"`
	Rows    [][]any                   `json:"rows"`
}

type chCatalog struct {
	tables              []CHPreviewTable
	types               map[string]map[string]string
	modes               map[string]map[string]model.ResultDisclosureMode
	serverMaxResultRows uint64
}

var chDateTimeZone = regexp.MustCompile(`^DateTime\('[A-Za-z0-9_+./-]+'\)$`)

func chTimestamp(typ string) bool { return typ == "DateTime" || chDateTimeZone.MatchString(typ) }
func chTemporal(typ string) bool  { return typ == "Date" || chTimestamp(typ) }

// The driver injects max_execution_time for a visible deadline. Keep Done/Err and the
// server's immutable timeout intact; transport reads and dials have independent bounds.
type chQueryContext struct{ context.Context }

func (chQueryContext) Deadline() (time.Time, bool) { return time.Time{}, false }

// ApplyWorksheetActions advertises Run only for a separately approved worksheet table
// and a bound credential. Execute always repeats these checks under its own lease.
func (s *CHPreview) ApplyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) {
	s.applyWorksheetActions(ctx, target, user)
}

func (s *CHPreview) applyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) chApproval {
	if s == nil || target.ConnectionContext.Engine != "clickhouse" {
		return chApproval{}
	}
	lease, err := s.acquireTargetContext(ctx, target.ResourceID)
	if err != nil {
		return chApproval{}
	}
	defer lease.Close()
	a := lease.approval
	if !chMatchTargetUser(a, *target, user) {
		return chApproval{}
	}
	target.AvailableActions.ClickHousePreview = true
	for _, table := range a.Tables {
		if !table.Worksheet {
			continue
		}
		if _, err := s.password(ctx, *target, a); err != nil {
			return chApproval{}
		}
		target.ClickHouseGeneration = chGeneration(a, lease.ca)
		target.AvailableActions.Run = true
		target.AvailableActions.SaveSheet = true
		target.AvailableActions.Explain = true
		// The shared grid checks every disclosed cell before serializing the current page.
		target.AvailableActions.Export = true
		target.AvailableActions.ClickHousePaging = true
		target.Readiness = model.ReadinessReady
		target.MissingFields = []string{}
		target.Governance.ExecutionEnabled = true
		target.Governance.SafetyState = model.SafetyStateReadonlySandboxEnabled
		target.Governance.CredentialState = string(model.QueryCredentialRuntimeSecretResolved)
		target.Governance.SafetyNote = "Approved read-only ClickHouse worksheet"
		policyNote := "Non-production, single-table queries only"
		if a.managed && target.IsProductionEnvironment() {
			policyNote = "Governed read-only ClickHouse worksheet (all environments policy)"
		}
		target.Governance.PolicyNotes = []string{policyNote}
		return a
	}
	return chApproval{}
}

func chCredentialURL(secret, address string) (*url.URL, error) {
	u, err := url.Parse(secret)
	if err != nil || u.Scheme != "clickhouses" || u.Host != address || u.User == nil || !chIdentifier.MatchString(u.User.Username()) || !chIdentifier.MatchString(strings.TrimPrefix(u.Path, "/")) || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, ErrQueryNotAllowed
	}
	if pw, ok := u.User.Password(); !ok || pw == "" {
		return nil, ErrQueryNotAllowed
	}
	return u, nil
}

func (s *CHPreview) password(ctx context.Context, target model.QueryTarget, a chApproval) (string, error) {
	if s == nil || s.execution == nil || s.execution.credentials == nil {
		return "", ErrQueryNotAllowed
	}
	if a.managed {
		if !workbookEnvironmentPolicyAllowsTarget(a.environmentPolicy, target) {
			return "", ErrQueryNotAllowed
		}
	} else {
		meta, err := s.execution.executions.GetCredential(ctx, target.ResourceID, "")
		if err != nil || !meta.Enabled || meta.EnvironmentPolicy != model.QueryEnvPolicyNonProdOnly || meta.Engine != "clickhouse" || meta.CredentialRef != a.CredentialRef {
			return "", ErrQueryNotAllowed
		}
	}
	secret, err := s.execution.credentials.Resolve(ctx, a.CredentialRef)
	if err != nil {
		return "", ErrQueryNotAllowed
	}
	u, err := chCredentialURL(secret, a.Address)
	if err != nil || u.Path != "/"+a.Database || u.User.Username() != a.User {
		return "", ErrQueryNotAllowed
	}
	password, _ := u.User.Password()
	return password, nil
}

func (s *CHPreview) sessionWithLease(ctx context.Context, lease *chTargetLease, target model.QueryTarget, user uint64, fn func(ch.Conn, chApproval, chCatalog) error) error {
	if lease == nil {
		return ErrQueryNotAllowed
	}
	a := lease.approval
	if !chMatchTargetUser(a, target, user) {
		return ErrQueryNotAllowed
	}
	password, err := s.password(ctx, target, a)
	if err != nil {
		return err
	}
	t := target.ConnectionContext
	ca := lease.ca
	var roots *x509.CertPool
	if len(ca) > 0 {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return ErrQueryNotAllowed
		}
	} else if !a.managed {
		return ErrQueryNotAllowed
	}
	a.generation = chGeneration(a, ca)
	serverName := a.tlsServerName(t.Host)
	var (
		conn    ch.Conn
		release func()
	)
	if s.poolCache != nil && len(ca) > 0 {
		conn, release, err = s.poolCache.AcquireClickHouse(a.Address, a.Database, a.User, password, serverName, ca)
		if err != nil {
			if errors.Is(err, ErrQueryNotAllowed) {
				return ErrQueryNotAllowed
			}
			return ErrQueryBackendFailure
		}
	} else {
		conn, err = ch.Open(&ch.Options{Addr: []string{a.Address}, Auth: ch.Auth{Database: a.Database, Username: a.User, Password: password}, TLS: &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}, MaxOpenConns: 1, MaxIdleConns: 1, DialTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, BlockBufferSize: 1, MaxCompressionBuffer: 1 << 20})
		if err != nil {
			return ErrQueryBackendFailure
		}
		release = func() { _ = conn.Close() }
	}
	defer release()
	wire := chQueryContext{ctx}
	var ready uint8
	var serverMaxResultRows uint64
	// Refuse accounts without server-side query budgets before reading any table data.
	err = conn.QueryRow(wire, `SELECT toUInt8(currentUser()=? AND currentDatabase()=? AND getSetting('readonly') = 1
        AND getSetting('allow_ddl') = 0 AND getSetting('max_execution_time') BETWEEN 0.001 AND 5
        AND getSetting('max_result_rows') BETWEEN 1 AND 4096 AND getSetting('max_result_bytes') BETWEEN 1 AND 1048576
        AND getSetting('max_rows_to_read') BETWEEN 1 AND 100000 AND getSetting('max_memory_usage') BETWEEN 1 AND 134217728
        AND getSetting('result_overflow_mode') = 'throw' AND getSetting('read_overflow_mode') = 'throw'
        AND getSetting('timeout_overflow_mode') = 'throw'),
        toUInt64(getSetting('max_result_rows'))`, a.User, a.Database).Scan(&ready, &serverMaxResultRows)
	if err != nil {
		if s.poolCache != nil {
			s.poolCache.EvictClickHouse(a.Address, a.Database, a.User, password, serverName, ca)
		}
		return ErrQueryBackendFailure
	}
	if ready != 1 {
		return ErrQueryNotAllowed
	}
	catalog, err := s.catalog(wire, conn, a, serverMaxResultRows)
	if err != nil {
		return err
	}
	catalog.serverMaxResultRows = serverMaxResultRows
	return fn(conn, a, catalog)
}

func (s *CHPreview) catalog(ctx context.Context, conn ch.Conn, a chApproval, serverMaxResultRows uint64) (chCatalog, error) {
	cat := chCatalog{tables: []CHPreviewTable{}, types: map[string]map[string]string{}, modes: map[string]map[string]model.ResultDisclosureMode{}}
	policies, err := s.policies.ListByTarget(ctx, a.TargetID)
	if err != nil {
		return cat, ErrQueryBackendFailure
	}
	names := make([]string, 0, len(a.Tables))
	for name := range a.Tables {
		names = append(names, name)
		cat.modes[name] = map[string]model.ResultDisclosureMode{}
		cat.types[name] = map[string]string{}
	}
	sort.Strings(names)
	for _, p := range policies {
		if p.TargetResourceID == a.TargetID && p.DatabaseName == a.Database && p.SchemaName == "" && cat.modes[p.ObjectName] != nil && p.Mode.Validate() == nil {
			cat.modes[p.ObjectName][p.ColumnName] = p.Mode
		}
	}
	if len(names) == 0 {
		return cat, nil
	}
	batchSize := chMetadataBatchSize(serverMaxResultRows)
	verifiedTables := make(map[string]bool, len(names))
	for start := 0; start < len(names); start += batchSize {
		end := min(start+batchSize, len(names))
		chunk := names[start:end]
		rows, err := conn.Query(ctx, `SELECT name,toString(uuid),engine FROM system.tables WHERE database=? AND name IN (?) ORDER BY name`, a.Database, chunk)
		if err != nil {
			return cat, chMetadataError(err)
		}
		for rows.Next() {
			var table, id, engine string
			if err := rows.Scan(&table, &id, &engine); err != nil {
				_ = rows.Close()
				return cat, ErrQueryBackendFailure
			}
			approved, ok := a.Tables[table]
			if !ok || approved.UUID != id || engine != "MergeTree" {
				_ = rows.Close()
				return cat, ErrQueryDisclosureBlocked
			}
			verifiedTables[table] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return cat, chMetadataError(err)
		}
		_ = rows.Close()
	}
	for _, name := range names {
		if !verifiedTables[name] {
			continue
		}
		approved := a.Tables[name]
		candidateCols := make([]string, 0, len(approved.Columns))
		seenCols := make(map[string]struct{}, len(approved.Columns))
		for _, col := range approved.Columns {
			if cat.modes[name][col] == "" {
				continue
			}
			if _, dup := seenCols[col]; dup {
				continue
			}
			seenCols[col] = struct{}{}
			candidateCols = append(candidateCols, col)
		}
		for start := 0; start < len(candidateCols); start += batchSize {
			end := min(start+batchSize, len(candidateCols))
			colChunk := candidateCols[start:end]
			rows, err := conn.Query(ctx, `SELECT name,type,default_kind FROM system.columns WHERE database=? AND table=? AND name IN (?) ORDER BY position`, a.Database, name, colChunk)
			if err != nil {
				return cat, chMetadataError(err)
			}
			for rows.Next() {
				var col, typ, kind string
				if err := rows.Scan(&col, &typ, &kind); err != nil {
					_ = rows.Close()
					return cat, ErrQueryBackendFailure
				}
				if kind == "" && slices.Contains(approved.Columns, col) && cat.modes[name][col] != "" && (chTemporal(typ) || slices.Contains([]string{"UInt32", "UInt64", "String", "Nullable(String)"}, typ)) {
					cat.types[name][col] = typ
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return cat, chMetadataError(err)
			}
			_ = rows.Close()
		}
	}
	for _, name := range names {
		table := CHPreviewTable{Name: name, Worksheet: a.Tables[name].Worksheet}
		for _, col := range a.Tables[name].Columns {
			if cat.types[name][col] != "" {
				table.Columns = append(table.Columns, col)
				if chTemporal(cat.types[name][col]) && cat.modes[name][col] == model.ResultDisclosureRawCopyAllowed && slices.Contains(a.Tables[name].DailyCountColumns, col) {
					table.DailyCountColumns = append(table.DailyCountColumns, col)
				}
			}
		}
		if len(table.Columns) > 0 {
			cat.tables = append(cat.tables, table)
		}
	}
	return cat, nil
}

func (s *CHPreview) Catalog(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64) (*CHPreviewCatalog, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(ctx, targetID)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return nil, err
	}
	if identity.PersonalOwnerID != 0 {
		if !eligiblePersonalTarget(target, false) {
			return nil, ErrQueryNotAllowed
		}
		return readPersonalMetadata(ctx, s.execution, identity, target, auditCHCatalog, func(ctx context.Context) (*CHPreviewCatalog, error) {
			return s.readCatalog(ctx, target, user)
		})
	}
	return s.readCatalog(ctx, target, user)
}

func (s *CHPreview) readCatalog(ctx context.Context, target model.QueryTarget, user uint64) (*CHPreviewCatalog, error) {
	var catalog *CHPreviewCatalog
	lease, err := s.acquireTargetContext(ctx, target.ResourceID)
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	err = s.sessionWithLease(ctx, lease, target, user, func(_ ch.Conn, a chApproval, c chCatalog) error {
		catalog = &CHPreviewCatalog{Generation: a.generation, Tables: c.tables}
		return nil
	})
	return catalog, err
}

func (s *CHPreview) Preview(ctx context.Context, user, id uint64, req CHPreviewRequest) (json.RawMessage, error) {
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.execution.access.findTarget(attempt, id)
	if err != nil {
		return nil, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return nil, err
	}
	if target.ConnectionContext.Engine != "clickhouse" {
		return nil, ErrQueryNotAllowed
	}
	started := time.Now()
	rec := model.QueryExecutionRecord{TargetResourceID: id, ActorUserID: user, Engine: "clickhouse"}
	var payload json.RawMessage
	var count int
	lease, err := s.acquireTargetContext(attempt, target.ResourceID)
	if err == nil {
		defer lease.Close()
		err = s.sessionWithLease(attempt, lease, target, user, func(conn ch.Conn, a chApproval, c chCatalog) error {
			rec.DatabaseName = a.Database
			if req.Generation != a.generation {
				return ErrQueryNotAllowed
			}
			if req.DailyCountColumn != "" {
				if req.Columns != nil || req.Limit != 0 {
					return ErrQueryValidationFailed
				}
				releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
				if !ok {
					return ErrQueryRateLimited
				}
				defer releaseLimit()
				var err error
				unregister := s.execution.registerActiveQuery(ctx, target, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: user}, a.Database, "", cancel)
				defer unregister()
				payload, count, err = chDailyCounts(attempt, conn, a, c, req, s.execution.clock.Now().UTC(), &rec)
				unregister()
				return err
			}
			if req.Limit < 1 || req.Limit > 20 || len(req.Columns) == 0 || len(req.Columns) > 8 {
				return ErrQueryValidationFailed
			}
			seen := map[string]bool{}
			var plan DisclosurePlan
			var columns []model.QueryResultColumn
			var projection []string
			for _, name := range req.Columns {
				typ := c.types[req.Table][name]
				if typ == "" {
					return ErrQueryDisclosureBlocked
				}
				if seen[name] {
					return ErrQueryValidationFailed
				}
				seen[name] = true
				mode := c.modes[req.Table][name]
				plan.Columns = append(plan.Columns, ColumnDisclosure{Mode: mode, CopyAllowed: mode == model.ResultDisclosureRawCopyAllowed})
				columns = append(columns, model.QueryResultColumn{Name: name, DatabaseType: typ, Nullable: typ == "Nullable(String)"})
				projection = append(projection, "`"+name+"`")
			}
			releaseLimit, ok := s.acquireRunLimit(target.ResourceID, user, a)
			if !ok {
				return ErrQueryRateLimited
			}
			defer releaseLimit()
			query := fmt.Sprintf("SELECT %s FROM `%s`.`%s` LIMIT %d", strings.Join(projection, ","), a.Database, req.Table, req.Limit)
			unregister := s.execution.registerActiveQuery(ctx, target, model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: user}, a.Database, "", cancel)
			defer unregister()
			values, readErr := readCHProjection(attempt, conn, query, req.Limit, columns, &rec)
			unregister()
			if readErr != nil {
				return readErr
			}
			cols, values, err := s.execution.disclosure.Apply(plan, columns, values)
			if err != nil {
				return ErrQueryDisclosureBlocked
			}
			encoded, err := json.Marshal(chPreviewResult{Columns: cols, Rows: values})
			if err != nil {
				return ErrQueryBackendFailure
			}
			if len(encoded) > 64<<10 {
				return ErrQueryResultTooLarge
			}
			payload = encoded
			count = len(values)
			return nil
		})
	}
	if err != nil && attempt.Err() != nil {
		err = attempt.Err()
	}
	_, err = s.finishAttempt(ctx, rec, started, count, err)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *CHPreview) finishAttempt(ctx context.Context, rec model.QueryExecutionRecord, started time.Time, count int, err error) (uint64, error) {
	rec.DurationMs = time.Since(started).Milliseconds()
	rec.RowCount = count
	rec.Status = model.QueryExecutionSuccess
	if err != nil {
		var valueErr *TemplateValueValidationError
		switch {
		case errors.As(err, &valueErr):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "validation_failed"
		case errors.Is(err, ErrQuerySavedStatementNotFound):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "saved_statement_not_found"
		case errors.Is(err, ErrQueryNotAllowed):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "query_not_allowed"
		case errors.Is(err, ErrQueryPageOutOfRange):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "page_out_of_range"
		case errors.Is(err, ErrQueryValidationFailed):
			rec.Status = model.QueryExecutionRejected
			rec.ErrorCode = "validation_failed"
		case errors.Is(err, context.Canceled):
			rec.Status = model.QueryExecutionCancelled
			rec.ErrorCode = "query_canceled"
		default:
			rec.Status, err, rec.ErrorCode, rec.ErrorMessage = classifyExecutorError(err)
		}
	}
	id, saveErr := s.execution.persistEvidencePair(ctx, rec, executionEvidenceQuery)
	if saveErr != nil {
		return 0, ErrQueryBackendFailure
	}
	return id, err
}

func readCHProjection(ctx context.Context, conn ch.Conn, query string, limit int, columns []model.QueryResultColumn, rec *model.QueryExecutionRecord) ([][]any, error) {
	wire := ch.Context(chQueryContext{ctx}, ch.WithQueryID(uuid.NewString()))
	rec.RemoteState = model.QueryExecutionRemoteUnknown
	rows, err := conn.Query(wire, query)
	if err != nil {
		return nil, chTargetError(err, rec)
	}
	defer rows.Close()
	types := rows.ColumnTypes()
	names := rows.Columns()
	if len(names) != len(columns) || len(types) != len(columns) {
		return nil, ErrQueryDisclosureBlocked
	}
	ptr := make([]any, len(columns))
	for i, col := range columns {
		if names[i] != col.Name || types[i].DatabaseTypeName() != col.DatabaseType {
			return nil, ErrQueryDisclosureBlocked
		}
		switch col.DatabaseType {
		case "UInt32":
			ptr[i] = new(uint32)
		case "UInt64":
			ptr[i] = new(uint64)
		case "Float64":
			ptr[i] = new(float64)
		case "Date":
			ptr[i] = new(time.Time)
		case "String":
			ptr[i] = new(string)
		case "Nullable(String)":
			ptr[i] = new(*string)
		default:
			if !chTimestamp(col.DatabaseType) {
				return nil, ErrQueryDisclosureBlocked
			}
			ptr[i] = new(time.Time)
		}
	}
	values := [][]any{}
	for rows.Next() {
		if len(values) >= limit {
			return nil, ErrQueryResultTooLarge
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, ErrQueryBackendFailure
		}
		row := make([]any, len(columns))
		for i, v := range ptr {
			var text *string
			switch p := v.(type) {
			case *uint32:
				row[i] = *p
			case *uint64:
				row[i] = strconv.FormatUint(*p, 10)
			case *float64:
				if math.IsNaN(*p) || math.IsInf(*p, 0) {
					row[i] = nil
				} else {
					row[i] = *p
				}
			case *time.Time:
				if columns[i].DatabaseType == "Date" {
					row[i] = p.Format(time.DateOnly)
				} else {
					row[i] = p.UTC().Format(time.RFC3339)
				}
			case *string:
				text = p
			case **string:
				text = *p
			}
			if text != nil {
				if len(*text) > 1024 || !utf8.ValidString(*text) {
					return nil, ErrQueryResultTooLarge
				}
				row[i] = strings.Clone(*text)
			}
		}
		values = append(values, row)
	}
	if err := rows.Err(); err != nil {
		return nil, chTargetError(err, rec)
	}
	if err := rows.Close(); err != nil {
		return nil, chTargetError(err, rec)
	}
	rec.RemoteState = model.QueryExecutionRemoteCompleted
	return values, nil
}

func chTargetError(err error, rec *model.QueryExecutionRecord) error {
	var ex *ch.Exception
	if errors.As(err, &ex) {
		rec.RemoteState = model.QueryExecutionRemoteStopped
		switch ex.Code {
		case 159:
			return context.DeadlineExceeded
		case 158, 396, 241:
			return ErrQueryResultTooLarge
		case 497:
			return ErrQueryNotAllowed
		}
	}
	return ErrQueryBackendFailure
}
