package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/dataclassification"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

// Controlled sentinel for stale discovery apply conflicts.
var (
	ErrDisclosureDiscoveryStale = errors.New("disclosure discovery snapshot changed; re-scan before applying tightening actions")
)

// DisclosureDiscoveryStore reads existing policies for a target scope and
// atomically tightens selected exposed_raw rows.
type DisclosureDiscoveryStore interface {
	ListPoliciesByScope(ctx context.Context, targetResourceID uint64, database, schema string) ([]model.ResultDisclosurePolicy, error)
	RecordDiscoveryScanAudit(ctx context.Context, actorUserID, targetResourceID uint64, changes []model.AuditChange) error
	ApplyTighteningBatchWithAudit(ctx context.Context, actorUserID, targetResourceID uint64, database, schema string, items []model.DisclosureDiscoveryApplyItem) (model.DisclosureDiscoveryApplyResponse, error)
}

// DisclosureCatalogNotesReader loads team Data Dictionary business notes and
// tags for columns across the bounded set of scanned tables in one exact
// (targetResourceID, database, schema) scope.
type DisclosureCatalogNotesReader interface {
	ListColumnNotesByScope(ctx context.Context, targetResourceID uint64, database, schema string, tableNames []string) ([]model.SchemaCatalogNote, error)
}

// DisclosureDiscoveryService scans read-only column metadata (zero row reads),
// enriched with team Data Dictionary business notes/tags, and lets
// administrators atomically tighten exposed_raw policies or explicitly mask
// unconfigured_blocked sensitive columns in bulk.
type DisclosureDiscoveryService struct {
	access        *TargetAccessResolver
	store         DisclosureDiscoveryStore
	notesReader   DisclosureCatalogNotesReader
	poolCache     *TargetPoolCache
	clock         Clock
	onDiscovery   func(engine, action string)
	mysqlDBOpener func(dsn string) (*sql.DB, func(), error)
	catalogFn     func(ctx context.Context, bound BoundTargetAccess, database, schema string) ([]dataclassification.ColumnMetadata, bool, int, error)
}

// NewDisclosureDiscoveryService constructs a DisclosureDiscoveryService.
func NewDisclosureDiscoveryService(
	access *TargetAccessResolver,
	store DisclosureDiscoveryStore,
	clock Clock,
) *DisclosureDiscoveryService {
	if clock == nil {
		clock = realSystemClock{}
	}
	svc := &DisclosureDiscoveryService{
		access: access,
		store:  store,
		clock:  clock,
	}
	svc.catalogFn = svc.readCatalogColumns
	return svc
}

// WithTargetPoolCache attaches the shared bounded target pool cache.
func (s *DisclosureDiscoveryService) WithTargetPoolCache(cache *TargetPoolCache) *DisclosureDiscoveryService {
	if s != nil {
		s.poolCache = cache
	}
	return s
}

// WithCatalogNotesReader attaches the Data Dictionary notes reader so Discover
// enriches metadata classification with team business notes and tags.
func (s *DisclosureDiscoveryService) WithCatalogNotesReader(reader DisclosureCatalogNotesReader) *DisclosureDiscoveryService {
	if s != nil {
		s.notesReader = reader
	}
	return s
}

// WithMetricsObserver attaches a zero-DB-scrape low-cardinality telemetry callback.
func (s *DisclosureDiscoveryService) WithMetricsObserver(fn func(engine, action string)) *DisclosureDiscoveryService {
	if s != nil {
		s.onDiscovery = fn
	}
	return s
}

func (s *DisclosureDiscoveryService) observeDiscovery(engine, action string) {
	if s != nil && s.onDiscovery != nil {
		s.onDiscovery(engine, action)
	}
}

// Discover performs read-only column metadata classification for an authorized
// admin actor, cross-references existing query_result_disclosure_policies, and
// emits a counts-only audit event.
func (s *DisclosureDiscoveryService) Discover(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.DisclosureDiscoveryRequest,
) (model.DisclosureDiscoveryResponse, error) {
	if actor.ID == 0 || actor.Role != "admin" {
		return model.DisclosureDiscoveryResponse{}, ErrQueryCredentialForbidden
	}
	resp, err := s.runDiscoveryScan(ctx, actor, req, true)
	if err != nil {
		s.observeDiscovery(resp.Engine, "error")
		return resp, err
	}
	s.observeDiscovery(resp.Engine, "scanned")
	return resp, nil
}

// ApplySuggestions re-scans live catalog + current policy rows, verifies
// expectedScanSha256 and that every requested item is currently exposed_raw, then
// atomically tightens (raw_copy_allowed -> masked_no_copy or delete_policy) in
// a single control-plane transaction.
func (s *DisclosureDiscoveryService) ApplySuggestions(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.DisclosureDiscoveryApplyRequest,
) (model.DisclosureDiscoveryApplyResponse, error) {
	var empty model.DisclosureDiscoveryApplyResponse
	if actor.ID == 0 || actor.Role != "admin" {
		return empty, ErrQueryCredentialForbidden
	}
	if err := req.Validate(); err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	scan, err := s.runDiscoveryScan(ctx, actor, model.DisclosureDiscoveryRequest{
		TargetResourceID: req.TargetResourceID,
		DatabaseName:     req.DatabaseName,
		SchemaName:       req.SchemaName,
	}, false)
	if err != nil {
		s.observeDiscovery(scan.Engine, "error")
		return empty, err
	}
	if scan.ScanSHA256 != strings.TrimSpace(req.ExpectedScanSHA256) {
		return empty, ErrDisclosureDiscoveryStale
	}

	canonicalTarget := model.QueryTarget{
		ResourceID: scan.TargetResourceID,
		ConnectionContext: model.QueryTargetConnectionContext{
			Engine: canonicalDisclosureEngine(scan.Engine),
		},
	}
	byKey := make(map[string]model.DisclosureDiscoveryItem, len(scan.Items))
	for _, it := range scan.Items {
		byKey[it.ObjectName+"\x00"+it.ColumnName] = it
	}
	for _, sel := range req.Items {
		if err := validatePolicyScope(canonicalTarget, scan.SchemaName, scan.DatabaseName, sel.ObjectName, sel.ColumnName); err != nil {
			return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		found, ok := byKey[sel.ObjectName+"\x00"+sel.ColumnName]
		if !ok {
			return empty, ErrDisclosureDiscoveryStale
		}
		if !found.Actionable {
			return empty, fmt.Errorf("%w: column %s.%s is not actionable in state %s", ErrValidationFailed, sel.ObjectName, sel.ColumnName, found.PolicyState)
		}
		switch found.PolicyState {
		case model.DisclosureDiscoveryStateExposedRaw:
			if found.CurrentPolicyID == nil {
				return empty, ErrDisclosureDiscoveryStale
			}
			if sel.PolicyID == 0 {
				return empty, fmt.Errorf("%w: policyId is required for exposed_raw column %s.%s", ErrValidationFailed, sel.ObjectName, sel.ColumnName)
			}
			if *found.CurrentPolicyID != sel.PolicyID {
				return empty, ErrDisclosureDiscoveryStale
			}
		case model.DisclosureDiscoveryStateUnconfiguredBlocked:
			if found.CurrentPolicyID != nil {
				return empty, ErrDisclosureDiscoveryStale
			}
			if sel.PolicyID != 0 {
				return empty, fmt.Errorf("%w: policyId must be omitted or 0 for unconfigured_blocked column %s.%s", ErrValidationFailed, sel.ObjectName, sel.ColumnName)
			}
			if !model.IsDisclosureMaskAction(sel.Action) {
				return empty, fmt.Errorf("%w: unconfigured_blocked column %s.%s only supports mask actions", ErrValidationFailed, sel.ObjectName, sel.ColumnName)
			}
		default:
			return empty, fmt.Errorf("%w: column %s.%s cannot be modified in state %s", ErrValidationFailed, sel.ObjectName, sel.ColumnName, found.PolicyState)
		}
	}

	applied, err := s.store.ApplyTighteningBatchWithAudit(ctx, actor.ID, req.TargetResourceID, scan.DatabaseName, scan.SchemaName, req.Items)
	if err != nil {
		s.observeDiscovery(scan.Engine, "error")
		return empty, err
	}
	s.observeDiscovery(scan.Engine, "applied")
	return applied, nil
}

func (s *DisclosureDiscoveryService) runDiscoveryScan(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.DisclosureDiscoveryRequest,
	writeAudit bool,
) (model.DisclosureDiscoveryResponse, error) {
	var empty model.DisclosureDiscoveryResponse
	if s == nil || s.access == nil || s.store == nil {
		return empty, ErrSchemaBackendError
	}
	if err := req.Validate(); err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	target, err := s.access.ResolveTarget(ctx, req.TargetResourceID)
	if err != nil {
		return empty, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return empty, err
	}

	engine := normalizeEngineName(target.ConnectionContext.Engine)
	if engine != "mysql" && engine != "tidb" && !isPGEngine(engine) {
		return empty, fmt.Errorf("%w: sensitive column discovery supports mysql, tidb, and postgresql targets", ErrValidationFailed)
	}
	empty.Engine = engine

	dbName := strings.TrimSpace(req.DatabaseName)
	schemaName := strings.TrimSpace(req.SchemaName)
	if isPGEngine(engine) {
		if schemaName == "" {
			return empty, fmt.Errorf("%w: schemaName is required for postgresql disclosure discovery", ErrValidationFailed)
		}
		if isPGSystemSchema(schemaName) {
			return empty, fmt.Errorf("%w: system schemas cannot be scanned for disclosure discovery", ErrValidationFailed)
		}
	} else {
		if schemaName != "" {
			return empty, fmt.Errorf("%w: schemaName must be empty for %s targets", ErrValidationFailed, engine)
		}
		if isMySQLSystemSchema(dbName) {
			return empty, fmt.Errorf("%w: system databases cannot be scanned for disclosure discovery", ErrValidationFailed)
		}
	}

	bound, err := s.access.ResolveMetadata(ctx, actor.ID, target.ResourceID, dbName)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return empty, ErrQueryTargetNotFound
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			return empty, fmt.Errorf("%w: %s", ErrSchemaNotAllowed, accessErr.Error())
		}
		return empty, err
	}
	if err := requireMFAForProductionTarget(ctx, bound.Target); err != nil {
		return empty, err
	}
	if !isPGEngine(engine) {
		dsnCfg, parseErr := mysqldriver.ParseDSN(bound.dsn)
		if parseErr != nil || dsnCfg.MultiStatements {
			return empty, fmt.Errorf("%w: target DSN fails multi-statement safety check", ErrSchemaNotAllowed)
		}
		if dsnCfg.DBName != "" && dsnCfg.DBName != dbName {
			return empty, fmt.Errorf("%w: databaseName must match bound MySQL connection database %q", ErrValidationFailed, dsnCfg.DBName)
		}
	}

	scanCtx, cancel := context.WithTimeout(ctx, precheckProdTimeout)
	defer cancel()

	cols, truncated, tableCount, err := s.catalogFn(scanCtx, bound, dbName, schemaName)
	if err != nil {
		return empty, err
	}

	policies, err := s.store.ListPoliciesByScope(ctx, target.ResourceID, dbName, schemaName)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}
	type colScopeKey struct {
		obj string
		col string
	}
	polMap := make(map[colScopeKey]model.ResultDisclosurePolicy, len(policies))
	for _, p := range policies {
		polMap[colScopeKey{obj: p.ObjectName, col: p.ColumnName}] = p
	}

	notesMap := make(map[colScopeKey]model.SchemaCatalogNote)
	if s.notesReader != nil && len(cols) > 0 {
		scannedTablesSet := make(map[string]struct{}, tableCount)
		scannedTables := make([]string, 0, tableCount)
		for _, col := range cols {
			if col.TableName == "" {
				continue
			}
			if _, seen := scannedTablesSet[col.TableName]; !seen {
				scannedTablesSet[col.TableName] = struct{}{}
				scannedTables = append(scannedTables, col.TableName)
			}
		}
		slices.Sort(scannedTables)
		if len(scannedTables) > 0 {
			notes, nErr := s.notesReader.ListColumnNotesByScope(ctx, target.ResourceID, dbName, schemaName, scannedTables)
			if nErr != nil {
				return empty, fmt.Errorf("%w: %v", ErrSchemaBackendError, nErr)
			}
			for _, n := range notes {
				if n.Column != "" {
					notesMap[colScopeKey{obj: n.Table, col: n.Column}] = n
				}
			}
		}
	}

	canonicalTarget := target
	canonicalTarget.ConnectionContext.Engine = canonicalDisclosureEngine(engine)

	items := make([]model.DisclosureDiscoveryItem, 0)
	summary := model.DisclosureDiscoverySummary{
		ScannedTables:  tableCount,
		ScannedColumns: len(cols),
	}
	for _, col := range cols {
		if note, hasNote := notesMap[colScopeKey{obj: col.TableName, col: col.ColumnName}]; hasNote {
			col.BusinessNote = note.BusinessNote
			col.Tags = note.Tags
		}
		match, hit := dataclassification.Classify(col)
		if !hit {
			continue
		}
		summary.SensitiveColumns++
		if match.MatchSource == dataclassification.MatchSourceBusinessNote || match.MatchSource == dataclassification.MatchSourceTag {
			summary.BusinessNoteMatched++
		}
		item := model.DisclosureDiscoveryItem{
			ObjectName:   col.TableName,
			ColumnName:   col.ColumnName,
			DataType:     col.DataType,
			RuleID:       match.RuleID,
			Category:     match.Category,
			Confidence:   match.Confidence,
			Reason:       match.Reason,
			MatchSource:  match.MatchSource,
			BusinessNote: strings.TrimSpace(col.BusinessNote),
		}
		if len(col.Tags) > 0 {
			item.Tags = slices.Clone(col.Tags)
		}
		if pol, exists := polMap[colScopeKey{obj: col.TableName, col: col.ColumnName}]; exists {
			pid := pol.ID
			item.CurrentPolicyID = &pid
			item.CurrentMode = pol.Mode
			switch pol.Mode {
			case model.ResultDisclosureRawCopyAllowed:
				item.PolicyState = model.DisclosureDiscoveryStateExposedRaw
				item.Actionable = true
				item.AllowedActions = []string{model.DisclosureTightenToMasked, model.DisclosureTightenDeleteRow}
				if match.CredentialRisk {
					item.RecommendedAction = model.DisclosureTightenDeleteRow
				} else {
					item.RecommendedAction = model.DisclosureTightenToMasked
				}
				summary.ExposedRawCount++
				summary.ActionableExposedRaw++
			case model.ResultDisclosureMaskedNoCopy:
				item.PolicyState = model.DisclosureDiscoveryStateAlreadyMasked
				item.Actionable = false
				item.AllowedActions = []string{}
				item.RecommendedAction = model.DisclosureRecommendKeepMask
				summary.AlreadyMaskedCount++
			default:
				item.PolicyState = model.DisclosureDiscoveryStateUnconfiguredBlocked
				item.CurrentMode = model.ResultDisclosureBlocked
				item.Actionable = false
				item.AllowedActions = []string{}
				item.RecommendedAction = model.DisclosureRecommendKeepBlk
				summary.UnconfiguredBlocked++
			}
		} else {
			item.PolicyState = model.DisclosureDiscoveryStateUnconfiguredBlocked
			item.CurrentMode = model.ResultDisclosureBlocked
			// Only declare an absent column actionable if the canonical
			// engine-specific policy management APIs can create AND later
			// update/delete a policy for this exact identifier tuple.
			if validatePolicyScope(canonicalTarget, schemaName, dbName, col.TableName, col.ColumnName) == nil {
				item.Actionable = true
				item.AllowedActions = []string{model.DisclosureTightenToMasked}
				if match.CredentialRisk {
					item.RecommendedAction = model.DisclosureRecommendKeepBlk
				} else {
					item.RecommendedAction = model.DisclosureTightenToMasked
				}
			} else {
				item.Actionable = false
				item.AllowedActions = []string{}
				item.RecommendedAction = model.DisclosureRecommendKeepBlk
			}
			summary.UnconfiguredBlocked++
		}
		items = append(items, item)
	}

	// Sort deterministically: exposed_raw first, then credential/high confidence, then table/column.
	slices.SortFunc(items, func(a, b model.DisclosureDiscoveryItem) int {
		if ra, rb := discoveryStateRank(a.PolicyState), discoveryStateRank(b.PolicyState); ra != rb {
			return ra - rb
		}
		if c := strings.Compare(a.ObjectName, b.ObjectName); c != 0 {
			return c
		}
		return strings.Compare(a.ColumnName, b.ColumnName)
	})

	scanSHA, err := computeDiscoveryScanSHA256(target.ResourceID, dbName, schemaName, truncated, items)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}

	resp := model.DisclosureDiscoveryResponse{
		RuleVersion:      dataclassification.RuleVersion,
		TargetResourceID: target.ResourceID,
		Engine:           engine,
		DatabaseName:     dbName,
		SchemaName:       schemaName,
		Truncated:        truncated,
		ScanSHA256:       scanSHA,
		Summary:          summary,
		Items:            items,
	}

	if writeAudit {
		evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
		defer finish()
		auditChanges := []model.AuditChange{
			{Field: "scannedTables", Operation: model.AuditChangeAdd, After: summary.ScannedTables},
			{Field: "scannedColumns", Operation: model.AuditChangeAdd, After: summary.ScannedColumns},
			{Field: "sensitiveColumns", Operation: model.AuditChangeAdd, After: summary.SensitiveColumns},
			{Field: "exposedRawCount", Operation: model.AuditChangeAdd, After: summary.ExposedRawCount},
			{Field: "unconfiguredBlockedCount", Operation: model.AuditChangeAdd, After: summary.UnconfiguredBlocked},
			{Field: "alreadyMaskedCount", Operation: model.AuditChangeAdd, After: summary.AlreadyMaskedCount},
			{Field: "truncated", Operation: model.AuditChangeAdd, After: truncated},
		}
		if aErr := s.store.RecordDiscoveryScanAudit(evidenceCtx, actor.ID, target.ResourceID, auditChanges); aErr != nil {
			return empty, ErrSchemaBackendError
		}
	}

	return resp, nil
}

func discoveryStateRank(state string) int {
	switch state {
	case model.DisclosureDiscoveryStateExposedRaw:
		return 0
	case model.DisclosureDiscoveryStateUnconfiguredBlocked:
		return 1
	default:
		return 2
	}
}

func canonicalDisclosureEngine(engine string) string {
	if isPGEngine(engine) {
		return "postgresql"
	}
	return engine
}

func computeDiscoveryScanSHA256(
	targetID uint64,
	dbName, schemaName string,
	truncated bool,
	items []model.DisclosureDiscoveryItem,
) (string, error) {
	type hashItem struct {
		ObjectName      string   `json:"objectName"`
		ColumnName      string   `json:"columnName"`
		DataType        string   `json:"dataType"`
		RuleID          string   `json:"ruleId"`
		MatchSource     string   `json:"matchSource"`
		BusinessNote    string   `json:"businessNote"`
		Tags            []string `json:"tags,omitempty"`
		PolicyState     string   `json:"policyState"`
		CurrentPolicyID *uint64  `json:"currentPolicyId,omitempty"`
		CurrentMode     string   `json:"currentMode"`
		Actionable      bool     `json:"actionable"`
	}
	payloadItems := make([]hashItem, 0, len(items))
	for _, it := range items {
		var sortedTags []string
		if len(it.Tags) > 0 {
			sortedTags = slices.Clone(it.Tags)
			slices.Sort(sortedTags)
		}
		payloadItems = append(payloadItems, hashItem{
			ObjectName:      it.ObjectName,
			ColumnName:      it.ColumnName,
			DataType:        it.DataType,
			RuleID:          it.RuleID,
			MatchSource:     it.MatchSource,
			BusinessNote:    it.BusinessNote,
			Tags:            sortedTags,
			PolicyState:     it.PolicyState,
			CurrentPolicyID: it.CurrentPolicyID,
			CurrentMode:     string(it.CurrentMode),
			Actionable:      it.Actionable,
		})
	}
	raw, err := json.Marshal(struct {
		RuleVersion string     `json:"ruleVersion"`
		TargetID    uint64     `json:"targetId"`
		Database    string     `json:"database"`
		Schema      string     `json:"schema"`
		Truncated   bool       `json:"truncated"`
		Items       []hashItem `json:"items"`
	}{
		RuleVersion: dataclassification.RuleVersion,
		TargetID:    targetID,
		Database:    dbName,
		Schema:      schemaName,
		Truncated:   truncated,
		Items:       payloadItems,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *DisclosureDiscoveryService) readCatalogColumns(
	ctx context.Context,
	bound BoundTargetAccess,
	database, schema string,
) ([]dataclassification.ColumnMetadata, bool, int, error) {
	if bound.pgConfig != nil {
		return s.readPGCatalogColumns(ctx, bound, database, schema)
	}
	return s.readMySQLCatalogColumns(ctx, bound, database)
}

func (s *DisclosureDiscoveryService) readMySQLCatalogColumns(
	ctx context.Context,
	bound BoundTargetAccess,
	database string,
) ([]dataclassification.ColumnMetadata, bool, int, error) {
	var (
		db      *sql.DB
		release func()
		err     error
	)
	if s.mysqlDBOpener != nil {
		db, release, err = s.mysqlDBOpener(bound.dsn)
	} else if s.poolCache != nil {
		db, release, err = s.poolCache.AcquireMySQL(bound.dsn)
	} else {
		db, err = sql.Open("mysql", bound.dsn)
		if err == nil {
			release = func() { _ = db.Close() }
		}
	}
	if err != nil {
		return nil, false, 0, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}
	defer release()

	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return nil, false, 0, mapDiffTargetError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = BINARY ? LIMIT 1`, database).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, 0, fmt.Errorf("%w: database %q not found", ErrSchemaNotFound, database)
		}
		return nil, false, 0, mapDiffTargetError(ctx, err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT BINARY c.TABLE_NAME,
		       BINARY c.COLUMN_NAME,
		       COALESCE(c.COLUMN_TYPE, ''),
		       LEFT(COALESCE(c.COLUMN_COMMENT, ''), 256)
		FROM information_schema.COLUMNS c
		JOIN information_schema.TABLES t
		  ON t.TABLE_SCHEMA = c.TABLE_SCHEMA
		 AND BINARY t.TABLE_NAME = BINARY c.TABLE_NAME
		 AND t.TABLE_TYPE = 'BASE TABLE'
		WHERE c.TABLE_SCHEMA = BINARY ?
		ORDER BY BINARY c.TABLE_NAME, c.ORDINAL_POSITION
		LIMIT ?
	`, database, maxCatalogColumnScanRows)
	if err != nil {
		return nil, false, 0, mapDiffTargetError(ctx, err)
	}
	defer rows.Close()

	var (
		out         []dataclassification.ColumnMetadata
		truncated   bool
		tablesSeen  = make(map[string]struct{})
		perTblCount = make(map[string]int)
	)
	for rows.Next() {
		var tbl, col, dt, comment string
		if sErr := rows.Scan(&tbl, &col, &dt, &comment); sErr != nil {
			return nil, false, 0, mapDiffTargetError(ctx, sErr)
		}
		if len(out) >= maxCatalogColumnScanRows-1 {
			truncated = true
			continue
		}
		if _, seen := tablesSeen[tbl]; !seen {
			if len(tablesSeen) >= schemadiff.MaxTablesPerSide {
				truncated = true
				continue
			}
			tablesSeen[tbl] = struct{}{}
		}
		if perTblCount[tbl] >= schemadiff.MaxColumnsPerTable {
			truncated = true
			continue
		}
		perTblCount[tbl]++
		out = append(out, dataclassification.ColumnMetadata{
			TableName:  tbl,
			ColumnName: col,
			DataType:   dt,
			Comment:    comment,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, mapDiffTargetError(ctx, err)
	}
	return out, truncated, len(tablesSeen), nil
}

func (s *DisclosureDiscoveryService) readPGCatalogColumns(
	ctx context.Context,
	bound BoundTargetAccess,
	database, schema string,
) ([]dataclassification.ColumnMetadata, bool, int, error) {
	var (
		out         []dataclassification.ColumnMetadata
		truncated   bool
		tablesSeen  = make(map[string]struct{})
		perTblCount = make(map[string]int)
	)
	err := withPGSchemaPooled(ctx, s.poolCache, bound.pgConfig, database, func(txCtx context.Context, tx pgx.Tx) error {
		var nsOID uint32
		if err := tx.QueryRow(txCtx, `SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = $1 LIMIT 1`, schema).Scan(&nsOID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: schema %q not found", ErrSchemaNotFound, schema)
			}
			return err
		}
		rows, err := tx.Query(txCtx, `
			SELECT c.relname::text,
			       a.attname::text,
			       pg_catalog.format_type(a.atttypid, a.atttypmod),
			       LEFT(COALESCE(pg_catalog.col_description(a.attrelid, a.attnum), ''), 256)
			FROM pg_catalog.pg_attribute a
			JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
			WHERE c.relnamespace = $1
			  AND c.relkind IN ('r', 'p')
			  AND c.relispartition = false
			  AND a.attnum > 0
			  AND NOT a.attisdropped
			ORDER BY c.relname::text COLLATE "C", a.attnum
			LIMIT $2
		`, nsOID, maxCatalogColumnScanRows)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tbl, col, dt, comment string
			if sErr := rows.Scan(&tbl, &col, &dt, &comment); sErr != nil {
				return sErr
			}
			if len(out) >= maxCatalogColumnScanRows-1 {
				truncated = true
				continue
			}
			if _, seen := tablesSeen[tbl]; !seen {
				if len(tablesSeen) >= schemadiff.MaxTablesPerSide {
					truncated = true
					continue
				}
				tablesSeen[tbl] = struct{}{}
			}
			if perTblCount[tbl] >= schemadiff.MaxColumnsPerTable {
				truncated = true
				continue
			}
			perTblCount[tbl]++
			out = append(out, dataclassification.ColumnMetadata{
				TableName:  tbl,
				ColumnName: col,
				DataType:   dt,
				Comment:    comment,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, 0, err
	}
	return out, truncated, len(tablesSeen), nil
}
