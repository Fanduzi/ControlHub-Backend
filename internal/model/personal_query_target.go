package model

// PersonalTargetPage is the discovery projection for a personally owned
// machine identity, including approved worksheet names and connection choices.
type PersonalTargetPage struct {
	Items    []PersonalQueryTarget `json:"items"`
	NextPage *int                  `json:"nextPage,omitempty"`
}

type PersonalQueryTarget struct {
	ResourceID  uint64                    `json:"resourceId"`
	DisplayName string                    `json:"displayName"`
	Engine      string                    `json:"engine"`
	Connections []PersonalQueryConnection `json:"connections,omitempty"`
	// SchemaPreview carries only names the operator already approved for the
	// token owner: Redis keys, MongoDB collections and fields, ClickHouse tables
	// and columns. Children name their parent instead of nesting, so the
	// projection stays flat for clients and bounded by the approval itself.
	SchemaPreview        []PersonalSchemaName `json:"schemaPreview,omitempty"`
	ClickHouseGeneration string               `json:"clickHouseGeneration,omitempty"`
	MongoPaging          bool                 `json:"mongoPaging,omitempty"`
	RedisSearchPrefixes  []string             `json:"redisSearchPrefixes,omitempty"`
}

type PersonalQueryConnection struct {
	Database      string `json:"database"`
	DefaultSchema string `json:"defaultSchema"`
}

// PersonalSchemaName is one approved name in a personal discovery projection.
// Parent is set for a name that belongs to another, such as a MongoDB field or
// a ClickHouse column.
type PersonalSchemaName struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Parent string `json:"parent,omitempty"`
}
