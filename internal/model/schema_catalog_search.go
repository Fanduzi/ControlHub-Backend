package model

// SchemaCatalogMatch identifies an inspectable table or view and the column
// that matched, when the search matched a column name.
type SchemaCatalogMatch struct {
	TargetID     uint64   `json:"targetId"`
	DisplayName  string   `json:"displayName"`
	Engine       string   `json:"engine"`
	Environment  string   `json:"environment"`
	Readiness    string   `json:"readiness"`
	Database     string   `json:"database"`
	Schema       string   `json:"schema,omitempty"`
	Object       string   `json:"object"`
	Kind         string   `json:"kind"`
	Column       string   `json:"column,omitempty"`
	Comment      string   `json:"comment,omitempty"`
	BusinessNote string   `json:"businessNote,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	IsFavorite   bool     `json:"isFavorite,omitempty"`
}

// SchemaCatalogSkip carries a fixed reason for a target or connection that
// could not be searched. It never includes an error from a database driver.
type SchemaCatalogSkip struct {
	TargetID    uint64 `json:"targetId"`
	DisplayName string `json:"displayName"`
	Database    string `json:"database,omitempty"`
	Reason      string `json:"reason"`
}

type SchemaCatalogSearchResponse struct {
	Items          []SchemaCatalogMatch `json:"items"`
	Skipped        []SchemaCatalogSkip  `json:"skipped"`
	TargetsChecked int                  `json:"targetsChecked"`
	TargetLimit    int                  `json:"targetLimit"`
	Truncated      bool                 `json:"truncated"`
}
