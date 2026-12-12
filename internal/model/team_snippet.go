package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Closed engine_type allowlist for governed team_sql_snippets (ADR-5).
const (
	SnippetEngineMySQL      = "mysql"
	SnippetEnginePostgreSQL = "postgresql"
	SnippetEngineTiDB       = "tidb"
	SnippetEngineClickHouse = "clickhouse"
)

const (
	MaxTeamSnippetNameRunes        = 120
	MaxTeamSnippetDescriptionRunes = 500
	MaxTeamSnippetStatementBytes   = 16384
	MaxTeamSnippetTags             = 8
	MaxTeamSnippetTagLen           = 32
	MaxTeamSnippetSearchLen        = 128
	MaxTeamSnippetListPageSize     = 100
)

var teamSnippetTagRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidateSnippetEngineType validates and normalizes the closed snippet engine enum.
func ValidateSnippetEngineType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case SnippetEngineMySQL:
		return SnippetEngineMySQL, nil
	case SnippetEnginePostgreSQL:
		return SnippetEnginePostgreSQL, nil
	case SnippetEngineTiDB:
		return SnippetEngineTiDB, nil
	case SnippetEngineClickHouse:
		return SnippetEngineClickHouse, nil
	default:
		return "", fmt.Errorf("engineType must be one of mysql, postgresql, tidb, clickhouse")
	}
}

// ValidateSnippetTags normalizes, deduplicates, sorts, and bounds snippet tag slugs.
func ValidateSnippetTags(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		slug := strings.ToLower(strings.TrimSpace(item))
		if slug == "" || len(slug) > MaxTeamSnippetTagLen || !teamSnippetTagRe.MatchString(slug) {
			return nil, fmt.Errorf("tags entries must match ^[a-z0-9][a-z0-9_-]{0,31}$")
		}
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
		if len(out) > MaxTeamSnippetTags {
			return nil, fmt.Errorf("at most %d tags are allowed", MaxTeamSnippetTags)
		}
	}
	slices.Sort(out)
	return out, nil
}

// ValidateSnippetTagFilter validates a single query tag filter slug.
func ValidateSnippetTagFilter(raw string) (string, error) {
	slug := strings.ToLower(strings.TrimSpace(raw))
	if slug == "" {
		return "", nil
	}
	if len(slug) > MaxTeamSnippetTagLen || !teamSnippetTagRe.MatchString(slug) {
		return "", fmt.Errorf("tag filter must match ^[a-z0-9][a-z0-9_-]{0,31}$")
	}
	return slug, nil
}

// TeamSQLSnippet is one governed cross-target read-only SQL snippet for Query Workbench.
type TeamSQLSnippet struct {
	ID                 uint64    `json:"id"`
	Name               string    `json:"name"`
	Description        string    `json:"description"`
	EngineType         string    `json:"engineType"`
	Statement          string    `json:"statement"`
	Tags               []string  `json:"tags"`
	IsGlobal           bool      `json:"isGlobal"`
	OwningTeamID       *uint64   `json:"owningTeamId"`
	ScopeEnvironmentID *uint64   `json:"scopeEnvironmentId"`
	ScopeOwnerID       *uint64   `json:"scopeOwnerId"`
	TeamName           *string   `json:"teamName,omitempty"`
	EnvironmentName    *string   `json:"environmentName,omitempty"`
	Version            uint64    `json:"version"`
	CreatedByUserID    uint64    `json:"createdByUserId"`
	UpdatedByUserID    *uint64   `json:"updatedByUserId"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// TeamSQLSnippetCreateRequest is the body for POST /query/team-snippets.
type TeamSQLSnippetCreateRequest struct {
	Name               string   `json:"name"`
	Description        *string  `json:"description,omitempty"`
	EngineType         string   `json:"engineType"`
	Statement          string   `json:"statement"`
	Tags               []string `json:"tags,omitempty"`
	IsGlobal           bool     `json:"isGlobal,omitempty"`
	OwningTeamID       *uint64  `json:"owningTeamId,omitempty"`
	ScopeEnvironmentID *uint64  `json:"scopeEnvironmentId,omitempty"`
	ScopeOwnerID       *uint64  `json:"scopeOwnerId,omitempty"`
}

// TeamSQLSnippetPatchRequest is the body for PATCH /query/team-snippets/{id}.
type TeamSQLSnippetPatchRequest struct {
	ExpectedVersion uint64    `json:"expectedVersion"`
	Name            *string   `json:"name,omitempty"`
	Description     *string   `json:"description,omitempty"`
	EngineType      *string   `json:"engineType,omitempty"`
	Statement       *string   `json:"statement,omitempty"`
	Tags            *[]string `json:"tags,omitempty"`
}

// TeamSQLSnippetListQuery holds validated query filters for GET /query/team-snippets.
type TeamSQLSnippetListQuery struct {
	EngineType string
	TeamID     *uint64
	Tag        string
	Query      string
	Page       int
	PageSize   int
}

// TeamSQLSnippetListResponse wraps GET /query/team-snippets.
type TeamSQLSnippetListResponse struct {
	Items    []TeamSQLSnippet `json:"items"`
	PageInfo PageInfo         `json:"pageInfo"`
}
