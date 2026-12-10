package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const workbookManagedQueryTimeout = 2 * time.Second

// workbookEnvironmentPolicyAllows evaluates a DB-managed workbook config's
// environment_policy fail-closed against the target's canonical environment tier.
//   - disabled         -> always blocked
//   - non_prod_only    -> only non-production tiers (staging/development/test)
//   - all_environments -> allowed in production and non-production environments
func workbookEnvironmentPolicyAllows(policy model.QueryEnvironmentPolicy, env string) bool {
	return workbookEnvironmentPolicyAllowsEnv(policy, model.Environment{Name: env})
}

func workbookEnvironmentPolicyAllowsTarget(policy model.QueryEnvironmentPolicy, target model.QueryTarget) bool {
	return workbookEnvironmentPolicyAllowsEnv(policy, model.Environment{
		Tier: target.EnvironmentTier,
		Slug: target.EnvironmentSlug,
		Name: target.ConnectionContext.Environment,
	})
}

func workbookEnvironmentPolicyAllowsEnv(policy model.QueryEnvironmentPolicy, env model.Environment) bool {
	switch policy {
	case model.QueryEnvPolicyAllEnvironments:
		return strings.TrimSpace(env.Name) != "" || strings.TrimSpace(env.Tier) != ""
	case model.QueryEnvPolicyNonProdOnly:
		return !env.IsProduction()
	default:
		return false
	}
}

func workbookManagedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, workbookManagedQueryTimeout)
}

func toWorksheetRunLimitsWire(in *model.WorkbookRunLimits) *worksheetRunLimitsWire {
	if in == nil {
		return nil
	}
	return &worksheetRunLimitsWire{
		MaxConcurrentRuns:        in.MaxConcurrentRuns,
		MaxConcurrentRunsPerUser: in.MaxConcurrentRunsPerUser,
		RunsPerSecond:            in.RunsPerSecond,
		RunsPerMinutePerUser:     in.RunsPerMinutePerUser,
	}
}

func managedCHApprovalFromConfig(rec model.WorkbookEngineConfig) (chApproval, []byte, bool) {
	if !rec.Enabled || rec.ResourceArchived || rec.ResourceID == 0 || rec.Engine != model.WorkbookEngineTypeClickHouse {
		return chApproval{}, nil, false
	}
	if model.ValidateCredentialRef(rec.CredentialRef) != nil || !workbookEnvironmentPolicyAllowsEnv(rec.EnvironmentPolicy, model.Environment{Tier: rec.EnvironmentTier, Slug: rec.EnvironmentSlug, Name: rec.EnvironmentName}) {
		return chApproval{}, nil, false
	}
	cfg, err := model.ParseWorkbookClickHouseConfig(rec.Config)
	if err != nil {
		return chApproval{}, nil, false
	}
	wireLimits := toWorksheetRunLimitsWire(cfg.Limits)
	limits, ok := wireLimits.resolve()
	if !ok {
		return chApproval{}, nil, false
	}

	tables := make(map[string]struct {
		UUID              string
		Columns           []string
		DailyCountColumns []string
		Worksheet         bool
	}, len(cfg.Tables))
	for name, t := range cfg.Tables {
		tables[name] = struct {
			UUID              string
			Columns           []string
			DailyCountColumns []string
			Worksheet         bool
		}{
			UUID:              t.UUID,
			Columns:           append([]string(nil), t.Columns...),
			DailyCountColumns: append([]string(nil), t.DailyCountColumns...),
			Worksheet:         t.Worksheet,
		}
	}

	h := sha256.New()
	_, _ = h.Write([]byte("managed-ch:"))
	_, _ = h.Write([]byte(strconv.FormatUint(rec.ResourceID, 10)))
	_, _ = h.Write([]byte(":v"))
	_, _ = h.Write([]byte(strconv.FormatUint(rec.Version, 10)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(rec.CredentialRef))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(string(rec.EnvironmentPolicy)))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write([]byte(rec.EnvironmentName))
	_, _ = h.Write([]byte("|"))
	_, _ = h.Write(rec.Config)

	a := chApproval{
		generation:        fmt.Sprintf("%x", h.Sum(nil)),
		TargetID:          rec.ResourceID,
		Environment:       rec.EnvironmentName,
		Address:           cfg.Address,
		Database:          cfg.Database,
		CredentialRef:     rec.CredentialRef,
		User:              cfg.User,
		RemoteTLS:         cfg.RemoteTLS,
		ServerName:        cfg.ServerName,
		Users:             append([]uint64(nil), cfg.Users...),
		Tables:            tables,
		Limits:            wireLimits,
		limits:            limits,
		managed:           true,
		managedVersion:    rec.Version,
		environmentPolicy: rec.EnvironmentPolicy,
	}
	return a, []byte(cfg.CAPEM), true
}

func managedRedisApprovalFromConfig(rec model.WorkbookEngineConfig) (redisApproval, bool) {
	if !rec.Enabled || rec.ResourceArchived || rec.ResourceID == 0 || rec.Engine != model.WorkbookEngineTypeRedis {
		return redisApproval{}, false
	}
	if model.ValidateCredentialRef(rec.CredentialRef) != nil || !workbookEnvironmentPolicyAllowsEnv(rec.EnvironmentPolicy, model.Environment{Tier: rec.EnvironmentTier, Slug: rec.EnvironmentSlug, Name: rec.EnvironmentName}) {
		return redisApproval{}, false
	}
	cfg, err := model.ParseWorkbookRedisConfig(rec.Config)
	if err != nil {
		return redisApproval{}, false
	}
	wireLimits := toWorksheetRunLimitsWire(cfg.Limits)
	limits, ok := wireLimits.resolve()
	if !ok {
		return redisApproval{}, false
	}
	return redisApproval{
		TargetID:          rec.ResourceID,
		Environment:       rec.EnvironmentName,
		Address:           cfg.Address,
		User:              cfg.User,
		CredentialRef:     rec.CredentialRef,
		CAPEM:             cfg.CAPEM,
		ServerName:        cfg.ServerName,
		Users:             append([]uint64(nil), cfg.Users...),
		Keys:              cfg.Keys,
		HashFields:        cfg.HashFields,
		ListKeys:          cfg.ListKeys,
		HashKeys:          cfg.HashKeys,
		SetKeys:           cfg.SetKeys,
		ZSetKeys:          cfg.ZSetKeys,
		AllowSlowlog:      cfg.AllowSlowlog,
		SearchPrefixes:    append([]string(nil), cfg.SearchPrefixes...),
		MetadataKeys:      append([]string(nil), cfg.MetadataKeys...),
		Limits:            wireLimits,
		limits:            limits,
		managed:           true,
		managedVersion:    rec.Version,
		environmentPolicy: rec.EnvironmentPolicy,
	}, true
}

func managedMongoApprovalFromConfig(rec model.WorkbookEngineConfig) (mongoApproval, bool) {
	if !rec.Enabled || rec.ResourceArchived || rec.ResourceID == 0 || rec.Engine != model.WorkbookEngineTypeMongoDB {
		return mongoApproval{}, false
	}
	if model.ValidateCredentialRef(rec.CredentialRef) != nil || !workbookEnvironmentPolicyAllowsEnv(rec.EnvironmentPolicy, model.Environment{Tier: rec.EnvironmentTier, Slug: rec.EnvironmentSlug, Name: rec.EnvironmentName}) {
		return mongoApproval{}, false
	}
	cfg, err := model.ParseWorkbookMongoConfig(rec.Config)
	if err != nil {
		return mongoApproval{}, false
	}
	maxTimeMS := int64(mongoDefaultMaxTimeMS)
	if cfg.MaxTimeMS != nil {
		maxTimeMS = int64(*cfg.MaxTimeMS)
	}
	wireLimits := toWorksheetRunLimitsWire(cfg.Limits)
	limits, ok := wireLimits.resolve()
	if !ok {
		return mongoApproval{}, false
	}
	return mongoApproval{
		TargetID:          rec.ResourceID,
		Environment:       rec.EnvironmentName,
		Address:           cfg.Address,
		User:              cfg.User,
		CredentialRef:     rec.CredentialRef,
		CAPEM:             cfg.CAPEM,
		ServerName:        cfg.ServerName,
		Users:             append([]uint64(nil), cfg.Users...),
		Database:          cfg.Database,
		Collections:       cfg.Collections,
		AllowAggregate:    cfg.AllowAggregate,
		MaxTimeMS:         cfg.MaxTimeMS,
		Limits:            wireLimits,
		limits:            limits,
		maxTimeMS:         maxTimeMS,
		managed:           true,
		managedVersion:    rec.Version,
		environmentPolicy: rec.EnvironmentPolicy,
	}, true
}

func capWorkbookTargetSummaries(items []model.WorkbookEngineTargetSummary) []model.WorkbookEngineTargetSummary {
	sorted := sortWorkbookTargetSummaries(items)
	if len(sorted) > model.WorkbookEngineMaxTargets {
		return sorted[:model.WorkbookEngineMaxTargets]
	}
	return sorted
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
	return s.loadApprovalsContext(context.Background())
}

func (s *MongoWorksheet) loadApprovalsContext(ctx context.Context) jsonApprovalSnapshot[mongoApproval] {
	if s == nil {
		return jsonApprovalSnapshot[mongoApproval]{mode: model.WorkbookEngineModeDisabled}
	}
	snap := jsonApprovalSnapshot[mongoApproval]{mode: model.WorkbookEngineModeDisabled}
	if s.path != "" {
		snap = loadJSONApprovalSet(model.WorkbookEngineMongoDB, s.path, mongoManifestMaxBytes, parseMongoApproval, &s.warnings)
	}
	if s.managedStore != nil {
		qCtx, cancel := workbookManagedContext(ctx)
		rows, err := s.managedStore.ListWorkbookEngineConfigsByEngine(qCtx, model.WorkbookEngineTypeMongoDB)
		cancel()
		if err != nil {
			// Fail closed: never fall back to file approvals when DB revocation state cannot be read.
			snap.targets = nil
			return snap
		}
		if len(rows) > 0 {
			if snap.targets == nil {
				snap.targets = make(map[uint64]mongoApproval, len(rows))
			}
			for _, rec := range rows {
				// Any DB-managed row for a resource overrides file approval (even when disabled/archived).
				delete(snap.targets, rec.ResourceID)
				if a, ok := managedMongoApprovalFromConfig(rec); ok {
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
// MongoDB workbook engine. It never exposes host paths, filenames, secrets, or CA PEMs.
func (s *MongoWorksheet) Diagnostics() model.WorkbookEngineDiagnostic {
	return s.DiagnosticsContext(context.Background())
}

// DiagnosticsContext returns metadata-only MongoDB workbook diagnostics
// combining file-based and DB-managed targets.
func (s *MongoWorksheet) DiagnosticsContext(ctx context.Context) model.WorkbookEngineDiagnostic {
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
		Engine:            model.WorkbookEngineMongoDB,
		Mode:              snap.mode,
		InvalidFileCount:  snap.invalidFileCount,
		ConfiguredTargets: capWorkbookTargetSummaries(targets),
	}
}

func (s *MongoWorksheet) approval(target model.QueryTarget, user uint64) (mongoApproval, error) {
	return s.approvalContext(context.Background(), target, user)
}

func (s *MongoWorksheet) approvalContext(ctx context.Context, target model.QueryTarget, user uint64) (mongoApproval, error) {
	var a mongoApproval
	t := target.ConnectionContext
	if t.Engine != "mongodb" || t.Host == "" || t.Port < 1 || t.Port > 65535 || user == 0 {
		return a, ErrQueryNotAllowed
	}
	snap := s.loadApprovalsContext(ctx)
	matched, ok := snap.targets[target.ResourceID]
	if !ok {
		return a, ErrQueryNotAllowed
	}
	if matched.managed {
		if !workbookEnvironmentPolicyAllowsTarget(matched.environmentPolicy, target) {
			return a, ErrQueryNotAllowed
		}
	} else if target.IsProductionEnvironment() {
		return a, ErrQueryNotAllowed
	}
	if matched.Environment != t.Environment || matched.Address != net.JoinHostPort(t.Host, strconv.Itoa(t.Port)) || !slices.Contains(matched.Users, user) {
		return a, ErrQueryNotAllowed
	}
	return matched, nil
}
