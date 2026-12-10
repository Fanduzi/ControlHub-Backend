package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	redisWorksheetTimeout    = 2 * time.Second
	redisManifestMaxBytes    = 64 << 10
	redisKeyPattern          = `[A-Za-z0-9:_-]{1,128}`
	redisCollectionMaxItems  = 50
	redisSlowlogDefaultCount = 10
	redisSlowlogMaxCount     = 25
)

var (
	redisKey      = regexp.MustCompile(`^` + redisKeyPattern + `$`)
	redisGet      = regexp.MustCompile(`^(?i:GET)[ \t]+(` + redisKeyPattern + `)$`)
	redisHGet     = regexp.MustCompile(`^(?i:HGET)[ \t]+(` + redisKeyPattern + `)[ \t]+(` + redisKeyPattern + `)$`)
	redisMetadata = regexp.MustCompile(`^(?i:(TYPE|TTL))[ \t]+(` + redisKeyPattern + `)$`)
	redisLRange   = regexp.MustCompile(`^(?i:LRANGE)[ \t]+(` + redisKeyPattern + `)[ \t]+(-?[0-9]+)[ \t]+(-?[0-9]+)$`)
	redisHGetAll  = regexp.MustCompile(`^(?i:HGETALL)[ \t]+(` + redisKeyPattern + `)$`)
	redisSMembers = regexp.MustCompile(`^(?i:SMEMBERS)[ \t]+(` + redisKeyPattern + `)$`)
	redisZRange   = regexp.MustCompile(`^(?i:ZRANGE)[ \t]+(` + redisKeyPattern + `)[ \t]+(-?[0-9]+)[ \t]+(-?[0-9]+)(?:[ \t]+(?i:(WITHSCORES)))?$`)
	redisSlowlog  = regexp.MustCompile(`^(?i:SLOWLOG)[ \t]+(?i:GET)(?:[ \t]+(-?[0-9]+))?$`)
	redisUsername = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// RedisWorksheet binds one or more trusted non-production Redis targets to DB 0.
// Each discovery or Run reads a fresh snapshot of the operator-owned approval(s).
type RedisWorksheet struct {
	path         string
	execution    *QueryExecutionService
	limiter      *worksheetRunLimiter
	poolCache    *TargetPoolCache
	managedStore WorkbookEngineManagedStore
	warnings     workbookWarningLog
}

func NewRedisWorksheet(path string, execution *QueryExecutionService) *RedisWorksheet {
	worksheet := &RedisWorksheet{path: path, execution: execution, limiter: newWorksheetRunLimiter(time.Now)}
	if execution != nil {
		execution.redisWorksheet = worksheet
	}
	return worksheet
}

// WithTargetPoolCache enables bounded TLS RESP2 connection reuse for Redis
// worksheet operations while keeping credential/CA isolation and fail-closed
// discard on protocol/cancellation anomalies.
func (s *RedisWorksheet) WithTargetPoolCache(cache *TargetPoolCache) *RedisWorksheet {
	s.poolCache = cache
	return s
}

// WithManagedConfigStore attaches the DB-managed workbook engine configuration
// store so Redis targets configured in MySQL merge with file-based configs.
func (s *RedisWorksheet) WithManagedConfigStore(store WorkbookEngineManagedStore) *RedisWorksheet {
	s.managedStore = store
	return s
}

type redisApproval struct {
	TargetID       uint64                                           `json:"targetId"`
	Environment    string                                           `json:"environment"`
	Address        string                                           `json:"address"`
	User           string                                           `json:"user"`
	CredentialRef  string                                           `json:"credentialRef"`
	CAPEM          string                                           `json:"caPem"`
	ServerName     string                                           `json:"serverName,omitempty"`
	Users          []uint64                                         `json:"users"`
	Keys           map[string]model.ResultDisclosureMode            `json:"keys"`
	HashFields     map[string]map[string]model.ResultDisclosureMode `json:"hashFields"`
	ListKeys       map[string]model.ResultDisclosureMode            `json:"listKeys,omitempty"`
	HashKeys       map[string]model.ResultDisclosureMode            `json:"hashKeys,omitempty"`
	SetKeys        map[string]model.ResultDisclosureMode            `json:"setKeys,omitempty"`
	ZSetKeys       map[string]model.ResultDisclosureMode            `json:"zsetKeys,omitempty"`
	AllowSlowlog   bool                                             `json:"allowSlowlog,omitempty"`
	SearchPrefixes []string                                         `json:"searchPrefixes"`
	MetadataKeys   []string                                         `json:"metadataKeys"`
	Limits         *worksheetRunLimitsWire                          `json:"limits"`

	limits            worksheetRunLimits
	managed           bool
	managedVersion    uint64
	environmentPolicy model.QueryEnvironmentPolicy
}

func parseRedisApproval(data []byte) (redisApproval, uint64, string, bool) {
	var a redisApproval
	if json.Unmarshal(data, &a) != nil {
		return redisApproval{}, 0, "invalid_json", false
	}
	hasApproval := len(a.Keys) > 0 || len(a.HashFields) > 0 || len(a.MetadataKeys) > 0 || len(a.SearchPrefixes) > 0 ||
		len(a.ListKeys) > 0 || len(a.HashKeys) > 0 || len(a.SetKeys) > 0 || len(a.ZSetKeys) > 0 || a.AllowSlowlog
	if a.TargetID == 0 || !isApprovedNonProduction(a.Environment) || !hasApproval {
		return redisApproval{}, 0, "invalid_approval", false
	}
	if _, _, ok := validWorkbookHostPort(a.Address); !ok {
		return redisApproval{}, 0, "invalid_approval", false
	}
	if len(a.Users) == 0 || !redisUsername.MatchString(a.User) || a.User == "default" || model.ValidateCredentialRef(a.CredentialRef) != nil {
		return redisApproval{}, 0, "invalid_approval", false
	}
	for _, keyMap := range []map[string]model.ResultDisclosureMode{a.Keys, a.ListKeys, a.HashKeys, a.SetKeys, a.ZSetKeys} {
		for key, mode := range keyMap {
			if !redisKey.MatchString(key) || mode.Validate() != nil {
				return redisApproval{}, 0, "invalid_approval", false
			}
		}
	}
	for key, fields := range a.HashFields {
		if !redisKey.MatchString(key) || len(fields) == 0 {
			return redisApproval{}, 0, "invalid_approval", false
		}
		for field, mode := range fields {
			if !redisKey.MatchString(field) || mode.Validate() != nil {
				return redisApproval{}, 0, "invalid_approval", false
			}
		}
	}
	for _, prefix := range a.SearchPrefixes {
		if !redisKey.MatchString(prefix) {
			return redisApproval{}, 0, "invalid_approval", false
		}
	}
	for _, key := range a.MetadataKeys {
		if !redisKey.MatchString(key) {
			return redisApproval{}, 0, "invalid_approval", false
		}
	}
	limits, ok := a.Limits.resolve()
	if !ok {
		return redisApproval{}, 0, "invalid_approval", false
	}
	a.limits = limits
	return a, a.TargetID, "", true
}

func (a redisApproval) capabilities() []string {
	caps := make([]string, 0, 9)
	if len(a.Keys) > 0 {
		caps = append(caps, "get")
	}
	if len(a.HashKeys) > 0 {
		caps = append(caps, "hash_scan")
	}
	if len(a.HashFields) > 0 {
		caps = append(caps, "hget")
	}
	if len(a.SearchPrefixes) > 0 {
		caps = append(caps, "key_search")
	}
	if len(a.ListKeys) > 0 {
		caps = append(caps, "list")
	}
	if len(a.MetadataKeys) > 0 {
		caps = append(caps, "metadata")
	}
	if len(a.SetKeys) > 0 {
		caps = append(caps, "set_scan")
	}
	if a.AllowSlowlog {
		caps = append(caps, "slowlog")
	}
	if len(a.ZSetKeys) > 0 {
		caps = append(caps, "zset")
	}
	slices.Sort(caps)
	return caps
}

func (s *RedisWorksheet) loadApprovals() jsonApprovalSnapshot[redisApproval] {
	return s.loadApprovalsContext(context.Background())
}

func (s *RedisWorksheet) loadApprovalsContext(ctx context.Context) jsonApprovalSnapshot[redisApproval] {
	if s == nil {
		return jsonApprovalSnapshot[redisApproval]{mode: model.WorkbookEngineModeDisabled}
	}
	snap := jsonApprovalSnapshot[redisApproval]{mode: model.WorkbookEngineModeDisabled}
	if s.path != "" {
		snap = loadJSONApprovalSet(model.WorkbookEngineRedis, s.path, redisManifestMaxBytes, parseRedisApproval, &s.warnings)
	}
	if s.managedStore != nil {
		qCtx, cancel := workbookManagedContext(ctx)
		rows, err := s.managedStore.ListWorkbookEngineConfigsByEngine(qCtx, model.WorkbookEngineTypeRedis)
		cancel()
		if err != nil {
			// Fail closed: never fall back to file approvals when DB revocation state cannot be read.
			snap.targets = nil
			return snap
		}
		if len(rows) > 0 {
			if snap.targets == nil {
				snap.targets = make(map[uint64]redisApproval, len(rows))
			}
			for _, rec := range rows {
				// Any DB-managed row for a resource overrides file approval (even when disabled/archived).
				delete(snap.targets, rec.ResourceID)
				if a, ok := managedRedisApprovalFromConfig(rec); ok {
					snap.targets[a.TargetID] = a
				}
			}
			if snap.mode == model.WorkbookEngineModeDisabled && len(snap.targets) > 0 {
				snap.mode = model.WorkbookEngineModeMulti
			}
		}
	}
	return snap
}

// Diagnostics returns a metadata-only runtime configuration summary for the
// Redis workbook engine. It never exposes host paths, filenames, secrets, or CA PEMs.
func (s *RedisWorksheet) Diagnostics() model.WorkbookEngineDiagnostic {
	return s.DiagnosticsContext(context.Background())
}

// DiagnosticsContext returns metadata-only Redis workbook diagnostics combining
// file-based and DB-managed targets.
func (s *RedisWorksheet) DiagnosticsContext(ctx context.Context) model.WorkbookEngineDiagnostic {
	snap := s.loadApprovalsContext(ctx)
	targets := make([]model.WorkbookEngineTargetSummary, 0, len(snap.targets))
	for _, a := range snap.targets {
		targets = append(targets, model.WorkbookEngineTargetSummary{
			TargetID:      a.TargetID,
			Environment:   a.Environment,
			CredentialRef: a.CredentialRef,
			Capabilities:  a.capabilities(),
		})
	}
	return model.WorkbookEngineDiagnostic{
		Engine:            model.WorkbookEngineRedis,
		Mode:              snap.mode,
		InvalidFileCount:  snap.invalidFileCount,
		ConfiguredTargets: capWorkbookTargetSummaries(targets),
	}
}

func (s *RedisWorksheet) approval(target model.QueryTarget, user uint64) (redisApproval, error) {
	return s.approvalContext(context.Background(), target, user)
}

func (s *RedisWorksheet) approvalContext(ctx context.Context, target model.QueryTarget, user uint64) (redisApproval, error) {
	var a redisApproval
	t := target.ConnectionContext
	if t.Engine != "redis" || t.Host == "" || t.Port < 1 || t.Port > 65535 || user == 0 {
		return a, ErrQueryNotAllowed
	}
	snap := s.loadApprovalsContext(ctx)
	matched, ok := snap.targets[target.ResourceID]
	if !ok {
		return a, ErrQueryNotAllowed
	}
	if matched.managed {
		if !workbookEnvironmentPolicyAllows(matched.environmentPolicy, t.Environment) {
			return a, ErrQueryNotAllowed
		}
	} else if !isApprovedNonProduction(t.Environment) {
		return a, ErrQueryNotAllowed
	}
	if matched.Environment != t.Environment || matched.Address != net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) || !slices.Contains(matched.Users, user) {
		return a, ErrQueryNotAllowed
	}
	return matched, nil
}

func redisCredentialURL(secret, address string) (*url.URL, error) {
	u, err := url.Parse(secret)
	if err != nil || u.Scheme != "rediss" || u.Host != address || u.Path != "/0" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.User == nil || !redisUsername.MatchString(u.User.Username()) || u.User.Username() == "default" {
		return nil, ErrQueryNotAllowed
	}
	if password, ok := u.User.Password(); !ok || password == "" {
		return nil, ErrQueryNotAllowed
	}
	return u, nil
}

func (s *RedisWorksheet) binding(ctx context.Context, target model.QueryTarget, a redisApproval) (string, *tls.Config, error) {
	if s == nil || s.execution == nil || s.execution.credentials == nil {
		return "", nil, ErrQueryNotAllowed
	}
	if a.managed {
		if !workbookEnvironmentPolicyAllows(a.environmentPolicy, target.ConnectionContext.Environment) {
			return "", nil, ErrQueryNotAllowed
		}
	} else {
		meta, err := s.execution.executions.GetCredential(ctx, target.ResourceID, "")
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, model.ErrInvalidCredentialMetadata) {
				return "", nil, ErrQueryNotAllowed
			}
			return "", nil, ErrQueryBackendFailure
		}
		if !meta.Enabled || meta.Engine != "redis" || meta.EnvironmentPolicy != model.QueryEnvPolicyNonProdOnly || meta.CredentialRef != a.CredentialRef || meta.ValidateConnectionIdentity() != nil {
			return "", nil, ErrQueryNotAllowed
		}
	}
	secret, err := s.execution.credentials.Resolve(ctx, a.CredentialRef)
	if err != nil {
		return "", nil, ErrQueryNotAllowed
	}
	u, err := redisCredentialURL(secret, a.Address)
	if err != nil || u.User.Username() != a.User {
		return "", nil, ErrQueryNotAllowed
	}
	var roots *x509.CertPool
	if a.CAPEM != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(a.CAPEM)) {
			return "", nil, ErrQueryNotAllowed
		}
	} else if !a.managed {
		return "", nil, ErrQueryNotAllowed
	}
	serverName := target.ConnectionContext.Host
	if a.ServerName != "" {
		serverName = a.ServerName
	}
	password, _ := u.User.Password()
	return password, &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}, nil
}

// ApplyWorksheetActions projects the caller's approved keys and hash fields.
func (s *RedisWorksheet) ApplyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) {
	s.applyWorksheetActions(ctx, target, user)
}

func (s *RedisWorksheet) applyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) []string {
	a, err := s.approvalContext(ctx, *target, user)
	if err != nil {
		return nil
	}
	if _, _, err := s.binding(ctx, *target, a); err != nil {
		return nil
	}
	totalKeys := len(a.Keys) + len(a.HashFields) + len(a.MetadataKeys) + len(a.ListKeys) + len(a.HashKeys) + len(a.SetKeys) + len(a.ZSetKeys)
	keys := make([]string, 0, totalKeys)
	seen := make(map[string]bool, totalKeys)
	addKey := func(key string) {
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	for _, keyMap := range []map[string]model.ResultDisclosureMode{a.Keys, a.ListKeys, a.HashKeys, a.SetKeys, a.ZSetKeys} {
		for key := range keyMap {
			addKey(key)
		}
	}
	for key := range a.HashFields {
		addKey(key)
	}
	for _, key := range a.MetadataKeys {
		addKey(key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		node := model.QueryTargetSchemaPreviewNode{Kind: "redis_key", Name: key}
		if fields, ok := a.HashFields[key]; ok {
			names := make([]string, 0, len(fields))
			for field := range fields {
				names = append(names, field)
			}
			slices.Sort(names)
			for _, field := range names {
				node.Children = append(node.Children, model.QueryTargetSchemaPreviewNode{Kind: "redis_hash_field", Name: field})
			}
		}
		target.SchemaPreview = append(target.SchemaPreview, node)
	}
	target.AvailableActions.RedisKeySearch = len(a.SearchPrefixes) != 0
	target.AvailableActions.Run = true
	target.Readiness = model.ReadinessReady
	target.MissingFields = []string{}
	target.Governance.ExecutionEnabled = true
	target.Governance.SafetyState = model.SafetyStateReadonlySandboxEnabled
	target.Governance.CredentialState = string(model.QueryCredentialRuntimeSecretResolved)
	target.Governance.SafetyNote = "Approved read-only Redis worksheet"
	policyNote := "Non-production, bounded read-only Redis commands within approved DB 0 scope"
	if a.managed && isProductionEnvironment(target.ConnectionContext.Environment) {
		policyNote = "Governed bounded read-only Redis commands within approved DB 0 scope (all environments policy)"
	}
	target.Governance.PolicyNotes = []string{policyNote}
	return a.SearchPrefixes
}

func (s *RedisWorksheet) execute(ctx context.Context, identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	started := time.Now()
	attempt, cancel := context.WithTimeout(ctx, redisWorksheetTimeout)
	defer cancel()
	rec := model.QueryExecutionRecord{TargetResourceID: target.ResourceID, Engine: "redis", StatementPreview: redisStatementPreview(req.Statement), Status: model.QueryExecutionSuccess, ReservationID: identity.ReservationID}
	if identity.Kind == model.QueryExecutionActorUser {
		rec.ActorUserID = identity.ID
	} else {
		rec.ActorMachinePrincipalID = identity.ID
	}
	columns, rows, truncated, limitApplied, err := s.read(attempt, cancel, identity, target, req, &rec)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	if err == nil {
		rec.RowCount = len(rows)
	} else {
		switch {
		case errors.Is(err, ErrQueryNotAllowed):
			rec.Status, rec.ErrorCode = model.QueryExecutionRejected, "query_not_allowed"
		case errors.Is(err, ErrQueryValidationFailed):
			rec.Status, rec.ErrorCode = model.QueryExecutionRejected, "validation_failed"
		default:
			rec.Status, err, rec.ErrorCode, rec.ErrorMessage = classifyExecutorError(err)
		}
	}
	rec.DurationMs = time.Since(started).Milliseconds()
	id, persistErr := s.execution.persistEvidencePair(ctx, rec, executionEvidenceQuery)
	if persistErr != nil {
		return model.QueryExecuteResponse{}, ErrQueryBackendFailure
	}
	if err != nil {
		return model.QueryExecuteResponse{}, err
	}
	cellTruncated := make([][]bool, len(rows))
	for i := range rows {
		cellTruncated[i] = make([]bool, len(columns))
	}
	return model.QueryExecuteResponse{
		ExecutionID: id, TargetResourceID: target.ResourceID, Engine: rec.Engine, Status: rec.Status,
		Columns: columns, Rows: rows, RowCount: rec.RowCount, Truncated: truncated, LimitApplied: limitApplied,
		CellTruncated: cellTruncated,
		ExecutedAt:    started.UTC(), DurationMs: rec.DurationMs,
	}, nil
}

// redisStatementPreview is the fixed evidence label for a Redis statement.
// Key, field and value never enter the preview.
func redisStatementPreview(statement string) string {
	if fields := strings.Fields(statement); len(fields) > 0 {
		switch strings.ToUpper(fields[0]) {
		case "HGET":
			return "Redis HGET"
		case "TYPE":
			return "Redis TYPE"
		case "TTL":
			return "Redis TTL"
		case "LRANGE":
			return "Redis LRANGE"
		case "HGETALL":
			return "Redis HGETALL"
		case "SMEMBERS":
			return "Redis SMEMBERS"
		case "ZRANGE":
			return "Redis ZRANGE"
		case "SLOWLOG":
			return "Redis SLOWLOG"
		}
	}
	return "Redis GET"
}

type redisCommandKind int

const (
	redisCmdGet redisCommandKind = iota
	redisCmdHGet
	redisCmdMetadata
	redisCmdLRange
	redisCmdHGetAll
	redisCmdSMembers
	redisCmdZRange
	redisCmdSlowlog
)

type redisCommand struct {
	kind       redisCommandKind
	verb       string
	key        string
	field      string
	start      int64
	stop       int64
	withScores bool
	count      int
}

func parseRedisCommand(statement string) (redisCommand, error) {
	if parts := redisGet.FindStringSubmatch(statement); parts != nil {
		return redisCommand{kind: redisCmdGet, key: parts[1]}, nil
	}
	if parts := redisHGet.FindStringSubmatch(statement); parts != nil {
		return redisCommand{kind: redisCmdHGet, key: parts[1], field: parts[2]}, nil
	}
	if parts := redisMetadata.FindStringSubmatch(statement); parts != nil {
		return redisCommand{kind: redisCmdMetadata, verb: strings.ToUpper(parts[1]), key: parts[2]}, nil
	}
	if parts := redisLRange.FindStringSubmatch(statement); parts != nil {
		start, err1 := strconv.ParseInt(parts[2], 10, 64)
		stop, err2 := strconv.ParseInt(parts[3], 10, 64)
		if err1 != nil || err2 != nil || start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
			return redisCommand{}, ErrQueryValidationFailed
		}
		return redisCommand{kind: redisCmdLRange, key: parts[1], start: start, stop: stop}, nil
	}
	if parts := redisHGetAll.FindStringSubmatch(statement); parts != nil {
		return redisCommand{kind: redisCmdHGetAll, key: parts[1]}, nil
	}
	if parts := redisSMembers.FindStringSubmatch(statement); parts != nil {
		return redisCommand{kind: redisCmdSMembers, key: parts[1]}, nil
	}
	if parts := redisZRange.FindStringSubmatch(statement); parts != nil {
		start, err1 := strconv.ParseInt(parts[2], 10, 64)
		stop, err2 := strconv.ParseInt(parts[3], 10, 64)
		if err1 != nil || err2 != nil || start < 0 || stop < start || stop-start >= redisCollectionMaxItems {
			return redisCommand{}, ErrQueryValidationFailed
		}
		return redisCommand{kind: redisCmdZRange, key: parts[1], start: start, stop: stop, withScores: parts[4] != ""}, nil
	}
	if parts := redisSlowlog.FindStringSubmatch(statement); parts != nil {
		count := redisSlowlogDefaultCount
		if parts[1] != "" {
			n, err := strconv.Atoi(parts[1])
			if err != nil || n < 1 || n > redisSlowlogMaxCount {
				return redisCommand{}, ErrQueryValidationFailed
			}
			count = n
		}
		return redisCommand{kind: redisCmdSlowlog, count: count}, nil
	}
	return redisCommand{}, ErrQueryValidationFailed
}

func (s *RedisWorksheet) read(ctx context.Context, cancel context.CancelFunc, identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest, rec *model.QueryExecutionRecord) ([]model.QueryResultColumn, [][]any, bool, int, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, nil, false, 0, err
	}
	a, err := s.approvalContext(ctx, target, user)
	if err != nil {
		return nil, nil, false, 0, err
	}
	if req.Database != "" || req.Schema != "" || req.ClientExecutionID != "" || req.ClickHouseGeneration != "" || req.Pagination != nil || len(req.Statement) > 300 {
		return nil, nil, false, 0, ErrQueryValidationFailed
	}
	cmd, err := parseRedisCommand(strings.Trim(req.Statement, " \t\r\n"))
	if err != nil {
		return nil, nil, false, 0, err
	}
	var columns []model.QueryResultColumn
	var plan DisclosurePlan
	rawCol := ColumnDisclosure{Mode: model.ResultDisclosureRawCopyAllowed, CopyAllowed: true}
	modeCol := func(m model.ResultDisclosureMode) ColumnDisclosure {
		return ColumnDisclosure{Mode: m, CopyAllowed: m == model.ResultDisclosureRawCopyAllowed}
	}
	limitApplied := 1
	switch cmd.kind {
	case redisCmdGet:
		m, ok := a.Keys[cmd.key]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{{Name: "value", DatabaseType: "string", Nullable: true}}
		plan.Columns = []ColumnDisclosure{modeCol(m)}
	case redisCmdHGet:
		m, ok := a.HashFields[cmd.key][cmd.field]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{{Name: "value", DatabaseType: "string", Nullable: true}}
		plan.Columns = []ColumnDisclosure{modeCol(m)}
	case redisCmdMetadata:
		if !slices.Contains(a.MetadataKeys, cmd.key) {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		col := model.QueryResultColumn{Name: "type", DatabaseType: "string"}
		if cmd.verb == "TTL" {
			col = model.QueryResultColumn{Name: "ttl_seconds", DatabaseType: "integer"}
		}
		columns = []model.QueryResultColumn{col}
		plan.Columns = []ColumnDisclosure{rawCol}
	case redisCmdLRange:
		m, ok := a.ListKeys[cmd.key]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{
			{Name: "index", DatabaseType: "integer"},
			{Name: "value", DatabaseType: "string"},
		}
		plan.Columns = []ColumnDisclosure{rawCol, modeCol(m)}
		limitApplied = int(cmd.stop - cmd.start + 1)
	case redisCmdHGetAll:
		m, ok := a.HashKeys[cmd.key]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{
			{Name: "field", DatabaseType: "string"},
			{Name: "value", DatabaseType: "string"},
		}
		plan.Columns = []ColumnDisclosure{rawCol, modeCol(m)}
		limitApplied = redisCollectionMaxItems
	case redisCmdSMembers:
		m, ok := a.SetKeys[cmd.key]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{{Name: "member", DatabaseType: "string"}}
		plan.Columns = []ColumnDisclosure{modeCol(m)}
		limitApplied = redisCollectionMaxItems
	case redisCmdZRange:
		m, ok := a.ZSetKeys[cmd.key]
		if !ok {
			return nil, nil, false, 0, ErrQueryDisclosureBlocked
		}
		columns = []model.QueryResultColumn{
			{Name: "rank", DatabaseType: "integer"},
			{Name: "member", DatabaseType: "string"},
		}
		plan.Columns = []ColumnDisclosure{rawCol, modeCol(m)}
		if cmd.withScores {
			columns = append(columns, model.QueryResultColumn{Name: "score", DatabaseType: "string"})
			plan.Columns = append(plan.Columns, rawCol)
		}
		limitApplied = int(cmd.stop - cmd.start + 1)
	case redisCmdSlowlog:
		if !a.AllowSlowlog {
			return nil, nil, false, 0, ErrQueryNotAllowed
		}
		columns = []model.QueryResultColumn{
			{Name: "id", DatabaseType: "integer"},
			{Name: "timestamp_utc", DatabaseType: "string"},
			{Name: "duration_us", DatabaseType: "integer"},
			{Name: "command_name", DatabaseType: "string"},
		}
		plan.Columns = []ColumnDisclosure{rawCol, rawCol, rawCol, rawCol}
		limitApplied = cmd.count
	}
	password, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return nil, nil, false, 0, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return nil, nil, false, 0, ErrQueryRateLimited
	}
	defer release()
	unregister := s.execution.registerActiveQuery(ctx, target, identity, "0", "", cancel)
	defer unregister()
	var rows [][]any
	var truncated bool
	switch cmd.kind {
	case redisCmdMetadata:
		var value any
		value, err = readRedisMetadataPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.verb, cmd.key, &rec.RemoteState)
		if err == nil {
			rows = [][]any{{value}}
		}
	case redisCmdHGet:
		var value any
		value, err = readRedisHGETPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, cmd.field, &rec.RemoteState)
		if err == nil {
			rows = [][]any{{value}}
		}
	case redisCmdGet:
		var value any
		value, err = readRedisGETPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, &rec.RemoteState)
		if err == nil {
			rows = [][]any{{value}}
		}
	case redisCmdLRange:
		var items []string
		items, err = readRedisLRANGEPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, cmd.start, cmd.stop, &rec.RemoteState)
		if err == nil {
			rows = make([][]any, len(items))
			for i, item := range items {
				rows[i] = []any{strconv.FormatInt(cmd.start+int64(i), 10), item}
			}
		}
	case redisCmdHGetAll:
		var res redisHashScanResult
		res, err = readRedisHGETALLPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, &rec.RemoteState)
		if err == nil {
			truncated = res.truncated
			rows = make([][]any, len(res.pairs))
			for i, pair := range res.pairs {
				rows[i] = []any{pair.field, pair.value}
			}
		}
	case redisCmdSMembers:
		var res redisSetScanResult
		res, err = readRedisSMEMBERSPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, &rec.RemoteState)
		if err == nil {
			truncated = res.truncated
			rows = make([][]any, len(res.members))
			for i, member := range res.members {
				rows[i] = []any{member}
			}
		}
	case redisCmdZRange:
		var entries []redisZSetEntry
		entries, err = readRedisZRANGEPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.key, cmd.start, cmd.stop, cmd.withScores, &rec.RemoteState)
		if err == nil {
			rows = make([][]any, len(entries))
			for i, entry := range entries {
				rank := strconv.FormatInt(cmd.start+int64(i), 10)
				if cmd.withScores {
					rows[i] = []any{rank, entry.member, entry.score}
				} else {
					rows[i] = []any{rank, entry.member}
				}
			}
		}
	case redisCmdSlowlog:
		var entries []redisSlowlogEntry
		entries, err = readRedisSLOWLOGPooled(ctx, s.poolCache, a.Address, a.User, password, []byte(a.CAPEM), tlsConfig, cmd.count, &rec.RemoteState)
		if err == nil {
			rows = make([][]any, len(entries))
			for i, entry := range entries {
				rows[i] = []any{entry.id, entry.timestampUTC, entry.durationUS, entry.commandName}
			}
		}
	}
	unregister()
	if err != nil {
		var networkError net.Error
		if errors.As(err, &networkError) && networkError.Timeout() {
			return nil, nil, false, 0, context.DeadlineExceeded
		}
		return nil, nil, false, 0, err
	}
	outCols, outRows, err := s.execution.disclosure.Apply(plan, columns, rows)
	return outCols, outRows, truncated, limitApplied, err
}
