// Package service provides business logic for resource reads and typed profile assembly.
package service

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// QueryTargetRepository defines the data access interface for the query target
// read model. The concrete MySQL implementation lives in
// internal/repository/mysql/query_target_repository.go.
type QueryTargetRepository interface {
	ListQueryTargets(ctx context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, int, error)
}

// QueryCredentialReader reads credential metadata for a query target. The
// concrete implementation is the query execution repository; it is an optional
// dependency of QueryTargetService — when absent, targets stay in their Phase 36
// locked state (no execution readiness is derived).
type QueryCredentialReader interface {
	// GetCredential reads one connection's credential row by composite key
	// (resourceID, databaseName). databaseName '' addresses the legacy
	// single-connection MySQL/TiDB row; a non-empty name addresses a
	// PostgreSQL connection row.
	GetCredential(ctx context.Context, resourceID uint64, databaseName string) (model.QueryCredentialMetadata, error)
}

// QueryConnectionLister enumerates a target's credential/connection rows for
// the connections[] read-model projection (spec G1 composite identity). The
// concrete implementation is the query execution repository; it is optional —
// the default production assembly does not wire it, so connections[] stays
// omitted. The T13/T14 E2E fixture listener wires it so the browser can
// enumerate real PostgreSQL (target, database) connections.
type QueryConnectionLister interface {
	// ListCredentials returns every connection row of one resource ordered by
	// database_name ('' first), fail-closed on a corrupt row.
	ListCredentials(ctx context.Context, resourceID uint64) ([]model.QueryCredentialMetadata, error)
}

// QueryCredentialBatchReader optionally loads credential rows for an entire
// page of query targets in one batched query instead of N per-target queries.
type QueryCredentialBatchReader interface {
	ListCredentialsByResourceIDs(ctx context.Context, resourceIDs []uint64) (map[uint64][]model.QueryCredentialMetadata, map[uint64]bool, error)
}

// QueryTargetService assembles the query target read model: it sources raw
// database_instance targets from the repository and derives the full workbench
// context (capability, readiness, governance, locked actions) for each.
type QueryTargetService struct {
	repo        QueryTargetRepository
	credentials QueryCredentialReader
	resolver    QueryCredentialResolver
	connections QueryConnectionLister
	preview     *CHPreview
	redis       *RedisWorksheet
	mongo       *MongoWorksheet
}

// NewQueryTargetService creates a QueryTargetService backed by the given
// query target repository. Without a credential reader it preserves the Phase 36
// behavior (all targets locked).
func NewQueryTargetService(repo QueryTargetRepository) *QueryTargetService {
	return &QueryTargetService{repo: repo}
}

// WithCredentialReader returns a copy of the service wired to read credential
// metadata, which unlocks Phase 37 readiness derivation (a mysql/tidb target
// with an allowed credential becomes ready). The receiver is not mutated.
func (s *QueryTargetService) WithCredentialReader(reader QueryCredentialReader) *QueryTargetService {
	cp := *s
	cp.credentials = reader
	return &cp
}

// WithCredentialResolver returns a copy of the service wired to resolve
// credential secrets, which applies the Phase 38A readiness correction: a target
// is ready ONLY when its credential resolves and binds (secret_resolved), never
// on metadata alone. When no resolver is wired, the Phase 37 metadata-only
// derivation is preserved (used by the dev seed path, which verifies binding at
// seed time). The receiver is not mutated.
func (s *QueryTargetService) WithCredentialResolver(resolver QueryCredentialResolver) *QueryTargetService {
	cp := *s
	cp.resolver = resolver
	return &cp
}

// WithConnectionLister returns a copy of the service wired to enumerate each
// target's connection rows into connections[]. Rows are projected verbatim —
// a disabled connection reports itself, never drags siblings down, and no
// sibling's credential/runtime is copied onto it. When the credential resolver
// is also wired, each row additionally carries its own resolver-verified
// runtime status. The receiver is not mutated.
// WithWorkbookDiscovery lets personal-token discovery reuse the approved-name
// projections of the non-SQL workbook engines. Nothing is disclosed unless the
// engine's own approval accepts the token owner.
func (s *QueryTargetService) WithWorkbookDiscovery(preview *CHPreview, redis *RedisWorksheet, mongo *MongoWorksheet) *QueryTargetService {
	s.preview, s.redis, s.mongo = preview, redis, mongo
	return s
}

func (s *QueryTargetService) WithConnectionLister(lister QueryConnectionLister) *QueryTargetService {
	cp := *s
	cp.connections = lister
	return &cp
}

// List returns query targets for the Query Workbench. Raw targets from the
// repository carry only identity and connection context; this method derives the
// remaining capability/readiness/governance/action state. When a credential
// reader is wired, mysql/tidb targets with an allowed credential are derived as
// ready (Phase 37); otherwise targets remain in their Phase 36 locked state.
//
// A credential read is classified so a failure is never masked as "no row": a
// missing row yields a nil credential (missing_metadata); an invalid-but-present
// row yields a credential the runtime inspector classifies as invalid_ref (a
// known locked state); an unexpected DB/read error fails the whole list loud
// rather than degrade the target to missing_metadata.
func (s *QueryTargetService) List(ctx context.Context, q model.QueryTargetListQuery) ([]model.QueryTarget, *model.PageInfo, error) {
	targets, total, err := s.repo.ListQueryTargets(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	var (
		batchCreds   map[uint64][]model.QueryCredentialMetadata
		batchInvalid map[uint64]bool
		haveBatch    bool
	)
	if len(targets) > 0 && (s.credentials != nil || s.connections != nil) {
		var batchReader QueryCredentialBatchReader
		if br, ok := s.credentials.(QueryCredentialBatchReader); ok {
			batchReader = br
		} else if br, ok := s.connections.(QueryCredentialBatchReader); ok {
			batchReader = br
		}
		if batchReader != nil {
			ids := make([]uint64, len(targets))
			for i := range targets {
				ids[i] = targets[i].ResourceID
			}
			batchCreds, batchInvalid, err = batchReader.ListCredentialsByResourceIDs(ctx, ids)
			if err != nil {
				return nil, nil, err
			}
			haveBatch = true
		}
	}
	for i := range targets {
		var (
			cred    *model.QueryCredentialMetadata
			readErr error
		)
		if haveBatch && s.credentials != nil {
			cred = s.extractLegacyCredentialFromBatch(batchCreds[targets[i].ResourceID], batchInvalid[targets[i].ResourceID])
		} else {
			cred, readErr = s.readTargetCredential(ctx, targets[i].ResourceID)
			if readErr != nil {
				return nil, nil, readErr
			}
		}
		if s.resolver != nil {
			runtime := InspectCredentialRuntime(ctx, s.resolver, targets[i], cred)
			targets[i] = completeQueryTargetWithRuntime(targets[i], cred, runtime)
		} else {
			targets[i] = completeQueryTarget(targets[i], cred)
		}
		if s.connections != nil {
			if haveBatch {
				if batchInvalid[targets[i].ResourceID] {
					return nil, nil, model.ErrInvalidCredentialMetadata
				}
				s.applyConnections(ctx, &targets[i], batchCreds[targets[i].ResourceID])
			} else if err := s.populateConnections(ctx, &targets[i]); err != nil {
				return nil, nil, err
			}
		}
	}
	var pageInfo *model.PageInfo
	if q.Page > 0 && q.PageSize > 0 {
		pi := model.NewPageInfo(q.Page, q.PageSize, total)
		pageInfo = &pi
	}
	return targets, pageInfo, nil
}

// ListPersonal returns one bounded page of verified targets. Pages of candidate
// metadata may be sparse; a caller chooses whether to follow NextPage.
func (s *QueryTargetService) ListPersonal(ctx context.Context, q model.QueryTargetListQuery, owner uint64) (model.PersonalTargetPage, error) {
	q.PersonalOnly = true
	q.PersonalPGEnabled = s.connections != nil
	result := model.PersonalTargetPage{Items: []model.PersonalQueryTarget{}}
	if s.resolver == nil || owner == 0 {
		return result, nil
	}
	items, page, err := s.List(ctx, q)
	if err != nil {
		return result, err
	}
	for _, t := range items {
		if !eligiblePersonalTarget(t, q.PersonalPGEnabled) {
			continue
		}
		item := model.PersonalQueryTarget{ResourceID: t.ResourceID, DisplayName: t.DisplayName, Engine: t.ConnectionContext.Engine}
		s.applyPersonalWorkbook(ctx, &t, &item, owner)
		if !t.AvailableActions.Run || t.Readiness != model.ReadinessReady {
			continue
		}
		if isPGEngine(item.Engine) {
			for _, c := range t.Connections {
				if c.Enabled && c.Runtime == model.QueryCredentialRuntimeSecretResolved && c.Database != "" {
					item.Connections = append(item.Connections, model.PersonalQueryConnection{Database: c.Database, DefaultSchema: c.DefaultSchema})
				}
			}
			if len(item.Connections) == 0 {
				continue
			}
		}
		result.Items = append(result.Items, item)
	}
	if page != nil && page.HasNextPage {
		next := page.Page + 1
		result.NextPage = &next
	}
	return result, nil
}

// applyPersonalWorkbook fills the approved capability of one non-SQL target.
// An engine that does not accept the owner leaves the projection empty, which
// keeps it out of the personal list: discovery never precedes authorization.
func (s *QueryTargetService) applyPersonalWorkbook(ctx context.Context, t *model.QueryTarget, item *model.PersonalQueryTarget, owner uint64) {
	if owner == 0 {
		return
	}
	switch t.ConnectionContext.Engine {
	case "clickhouse":
		if s.preview == nil {
			return
		}
		a := s.preview.applyWorksheetActions(ctx, t, owner)
		item.ClickHouseGeneration = t.ClickHouseGeneration
		for _, name := range slices.Sorted(maps.Keys(a.Tables)) {
			table := a.Tables[name]
			if !table.Worksheet {
				continue
			}
			item.SchemaPreview = append(item.SchemaPreview, model.PersonalSchemaName{Kind: "clickhouse_table", Name: name})
			for _, column := range table.Columns {
				item.SchemaPreview = append(item.SchemaPreview, model.PersonalSchemaName{Kind: "clickhouse_column", Name: column, Parent: name})
			}
		}
		return
	case "redis":
		if s.redis == nil {
			return
		}
		item.RedisSearchPrefixes = s.redis.applyWorksheetActions(ctx, t, owner)
	case "mongodb":
		if s.mongo == nil {
			return
		}
		s.mongo.ApplyWorksheetActions(ctx, t, owner)
		item.MongoPaging = t.AvailableActions.MongoPaging
	default:
		return
	}
	if !t.AvailableActions.Run || t.Readiness != model.ReadinessReady {
		return
	}
	item.SchemaPreview = flattenPersonalSchema(t.SchemaPreview, "")
}

func flattenPersonalSchema(nodes []model.QueryTargetSchemaPreviewNode, parent string) []model.PersonalSchemaName {
	out := make([]model.PersonalSchemaName, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, model.PersonalSchemaName{Kind: node.Kind, Name: node.Name, Parent: parent})
		out = append(out, flattenPersonalSchema(node.Children, node.Name)...)
	}
	return out
}

// populateConnections fills target.Connections with one verbatim entry per
// credential row and, when the resolver is wired, the per-connection runtime
// status inspected against that row alone. A lister read error fails the whole
// list loud — a half-enumerated connections[] is never emitted. For a
// postgresql target with at least one resolver-verified connection the result
// contract can produce exportable pages, so the CSV affordance is marked
// available; per-column disclosure and the cell-truncation matrix still gate
// every concrete export. A mysql/tidb target whose own ”-row credential is
// resolver-verified gains the same read-model CSV affordance in this
// fixture-only path — cmd/server never wires the connections lister, so
// production targets still report export=false.
func (s *QueryTargetService) extractLegacyCredentialFromBatch(rows []model.QueryCredentialMetadata, hasInvalid bool) *model.QueryCredentialMetadata {
	for i := range rows {
		if rows[i].DatabaseName != "" {
			continue
		}
		c := rows[i]
		if hasInvalid || model.ValidateCredentialRef(c.CredentialRef) != nil || c.EnvironmentPolicy.Validate() != nil {
			if s.resolver == nil {
				return nil
			}
			c.CredentialRef = ""
			c.EnvironmentPolicy = model.QueryEnvPolicyDisabled
			return &c
		}
		return &c
	}
	return nil
}

func (s *QueryTargetService) populateConnections(ctx context.Context, target *model.QueryTarget) error {
	rows, err := s.connections.ListCredentials(ctx, target.ResourceID)
	if err != nil {
		return err
	}
	s.applyConnections(ctx, target, rows)
	return nil
}

func (s *QueryTargetService) applyConnections(ctx context.Context, target *model.QueryTarget, rows []model.QueryCredentialMetadata) {
	conns := make([]model.QueryTargetConnection, 0, len(rows))
	pgResolved := false
	resolved := false
	for i := range rows {
		row := rows[i]
		conn := model.QueryTargetConnection{
			Database:          row.DatabaseName,
			DefaultSchema:     row.DefaultSchema,
			Enabled:           row.Enabled,
			EnvironmentPolicy: row.EnvironmentPolicy,
		}
		if s.resolver != nil {
			conn.Runtime = InspectCredentialRuntime(ctx, s.resolver, *target, &row)
			if conn.Runtime == model.QueryCredentialRuntimeSecretResolved {
				resolved = true
				if isPGEngine(target.ConnectionContext.Engine) {
					pgResolved = true
				}
			}
		}
		conns = append(conns, conn)
	}
	target.Connections = conns
	if isPGEngine(target.ConnectionContext.Engine) && s.resolver != nil && len(conns) > 0 {
		applyPGConnectionReadiness(target, conns)
	}
	if pgResolved {
		target.AvailableActions.Run = true
		target.AvailableActions.Export = true
		target.AvailableActions.Explain = true
	} else if resolved && target.AvailableActions.Run {
		target.AvailableActions.Export = true
	}
}

// applyPGConnectionReadiness derives a composite PostgreSQL target's
// target-level readiness/governance from its verbatim per-connection runtime
// statuses instead of the legacy (resource_id,”)-row derivation — composite
// targets intentionally carry no ” credential row, so that derivation could
// only ever report missing_metadata/credential_required even while a real
// connection resolves and executes. This is a read-model summary only:
// per-connection runtime stays verbatim in connections[] and the execute
// path re-checks binding and per-connection policy on every request, so
// aggregating here never widens execution.
//
//   - >=1 secret_resolved            -> ready (mixed states stay per connection)
//   - all incomplete_connection      -> keep the ”-row missing_connection
//     derivation (same host/port gap produced it — nothing new to say)
//   - all disabled/policy_blocked/invalid_ref -> disabled
//   - otherwise                      -> credential_required; the summary
//     credentialState prefers the first credential-side gap
//     (missing_metadata/secret_missing/binding_mismatch) because that is the
//     actionable fix, falling back to the first row's verbatim status.
func applyPGConnectionReadiness(target *model.QueryTarget, conns []model.QueryTargetConnection) {
	resolved, incomplete, locked := 0, 0, 0
	credentialGap := ""
	for _, c := range conns {
		switch c.Runtime {
		case model.QueryCredentialRuntimeSecretResolved:
			resolved++
		case model.QueryCredentialRuntimeIncompleteConnection:
			incomplete++
		case model.QueryCredentialRuntimeDisabled,
			model.QueryCredentialRuntimePolicyBlocked,
			model.QueryCredentialRuntimeInvalidRef:
			locked++
		default:
			if credentialGap == "" {
				credentialGap = string(c.Runtime)
			}
		}
	}

	var readiness model.QueryTargetReadiness
	var safety model.QueryTargetSafetyState
	credentialState := credentialGap
	switch {
	case resolved > 0:
		readiness = model.ReadinessReady
		safety = model.SafetyStateReadonlySandboxEnabled
		credentialState = string(model.QueryCredentialRuntimeSecretResolved)
	case incomplete == len(conns):
		return
	case locked == len(conns):
		readiness = model.ReadinessDisabled
		safety = model.SafetyStateExecutionDisabled
		if credentialState == "" {
			credentialState = string(conns[0].Runtime)
		}
	default:
		readiness = model.ReadinessCredentialRequired
		safety = model.SafetyStateCredentialMissing
		if credentialState == "" {
			credentialState = string(conns[0].Runtime)
		}
	}

	target.Readiness = readiness
	target.MissingFields = []string{}
	target.Governance = model.QueryTargetGovernance{
		ExecutionEnabled: resolved > 0,
		CredentialState:  credentialState,
		AuditRequired:    true,
		SafetyState:      safety,
		SafetyNote:       querySafetyNoteFor(readiness),
		PolicyNotes:      policyNotesFor(readiness, target.ConnectionContext.Environment),
	}
}

// readTargetCredential reads one target's credential metadata and classifies the
// outcome for readiness derivation. It never lets a corrupt row become ready and
// never masks an error as "no row":
//   - no reader wired -> (nil, nil) (Phase 36 locked derivation);
//   - valid row -> (&cred, nil);
//   - no row (sql.ErrNoRows) -> (nil, nil) so the inspector reports missing_metadata;
//   - a row whose stored ref/policy is invalid (ErrInvalidCredentialMetadata):
//     in the runtime path return sanitized metadata that forces invalid_ref; in
//     the non-runtime path return (nil, nil) — that path cannot classify
//     invalid_ref and must not let a corrupt row become ready;
//   - any other read error -> (nil, err) so List fails loud.
func (s *QueryTargetService) readTargetCredential(ctx context.Context, resourceID uint64) (*model.QueryCredentialMetadata, error) {
	if s.credentials == nil {
		return nil, nil
	}
	c, err := s.credentials.GetCredential(ctx, resourceID, "")
	switch {
	case err == nil:
		return &c, nil
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case errors.Is(err, model.ErrInvalidCredentialMetadata):
		if s.resolver == nil {
			return nil, nil
		}
		c.CredentialRef = ""
		c.EnvironmentPolicy = model.QueryEnvPolicyDisabled
		return &c, nil
	default:
		return nil, err
	}
}

// querySafetyNoteLocked is the boundary message shown when execution is not
// available for a target.
const querySafetyNoteLocked = "Query execution is not enabled in this phase."

// querySafetyNoteFor returns the governance safety note appropriate to a
// readiness state. A ready target explicitly states execution is enabled; every
// other state stays on the locked boundary message.
func querySafetyNoteFor(readiness model.QueryTargetReadiness) string {
	if readiness == model.ReadinessReady {
		return "Read-only SELECT execution is enabled under the backend sandbox."
	}
	return querySafetyNoteLocked
}

// classifyQueryKind maps a database engine to the query kind a future workbench
// would use. Unknown or empty engines resolve to unsupported so they stay
// visible instead of vanishing.
func classifyQueryKind(engine string) model.QueryKind {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "mysql", "mariadb", "percona", "tidb", "postgresql", "clickhouse":
		return model.QueryKindSQL
	case "redis":
		return model.QueryKindRedis
	case "mongodb":
		return model.QueryKindMongo
	default:
		return model.QueryKindUnsupported
	}
}

// capabilityFor derives the editor mode and language label for a query kind so
// the frontend never has to guess from raw engine strings.
func capabilityFor(kind model.QueryKind) model.QueryTargetCapability {
	switch kind {
	case model.QueryKindSQL:
		return model.QueryTargetCapability{QueryKind: kind, EditorMode: "sql", LanguageLabel: "SQL"}
	case model.QueryKindRedis:
		return model.QueryTargetCapability{QueryKind: kind, EditorMode: "redis", LanguageLabel: "Redis command"}
	case model.QueryKindMongo:
		return model.QueryTargetCapability{QueryKind: kind, EditorMode: "mongo", LanguageLabel: "Mongo query"}
	default:
		return model.QueryTargetCapability{QueryKind: kind, EditorMode: "text", LanguageLabel: "Unsupported"}
	}
}

// completeQueryTarget is the pure derivation that turns a target's connection
// context (and optional credential metadata) into the full workbench context:
// capability, readiness, missing fields, governance, actions, and schema
// preview. It returns a new target and does not mutate its input.
//
// Derivation rules:
//   - known engine   -> sql/redis/mongo capability
//   - unknown engine -> unsupported (stays visible)
//   - empty engine / missing host / missing port -> missing_connection
//   - mysql/tidb with a complete connection and an allowed credential -> ready
//     (readonly_sandbox_enabled, Run action enabled)
//   - mysql/tidb with a credential that is disabled or policy-disallowed -> disabled
//   - otherwise -> credential_required
//   - schemaPreview is always empty (no live introspection, no stored names)
func completeQueryTarget(in model.QueryTarget, cred *model.QueryCredentialMetadata) model.QueryTarget {
	out := in
	out.Capability = capabilityFor(classifyQueryKind(in.ConnectionContext.Engine))
	out.AvailableActions = model.QueryTargetAvailableActions{}
	// Non-nil empty slices serialize to [] (not null), matching the OpenAPI
	// contract that requires these as non-nullable arrays.
	out.SchemaPreview = []model.QueryTargetSchemaPreviewNode{}

	missing := make([]string, 0, 4)
	if in.ConnectionContext.Engine == "" {
		missing = append(missing, "engine")
	}
	if in.ConnectionContext.Host == "" {
		missing = append(missing, "host")
	}
	if in.ConnectionContext.Port == 0 {
		missing = append(missing, "port")
	}

	var readiness model.QueryTargetReadiness
	var safety model.QueryTargetSafetyState
	credentialState := "missing_readonly_credential"
	executionEnabled := false

	switch {
	case in.ConnectionContext.Engine != "" && out.Capability.QueryKind == model.QueryKindUnsupported:
		readiness = model.ReadinessUnsupportedEngine
		safety = model.SafetyStateUnsupportedEngine
	case len(missing) > 0:
		readiness = model.ReadinessMissingConnection
		safety = model.SafetyStateConnectionIncomplete
	case !isExecutableEngine(in.ConnectionContext.Engine):
		// SQL engine but not mysql/tidb (postgres/clickhouse): not executable in
		// Phase 37. Stays locked as credential_required (unchanged from Phase 36).
		readiness = model.ReadinessCredentialRequired
		safety = model.SafetyStateCredentialMissing
		missing = append(missing, "readonlyCredential")
	case cred != nil && credentialAllowsExecutionForTarget(*cred, in):
		// READY: backend-enforced read-only SELECT sandbox.
		readiness = model.ReadinessReady
		safety = model.SafetyStateReadonlySandboxEnabled
		credentialState = "configured_readonly_credential"
		executionEnabled = true
		out.AvailableActions.Run = true
		if isExplainEngine(in.ConnectionContext.Engine) {
			out.AvailableActions.Explain = true
		}
	case cred != nil:
		// Credential present but disabled or environment policy disallows -> locked.
		readiness = model.ReadinessDisabled
		safety = model.SafetyStateExecutionDisabled
	default:
		readiness = model.ReadinessCredentialRequired
		safety = model.SafetyStateCredentialMissing
		missing = append(missing, "readonlyCredential")
	}

	out.Readiness = readiness
	out.MissingFields = missing
	out.Governance = model.QueryTargetGovernance{
		ExecutionEnabled: executionEnabled,
		CredentialState:  credentialState,
		AuditRequired:    true,
		SafetyState:      safety,
		SafetyNote:       querySafetyNoteFor(readiness),
		PolicyNotes: policyNotesForEnv(readiness, model.Environment{
			Tier: in.EnvironmentTier,
			Slug: in.EnvironmentSlug,
			Name: in.ConnectionContext.Environment,
		}),
	}
	return out
}

// completeQueryTargetWithRuntime applies a runtime credential status to a target
// so GET /query-targets marks a target ready ONLY when the runtime status is
// secret_resolved. It reuses the pure capability/identity derivation from
// completeQueryTarget, then overrides readiness/governance/actions from the
// runtime status. This is the Phase 38A readiness correction: metadata alone
// never makes a target ready. credentialState mirrors the runtime status string
// so the frontend can render a human reason from a single vocabulary.
func completeQueryTargetWithRuntime(in model.QueryTarget, cred *model.QueryCredentialMetadata, runtime model.QueryCredentialRuntimeStatus) model.QueryTarget {
	out := completeQueryTarget(in, cred)
	out.AvailableActions = model.QueryTargetAvailableActions{}

	var (
		readiness        model.QueryTargetReadiness
		safety           model.QueryTargetSafetyState
		executionEnabled bool
	)
	switch runtime {
	case model.QueryCredentialRuntimeSecretResolved:
		readiness = model.ReadinessReady
		safety = model.SafetyStateReadonlySandboxEnabled
		executionEnabled = true
		out.AvailableActions.Run = true
		if isExplainEngine(in.ConnectionContext.Engine) {
			out.AvailableActions.Explain = true
		}
	case model.QueryCredentialRuntimeUnsupportedTarget:
		readiness = model.ReadinessUnsupportedEngine
		safety = model.SafetyStateUnsupportedEngine
	case model.QueryCredentialRuntimeIncompleteConnection:
		readiness = model.ReadinessMissingConnection
		safety = model.SafetyStateConnectionIncomplete
	case model.QueryCredentialRuntimeDisabled,
		model.QueryCredentialRuntimePolicyBlocked,
		model.QueryCredentialRuntimeInvalidRef:
		readiness = model.ReadinessDisabled
		safety = model.SafetyStateExecutionDisabled
	default: // missing_metadata, secret_missing, binding_mismatch
		readiness = model.ReadinessCredentialRequired
		safety = model.SafetyStateCredentialMissing
	}

	out.Readiness = readiness
	out.Governance.ExecutionEnabled = executionEnabled
	out.Governance.CredentialState = string(runtime)
	out.Governance.SafetyState = safety
	out.Governance.SafetyNote = querySafetyNoteFor(readiness)
	out.Governance.PolicyNotes = policyNotesForEnv(readiness, model.Environment{
		Tier: in.EnvironmentTier,
		Slug: in.EnvironmentSlug,
		Name: in.ConnectionContext.Environment,
	})
	return out
}

// isExecutableEngine reports whether an engine is supported for Phase 37
// read-only execution (MySQL/TiDB only). PostgreSQL remains a credential-
// managed engine but is NOT executable until the governed PG chain is wired —
// keeping it out of this set is the execution fail-closed boundary.
func isExecutableEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "mysql", "mariadb", "percona", "tidb":
		return true
	}
	return false
}

// isCredentialManagedEngine reports whether an engine's targets carry managed
// credential metadata (read/upsert/delete + runtime inspection). PostgreSQL is
// included so its connection rows are manageable; it stays outside
// isExecutableEngine so no execution path opens early.
func isCredentialManagedEngine(engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "mysql", "mariadb", "percona", "tidb", "postgresql":
		return true
	}
	return false
}

// isPGEngine reports whether the engine is PostgreSQL — the engine whose
// connections are keyed by (resource_id, database_name) and bound via
// validatePGDSNBinding rather than the MySQL DSN check.
func isPGEngine(engine string) bool {
	return strings.EqualFold(strings.TrimSpace(engine), "postgresql")
}

// credentialAllowsExecution applies the credential binding + environment-policy
// matrix. It is shared by readiness derivation (QueryTargetService) and execute
// gating (QueryExecutionService) so the two paths agree. A credential whose
// engine does not match the target engine, an unknown/empty policy, or a
// disabled credential fails closed (locked / rejected). Production is executable
// only under all_environments.
func credentialAllowsExecution(cred model.QueryCredentialMetadata, targetEngine, environment string) bool {
	return credentialAllowsExecutionEnv(cred, targetEngine, model.Environment{Name: environment})
}

func credentialAllowsExecutionForTarget(cred model.QueryCredentialMetadata, target model.QueryTarget) bool {
	return credentialAllowsExecutionEnv(cred, target.ConnectionContext.Engine, model.Environment{
		Tier: target.EnvironmentTier,
		Slug: target.EnvironmentSlug,
		Name: target.ConnectionContext.Environment,
	})
}

func credentialAllowsExecutionEnv(cred model.QueryCredentialMetadata, targetEngine string, env model.Environment) bool {
	if !cred.Enabled {
		return false
	}
	if !engineHostMatches(cred.Engine, targetEngine) {
		// The credential is for a different engine than the selected target.
		return false
	}
	if err := cred.EnvironmentPolicy.Validate(); err != nil {
		return false
	}
	switch cred.EnvironmentPolicy {
	case model.QueryEnvPolicyAllEnvironments:
		return true
	case model.QueryEnvPolicyNonProdOnly:
		return !env.IsProduction()
	default:
		return false
	}
}

// policyNotesFor returns short, human-readable reasons or future constraints
// for the governance panel.
func policyNotesFor(readiness model.QueryTargetReadiness, environment string) []string {
	return policyNotesForEnv(readiness, model.Environment{Name: environment})
}

func policyNotesForEnv(readiness model.QueryTargetReadiness, env model.Environment) []string {
	var notes []string
	switch readiness {
	case model.ReadinessUnsupportedEngine:
		notes = append(notes, "Engine is not supported for query execution.")
	case model.ReadinessMissingConnection:
		notes = append(notes, "Connection metadata is incomplete before execution can be considered.")
	default:
		notes = append(notes, "Read-only credentials are required before execution.")
	}
	if env.IsProduction() {
		notes = append(notes, "Production queries require stricter defaults.")
	}
	return notes
}

// isProductionEnvironment delegates to the single canonical model.Environment.IsProduction()
// check so production gating fails closed across all environments.
func isProductionEnvironment(environment string) bool {
	return model.Environment{Name: environment}.IsProduction()
}
