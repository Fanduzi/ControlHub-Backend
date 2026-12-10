package model

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// WorkbookEngineType identifies one DB-managed governed workbook engine.
type WorkbookEngineType string

const (
	WorkbookEngineTypeClickHouse WorkbookEngineType = "clickhouse"
	WorkbookEngineTypeRedis      WorkbookEngineType = "redis"
	WorkbookEngineTypeMongoDB    WorkbookEngineType = "mongodb"

	// MaxWorkbookEngineConfigJSONBytes caps config_json size at 64 KiB.
	MaxWorkbookEngineConfigJSONBytes = 64 << 10

	workbookMaxApprovedUsers     = 256
	workbookMaxTables            = 64
	workbookMaxColumnsPerTable   = 64
	workbookMaxCollections       = 64
	workbookMaxCollectionFields  = 32
	workbookMaxMongoProjection   = 4
	workbookMaxMongoPathLen      = 128
	workbookMaxRedisKeyEntries   = 256
	workbookMinMongoMaxTimeMS    = 50
	workbookMaxMongoMaxTimeMS    = 2000
	workbookMaxConcurrentRuns    = 16
	workbookMaxConcurrentPerUser = 4
	workbookMaxRunsPerSecond     = 50
	workbookMaxRunsPerMinPerUser = 600
)

var (
	workbookCHIdent    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	workbookHostLabel  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	workbookRedisKey   = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,128}$`)
	workbookRedisUser  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	workbookMongoName  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	workbookMongoField = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
)

// Validate checks that the engine is one of clickhouse, redis, or mongodb.
func (t WorkbookEngineType) Validate() error {
	switch t {
	case WorkbookEngineTypeClickHouse, WorkbookEngineTypeRedis, WorkbookEngineTypeMongoDB:
		return nil
	default:
		return fmt.Errorf("engine must be one of clickhouse, redis, or mongodb")
	}
}

// WorkbookRunLimits mirrors the per-target and per-user rate/concurrency limits
// accepted by workbook engine configs.
type WorkbookRunLimits struct {
	MaxConcurrentRuns        *int `json:"maxConcurrentRuns,omitempty"`
	MaxConcurrentRunsPerUser *int `json:"maxConcurrentRunsPerUser,omitempty"`
	RunsPerSecond            *int `json:"runsPerSecond,omitempty"`
	RunsPerMinutePerUser     *int `json:"runsPerMinutePerUser,omitempty"`
}

// Validate checks that every supplied limit stays inside its closed bound.
func (l *WorkbookRunLimits) Validate() error {
	if l == nil {
		return nil
	}
	if l.MaxConcurrentRuns != nil && (*l.MaxConcurrentRuns < 1 || *l.MaxConcurrentRuns > workbookMaxConcurrentRuns) {
		return fmt.Errorf("limits.maxConcurrentRuns must be between 1 and %d", workbookMaxConcurrentRuns)
	}
	if l.MaxConcurrentRunsPerUser != nil && (*l.MaxConcurrentRunsPerUser < 1 || *l.MaxConcurrentRunsPerUser > workbookMaxConcurrentPerUser) {
		return fmt.Errorf("limits.maxConcurrentRunsPerUser must be between 1 and %d", workbookMaxConcurrentPerUser)
	}
	if l.RunsPerSecond != nil && (*l.RunsPerSecond < 1 || *l.RunsPerSecond > workbookMaxRunsPerSecond) {
		return fmt.Errorf("limits.runsPerSecond must be between 1 and %d", workbookMaxRunsPerSecond)
	}
	if l.RunsPerMinutePerUser != nil && (*l.RunsPerMinutePerUser < 1 || *l.RunsPerMinutePerUser > workbookMaxRunsPerMinPerUser) {
		return fmt.Errorf("limits.runsPerMinutePerUser must be between 1 and %d", workbookMaxRunsPerMinPerUser)
	}
	return nil
}

// WorkbookClickHouseTableConfig defines one approved ClickHouse table inside a
// DB-managed ClickHouse workbook configuration.
type WorkbookClickHouseTableConfig struct {
	UUID              string   `json:"uuid"`
	Columns           []string `json:"columns"`
	DailyCountColumns []string `json:"dailyCountColumns,omitempty"`
	Worksheet         bool     `json:"worksheet,omitempty"`
}

// WorkbookClickHouseConfig defines validated non-secret ClickHouse workbook config.
type WorkbookClickHouseConfig struct {
	Address    string                                   `json:"address"`
	Database   string                                   `json:"database"`
	User       string                                   `json:"user"`
	RemoteTLS  bool                                     `json:"remoteTLS,omitempty"`
	ServerName string                                   `json:"serverName,omitempty"`
	CAPEM      string                                   `json:"caPem,omitempty"`
	Users      []uint64                                 `json:"users"`
	Tables     map[string]WorkbookClickHouseTableConfig `json:"tables"`
	Limits     *WorkbookRunLimits                       `json:"limits,omitempty"`
}

// WorkbookRedisConfig defines validated non-secret Redis workbook config.
type WorkbookRedisConfig struct {
	Address        string                                     `json:"address"`
	User           string                                     `json:"user"`
	CAPEM          string                                     `json:"caPem,omitempty"`
	ServerName     string                                     `json:"serverName,omitempty"`
	Users          []uint64                                   `json:"users"`
	Keys           map[string]ResultDisclosureMode            `json:"keys,omitempty"`
	HashFields     map[string]map[string]ResultDisclosureMode `json:"hashFields,omitempty"`
	ListKeys       map[string]ResultDisclosureMode            `json:"listKeys,omitempty"`
	HashKeys       map[string]ResultDisclosureMode            `json:"hashKeys,omitempty"`
	SetKeys        map[string]ResultDisclosureMode            `json:"setKeys,omitempty"`
	ZSetKeys       map[string]ResultDisclosureMode            `json:"zsetKeys,omitempty"`
	AllowSlowlog   bool                                       `json:"allowSlowlog,omitempty"`
	SearchPrefixes []string                                   `json:"searchPrefixes,omitempty"`
	MetadataKeys   []string                                   `json:"metadataKeys,omitempty"`
	Limits         *WorkbookRunLimits                         `json:"limits,omitempty"`
}

// WorkbookMongoConfig defines validated non-secret MongoDB workbook config.
type WorkbookMongoConfig struct {
	Address        string                                     `json:"address"`
	Database       string                                     `json:"database"`
	User           string                                     `json:"user"`
	CAPEM          string                                     `json:"caPem,omitempty"`
	ServerName     string                                     `json:"serverName,omitempty"`
	Users          []uint64                                   `json:"users"`
	Collections    map[string]map[string]ResultDisclosureMode `json:"collections"`
	AllowAggregate bool                                       `json:"allowAggregate,omitempty"`
	MaxTimeMS      *int                                       `json:"maxTimeMS,omitempty"`
	Limits         *WorkbookRunLimits                         `json:"limits,omitempty"`
}

// WorkbookEngineConfig is the persisted domain record for one DB-managed
// workbook engine target configuration. Never holds raw passwords or DSNs.
type WorkbookEngineConfig struct {
	ResourceID        uint64                 `json:"resourceId"`
	ResourceName      string                 `json:"resourceName"`
	EnvironmentName   string                 `json:"environmentName"`
	EnvironmentSlug   string                 `json:"environmentSlug"`
	EnvironmentTier   string                 `json:"-"`
	ResourceArchived  bool                   `json:"-"`
	Engine            WorkbookEngineType     `json:"engine"`
	CredentialRef     string                 `json:"credentialRef"`
	EnvironmentPolicy QueryEnvironmentPolicy `json:"environmentPolicy"`
	Enabled           bool                   `json:"enabled"`
	Version           uint64                 `json:"version"`
	Config            json.RawMessage        `json:"config"`
	UpdatedByUserID   *uint64                `json:"updatedByUserId"`
	CreatedAt         time.Time              `json:"createdAt"`
	UpdatedAt         time.Time              `json:"updatedAt"`
}

// WorkbookEngineConfigSummary is the API-safe projection returned by
// /admin/workbook-engines endpoints, enriched with secretSource and resource metadata.
type WorkbookEngineConfigSummary struct {
	ResourceID        uint64                      `json:"resourceId"`
	ResourceName      string                      `json:"resourceName"`
	EnvironmentSlug   string                      `json:"environmentSlug"`
	Engine            WorkbookEngineType          `json:"engine"`
	CredentialRef     string                      `json:"credentialRef"`
	EnvironmentPolicy QueryEnvironmentPolicy      `json:"environmentPolicy"`
	Enabled           bool                        `json:"enabled"`
	Version           uint64                      `json:"version"`
	SecretSource      QueryCredentialSecretSource `json:"secretSource"`
	Config            json.RawMessage             `json:"config"`
	UpdatedByUserID   *uint64                     `json:"updatedByUserId"`
	CreatedAt         time.Time                   `json:"createdAt"`
	UpdatedAt         time.Time                   `json:"updatedAt"`
}

// WorkbookEngineConfigListResponse is the response envelope for GET /admin/workbook-engines.
type WorkbookEngineConfigListResponse struct {
	Items []WorkbookEngineConfigSummary `json:"items"`
}

// WorkbookEngineConfigUpsertInput is the request payload for PUT /admin/workbook-engines/{resourceId}.
type WorkbookEngineConfigUpsertInput struct {
	Engine            WorkbookEngineType     `json:"engine"`
	CredentialRef     string                 `json:"credentialRef"`
	EnvironmentPolicy QueryEnvironmentPolicy `json:"environmentPolicy"`
	Enabled           bool                   `json:"enabled"`
	Config            json.RawMessage        `json:"config"`
}

// ValidateAndNormalize strictly validates the upsert payload and returns
// canonical re-encoded engine config JSON guaranteed free of embedded secrets.
func (in WorkbookEngineConfigUpsertInput) ValidateAndNormalize() (json.RawMessage, error) {
	if err := in.Engine.Validate(); err != nil {
		return nil, err
	}
	if err := ValidateCredentialRef(in.CredentialRef); err != nil {
		return nil, err
	}
	if err := in.EnvironmentPolicy.Validate(); err != nil {
		return nil, err
	}
	return ValidateWorkbookEngineConfigJSON(in.Engine, in.Config)
}

// ValidateWorkbookEngineConfigJSON validates an engine-specific workbook JSON
// payload (<= 64 KiB), rejecting embedded secrets and unknown fields, and
// returns canonical marshaled JSON.
func ValidateWorkbookEngineConfigJSON(engine WorkbookEngineType, raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("config is required")
	}
	if len(trimmed) > MaxWorkbookEngineConfigJSONBytes {
		return nil, fmt.Errorf("config must not exceed %d bytes", MaxWorkbookEngineConfigJSONBytes)
	}
	if err := rejectForbiddenSecretKeys(trimmed); err != nil {
		return nil, err
	}
	var canonical []byte
	var err error
	switch engine {
	case WorkbookEngineTypeClickHouse:
		cfg, parseErr := ParseWorkbookClickHouseConfig(trimmed)
		if parseErr != nil {
			return nil, parseErr
		}
		canonical, err = json.Marshal(cfg)
	case WorkbookEngineTypeRedis:
		cfg, parseErr := ParseWorkbookRedisConfig(trimmed)
		if parseErr != nil {
			return nil, parseErr
		}
		canonical, err = json.Marshal(cfg)
	case WorkbookEngineTypeMongoDB:
		cfg, parseErr := ParseWorkbookMongoConfig(trimmed)
		if parseErr != nil {
			return nil, parseErr
		}
		canonical, err = json.Marshal(cfg)
	default:
		return nil, engine.Validate()
	}
	if err != nil {
		return nil, errors.New("failed to serialize validated workbook config")
	}
	if len(canonical) > MaxWorkbookEngineConfigJSONBytes {
		return nil, fmt.Errorf("config must not exceed %d bytes", MaxWorkbookEngineConfigJSONBytes)
	}
	return json.RawMessage(canonical), nil
}

// ParseWorkbookClickHouseConfig strictly decodes and validates a ClickHouse config JSON blob.
func ParseWorkbookClickHouseConfig(data []byte) (WorkbookClickHouseConfig, error) {
	var cfg WorkbookClickHouseConfig
	if err := decodeStrictWorkbookJSON(data, &cfg); err != nil {
		return WorkbookClickHouseConfig{}, err
	}
	host, _, ok := validateWorkbookAddress(cfg.Address)
	if !ok {
		return WorkbookClickHouseConfig{}, errors.New("config.address must be a canonical host:port")
	}
	if cfg.RemoteTLS {
		if !validateWorkbookHostOrIP(host) || !validateWorkbookHostOrIP(cfg.ServerName) {
			return WorkbookClickHouseConfig{}, errors.New("config.serverName and address host must be valid hostnames or IPs when remoteTLS is enabled")
		}
	} else {
		if cfg.ServerName != "" {
			return WorkbookClickHouseConfig{}, errors.New("config.serverName requires remoteTLS=true")
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return WorkbookClickHouseConfig{}, errors.New("config.address must be loopback unless remoteTLS is enabled")
		}
	}
	if !workbookCHIdent.MatchString(cfg.Database) {
		return WorkbookClickHouseConfig{}, errors.New("config.database must be a valid ClickHouse identifier")
	}
	if !workbookCHIdent.MatchString(cfg.User) {
		return WorkbookClickHouseConfig{}, errors.New("config.user must be a valid ClickHouse identifier")
	}
	if err := validateOptionalCAPEM(cfg.CAPEM); err != nil {
		return WorkbookClickHouseConfig{}, err
	}
	if err := validateWorkbookUsers(cfg.Users); err != nil {
		return WorkbookClickHouseConfig{}, err
	}
	if len(cfg.Tables) == 0 || len(cfg.Tables) > workbookMaxTables {
		return WorkbookClickHouseConfig{}, fmt.Errorf("config.tables must contain between 1 and %d tables", workbookMaxTables)
	}
	for name, tbl := range cfg.Tables {
		if !workbookCHIdent.MatchString(name) {
			return WorkbookClickHouseConfig{}, errors.New("config.tables contains an invalid ClickHouse table identifier")
		}
		parsedUUID, err := uuid.Parse(tbl.UUID)
		if err != nil || parsedUUID == uuid.Nil {
			return WorkbookClickHouseConfig{}, errors.New("config.tables.*.uuid must be a non-nil UUID")
		}
		if len(tbl.Columns) == 0 || len(tbl.Columns) > workbookMaxColumnsPerTable {
			return WorkbookClickHouseConfig{}, fmt.Errorf("config.tables.*.columns must contain between 1 and %d columns", workbookMaxColumnsPerTable)
		}
		seen := make(map[string]struct{}, len(tbl.Columns))
		for _, col := range tbl.Columns {
			if !workbookCHIdent.MatchString(col) {
				return WorkbookClickHouseConfig{}, errors.New("config.tables.*.columns contains an invalid column identifier")
			}
			if _, dup := seen[col]; dup {
				return WorkbookClickHouseConfig{}, errors.New("config.tables.*.columns must not contain duplicates")
			}
			seen[col] = struct{}{}
		}
		for _, col := range tbl.DailyCountColumns {
			if _, ok := seen[col]; !ok {
				return WorkbookClickHouseConfig{}, errors.New("config.tables.*.dailyCountColumns must reference approved columns")
			}
		}
	}
	if err := cfg.Limits.Validate(); err != nil {
		return WorkbookClickHouseConfig{}, err
	}
	return cfg, nil
}

// ParseWorkbookRedisConfig strictly decodes and validates a Redis config JSON blob.
func ParseWorkbookRedisConfig(data []byte) (WorkbookRedisConfig, error) {
	var cfg WorkbookRedisConfig
	if err := decodeStrictWorkbookJSON(data, &cfg); err != nil {
		return WorkbookRedisConfig{}, err
	}
	if _, _, ok := validateWorkbookAddress(cfg.Address); !ok {
		return WorkbookRedisConfig{}, errors.New("config.address must be a canonical host:port")
	}
	if !workbookRedisUser.MatchString(cfg.User) || cfg.User == "default" {
		return WorkbookRedisConfig{}, errors.New("config.user must be a valid non-default Redis ACL username")
	}
	if cfg.ServerName != "" && !validateWorkbookHostOrIP(cfg.ServerName) {
		return WorkbookRedisConfig{}, errors.New("config.serverName must be a valid hostname or IP")
	}
	if err := validateOptionalCAPEM(cfg.CAPEM); err != nil {
		return WorkbookRedisConfig{}, err
	}
	if err := validateWorkbookUsers(cfg.Users); err != nil {
		return WorkbookRedisConfig{}, err
	}
	hasApproval := len(cfg.Keys) > 0 || len(cfg.HashFields) > 0 || len(cfg.MetadataKeys) > 0 || len(cfg.SearchPrefixes) > 0 ||
		len(cfg.ListKeys) > 0 || len(cfg.HashKeys) > 0 || len(cfg.SetKeys) > 0 || len(cfg.ZSetKeys) > 0 || cfg.AllowSlowlog
	if !hasApproval {
		return WorkbookRedisConfig{}, errors.New("config must approve at least one Redis key, hash field, metadata key, search prefix, collection, or slowlog")
	}
	totalEntries := len(cfg.Keys) + len(cfg.HashFields) + len(cfg.MetadataKeys) + len(cfg.SearchPrefixes) +
		len(cfg.ListKeys) + len(cfg.HashKeys) + len(cfg.SetKeys) + len(cfg.ZSetKeys)
	if totalEntries > workbookMaxRedisKeyEntries {
		return WorkbookRedisConfig{}, fmt.Errorf("config must not approve more than %d Redis key entries", workbookMaxRedisKeyEntries)
	}
	for _, keyMap := range []map[string]ResultDisclosureMode{cfg.Keys, cfg.ListKeys, cfg.HashKeys, cfg.SetKeys, cfg.ZSetKeys} {
		for key, mode := range keyMap {
			if !workbookRedisKey.MatchString(key) || mode.Validate() != nil {
				return WorkbookRedisConfig{}, errors.New("config contains an invalid Redis key or disclosure mode")
			}
		}
	}
	for key, fields := range cfg.HashFields {
		if !workbookRedisKey.MatchString(key) || len(fields) == 0 || len(fields) > workbookMaxRedisKeyEntries {
			return WorkbookRedisConfig{}, errors.New("config.hashFields contains an invalid key or empty field map")
		}
		for field, mode := range fields {
			if !workbookRedisKey.MatchString(field) || mode.Validate() != nil {
				return WorkbookRedisConfig{}, errors.New("config.hashFields contains an invalid field or disclosure mode")
			}
		}
	}
	for _, prefix := range cfg.SearchPrefixes {
		if !workbookRedisKey.MatchString(prefix) {
			return WorkbookRedisConfig{}, errors.New("config.searchPrefixes contains an invalid Redis prefix")
		}
	}
	for _, key := range cfg.MetadataKeys {
		if !workbookRedisKey.MatchString(key) {
			return WorkbookRedisConfig{}, errors.New("config.metadataKeys contains an invalid Redis key")
		}
	}
	if err := cfg.Limits.Validate(); err != nil {
		return WorkbookRedisConfig{}, err
	}
	return cfg, nil
}

// ParseWorkbookMongoConfig strictly decodes and validates a MongoDB config JSON blob.
func ParseWorkbookMongoConfig(data []byte) (WorkbookMongoConfig, error) {
	var cfg WorkbookMongoConfig
	if err := decodeStrictWorkbookJSON(data, &cfg); err != nil {
		return WorkbookMongoConfig{}, err
	}
	if _, _, ok := validateWorkbookAddress(cfg.Address); !ok {
		return WorkbookMongoConfig{}, errors.New("config.address must be a canonical host:port")
	}
	if !workbookMongoName.MatchString(cfg.Database) {
		return WorkbookMongoConfig{}, errors.New("config.database must be a valid MongoDB database name")
	}
	if !workbookMongoName.MatchString(cfg.User) {
		return WorkbookMongoConfig{}, errors.New("config.user must be a valid MongoDB username")
	}
	if cfg.ServerName != "" && !validateWorkbookHostOrIP(cfg.ServerName) {
		return WorkbookMongoConfig{}, errors.New("config.serverName must be a valid hostname or IP")
	}
	if err := validateOptionalCAPEM(cfg.CAPEM); err != nil {
		return WorkbookMongoConfig{}, err
	}
	if err := validateWorkbookUsers(cfg.Users); err != nil {
		return WorkbookMongoConfig{}, err
	}
	if len(cfg.Collections) == 0 || len(cfg.Collections) > workbookMaxCollections {
		return WorkbookMongoConfig{}, fmt.Errorf("config.collections must contain between 1 and %d collections", workbookMaxCollections)
	}
	for collection, fields := range cfg.Collections {
		if !workbookMongoName.MatchString(collection) || len(fields) == 0 || len(fields) > workbookMaxCollectionFields {
			return WorkbookMongoConfig{}, errors.New("config.collections contains an invalid collection name or field count")
		}
		for field, mode := range fields {
			if !validateWorkbookMongoProjectionPath(field) || mode.Validate() != nil {
				return WorkbookMongoConfig{}, errors.New("config.collections contains an invalid field path or disclosure mode")
			}
			for end := strings.LastIndexByte(field, '.'); end >= 0; end = strings.LastIndexByte(field[:end], '.') {
				if _, exists := fields[field[:end]]; exists {
					return WorkbookMongoConfig{}, errors.New("config.collections must not contain overlapping field prefixes")
				}
			}
		}
	}
	if cfg.MaxTimeMS != nil && (*cfg.MaxTimeMS < workbookMinMongoMaxTimeMS || *cfg.MaxTimeMS > workbookMaxMongoMaxTimeMS) {
		return WorkbookMongoConfig{}, fmt.Errorf("config.maxTimeMS must be between %d and %d", workbookMinMongoMaxTimeMS, workbookMaxMongoMaxTimeMS)
	}
	if err := cfg.Limits.Validate(); err != nil {
		return WorkbookMongoConfig{}, err
	}
	return cfg, nil
}

func decodeStrictWorkbookJSON(data []byte, dst any) error {
	if len(data) == 0 || len(data) > MaxWorkbookEngineConfigJSONBytes {
		return fmt.Errorf("config must be between 1 and %d bytes", MaxWorkbookEngineConfigJSONBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("config JSON does not match the engine schema")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("config JSON must contain a single JSON object")
	}
	return nil
}

var forbiddenWorkbookSecretKeys = map[string]struct{}{
	"password":         {},
	"passwd":           {},
	"pwd":              {},
	"pass":             {},
	"dsn":              {},
	"uri":              {},
	"connectionstring": {},
	"connstr":          {},
	"connectionurl":    {},
	"connectionuri":    {},
	"secret":           {},
	"token":            {},
	"apikey":           {},
	"privatekey":       {},
	"clientkey":        {},
	"authkey":          {},
	"credentials":      {},
}

var embeddedCredentialURIPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/\s@]+:[^/\s@]+@`)

func rejectForbiddenSecretKeys(raw []byte) error {
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return errors.New("config must be a JSON object")
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return errors.New("config must be a JSON object")
	}
	return walkForbiddenSecrets(obj, 0, "", 0)
}

// walkForbiddenSecrets rejects schema-level secret keys (password, dsn, secret,
// uri, etc.) and embedded private keys / credential-bearing URIs in any string
// value, while allowing legitimate database/cache data-name maps (MongoDB
// collections.*, Redis keys/hashFields/listKeys/hashKeys/setKeys/zsetKeys/
// metadataKeys, and ClickHouse table names under tables.*) to reference valid
// column, field, table, or key names like "password" or "secret".
func walkForbiddenSecrets(node any, depth int, parentKey string, dataKeySkipDepth int) error {
	if depth > 16 {
		return errors.New("config JSON nesting depth exceeded")
	}
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			if dataKeySkipDepth == 0 {
				normalized := normalizeSecretKeyName(k)
				if _, forbidden := forbiddenWorkbookSecretKeys[normalized]; forbidden {
					return errors.New("config must not contain embedded secret fields (password, dsn, secret, or uri)")
				}
			}
			nextSkip := 0
			if dataKeySkipDepth > 0 {
				nextSkip = dataKeySkipDepth - 1
			} else if depth == 0 {
				switch k {
				case "keys", "listKeys", "hashKeys", "setKeys", "zsetKeys", "metadataKeys", "tables":
					nextSkip = 1
				case "collections", "hashFields":
					nextSkip = 2
				}
			}
			if err := walkForbiddenSecrets(child, depth+1, k, nextSkip); err != nil {
				return err
			}
		}
	case []any:
		for _, elem := range v {
			if err := walkForbiddenSecrets(elem, depth+1, parentKey, dataKeySkipDepth); err != nil {
				return err
			}
		}
	case string:
		if strings.Contains(strings.ToUpper(v), "PRIVATE KEY") || embeddedCredentialURIPattern.MatchString(v) {
			return errors.New("config must not contain embedded credentials, private keys, or credential-bearing URIs")
		}
	}
	return nil
}

func normalizeSecretKeyName(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range strings.ToLower(key) {
		if r == '_' || r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func validateWorkbookAddress(addr string) (string, int, bool) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return "", 0, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false
	}
	if net.JoinHostPort(host, strconv.Itoa(port)) != addr {
		return "", 0, false
	}
	return host, port, true
}

func validateWorkbookHostOrIP(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, " \t\r\n*[]/\\") {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !workbookHostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validateOptionalCAPEM(caPEM string) error {
	if caPEM == "" {
		return nil
	}
	if len(caPEM) > MaxWorkbookEngineConfigJSONBytes {
		return errors.New("config.caPem exceeds maximum size")
	}
	rest := []byte(caPEM)
	certCount := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			if len(bytes.TrimSpace(rest)) > 0 {
				return errors.New("config.caPem must contain only valid PEM CERTIFICATE blocks")
			}
			break
		}
		if block.Type != "CERTIFICATE" {
			return errors.New("config.caPem must contain only CERTIFICATE PEM blocks (private keys are forbidden)")
		}
		certCount++
	}
	if certCount == 0 {
		return errors.New("config.caPem must contain at least one valid X.509 certificate")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(caPEM)) {
		return errors.New("config.caPem contains an invalid X.509 certificate")
	}
	return nil
}

func validateWorkbookUsers(users []uint64) error {
	if len(users) == 0 || len(users) > workbookMaxApprovedUsers {
		return fmt.Errorf("config.users must contain between 1 and %d user IDs", workbookMaxApprovedUsers)
	}
	seen := make(map[uint64]struct{}, len(users))
	for _, id := range users {
		if id == 0 {
			return errors.New("config.users entries must be positive user IDs")
		}
		if _, dup := seen[id]; dup {
			return errors.New("config.users must not contain duplicate user IDs")
		}
		seen[id] = struct{}{}
	}
	return nil
}

func validateWorkbookMongoProjectionPath(path string) bool {
	parts := strings.Split(path, ".")
	if len(parts) > workbookMaxMongoProjection || len(path) > workbookMaxMongoPathLen {
		return false
	}
	return !slices.ContainsFunc(parts, func(part string) bool {
		return !(part == "_id" || (workbookMongoField.MatchString(part) && !strings.HasPrefix(part, "__")))
	})
}
