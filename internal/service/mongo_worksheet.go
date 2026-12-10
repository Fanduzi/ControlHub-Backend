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
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	mongoWorksheetTimeout    = 2 * time.Second
	mongoManifestMaxBytes    = 64 << 10
	mongoStatementMaxLen     = 4096
	mongoFieldValueLimit     = 1024
	mongoRowLimitDefault     = 50
	mongoRowLimitMax         = 100
	mongoFilterFieldMax      = 16
	mongoSortFieldMax        = 4
	mongoAggregateMaxStages  = 5
	mongoGroupAccumulatorMax = 8
	mongoCollectionFields    = 32
	mongoDefaultMaxTimeMS    = 500
	mongoComment             = "controlhub-worksheet"
)

var (
	mongoName      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	mongoField     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	mongoFind      = regexp.MustCompile(`^db\.([A-Za-z0-9_-]{1,64})\.find\(`)
	mongoAggregate = regexp.MustCompile(`^db\.([A-Za-z0-9_-]{1,64})\.aggregate\(`)
)

// MongoWorksheet binds one or more trusted non-production MongoDB targets to
// their approved databases. Each discovery or Run reads a fresh snapshot of the
// operator-owned approval(s); every Run is an index-gated find or bounded aggregate.
type MongoWorksheet struct {
	path        string
	execution   *QueryExecutionService
	limiter     *worksheetRunLimiter
	snapshotKey []byte
	poolCache   *TargetPoolCache
	warnings    workbookWarningLog
}

func NewMongoWorksheet(path string, execution *QueryExecutionService, snapshotKey string) *MongoWorksheet {
	worksheet := &MongoWorksheet{path: path, execution: execution, limiter: newWorksheetRunLimiter(time.Now), snapshotKey: []byte(snapshotKey)}
	if execution != nil {
		execution.mongoWorksheet = worksheet
	}
	return worksheet
}

// WithTargetPoolCache enables bounded TLS SCRAM-SHA-256 *mongo.Client reuse
// keyed by endpoint, database, credentials, authSource, serverName, and CA PEM.
func (s *MongoWorksheet) WithTargetPoolCache(cache *TargetPoolCache) *MongoWorksheet {
	s.poolCache = cache
	return s
}

type mongoApproval struct {
	TargetID       uint64                                           `json:"targetId"`
	Environment    string                                           `json:"environment"`
	Address        string                                           `json:"address"`
	User           string                                           `json:"user"`
	CredentialRef  string                                           `json:"credentialRef"`
	CAPEM          string                                           `json:"caPem"`
	Users          []uint64                                         `json:"users"`
	Database       string                                           `json:"database"`
	Collections    map[string]map[string]model.ResultDisclosureMode `json:"collections"`
	AllowAggregate bool                                             `json:"allowAggregate,omitempty"`
	MaxTimeMS      *int                                             `json:"maxTimeMS"`
	Limits         *worksheetRunLimitsWire                          `json:"limits"`

	limits    worksheetRunLimits
	maxTimeMS int64
}

func mongoFieldNameValid(name string) bool {
	return name == "_id" || (mongoField.MatchString(name) && !strings.HasPrefix(name, "__"))
}

func mongoProjectionPathValid(path string) bool {
	parts := strings.Split(path, ".")
	if len(parts) > 4 || len(path) > 128 {
		return false
	}
	return !slices.ContainsFunc(parts, func(part string) bool { return !mongoFieldNameValid(part) })
}

func parseMongoApproval(data []byte) (mongoApproval, uint64, string, bool) {
	var a mongoApproval
	if json.Unmarshal(data, &a) != nil {
		return mongoApproval{}, 0, "invalid_json", false
	}
	if a.TargetID == 0 || !isApprovedNonProduction(a.Environment) {
		return mongoApproval{}, 0, "invalid_approval", false
	}
	if _, _, ok := validWorkbookHostPort(a.Address); !ok {
		return mongoApproval{}, 0, "invalid_approval", false
	}
	if len(a.Users) == 0 || !mongoName.MatchString(a.User) || model.ValidateCredentialRef(a.CredentialRef) != nil || !mongoName.MatchString(a.Database) || len(a.Collections) == 0 {
		return mongoApproval{}, 0, "invalid_approval", false
	}
	for collection, fields := range a.Collections {
		if !mongoName.MatchString(collection) || len(fields) == 0 || len(fields) > mongoCollectionFields {
			return mongoApproval{}, 0, "invalid_approval", false
		}
		for field, mode := range fields {
			if !mongoProjectionPathValid(field) || mode.Validate() != nil {
				return mongoApproval{}, 0, "invalid_approval", false
			}
			for end := strings.LastIndexByte(field, '.'); end >= 0; end = strings.LastIndexByte(field[:end], '.') {
				if _, exists := fields[field[:end]]; exists {
					return mongoApproval{}, 0, "invalid_approval", false
				}
			}
		}
	}
	maxTimeMS := int64(mongoDefaultMaxTimeMS)
	if a.MaxTimeMS != nil {
		if *a.MaxTimeMS < 50 || *a.MaxTimeMS > 2000 {
			return mongoApproval{}, 0, "invalid_approval", false
		}
		maxTimeMS = int64(*a.MaxTimeMS)
	}
	a.maxTimeMS = maxTimeMS
	limits, ok := a.Limits.resolve()
	if !ok {
		return mongoApproval{}, 0, "invalid_approval", false
	}
	a.limits = limits
	return a, a.TargetID, "", true
}

func (a mongoApproval) capabilities() []string {
	caps := make([]string, 0, 2)
	if a.AllowAggregate {
		caps = append(caps, "aggregate")
	}
	if len(a.Collections) > 0 {
		caps = append(caps, "find")
	}
	slices.Sort(caps)
	return caps
}

func (s *MongoWorksheet) loadApprovals() jsonApprovalSnapshot[mongoApproval] {
	if s == nil || s.path == "" {
		return jsonApprovalSnapshot[mongoApproval]{mode: model.WorkbookEngineModeDisabled}
	}
	return loadJSONApprovalSet(model.WorkbookEngineMongoDB, s.path, mongoManifestMaxBytes, parseMongoApproval, &s.warnings)
}

// Diagnostics returns a metadata-only runtime configuration summary for the
// MongoDB workbook engine. It never exposes host paths, filenames, secrets, or CA PEMs.
func (s *MongoWorksheet) Diagnostics() model.WorkbookEngineDiagnostic {
	snap := s.loadApprovals()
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
		Engine:            model.WorkbookEngineMongoDB,
		Mode:              snap.mode,
		InvalidFileCount:  snap.invalidFileCount,
		ConfiguredTargets: sortWorkbookTargetSummaries(targets),
	}
}

func (s *MongoWorksheet) approval(target model.QueryTarget, user uint64) (mongoApproval, error) {
	var a mongoApproval
	t := target.ConnectionContext
	if t.Engine != "mongodb" || !isApprovedNonProduction(t.Environment) || t.Host == "" || t.Port < 1 || t.Port > 65535 || user == 0 {
		return a, ErrQueryNotAllowed
	}
	snap := s.loadApprovals()
	matched, ok := snap.targets[target.ResourceID]
	if !ok {
		return a, ErrQueryNotAllowed
	}
	if matched.Environment != t.Environment || matched.Address != net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) || !slices.Contains(matched.Users, user) {
		return a, ErrQueryNotAllowed
	}
	return matched, nil
}

type mongoCredential struct {
	username   string
	password   string
	authSource string
}

// mongoCredentialURL accepts exactly
// mongodb://<user>:<password>@<host:port>/<database> plus an optional single
// authSource=<db> query parameter. Anything else fails closed. An empty
// database checks shape only — the binding layer always passes the approval
// database so the credential can never target a different one.
func mongoCredentialURL(secret, address, database string) (mongoCredential, error) {
	u, err := url.Parse(secret)
	if err != nil || u.Scheme != "mongodb" || u.Host != address || u.ForceQuery || u.Fragment != "" || u.User == nil {
		return mongoCredential{}, ErrQueryNotAllowed
	}
	pathDB := strings.TrimPrefix(u.Path, "/")
	if !mongoName.MatchString(pathDB) || (database != "" && pathDB != database) || !mongoName.MatchString(u.User.Username()) {
		return mongoCredential{}, ErrQueryNotAllowed
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return mongoCredential{}, ErrQueryNotAllowed
	}
	authSource := pathDB
	if u.RawQuery != "" {
		params, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(params) != 1 || len(params["authSource"]) != 1 || !mongoName.MatchString(params["authSource"][0]) {
			return mongoCredential{}, ErrQueryNotAllowed
		}
		authSource = params["authSource"][0]
	}
	return mongoCredential{username: u.User.Username(), password: password, authSource: authSource}, nil
}

func (s *MongoWorksheet) binding(ctx context.Context, target model.QueryTarget, a mongoApproval) (mongoCredential, *tls.Config, error) {
	meta, err := s.execution.executions.GetCredential(ctx, target.ResourceID, "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, model.ErrInvalidCredentialMetadata) {
			return mongoCredential{}, nil, ErrQueryNotAllowed
		}
		return mongoCredential{}, nil, ErrQueryBackendFailure
	}
	if !meta.Enabled || meta.Engine != "mongodb" || meta.EnvironmentPolicy != model.QueryEnvPolicyNonProdOnly || meta.CredentialRef != a.CredentialRef || meta.ValidateConnectionIdentity() != nil {
		return mongoCredential{}, nil, ErrQueryNotAllowed
	}
	secret, err := s.execution.credentials.Resolve(ctx, a.CredentialRef)
	if err != nil {
		return mongoCredential{}, nil, ErrQueryNotAllowed
	}
	cred, err := mongoCredentialURL(secret, a.Address, a.Database)
	roots := x509.NewCertPool()
	if err != nil || cred.username != a.User || !roots.AppendCertsFromPEM([]byte(a.CAPEM)) {
		return mongoCredential{}, nil, ErrQueryNotAllowed
	}
	return cred, &tls.Config{RootCAs: roots, ServerName: target.ConnectionContext.Host, MinVersion: tls.VersionTLS12}, nil
}

// ApplyWorksheetActions projects the caller's approved collections and fields
// into the existing object list.
func (s *MongoWorksheet) ApplyWorksheetActions(ctx context.Context, target *model.QueryTarget, user uint64) {
	a, err := s.approval(*target, user)
	if err != nil {
		return
	}
	if _, _, err := s.binding(ctx, *target, a); err != nil {
		return
	}
	collections := make([]string, 0, len(a.Collections))
	for collection := range a.Collections {
		collections = append(collections, collection)
	}
	slices.Sort(collections)
	for _, collection := range collections {
		node := model.QueryTargetSchemaPreviewNode{Kind: "mongo_collection", Name: collection}
		fields := make([]string, 0, len(a.Collections[collection]))
		for field := range a.Collections[collection] {
			fields = append(fields, field)
		}
		slices.Sort(fields)
		for _, field := range fields {
			node.Children = append(node.Children, model.QueryTargetSchemaPreviewNode{Kind: "mongo_field", Name: field})
		}
		target.SchemaPreview = append(target.SchemaPreview, node)
	}
	target.AvailableActions.MongoPaging = len(s.snapshotKey) != 0
	target.AvailableActions.Run = true
	target.Readiness = model.ReadinessReady
	target.MissingFields = []string{}
	target.Governance.ExecutionEnabled = true
	target.Governance.SafetyState = model.SafetyStateReadonlySandboxEnabled
	target.Governance.CredentialState = string(model.QueryCredentialRuntimeSecretResolved)
	target.Governance.SafetyNote = "Approved read-only MongoDB worksheet"
	policyNote := "Non-production, index-backed find on approved collections and fields"
	if a.AllowAggregate {
		policyNote = "Non-production, index-backed find and bounded aggregate on approved collections and fields"
	}
	target.Governance.PolicyNotes = []string{policyNote}
}

// mongoStatementPreview is the fixed literal-free evidence label for MongoDB.
func mongoStatementPreview(statement string) string {
	if mongoAggregate.MatchString(strings.Trim(statement, " \t\r\n")) {
		return "MongoDB aggregate"
	}
	return "MongoDB find"
}

func (s *MongoWorksheet) execute(ctx context.Context, identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	started := time.Now()
	attempt, cancel := context.WithTimeout(ctx, mongoWorksheetTimeout)
	defer cancel()
	rec := model.QueryExecutionRecord{TargetResourceID: target.ResourceID, Engine: "mongodb", StatementPreview: mongoStatementPreview(req.Statement), Status: model.QueryExecutionSuccess, ReservationID: identity.ReservationID}
	if identity.Kind == model.QueryExecutionActorUser {
		rec.ActorUserID = identity.ID
	} else {
		rec.ActorMachinePrincipalID = identity.ID
	}
	var page mongoResultPage
	columns, rows, truncated, cellTruncated, limitApplied, err := s.read(attempt, cancel, identity, target, req, &rec, &page)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	if err == nil {
		rec.RowCount = len(rows)
	} else {
		switch {
		case errors.Is(err, ErrQueryNotAllowed):
			rec.Status, rec.ErrorCode = model.QueryExecutionRejected, "query_not_allowed"
		case errors.Is(err, ErrQueryValidationFailed), errors.Is(err, ErrQueryPageOutOfRange):
			rec.Status, rec.ErrorCode = model.QueryExecutionRejected, "validation_failed"
			if errors.Is(err, ErrQueryPageOutOfRange) {
				rec.ErrorCode = "page_out_of_range"
			}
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
	return model.QueryExecuteResponse{
		ExecutionID: id, TargetResourceID: target.ResourceID, Engine: rec.Engine, Status: rec.Status,
		Columns: columns, Rows: rows, RowCount: rec.RowCount, Truncated: truncated, LimitApplied: limitApplied,
		CellTruncated: cellTruncated, Pagination: page.Response, MongoSnapshot: page.Token,
		ExecutedAt: started.UTC(), DurationMs: rec.DurationMs,
	}, nil
}

func (s *MongoWorksheet) read(ctx context.Context, cancel context.CancelFunc, identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest, rec *model.QueryExecutionRecord, page *mongoResultPage) ([]model.QueryResultColumn, [][]any, bool, [][]bool, int, error) {
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	a, err := s.approval(target, user)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	if (req.Database != "" && req.Database != a.Database) || req.Schema != "" || req.ClientExecutionID != "" || req.ClickHouseGeneration != "" || len(req.Statement) > mongoStatementMaxLen {
		return nil, nil, false, nil, 0, ErrQueryValidationFailed
	}
	trimmed := strings.Trim(req.Statement, " \t\r\n")
	if mongoAggregate.MatchString(trimmed) {
		return s.readAggregate(ctx, cancel, identity, target, req, a, trimmed, rec)
	}
	query, err := parseMongoFind(trimmed, a)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	maxRows := req.MaxRows
	if maxRows <= 0 {
		maxRows = mongoRowLimitDefault
	}
	if maxRows > mongoRowLimitMax {
		maxRows = mongoRowLimitMax
	}
	*page, err = s.preparePage(identity, target, req, a, query, maxRows)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	cred, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return nil, nil, false, nil, 0, ErrQueryRateLimited
	}
	defer release()
	limit := maxRows
	if page.Request != nil {
		limit = min(page.Request.PageSize, maxRows-page.Offset)
	}
	unregister := s.execution.registerActiveQuery(ctx, target, identity, a.Database, "", cancel)
	defer unregister()
	fields, truncated, err := s.runFind(ctx, a, cred, tlsConfig, query, limit, page, &rec.RemoteState)
	unregister()
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	if page.Request != nil {
		if page.Offset > 0 && len(fields) == 0 {
			return nil, nil, false, nil, 0, ErrQueryPageOutOfRange
		}
		page.Response = &model.QueryExecutePaginationResponse{
			Page: page.Request.Page, PageSize: page.Request.PageSize,
			HasPreviousPage: page.Offset > 0,
			HasNextPage:     truncated && page.Offset+limit < maxRows,
		}
		page.Token = s.signSnapshot(page.Snapshot, page.Binding)
		truncated = truncated && !page.Response.HasNextPage
	}
	columns := make([]model.QueryResultColumn, 0, len(query.columns))
	plan := DisclosurePlan{Columns: make([]ColumnDisclosure, 0, len(query.columns))}
	for _, name := range query.columns {
		mode := a.Collections[query.collection][name]
		columns = append(columns, model.QueryResultColumn{Name: name, DatabaseType: "bson", Nullable: true})
		plan.Columns = append(plan.Columns, ColumnDisclosure{Mode: mode, CopyAllowed: mode == model.ResultDisclosureRawCopyAllowed})
	}
	rows := make([][]any, 0, len(fields))
	cellTruncated := make([][]bool, 0, len(fields))
	for _, doc := range fields {
		row := make([]any, len(query.columns))
		marks := make([]bool, len(query.columns))
		for i, name := range query.columns {
			cell := doc[name]
			if cell.truncated {
				marks[i] = true
			} else {
				row[i] = cell.value
			}
		}
		rows = append(rows, row)
		cellTruncated = append(cellTruncated, marks)
	}
	columns, rows, err = s.execution.disclosure.Apply(plan, columns, rows)
	return columns, rows, truncated, cellTruncated, maxRows, err
}

func (s *MongoWorksheet) readAggregate(ctx context.Context, cancel context.CancelFunc, identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest, a mongoApproval, statement string, rec *model.QueryExecutionRecord) ([]model.QueryResultColumn, [][]any, bool, [][]bool, int, error) {
	if req.Pagination != nil || req.MongoSnapshot != "" {
		return nil, nil, false, nil, 0, ErrQueryValidationFailed
	}
	query, err := parseMongoAggregate(statement, a)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	maxRows := req.MaxRows
	if maxRows <= 0 {
		maxRows = mongoRowLimitDefault
	}
	if maxRows > mongoRowLimitMax {
		maxRows = mongoRowLimitMax
	}
	limit := maxRows
	probeExtra := true
	if query.hasUserLimit && query.userLimit <= maxRows {
		limit = query.userLimit
		probeExtra = false
	}
	cred, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	user, err := personalApprovalUser(identity)
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return nil, nil, false, nil, 0, ErrQueryRateLimited
	}
	defer release()
	unregister := s.execution.registerActiveQuery(ctx, target, identity, a.Database, "", cancel)
	defer unregister()
	fields, truncated, err := s.runAggregate(ctx, a, cred, tlsConfig, query, limit, probeExtra, &rec.RemoteState)
	unregister()
	if err != nil {
		return nil, nil, false, nil, 0, err
	}
	columns := make([]model.QueryResultColumn, 0, len(query.columns))
	plan := DisclosurePlan{Columns: make([]ColumnDisclosure, 0, len(query.columns))}
	for _, name := range query.columns {
		mode := query.columnModes[name]
		columns = append(columns, model.QueryResultColumn{Name: name, DatabaseType: "bson", Nullable: true})
		plan.Columns = append(plan.Columns, ColumnDisclosure{Mode: mode, CopyAllowed: mode == model.ResultDisclosureRawCopyAllowed})
	}
	rows := make([][]any, 0, len(fields))
	cellTruncated := make([][]bool, 0, len(fields))
	for _, doc := range fields {
		row := make([]any, len(query.columns))
		marks := make([]bool, len(query.columns))
		for i, name := range query.columns {
			cell := doc[name]
			if cell.truncated {
				marks[i] = true
			} else {
				row[i] = cell.value
			}
		}
		rows = append(rows, row)
		cellTruncated = append(cellTruncated, marks)
	}
	columns, rows, err = s.execution.disclosure.Apply(plan, columns, rows)
	return columns, rows, truncated, cellTruncated, limit, err
}

func (s *MongoWorksheet) acquireClient(ctx context.Context, a mongoApproval, cred mongoCredential, tlsConfig *tls.Config) (*mongo.Client, func(), error) {
	if s.poolCache != nil {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 {
			return nil, nil, context.DeadlineExceeded
		}
		leased, release, err := s.poolCache.AcquireMongo(ctx, a.Address, a.Database, cred.username, cred.password, cred.authSource, []byte(a.CAPEM), tlsConfig)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, nil, err
			}
			return nil, nil, ErrQueryBackendFailure
		}
		return leased, release, nil
	}
	opts := options.Client().
		SetHosts([]string{a.Address}).
		SetDirect(true).
		SetAuth(options.Credential{AuthMechanism: "SCRAM-SHA-256", Username: cred.username, Password: cred.password, AuthSource: cred.authSource}).
		SetTLSConfig(tlsConfig).
		SetReadPreference(readpref.SecondaryPreferred()).
		SetMaxPoolSize(1).
		SetRetryReads(false).
		SetRetryWrites(false).
		SetAppName(mongoComment)
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil, context.DeadlineExceeded
		}
		opts.SetServerSelectionTimeout(remaining).SetConnectTimeout(remaining)
	}
	ephemeral, err := mongo.Connect(opts)
	if err != nil {
		return nil, nil, ErrQueryBackendFailure
	}
	cleanup := func() {
		// A wedged server must not hold the goroutine or the limiter slots.
		disconnectCtx, disconnectCancel := context.WithTimeout(context.Background(), time.Second)
		defer disconnectCancel()
		_ = ephemeral.Disconnect(disconnectCtx)
	}
	return ephemeral, cleanup, nil
}

// runAggregate explains the bounded pipeline first to prove an index-backed
// initial access plan, then executes it with allowDiskUse: false, hint, and
// server-side per-cell byte capping.
func (s *MongoWorksheet) runAggregate(ctx context.Context, a mongoApproval, cred mongoCredential, tlsConfig *tls.Config, query mongoAggregateQuery, limit int, probeExtra bool, remote *model.QueryExecutionRemoteState) ([]map[string]mongoCell, bool, error) {
	client, release, err := s.acquireClient(ctx, a, cred, tlsConfig)
	if err != nil {
		return nil, false, err
	}
	defer release()
	db := client.Database(a.Database)
	fetch := limit
	if probeExtra {
		fetch++
	}
	runOpts := options.RunCmd().SetReadPreference(readpref.SecondaryPreferred())

	*remote = model.QueryExecutionRemoteUnknown
	explainAgg := bson.D{
		{Key: "aggregate", Value: query.collection},
		{Key: "pipeline", Value: query.explainPipeline(fetch)},
		{Key: "cursor", Value: bson.D{}},
		{Key: "allowDiskUse", Value: false},
	}
	explain := bson.D{
		{Key: "explain", Value: explainAgg},
		{Key: "verbosity", Value: "queryPlanner"},
		{Key: "maxTimeMS", Value: a.maxTimeMS},
	}
	var planOut bson.M
	if err := db.RunCommand(deadlineFreeContext{ctx}, explain, runOpts).Decode(&planOut); err != nil {
		return nil, false, mongoReplyError(err, remote)
	}
	*remote = model.QueryExecutionRemoteCompleted
	indexName, ok := mongoAggregateIndexGate(planOut, query.hasGroup, len(query.postSort) > 0)
	if !ok {
		return nil, false, ErrQueryIndexRequired
	}

	aggCmd := bson.D{
		{Key: "aggregate", Value: query.collection},
		{Key: "pipeline", Value: query.execPipeline(fetch)},
		{Key: "cursor", Value: bson.D{{Key: "batchSize", Value: fetch + 1}}},
		{Key: "allowDiskUse", Value: false},
		{Key: "maxTimeMS", Value: a.maxTimeMS},
		{Key: "hint", Value: indexName},
		{Key: "comment", Value: mongoComment},
	}
	var out bson.M
	if err := db.RunCommand(deadlineFreeContext{ctx}, aggCmd, runOpts).Decode(&out); err != nil {
		return nil, false, mongoReplyError(err, remote)
	}
	*remote = model.QueryExecutionRemoteCompleted
	cursor := mongoDocM(out["cursor"])
	if cursor == nil {
		return nil, false, ErrQueryBackendFailure
	}
	var cursorID int64 = -1
	switch id := cursor["id"].(type) {
	case int64:
		cursorID = id
	case int32:
		cursorID = int64(id)
	}
	if cursorID != 0 {
		return nil, false, ErrQueryBackendFailure
	}
	batch, ok := cursor["firstBatch"].(bson.A)
	if !ok || len(batch) > fetch {
		return nil, false, ErrQueryBackendFailure
	}
	docs := make([]map[string]mongoCell, 0, len(batch))
	for _, item := range batch {
		raw := mongoDocM(item)
		if raw == nil {
			return nil, false, ErrQueryBackendFailure
		}
		doc := make(map[string]mongoCell, len(query.columns))
		for _, name := range query.columns {
			var cell mongoCell
			if over, _ := raw[query.overFlag(name)].(bool); over {
				cell.truncated = true
			} else if value, bad := mongoCellValue(raw[query.projectionAlias(name)]); bad {
				cell.truncated = true
			} else {
				cell.value = value
			}
			doc[name] = cell
		}
		docs = append(docs, doc)
	}
	truncated := len(docs) > limit
	if truncated {
		docs = docs[:limit]
	}
	return docs, truncated, nil
}

// runFind acquires a target-scoped MongoDB client (reused when poolCache is
// configured, or short-lived per attempt when nil), proves the plan is
// index-backed, then runs the capped find.
func (s *MongoWorksheet) runFind(ctx context.Context, a mongoApproval, cred mongoCredential, tlsConfig *tls.Config, query mongoFindQuery, maxRows int, page *mongoResultPage, remote *model.QueryExecutionRemoteState) ([]map[string]mongoCell, bool, error) {
	client, release, err := s.acquireClient(ctx, a, cred, tlsConfig)
	if err != nil {
		return nil, false, err
	}
	defer release()
	db := client.Database(a.Database)

	// The explain is the first server command; past this point a disconnect
	// can no longer prove the server saw nothing.
	*remote = model.QueryExecutionRemoteUnknown
	explainFind := bson.D{{Key: "find", Value: query.collection}, {Key: "filter", Value: query.filter}, {Key: "limit", Value: maxRows + 1}}
	if len(query.sort) > 0 {
		explainFind = append(explainFind, bson.E{Key: "sort", Value: query.sort})
	}
	if page.Request != nil {
		explainFind = append(explainFind, bson.E{Key: "skip", Value: page.Offset}, bson.E{Key: "collation", Value: bson.D{{Key: "locale", Value: "simple"}}})
	}
	findSort := len(query.sort) > 0
	explain := bson.D{
		{Key: "explain", Value: explainFind},
		{Key: "verbosity", Value: "queryPlanner"},
		{Key: "maxTimeMS", Value: a.maxTimeMS},
	}
	var planOut bson.M
	if err := db.RunCommand(deadlineFreeContext{ctx}, explain).Decode(&planOut); err != nil {
		return nil, false, mongoReplyError(err, remote)
	}
	*remote = model.QueryExecutionRemoteCompleted
	indexName, ok := mongoIndexGate(planOut)
	if !ok {
		return nil, false, ErrQueryIndexRequired
	}
	find := bson.D{
		{Key: "find", Value: query.collection},
		{Key: "filter", Value: query.filter},
		{Key: "projection", Value: query.cappedProjection()},
		{Key: "limit", Value: maxRows + 1},
	}
	if findSort {
		find = append(find, bson.E{Key: "sort", Value: query.sort})
	}
	if page.Request != nil {
		concern := bson.D{{Key: "level", Value: "snapshot"}}
		if page.Snapshot.Timestamp.T != 0 {
			concern = append(concern, bson.E{Key: "atClusterTime", Value: page.Snapshot.Timestamp})
		}
		find = append(find, bson.E{Key: "skip", Value: page.Offset}, bson.E{Key: "readConcern", Value: concern}, bson.E{Key: "collation", Value: bson.D{{Key: "locale", Value: "simple"}}})
	}
	find = append(find,
		bson.E{Key: "singleBatch", Value: true},
		bson.E{Key: "maxTimeMS", Value: a.maxTimeMS},
		bson.E{Key: "hint", Value: indexName},
		bson.E{Key: "comment", Value: mongoComment},
	)
	var out bson.M
	if err := db.RunCommand(deadlineFreeContext{ctx}, find).Decode(&out); err != nil {
		return nil, false, mongoReplyError(err, remote)
	}
	*remote = model.QueryExecutionRemoteCompleted
	cursor := mongoDocM(out["cursor"])
	if cursor == nil {
		return nil, false, ErrQueryBackendFailure
	}
	var cursorID int64 = -1
	switch id := cursor["id"].(type) {
	case int64:
		cursorID = id
	case int32:
		cursorID = int64(id)
	}
	if cursorID != 0 {
		return nil, false, ErrQueryBackendFailure
	}
	if page.Request != nil && page.Snapshot.Timestamp.T == 0 {
		stamp, ok := cursor["atClusterTime"].(bson.Timestamp)
		if !ok || stamp.T == 0 {
			return nil, false, ErrQueryBackendFailure
		}
		page.Snapshot = mongoSnapshot{Timestamp: stamp, Expires: time.Now().Add(mongoSnapshotLifetime).Unix()}
	}
	batch, ok := cursor["firstBatch"].(bson.A)
	if !ok || len(batch) > maxRows+1 {
		return nil, false, ErrQueryBackendFailure
	}
	docs := make([]map[string]mongoCell, 0, len(batch))
	for _, item := range batch {
		raw := mongoDocM(item)
		if raw == nil {
			return nil, false, ErrQueryBackendFailure
		}
		doc := make(map[string]mongoCell, len(query.columns))
		for _, name := range query.columns {
			var cell mongoCell
			if over, _ := raw[query.overFlag(name)].(bool); over {
				cell.truncated = true
			} else if value, bad := mongoCellValue(raw[query.projectionAlias(name)]); bad {
				cell.truncated = true
			} else {
				cell.value = value
			}
			doc[name] = cell
		}
		docs = append(docs, doc)
	}
	truncated := len(docs) > maxRows
	if truncated {
		docs = docs[:maxRows]
	}
	return docs, truncated, nil
}

// deadlineFreeContext hides the attempt deadline from the driver so it never
// appends its own maxTimeMS — the approval's explicit cap is the only one.
// Cancellation still propagates through Done.
type deadlineFreeContext struct{ context.Context }

func (deadlineFreeContext) Deadline() (time.Time, bool) { return time.Time{}, false }

// mongoReplyError maps a MongoDB command outcome to a controlled sentinel.
// Server-reported errors complete the remote attempt; transport failures and
// deadline-driven selection failures stay at the caller's timeout sentinel.
func mongoReplyError(err error, remote *model.QueryExecutionRemoteState) error {
	var commandErr mongo.CommandError
	if errors.As(err, &commandErr) {
		*remote = model.QueryExecutionRemoteCompleted
		switch commandErr.Code {
		case 50:
			return context.DeadlineExceeded
		case 13:
			return ErrQueryNotAllowed
		case 246, 286:
			return ErrQueryPageOutOfRange
		}
		return ErrQueryBackendFailure
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return context.DeadlineExceeded
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return ErrQueryBackendFailure
}
