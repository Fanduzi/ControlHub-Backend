package service

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	ast "github.com/AfterShip/clickhouse-sql-parser/parser"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// TeamSQLSnippetRepository persists governed cross-target read-only SQL snippets
// under live AccessScope enforcement, optimistic concurrency, and atomic audits.
type TeamSQLSnippetRepository interface {
	ListTeamSQLSnippets(ctx context.Context, q model.TeamSQLSnippetListQuery) ([]model.TeamSQLSnippet, int, error)
	GetTeamSQLSnippetByID(ctx context.Context, id uint64) (model.TeamSQLSnippet, error)
	CreateTeamSQLSnippetWithAudit(ctx context.Context, actor AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error)
	UpdateTeamSQLSnippetWithAudit(
		ctx context.Context,
		actor AuthenticatedUser,
		id uint64,
		req model.TeamSQLSnippetPatchRequest,
		validateSQL func(engineType, statement string) error,
	) (model.TeamSQLSnippet, error)
	DeleteTeamSQLSnippetWithAudit(ctx context.Context, actor AuthenticatedUser, id uint64) (string, error)
}

// TeamSQLSnippetMetricsObserver records bounded-cardinality snippet mutation telemetry.
type TeamSQLSnippetMetricsObserver func(action, engine string)

// TeamSQLSnippetService orchestrates validation, read-only SQL AST verification,
// RBAC/scope enforcement, and CRUD for the governed Team SQL Snippet Library (ADR-5).
type TeamSQLSnippetService struct {
	repo      TeamSQLSnippetRepository
	guard     *QueryGuard
	onSnippet TeamSQLSnippetMetricsObserver
}

// NewTeamSQLSnippetService constructs a TeamSQLSnippetService.
func NewTeamSQLSnippetService(repo TeamSQLSnippetRepository, guard *QueryGuard) *TeamSQLSnippetService {
	if guard == nil {
		guard = NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500})
	}
	return &TeamSQLSnippetService{
		repo:  repo,
		guard: guard,
	}
}

// WithMetricsObserver attaches a low-cardinality metrics hook (ADR-6).
func (s *TeamSQLSnippetService) WithMetricsObserver(fn TeamSQLSnippetMetricsObserver) *TeamSQLSnippetService {
	if s != nil {
		s.onSnippet = fn
	}
	return s
}

func (s *TeamSQLSnippetService) recordSnippet(action, engine string) {
	if s != nil && s.onSnippet != nil {
		s.onSnippet(action, engine)
	}
}

// List returns paginated global and in-scope team SQL snippets.
func (s *TeamSQLSnippetService) List(ctx context.Context, q model.TeamSQLSnippetListQuery) (model.TeamSQLSnippetListResponse, error) {
	if q.PageSize > model.MaxTeamSnippetListPageSize {
		q.PageSize = model.MaxTeamSnippetListPageSize
	}
	page, pageSize := model.NormalizePagination(q.Page, q.PageSize)
	q.Page = page
	q.PageSize = pageSize

	if q.EngineType != "" {
		eng, err := model.ValidateSnippetEngineType(q.EngineType)
		if err != nil {
			return model.TeamSQLSnippetListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.EngineType = eng
	}
	if err := validateOptionalPositiveID("teamId", q.TeamID); err != nil {
		return model.TeamSQLSnippetListResponse{}, err
	}
	if q.Tag != "" {
		tag, err := model.ValidateSnippetTagFilter(q.Tag)
		if err != nil {
			return model.TeamSQLSnippetListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Tag = tag
	}
	if q.Query != "" {
		cleanQ, err := model.ValidatePlainTextInput("q", q.Query, 0, model.MaxTeamSnippetSearchLen, false)
		if err != nil {
			return model.TeamSQLSnippetListResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		q.Query = cleanQ
	}

	items, total, err := s.repo.ListTeamSQLSnippets(ctx, q)
	if err != nil {
		return model.TeamSQLSnippetListResponse{}, err
	}
	if items == nil {
		items = []model.TeamSQLSnippet{}
	}
	return model.TeamSQLSnippetListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Get retrieves one visible snippet or returns 404 team_snippet_not_found.
func (s *TeamSQLSnippetService) Get(ctx context.Context, id uint64) (model.TeamSQLSnippet, error) {
	if id == 0 {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: snippet id must be positive", ErrValidationFailed)
	}
	return s.repo.GetTeamSQLSnippetByID(ctx, id)
}

// Create validates input, verifies read-only SELECT AST per engine, enforces
// global-admin-only isGlobal or team scope rules, and persists the snippet.
func (s *TeamSQLSnippetService) Create(ctx context.Context, actor AuthenticatedUser, req model.TeamSQLSnippetCreateRequest) (model.TeamSQLSnippet, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.TeamSQLSnippet{}, ErrQueryCredentialForbidden
	}

	name, err := model.ValidatePlainTextInput("name", req.Name, 1, model.MaxTeamSnippetNameRunes, false)
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var desc string
	if req.Description != nil {
		d, dErr := model.ValidatePlainTextInput("description", *req.Description, 0, model.MaxTeamSnippetDescriptionRunes, true)
		if dErr != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, dErr)
		}
		desc = d
	}
	eng, err := model.ValidateSnippetEngineType(req.EngineType)
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tags, err := model.ValidateSnippetTags(req.Tags)
	if err != nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	stmt, err := s.ValidateReadOnlySnippetSQL(eng, req.Statement)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}

	if req.IsGlobal {
		if !isUnrestrictedGlobalAdmin(ctx, actor) {
			return model.TeamSQLSnippet{}, ErrQueryCredentialForbidden
		}
		if req.OwningTeamID != nil || req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: global snippets must not set owningTeamId, scopeEnvironmentId, or scopeOwnerId", ErrValidationFailed)
		}
	} else {
		if req.OwningTeamID == nil || *req.OwningTeamID == 0 {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: owningTeamId is required for team-scoped snippets", ErrValidationFailed)
		}
		if err := validateOptionalPositiveID("scopeEnvironmentId", req.ScopeEnvironmentID); err != nil {
			return model.TeamSQLSnippet{}, err
		}
		if err := validateOptionalPositiveID("scopeOwnerId", req.ScopeOwnerID); err != nil {
			return model.TeamSQLSnippet{}, err
		}
	}

	req.Name = name
	req.Description = &desc
	req.EngineType = eng
	req.Statement = stmt
	req.Tags = tags

	created, err := s.repo.CreateTeamSQLSnippetWithAudit(ctx, actor, req)
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	s.recordSnippet("created", created.EngineType)
	return created, nil
}

// Update validates partial mutation fields, enforces optimistic expectedVersion,
// re-validates read-only SQL AST against the effective engine, and persists.
func (s *TeamSQLSnippetService) Update(ctx context.Context, actor AuthenticatedUser, id uint64, req model.TeamSQLSnippetPatchRequest) (model.TeamSQLSnippet, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.TeamSQLSnippet{}, ErrQueryCredentialForbidden
	}
	if id == 0 {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: snippet id must be positive", ErrValidationFailed)
	}
	if req.ExpectedVersion == 0 {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: expectedVersion must be a positive integer", ErrValidationFailed)
	}
	if req.Name == nil && req.Description == nil && req.EngineType == nil && req.Statement == nil && req.Tags == nil {
		return model.TeamSQLSnippet{}, fmt.Errorf("%w: at least one field must be provided", ErrValidationFailed)
	}

	if req.Name != nil {
		v, err := model.ValidatePlainTextInput("name", *req.Name, 1, model.MaxTeamSnippetNameRunes, false)
		if err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Name = &v
	}
	if req.Description != nil {
		v, err := model.ValidatePlainTextInput("description", *req.Description, 0, model.MaxTeamSnippetDescriptionRunes, true)
		if err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Description = &v
	}
	if req.EngineType != nil {
		v, err := model.ValidateSnippetEngineType(*req.EngineType)
		if err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.EngineType = &v
	}
	if req.Tags != nil {
		v, err := model.ValidateSnippetTags(*req.Tags)
		if err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		req.Tags = &v
	}
	if req.Statement != nil {
		if err := validateSnippetStatementEnvelope(*req.Statement); err != nil {
			return model.TeamSQLSnippet{}, err
		}
		trimmed := strings.TrimSpace(*req.Statement)
		req.Statement = &trimmed
	}
	// Pre-initialize the PG WASM parser before opening a FOR UPDATE transaction
	// strictly when this PATCH targets PostgreSQL, so cold WASM compilation never
	// holds a MySQL row lock and non-PostgreSQL PATCHes do not pay WASM startup.
	needsPGInit := false
	if req.EngineType != nil {
		needsPGInit = *req.EngineType == model.SnippetEnginePostgreSQL
	} else if req.Statement != nil {
		if existing, gErr := s.repo.GetTeamSQLSnippetByID(ctx, id); gErr == nil && existing.EngineType == model.SnippetEnginePostgreSQL {
			needsPGInit = true
		}
	}
	if needsPGInit {
		if err := pgsql.EnsureInitialized(); err != nil {
			return model.TeamSQLSnippet{}, fmt.Errorf("initialize postgresql parser: %w", err)
		}
	}

	updated, err := s.repo.UpdateTeamSQLSnippetWithAudit(ctx, actor, id, req, func(engineType, statement string) error {
		_, vErr := s.ValidateReadOnlySnippetSQL(engineType, statement)
		return vErr
	})
	if err != nil {
		return model.TeamSQLSnippet{}, err
	}
	s.recordSnippet("updated", updated.EngineType)
	return updated, nil
}

// Delete removes a governed snippet under write authorization and atomic auditing.
func (s *TeamSQLSnippetService) Delete(ctx context.Context, actor AuthenticatedUser, id uint64) error {
	if actor.ID == 0 || actor.Role == "viewer" {
		return ErrQueryCredentialForbidden
	}
	if id == 0 {
		return fmt.Errorf("%w: snippet id must be positive", ErrValidationFailed)
	}
	engineType, err := s.repo.DeleteTeamSQLSnippetWithAudit(ctx, actor, id)
	if err != nil {
		return err
	}
	s.recordSnippet("deleted", engineType)
	return nil
}

// ValidateReadOnlySnippetSQL enforces strict single-statement read-only SELECT
// AST compliance for mysql, tidb, postgresql, and clickhouse snippets (ADR-5).
func (s *TeamSQLSnippetService) ValidateReadOnlySnippetSQL(engineType, statement string) (string, error) {
	if err := validateSnippetStatementEnvelope(statement); err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(statement)

	switch engineType {
	case model.SnippetEngineMySQL, model.SnippetEngineTiDB:
		if containsMySQLExecutableComment(trimmed) {
			return "", fmt.Errorf("%w: mysql/tidb snippet must not contain MySQL executable comments (/*!...*/)", ErrValidationFailed)
		}
		clean, err := s.guard.GuardSavedStatement(trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: mysql/tidb snippet must be a single read-only SELECT (%v)", ErrValidationFailed, err)
		}
		return clean, nil

	case model.SnippetEnginePostgreSQL:
		guarded, err := pgsql.GuardPG(trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: postgresql snippet must be a single read-only SELECT (%v)", ErrValidationFailed, err)
		}
		if _, err := pgsql.PaginatePG(guarded.Tree, pgsql.PageOptions{
			Page:     1,
			PageSize: model.AllowedPageSizes[0],
			MaxRows:  math.MaxInt32,
		}); err != nil {
			return "", fmt.Errorf("%w: postgresql snippet has unsupported LIMIT/OFFSET (%v)", ErrValidationFailed, err)
		}
		return trimmed, nil

	case model.SnippetEngineClickHouse:
		if err := validateClickHouseReadOnlySnippet(trimmed); err != nil {
			return "", fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return trimmed, nil

	default:
		return "", fmt.Errorf("%w: unsupported snippet engineType", ErrValidationFailed)
	}
}

func validateSnippetStatementEnvelope(statement string) error {
	if !utf8.ValidString(statement) {
		return fmt.Errorf("%w: statement must be valid UTF-8", ErrValidationFailed)
	}
	if strings.ContainsRune(statement, '\x00') {
		return fmt.Errorf("%w: statement must not contain NUL bytes", ErrValidationFailed)
	}
	if len(statement) > model.MaxTeamSnippetStatementBytes {
		return fmt.Errorf("%w: statement exceeds maximum size of %d bytes", ErrValidationFailed, model.MaxTeamSnippetStatementBytes)
	}
	if strings.TrimSpace(statement) == "" {
		return fmt.Errorf("%w: statement must not be empty", ErrValidationFailed)
	}
	return nil
}

func isUnrestrictedGlobalAdmin(ctx context.Context, actor AuthenticatedUser) bool {
	if actor.Role != "admin" || actor.AccessMode == model.AccessModeScoped {
		return false
	}
	if actor.AccessScope.IsRestricted() {
		return false
	}
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() {
		return false
	}
	return true
}

var forbiddenClickHouseSnippetFuncs = map[string]bool{
	"url":                true,
	"file":               true,
	"filecluster":        true,
	"remote":             true,
	"remotesecure":       true,
	"s3":                 true,
	"s3cluster":          true,
	"hdfs":               true,
	"hdfscluster":        true,
	"mysql":              true,
	"postgresql":         true,
	"jdbc":               true,
	"odbc":               true,
	"input":              true,
	"executable":         true,
	"executablepool":     true,
	"azureblobstorage":   true,
	"gcs":                true,
	"sqlite":             true,
	"mongodb":            true,
	"redis":              true,
	"cluster":            true,
	"clusterallreplicas": true,
	"sleep":              true,
	"sleepeachrow":       true,
}

func validateClickHouseReadOnlySnippet(statement string) error {
	// Token/quote/comment-aware INTO OUTFILE check so string literals like
	// SELECT 'INTO OUTFILE' AS label are permitted while real INTO OUTFILE fails.
	if containsClickHouseIntoOutfile(statement) {
		return fmt.Errorf("clickhouse snippet must not contain INTO OUTFILE")
	}
	stmts, err := ast.NewParser(statement).ParseStmts()
	if err != nil || len(stmts) != 1 {
		return fmt.Errorf("clickhouse snippet must be a single valid read-only SELECT statement")
	}
	sel, ok := stmts[0].(*ast.SelectQuery)
	if !ok {
		return fmt.Errorf("clickhouse snippet must be a SELECT statement")
	}
	if sel.Settings != nil || sel.Format != nil {
		return fmt.Errorf("clickhouse SETTINGS and FORMAT clauses are not allowed in governed snippets")
	}

	var forbiddenErr error
	visitor := &ast.DefaultASTVisitor{}
	visitor.Visit = func(expr ast.Expr) error {
		if forbiddenErr != nil {
			return forbiddenErr
		}
		switch n := expr.(type) {
		case *ast.SelectQuery:
			if n.Settings != nil || n.Format != nil {
				forbiddenErr = fmt.Errorf("clickhouse SETTINGS and FORMAT clauses are not allowed in governed snippets")
				return forbiddenErr
			}
		case *ast.TableFunctionExpr:
			forbiddenErr = fmt.Errorf("clickhouse table functions are not allowed in governed snippets")
			return forbiddenErr
		case *ast.FunctionExpr:
			if n.Name != nil {
				name := strings.ToLower(strings.TrimSpace(n.Name.Name))
				if forbiddenClickHouseSnippetFuncs[name] {
					forbiddenErr = fmt.Errorf("clickhouse external/unsafe function %q is not allowed", n.Name.Name)
					return forbiddenErr
				}
			}
		}
		return nil
	}
	if err := sel.Accept(visitor); err != nil {
		return err
	}
	return forbiddenErr
}

// containsMySQLExecutableComment reports whether s contains an unquoted MySQL
// executable comment (/*!...*/), skipping string literals, quoted identifiers,
// and standard line/block comments.
func containsMySQLExecutableComment(s string) bool {
	n := len(s)
	for i := 0; i < n; {
		ch := s[i]
		switch {
		case ch == '\'' || ch == '"':
			quote := ch
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == quote {
					if i+1 < n && s[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case ch == '`':
			i++
			for i < n {
				if s[i] == '`' {
					if i+1 < n && s[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case ch == '-' && i+1 < n && s[i+1] == '-' && (i+2 >= n || isMySQLCommentSpace(s[i+2])):
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
		case ch == '#':
			i++
			for i < n && s[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < n && s[i+1] == '*':
			if i+2 < n && s[i+2] == '!' {
				return true
			}
			i += 2
			for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
		default:
			i++
		}
	}
	return false
}

// containsClickHouseIntoOutfile checks for adjacent unquoted INTO OUTFILE tokens
// while skipping string literals, quoted identifiers, and comments.
func containsClickHouseIntoOutfile(s string) bool {
	n := len(s)
	prevWord := ""
	for i := 0; i < n; {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v':
			i++
		case ch == '\'' || ch == '"':
			quote := ch
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == quote {
					if i+1 < n && s[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			prevWord = ""
		case ch == '`':
			i++
			for i < n {
				if s[i] == '`' {
					if i+1 < n && s[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			prevWord = ""
		case ch == '-' && i+1 < n && s[i+1] == '-':
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < n && s[i+1] == '*':
			i += 2
			depth := 1
			for i+1 < n && depth > 0 {
				if s[i] == '/' && s[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if s[i] == '*' && s[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
		case isASCIIIdentStart(ch):
			start := i
			i++
			for i < n && isASCIIIdentCont(s[i]) {
				i++
			}
			word := strings.ToUpper(s[start:i])
			if prevWord == "INTO" && word == "OUTFILE" {
				return true
			}
			prevWord = word
		default:
			prevWord = ""
			i++
		}
	}
	return false
}

func isASCIIIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isASCIIIdentCont(ch byte) bool {
	return isASCIIIdentStart(ch) || (ch >= '0' && ch <= '9')
}

func isMySQLCommentSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v'
}
