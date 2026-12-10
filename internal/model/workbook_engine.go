package model

// WorkbookEngineMaxTargets is the hard upper bound on active targets admitted
// per workbook engine in multi-target directory mode.
const WorkbookEngineMaxTargets = 32

// WorkbookEngineName identifies one non-SQL / governed workbook engine.
type WorkbookEngineName string

const (
	WorkbookEngineRedis      WorkbookEngineName = "redis"
	WorkbookEngineMongoDB    WorkbookEngineName = "mongodb"
	WorkbookEngineClickHouse WorkbookEngineName = "clickhouse"
)

// WorkbookEngineMode reports how a workbook engine's approval source is configured.
type WorkbookEngineMode string

const (
	WorkbookEngineModeDisabled WorkbookEngineMode = "disabled"
	WorkbookEngineModeSingle   WorkbookEngineMode = "single"
	WorkbookEngineModeMulti    WorkbookEngineMode = "multi"
)

// WorkbookEngineTargetSummary carries strictly metadata-only diagnostics for one
// configured workbook engine target. It never contains host filesystem paths,
// filenames, credentials, DSNs, CA PEM certificates, or approved user/key lists.
type WorkbookEngineTargetSummary struct {
	TargetID      uint64   `json:"targetId"`
	Environment   string   `json:"environment"`
	CredentialRef string   `json:"credentialRef"`
	Capabilities  []string `json:"capabilities"`
}

// WorkbookEngineDiagnostic summarizes one workbook engine's runtime approval
// posture for GET /ops/workbook-engines.
type WorkbookEngineDiagnostic struct {
	Engine            WorkbookEngineName            `json:"engine"`
	Mode              WorkbookEngineMode            `json:"mode"`
	InvalidFileCount  int                           `json:"invalidFileCount"`
	ConfiguredTargets []WorkbookEngineTargetSummary `json:"configuredTargets"`
}

// WorkbookEnginesResponse is the response envelope for GET /ops/workbook-engines.
type WorkbookEnginesResponse struct {
	Engines []WorkbookEngineDiagnostic `json:"engines"`
}
