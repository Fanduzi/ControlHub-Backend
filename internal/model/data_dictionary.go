package model

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	SchemaCatalogNotesListLimit  = 200
	SchemaCatalogNoteMaxRunes    = 1000
	SchemaCatalogNoteMaxTags     = 8
	SchemaCatalogNoteMaxTagRunes = 32
	SchemaCatalogIdentMaxRunes   = 128

	FavoriteTablesMaxPerUser = 100

	ERGraphDefaultMaxTables = 36
	ERGraphMaxTablesCap     = 60

	ERRelationForeignKey = "foreign_key"
	ERRelationInferred   = "inferred"
)

// TableIdentityKey uniquely identifies a table/view within a database target.
type TableIdentityKey struct {
	ResourceID uint64
	Database   string
	Schema     string
	Table      string
}

// CatalogObjectKey uniquely identifies a table (Column == "") or column within a database target.
type CatalogObjectKey struct {
	ResourceID uint64
	Database   string
	Schema     string
	Table      string
	Column     string
}

// SchemaCatalogNote is one team-shared business note + tag set attached to a table or column.
type SchemaCatalogNote struct {
	ID                  uint64    `json:"id"`
	ResourceID          uint64    `json:"resourceId"`
	ResourceDisplayName string    `json:"resourceDisplayName,omitempty"`
	Engine              string    `json:"engine,omitempty"`
	Environment         string    `json:"environment,omitempty"`
	Database            string    `json:"database"`
	Schema              string    `json:"schema"`
	Table               string    `json:"table"`
	Column              string    `json:"column"`
	BusinessNote        string    `json:"businessNote"`
	Tags                []string  `json:"tags"`
	UpdatedByUserID     *uint64   `json:"updatedByUserId,omitempty"`
	UpdatedByName       string    `json:"updatedByName,omitempty"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// SchemaCatalogNoteListResponse wraps a bounded list of team business notes.
type SchemaCatalogNoteListResponse struct {
	Items []SchemaCatalogNote `json:"items"`
}

// SchemaCatalogNoteFilter filters GET /schema-catalog/notes.
type SchemaCatalogNoteFilter struct {
	ResourceID uint64
	Database   string
	Schema     string
	Table      string
	Query      string
	Limit      int
}

// SchemaCatalogNoteUpsertRequest is the strict JSON payload for PUT /schema-catalog/notes.
type SchemaCatalogNoteUpsertRequest struct {
	ResourceID   uint64   `json:"resourceId"`
	Database     string   `json:"database"`
	Schema       string   `json:"schema"`
	Table        string   `json:"table"`
	Column       string   `json:"column"`
	BusinessNote string   `json:"businessNote"`
	Tags         []string `json:"tags"`
}

// NormalizeAndValidate trims and validates a note upsert request in place.
func (r *SchemaCatalogNoteUpsertRequest) NormalizeAndValidate() error {
	if r.ResourceID == 0 {
		return fmt.Errorf("resourceId must be a positive integer")
	}
	var err error
	if r.Database, err = validateCatalogIdent(r.Database, "database", true); err != nil {
		return err
	}
	if r.Schema, err = validateCatalogIdent(r.Schema, "schema", false); err != nil {
		return err
	}
	if r.Table, err = validateCatalogIdent(r.Table, "table", true); err != nil {
		return err
	}
	if r.Column, err = validateCatalogIdent(r.Column, "column", false); err != nil {
		return err
	}
	note := strings.TrimSpace(r.BusinessNote)
	if !utf8.ValidString(note) || strings.ContainsRune(note, 0) {
		return fmt.Errorf("businessNote contains invalid characters")
	}
	noteRunes := utf8.RuneCountInString(note)
	if noteRunes < 1 || noteRunes > SchemaCatalogNoteMaxRunes {
		return fmt.Errorf("businessNote must be between 1 and %d characters", SchemaCatalogNoteMaxRunes)
	}
	r.BusinessNote = note

	if len(r.Tags) > SchemaCatalogNoteMaxTags {
		return fmt.Errorf("tags may contain at most %d items", SchemaCatalogNoteMaxTags)
	}
	cleanedTags := make([]string, 0, len(r.Tags))
	seen := make(map[string]struct{}, len(r.Tags))
	for _, rawTag := range r.Tags {
		tag := strings.TrimSpace(rawTag)
		if !utf8.ValidString(tag) || strings.ContainsRune(tag, 0) {
			return fmt.Errorf("tags contain invalid characters")
		}
		tagRunes := utf8.RuneCountInString(tag)
		if tagRunes < 1 || tagRunes > SchemaCatalogNoteMaxTagRunes {
			return fmt.Errorf("each tag must be between 1 and %d characters", SchemaCatalogNoteMaxTagRunes)
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		cleanedTags = append(cleanedTags, tag)
	}
	r.Tags = cleanedTags
	return nil
}

// FavoriteTable is one operator-starred database table enriched with CI metadata.
type FavoriteTable struct {
	ResourceID          uint64    `json:"resourceId"`
	ResourceDisplayName string    `json:"resourceDisplayName"`
	Engine              string    `json:"engine"`
	Environment         string    `json:"environment"`
	Database            string    `json:"database"`
	Schema              string    `json:"schema"`
	Table               string    `json:"table"`
	CreatedAt           time.Time `json:"createdAt"`
}

// FavoriteTableListResponse wraps the caller's starred tables.
type FavoriteTableListResponse struct {
	Items []FavoriteTable `json:"items"`
}

// FavoriteTableUpsertRequest is the strict JSON payload for PUT /me/favorite-tables.
type FavoriteTableUpsertRequest struct {
	ResourceID uint64 `json:"resourceId"`
	Database   string `json:"database"`
	Schema     string `json:"schema"`
	Table      string `json:"table"`
}

// NormalizeAndValidate trims and validates a favorite table upsert request.
func (r *FavoriteTableUpsertRequest) NormalizeAndValidate() error {
	if r.ResourceID == 0 {
		return fmt.Errorf("resourceId must be a positive integer")
	}
	var err error
	if r.Database, err = validateCatalogIdent(r.Database, "database", true); err != nil {
		return err
	}
	if r.Schema, err = validateCatalogIdent(r.Schema, "schema", false); err != nil {
		return err
	}
	if r.Table, err = validateCatalogIdent(r.Table, "table", true); err != nil {
		return err
	}
	return nil
}

// FavoriteTableDeleteKey identifies a favorite table to remove for the caller.
type FavoriteTableDeleteKey struct {
	ResourceID uint64
	Database   string
	Schema     string
	Table      string
}

// NormalizeAndValidate trims and validates a favorite table delete key.
func (k *FavoriteTableDeleteKey) NormalizeAndValidate() error {
	if k.ResourceID == 0 {
		return fmt.Errorf("resourceId must be a positive integer")
	}
	var err error
	if k.Database, err = validateCatalogIdent(k.Database, "database", true); err != nil {
		return err
	}
	if k.Schema, err = validateCatalogIdent(k.Schema, "schema", false); err != nil {
		return err
	}
	if k.Table, err = validateCatalogIdent(k.Table, "table", true); err != nil {
		return err
	}
	return nil
}

// ERGraphColumn describes one column on an ER diagram table node.
type ERGraphColumn struct {
	Name         string `json:"name"`
	DataType     string `json:"dataType"`
	IsPrimaryKey bool   `json:"isPrimaryKey"`
	IsForeignKey bool   `json:"isForeignKey"`
	Comment      string `json:"comment"`
	BusinessNote string `json:"businessNote"`
}

// ERGraphNode describes one table card on a database-wide ER diagram.
type ERGraphNode struct {
	Table        string          `json:"table"`
	Comment      string          `json:"comment"`
	BusinessNote string          `json:"businessNote"`
	Tags         []string        `json:"tags"`
	IsFavorite   bool            `json:"isFavorite"`
	Columns      []ERGraphColumn `json:"columns"`
}

// ERGraphEdge describes one physical foreign-key or inferred naming-convention edge.
type ERGraphEdge struct {
	ID             string `json:"id"`
	SourceTable    string `json:"sourceTable"`
	SourceColumn   string `json:"sourceColumn"`
	TargetTable    string `json:"targetTable"`
	TargetColumn   string `json:"targetColumn"`
	RelationType   string `json:"relationType"`
	JoinSQLSnippet string `json:"joinSqlSnippet"`
}

// ERGraphResponse is the response envelope for GET /query-targets/{id}/er-graph.
type ERGraphResponse struct {
	TargetID    uint64        `json:"targetId"`
	Engine      string        `json:"engine"`
	Database    string        `json:"database"`
	Schema      string        `json:"schema"`
	Truncated   bool          `json:"truncated"`
	TotalTables int           `json:"totalTables"`
	Nodes       []ERGraphNode `json:"nodes"`
	Edges       []ERGraphEdge `json:"edges"`
}

func validateCatalogIdent(raw, field string, required bool) (string, error) {
	v := strings.TrimSpace(raw)
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
		return "", fmt.Errorf("%s contains invalid characters", field)
	}
	n := utf8.RuneCountInString(v)
	if required && n == 0 {
		return "", fmt.Errorf("%s is required", field)
	}
	if n > SchemaCatalogIdentMaxRunes {
		return "", fmt.Errorf("%s must be at most %d characters", field, SchemaCatalogIdentMaxRunes)
	}
	return v, nil
}
