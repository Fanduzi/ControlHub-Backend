package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/fan/controlhub/internal/model"
)

const auditSchemaERGraphRead = "query.schema.er_graph.read"

var (
	ErrDataDictionaryNoteNotFound     = errors.New("schema catalog note not found")
	ErrDataDictionaryResourceNotFound = errors.New("database target not found")
	ErrDataDictionaryForbidden        = errors.New("editor or admin role is required")
	ErrFavoriteTableLimitExceeded     = errors.New("maximum of 100 favorite tables per user reached")
)

// DataDictionaryCatalogReader is the narrow read-only seam consumed by
// QuerySchemaService.SearchCatalog to enrich live schema matches and merge
// matching team business notes without coupling to mutation paths.
type DataDictionaryCatalogReader interface {
	SearchScopedNotes(ctx context.Context, environmentID uint64, targetIDs []uint64, query string, limit int) ([]model.SchemaCatalogNote, error)
	ListNotesForTargets(ctx context.Context, targetIDs []uint64) ([]model.SchemaCatalogNote, error)
	ListFavoriteTableKeysForUser(ctx context.Context, userID uint64) (map[model.TableIdentityKey]bool, error)
}

// DataDictionaryRepository persists team business notes and personal favorite
// tables while enforcing live AccessScope at the SQL boundary.
type DataDictionaryRepository interface {
	DataDictionaryCatalogReader
	ListNotes(ctx context.Context, filter model.SchemaCatalogNoteFilter) ([]model.SchemaCatalogNote, error)
	UpsertNoteWithAudit(ctx context.Context, actorUserID uint64, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error)
	DeleteNoteWithAudit(ctx context.Context, actorUserID uint64, noteID uint64) error
	ListFavorites(ctx context.Context, userID uint64, limit int) ([]model.FavoriteTable, error)
	UpsertFavorite(ctx context.Context, userID uint64, req model.FavoriteTableUpsertRequest, maxPerUser int) (model.FavoriteTable, error)
	DeleteFavorite(ctx context.Context, userID uint64, key model.FavoriteTableDeleteKey) error
}

// DataDictionaryService orchestrates team business notes, personal favorite
// tables, and database-wide ER diagram generation.
type DataDictionaryService struct {
	repo        DataDictionaryRepository
	access      *TargetAccessResolver
	connections QueryConnectionLister
	audit       QueryExecutionRepository
	poolCache   *TargetPoolCache
	erInspector erGraphInspector
}

// NewDataDictionaryService wires DataDictionaryService with its dependencies.
func NewDataDictionaryService(
	repo DataDictionaryRepository,
	access *TargetAccessResolver,
	audit QueryExecutionRepository,
) *DataDictionaryService {
	return &DataDictionaryService{
		repo:   repo,
		access: access,
		audit:  audit,
	}
}

// WithTargetPoolCache enables bounded target connection pool reuse for ER graph reads.
func (s *DataDictionaryService) WithTargetPoolCache(cache *TargetPoolCache) *DataDictionaryService {
	s.poolCache = cache
	return s
}

// WithConnectionLister enables optional PostgreSQL database auto-selection when
// GET /query-targets/{id}/er-graph omits the database parameter on a PG target.
func (s *DataDictionaryService) WithConnectionLister(lister QueryConnectionLister) *DataDictionaryService {
	s.connections = lister
	return s
}

func (s *DataDictionaryService) inspector() erGraphInspector {
	if s.erInspector != nil {
		return s.erInspector
	}
	return liveERGraphInspector{poolCache: s.poolCache}
}

// ListNotes returns team business notes visible under the caller's live AccessScope.
func (s *DataDictionaryService) ListNotes(ctx context.Context, filter model.SchemaCatalogNoteFilter) (model.SchemaCatalogNoteListResponse, error) {
	if s == nil || s.repo == nil {
		return model.SchemaCatalogNoteListResponse{}, errors.New("data dictionary repository unavailable")
	}
	filter.Database = strings.TrimSpace(filter.Database)
	filter.Schema = strings.TrimSpace(filter.Schema)
	filter.Table = strings.TrimSpace(filter.Table)
	filter.Query = strings.TrimSpace(filter.Query)
	if !utf8.ValidString(filter.Database) || utf8.RuneCountInString(filter.Database) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(filter.Database, 0) {
		return model.SchemaCatalogNoteListResponse{}, fmt.Errorf("%w: invalid database filter", ErrValidationFailed)
	}
	if !utf8.ValidString(filter.Schema) || utf8.RuneCountInString(filter.Schema) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(filter.Schema, 0) {
		return model.SchemaCatalogNoteListResponse{}, fmt.Errorf("%w: invalid schema filter", ErrValidationFailed)
	}
	if !utf8.ValidString(filter.Table) || utf8.RuneCountInString(filter.Table) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(filter.Table, 0) {
		return model.SchemaCatalogNoteListResponse{}, fmt.Errorf("%w: invalid table filter", ErrValidationFailed)
	}
	if !utf8.ValidString(filter.Query) || utf8.RuneCountInString(filter.Query) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(filter.Query, 0) {
		return model.SchemaCatalogNoteListResponse{}, fmt.Errorf("%w: invalid q filter", ErrValidationFailed)
	}
	if filter.Limit <= 0 || filter.Limit > model.SchemaCatalogNotesListLimit {
		filter.Limit = model.SchemaCatalogNotesListLimit
	}
	items, err := s.repo.ListNotes(ctx, filter)
	if err != nil {
		return model.SchemaCatalogNoteListResponse{}, err
	}
	if items == nil {
		items = []model.SchemaCatalogNote{}
	}
	for i := range items {
		if items[i].Tags == nil {
			items[i].Tags = []string{}
		}
	}
	return model.SchemaCatalogNoteListResponse{Items: items}, nil
}

// UpsertNote creates or updates a team business note (editor/admin only) and emits
// an atomic schema_catalog.note.upserted audit event.
func (s *DataDictionaryService) UpsertNote(ctx context.Context, actor AuthenticatedUser, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error) {
	if s == nil || s.repo == nil {
		return model.SchemaCatalogNote{}, errors.New("data dictionary repository unavailable")
	}
	if actor.Role != "editor" && actor.Role != "admin" {
		return model.SchemaCatalogNote{}, ErrDataDictionaryForbidden
	}
	if err := req.NormalizeAndValidate(); err != nil {
		return model.SchemaCatalogNote{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	note, err := s.repo.UpsertNoteWithAudit(ctx, actor.ID, req)
	if err != nil {
		return model.SchemaCatalogNote{}, err
	}
	if note.Tags == nil {
		note.Tags = []string{}
	}
	return note, nil
}

// DeleteNote removes a team business note (editor/admin only, live AccessScope checked)
// and emits an atomic schema_catalog.note.deleted audit event.
func (s *DataDictionaryService) DeleteNote(ctx context.Context, actor AuthenticatedUser, noteID uint64) error {
	if s == nil || s.repo == nil {
		return errors.New("data dictionary repository unavailable")
	}
	if actor.Role != "editor" && actor.Role != "admin" {
		return ErrDataDictionaryForbidden
	}
	if noteID == 0 {
		return fmt.Errorf("%w: note id must be a positive integer", ErrValidationFailed)
	}
	return s.repo.DeleteNoteWithAudit(ctx, actor.ID, noteID)
}

// ListFavorites returns the caller's starred tables filtered by live AccessScope.
func (s *DataDictionaryService) ListFavorites(ctx context.Context, actor AuthenticatedUser) (model.FavoriteTableListResponse, error) {
	if s == nil || s.repo == nil {
		return model.FavoriteTableListResponse{}, errors.New("data dictionary repository unavailable")
	}
	items, err := s.repo.ListFavorites(ctx, actor.ID, model.FavoriteTablesMaxPerUser)
	if err != nil {
		return model.FavoriteTableListResponse{}, err
	}
	if items == nil {
		items = []model.FavoriteTable{}
	}
	return model.FavoriteTableListResponse{Items: items}, nil
}

// UpsertFavorite idempotently stars a table for the caller (any authenticated role,
// live AccessScope checked, capped at 100 favorites per user).
func (s *DataDictionaryService) UpsertFavorite(ctx context.Context, actor AuthenticatedUser, req model.FavoriteTableUpsertRequest) (model.FavoriteTable, error) {
	if s == nil || s.repo == nil {
		return model.FavoriteTable{}, errors.New("data dictionary repository unavailable")
	}
	if err := req.NormalizeAndValidate(); err != nil {
		return model.FavoriteTable{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.UpsertFavorite(ctx, actor.ID, req, model.FavoriteTablesMaxPerUser)
}

// DeleteFavorite removes one of the caller's own starred tables (idempotent).
func (s *DataDictionaryService) DeleteFavorite(ctx context.Context, actor AuthenticatedUser, key model.FavoriteTableDeleteKey) error {
	if s == nil || s.repo == nil {
		return errors.New("data dictionary repository unavailable")
	}
	if err := key.NormalizeAndValidate(); err != nil {
		return fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	return s.repo.DeleteFavorite(ctx, actor.ID, key)
}

// GetERGraph inspects a database target's tables, columns, comments, and physical FKs
// via its governed read-only credential, merges team business notes and caller favorite
// flags, and runs deterministic *_id naming-convention edge inference.
func (s *DataDictionaryService) GetERGraph(
	ctx context.Context,
	actor AuthenticatedUser,
	targetID uint64,
	database string,
	schema string,
	maxTables int,
) (model.ERGraphResponse, error) {
	if s == nil || s.access == nil {
		return model.ERGraphResponse{}, ErrSchemaBackendError
	}
	if targetID == 0 {
		return model.ERGraphResponse{}, ErrSchemaValidationFailed
	}
	if maxTables == 0 {
		maxTables = model.ERGraphDefaultMaxTables
	}
	if maxTables < 1 || maxTables > model.ERGraphMaxTablesCap {
		return model.ERGraphResponse{}, ErrSchemaValidationFailed
	}
	if !utf8.ValidString(database) || utf8.RuneCountInString(database) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(database, 0) {
		return model.ERGraphResponse{}, ErrSchemaValidationFailed
	}
	if !utf8.ValidString(schema) || utf8.RuneCountInString(schema) > model.SchemaCatalogIdentMaxRunes || strings.ContainsRune(schema, 0) {
		return model.ERGraphResponse{}, ErrSchemaValidationFailed
	}

	target, err := s.access.ResolveTarget(ctx, targetID)
	if err != nil {
		return model.ERGraphResponse{}, mapERAccessError(err)
	}
	engine := strings.ToLower(strings.TrimSpace(target.ConnectionContext.Engine))
	isPG := isPGEngine(engine)
	if !isPG && !isExecutableEngine(engine) {
		return model.ERGraphResponse{}, ErrSchemaNotAllowed
	}

	if !isPG {
		if database == "" || schema != "" {
			return model.ERGraphResponse{}, ErrSchemaValidationFailed
		}
	} else if database == "" {
		resolvedDB, pickErr := s.pickDefaultPGDatabase(ctx, targetID)
		if pickErr != nil {
			return model.ERGraphResponse{}, pickErr
		}
		database = resolvedDB
	}

	bound, err := s.access.ResolveMetadata(ctx, actor.ID, targetID, database)
	if err != nil {
		return model.ERGraphResponse{}, mapERAccessError(err)
	}

	var (
		snap       RawERGraphSnapshot
		inspectErr error
	)
	if isPG {
		defaultSchema := bound.Credential.DefaultSchema
		if defaultSchema == "" {
			defaultSchema = "public"
		}
		snap, inspectErr = s.inspector().InspectPG(ctx, bound.pgConfig, database, schema, defaultSchema, maxTables)
	} else {
		snap, inspectErr = s.inspector().InspectMySQL(ctx, bound.dsn, database, maxTables)
	}
	if inspectErr != nil {
		if s.audit != nil {
			_ = s.audit.InsertAuditEvent(ctx, actor.ID, targetID, auditSchemaERGraphRead, "failed")
		}
		return model.ERGraphResponse{}, mapERInspectorError(inspectErr)
	}

	if snap.Nodes == nil {
		snap.Nodes = []model.ERGraphNode{}
	}

	// Merge team business notes and caller favorite flags (live DB read, never cached across users).
	if s.repo != nil && len(snap.Nodes) > 0 {
		if notes, nErr := s.repo.ListNotes(ctx, model.SchemaCatalogNoteFilter{
			ResourceID: targetID,
			Database:   snap.Database,
			Schema:     snap.Schema,
			Limit:      1000,
		}); nErr == nil {
			tableNotes := make(map[string]model.SchemaCatalogNote, len(notes))
			colNotes := make(map[string]string, len(notes))
			for _, n := range notes {
				if n.Schema != snap.Schema {
					continue
				}
				if n.Column == "" {
					tableNotes[n.Table] = n
				} else {
					colNotes[n.Table+"\x00"+n.Column] = n.BusinessNote
				}
			}
			for i := range snap.Nodes {
				if tn, ok := tableNotes[snap.Nodes[i].Table]; ok {
					snap.Nodes[i].BusinessNote = tn.BusinessNote
					if len(tn.Tags) > 0 {
						tagsCopy := make([]string, len(tn.Tags))
						copy(tagsCopy, tn.Tags)
						snap.Nodes[i].Tags = tagsCopy
					}
				}
				for ci := range snap.Nodes[i].Columns {
					if cn, ok := colNotes[snap.Nodes[i].Table+"\x00"+snap.Nodes[i].Columns[ci].Name]; ok {
						snap.Nodes[i].Columns[ci].BusinessNote = cn
					}
				}
			}
		}

		if favKeys, fErr := s.repo.ListFavoriteTableKeysForUser(ctx, actor.ID); fErr == nil {
			for i := range snap.Nodes {
				key := model.TableIdentityKey{
					ResourceID: targetID,
					Database:   snap.Database,
					Schema:     snap.Schema,
					Table:      snap.Nodes[i].Table,
				}
				if favKeys[key] {
					snap.Nodes[i].IsFavorite = true
				}
			}
		}
	}

	edges := InferEREdges(engine, snap.Database, snap.Schema, snap.Nodes, snap.PhysicalEdges)
	if edges == nil {
		edges = []model.ERGraphEdge{}
	}

	if s.audit != nil {
		if aErr := s.audit.InsertAuditEvent(ctx, actor.ID, targetID, auditSchemaERGraphRead, "success"); aErr != nil {
			return model.ERGraphResponse{}, ErrSchemaBackendError
		}
	}

	return model.ERGraphResponse{
		TargetID:    targetID,
		Engine:      engine,
		Database:    snap.Database,
		Schema:      snap.Schema,
		Truncated:   snap.Truncated,
		TotalTables: snap.TotalTables,
		Nodes:       snap.Nodes,
		Edges:       edges,
	}, nil
}

func (s *DataDictionaryService) pickDefaultPGDatabase(ctx context.Context, targetID uint64) (string, error) {
	if s.connections == nil {
		return "", ErrSchemaValidationFailed
	}
	creds, err := s.connections.ListCredentials(ctx, targetID)
	if err != nil {
		return "", ErrSchemaBackendError
	}
	for _, c := range creds {
		if c.Enabled && c.DatabaseName != "" {
			return c.DatabaseName, nil
		}
	}
	if len(creds) > 0 {
		return "", ErrSchemaConnectionDisabled
	}
	return "", ErrSchemaConnectionNotFound
}

func mapERAccessError(err error) error {
	switch {
	case errors.Is(err, ErrQueryTargetNotFound):
		return ErrSchemaTargetNotFound
	case errors.Is(err, ErrSchemaValidationFailed),
		errors.Is(err, ErrSchemaConnectionNotFound),
		errors.Is(err, ErrSchemaConnectionDisabled),
		errors.Is(err, ErrSchemaBindingMismatch),
		errors.Is(err, ErrSchemaNotFound),
		errors.Is(err, ErrSchemaNotUsable),
		errors.Is(err, ErrPGVersionUnsupported):
		return err
	default:
		return ErrSchemaNotAllowed
	}
}

func mapERInspectorError(err error) error {
	switch {
	case errors.Is(err, ErrSchemaValidationFailed),
		errors.Is(err, ErrSchemaNotFound),
		errors.Is(err, ErrSchemaNotUsable),
		errors.Is(err, ErrSchemaBindingMismatch),
		errors.Is(err, ErrPGVersionUnsupported),
		errors.Is(err, ErrSchemaTimeout),
		errors.Is(err, ErrSchemaBackendError):
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ErrSchemaTimeout
	default:
		return ErrSchemaBackendError
	}
}
