// Package service provides the Phase 38A query credential metadata service.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// Sentinel errors for the credential metadata service. They map to controlled
// HTTP responses (403 / 400 / 404) and never carry a DSN, host, port, or secret.
var (
	ErrQueryCredentialForbidden  = errors.New("query credential operation requires admin role")
	ErrQueryCredentialValidation = errors.New("query credential validation failed")
)

// adminRole is the only role permitted to write or delete credential metadata.
const adminRole = "admin"

// isAdmin reports whether an authenticated actor may manage credential metadata.
func isAdmin(actor AuthenticatedUser) bool {
	return actor.Role == adminRole
}

// QueryCredentialMetadataStore is the data-access interface for credential
// metadata and audit. The concrete implementation is the query execution
// repository (mysql.QueryExecutionRepository), which stores metadata only —
// never a DSN. Defining it where it is used follows the service-layer interface
// convention used across ControlHub.
//
// The write/delete methods are ATOMIC "metadata change + audit" operations: the
// store (not the service) owns the transaction, so a failed audit write rolls
// back the metadata change. This keeps the "every successful change is audited"
// guarantee — there is never a configured row without its audit trail.
type QueryCredentialMetadataStore interface {
	// GetCredential reads one connection's credential row by composite key
	// (resourceID, databaseName); '' addresses the legacy MySQL/TiDB row.
	GetCredential(ctx context.Context, resourceID uint64, databaseName string) (model.QueryCredentialMetadata, error)
	UpsertCredentialMetadataWithAudit(ctx context.Context, meta model.QueryCredentialMetadata, actorUserID uint64, eventType, result string) error
	DeleteCredentialMetadataWithAudit(ctx context.Context, resourceID uint64, databaseName string, actorUserID uint64, eventType, result string) error
	InsertAuditEvent(ctx context.Context, actorUserID, targetID uint64, eventType, result string) error
}

// query credential audit event types and the success result vocabulary.
const (
	queryCredentialUpdatedEvent = "query.credential.updated"
	queryCredentialDeletedEvent = "query.credential.deleted"
	auditResultSuccess          = "success"
)

// InspectCredentialRuntime evaluates the runtime status of a target's credential
// binding WITHOUT ever storing or returning the DSN. It mirrors the execute
// path's checks (engine, connection, ref validity, enabled, policy, secret
// resolution, host/port binding) so GET /query-targets readiness agrees with
// execution. cred may be nil (no metadata row). The resolver is never called for
// a status decided before resolution (unsupported, incomplete, missing,
// invalid, disabled, policy_blocked).
//
// PostgreSQL connections are inspected through the PG binding validator: the
// DSN's dbname must equal the credential row's database_name — the composite
// connection identity segment — not merely the target's host/port.
func InspectCredentialRuntime(ctx context.Context, resolver QueryCredentialResolver, target model.QueryTarget, cred *model.QueryCredentialMetadata) model.QueryCredentialRuntimeStatus {
	return inspectCredentialRuntime(ctx, resolver, target, cred, false)
}

func inspectCredentialRuntime(ctx context.Context, resolver QueryCredentialResolver, target model.QueryTarget, cred *model.QueryCredentialMetadata, managedNonProduction bool) model.QueryCredentialRuntimeStatus {
	return resolveCredentialBinding(ctx, resolver, target, cred, managedNonProduction).status
}

// Bound connection material is internal to the service. The status projection
// deliberately discards it, and only an explicit Test Connection may dial it.
type credentialBinding struct {
	status model.QueryCredentialRuntimeStatus
	dsn    string
	pg     *pgx.ConnConfig
	err    error
}

func resolveCredentialBinding(ctx context.Context, resolver QueryCredentialResolver, target model.QueryTarget, cred *model.QueryCredentialMetadata, managedNonProduction bool) credentialBinding {
	engine := target.ConnectionContext.Engine
	if !isCredentialManagedEngine(engine) && !managedNonProduction {
		return credentialBinding{status: model.QueryCredentialRuntimeUnsupportedTarget}
	}
	if target.ConnectionContext.Host == "" || target.ConnectionContext.Port == 0 {
		return credentialBinding{status: model.QueryCredentialRuntimeIncompleteConnection}
	}
	if cred == nil {
		return credentialBinding{status: model.QueryCredentialRuntimeMissingMetadata}
	}
	if model.ValidateCredentialRef(cred.CredentialRef) != nil || cred.ValidateConnectionIdentity() != nil {
		return credentialBinding{status: model.QueryCredentialRuntimeInvalidRef}
	}
	if !cred.Enabled {
		return credentialBinding{status: model.QueryCredentialRuntimeDisabled}
	}
	if managedNonProduction && (!isApprovedNonProduction(target.ConnectionContext.Environment) || cred.EnvironmentPolicy != model.QueryEnvPolicyNonProdOnly) {
		return credentialBinding{status: model.QueryCredentialRuntimePolicyBlocked}
	}
	if !credentialAllowsExecution(*cred, engine, target.ConnectionContext.Environment) {
		return credentialBinding{status: model.QueryCredentialRuntimePolicyBlocked}
	}
	dsn, err := resolver.Resolve(ctx, cred.CredentialRef)
	if err != nil || dsn == "" {
		return credentialBinding{status: model.QueryCredentialRuntimeSecretMissing}
	}
	var pg *pgx.ConnConfig
	switch {
	case engine == "clickhouse":
		_, err = chCredentialURL(dsn, net.JoinHostPort(target.ConnectionContext.Host, strconv.Itoa(target.ConnectionContext.Port)))
	case engine == "redis":
		_, err = redisCredentialURL(dsn, net.JoinHostPort(target.ConnectionContext.Host, strconv.Itoa(target.ConnectionContext.Port)))
	case engine == "mongodb":
		_, err = mongoCredentialURL(dsn, net.JoinHostPort(target.ConnectionContext.Host, strconv.Itoa(target.ConnectionContext.Port)), cred.DatabaseName)
	case isPGEngine(engine):
		pg, err = validatePGDSNBindingForTarget(dsn, target, cred.DatabaseName)
	default:
		err = validateDSNBinding(dsn, target)
	}
	if err != nil {
		return credentialBinding{status: model.QueryCredentialRuntimeBindingMismatch, err: err}
	}
	return credentialBinding{status: model.QueryCredentialRuntimeSecretResolved, dsn: dsn, pg: pg}
}

// QueryCredentialService manages credential metadata for query target
// connections — legacy MySQL/TiDB rows at (resource, ”) and PostgreSQL
// connection rows at (resource, database). It inspects runtime status (never
// returning the DSN), enforces the admin-only write/delete boundary, persists
// metadata only, and records an audit event for every successful write/delete.
// The engine is always derived from the selected target, never accepted from a
// request.
type QueryCredentialService struct {
	chPreviewCredentials      bool
	redisWorksheetCredentials bool
	mongoWorksheetCredentials bool
	targets                   QueryTargetRepository
	store                     QueryCredentialMetadataStore
	resolver                  QueryCredentialResolver
}

// EnableCHPreviewCredentials permits staging-only profile setup without granting SQL execution.
func (s *QueryCredentialService) EnableCHPreviewCredentials() { s.chPreviewCredentials = true }

// EnableRedisWorksheetCredentials enables admin metadata writes for non-production Redis.
func (s *QueryCredentialService) EnableRedisWorksheetCredentials() {
	s.redisWorksheetCredentials = true
}

// EnableMongoWorksheetCredentials enables admin metadata writes for non-production MongoDB.
func (s *QueryCredentialService) EnableMongoWorksheetCredentials() {
	s.mongoWorksheetCredentials = true
}

func (s *QueryCredentialService) managesNonProductionEngine(engine string) bool {
	return (engine == "clickhouse" && s.chPreviewCredentials) || (engine == "redis" && s.redisWorksheetCredentials) || (engine == "mongodb" && s.mongoWorksheetCredentials)
}

// NewQueryCredentialService wires the service with the query target read model,
// the metadata/audit store, and the credential resolver.
func NewQueryCredentialService(targets QueryTargetRepository, store QueryCredentialMetadataStore, resolver QueryCredentialResolver) *QueryCredentialService {
	return &QueryCredentialService{targets: targets, store: store, resolver: resolver}
}

// GetStatus returns the credential status for a target, stable even when no
// metadata row exists. It never returns a DSN, host, or port. A missing target
// maps to ErrQueryTargetNotFound.
//
// The credential read is classified so a failure is never masked as "no row":
//   - no row (sql.ErrNoRows) -> missing_metadata, target locked;
//   - a row whose stored ref/policy is invalid (ErrInvalidCredentialMetadata) ->
//     invalid_ref, target locked, resolver NOT consulted, configured=true with
//     the raw ref suppressed (it failed validation and could be DSN-shaped);
//   - any other read error -> propagated as a controlled backend error (the
//     handler maps it to 500), never missing_metadata.
func (s *QueryCredentialService) GetStatus(ctx context.Context, targetID uint64, databaseName string) (model.QueryCredentialStatusResponse, error) {
	target, err := s.findTarget(ctx, targetID)
	if err != nil {
		return model.QueryCredentialStatusResponse{}, err
	}
	if err := validateConnectionSelector(target.ConnectionContext.Engine, databaseName); err != nil {
		return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: %v", ErrQueryCredentialValidation, err)
	}
	c, readErr := s.store.GetCredential(ctx, targetID, databaseName)
	managedNonProduction := s.managesNonProductionEngine(target.ConnectionContext.Engine)
	switch {
	case readErr == nil:
		runtime := inspectCredentialRuntime(ctx, s.resolver, target, &c, managedNonProduction)
		return s.buildStatusWithSource(ctx, target, &c, runtime), nil
	case errors.Is(readErr, sql.ErrNoRows):
		runtime := inspectCredentialRuntime(ctx, s.resolver, target, nil, managedNonProduction)
		return buildCredentialStatusResponse(target, nil, runtime), nil
	case errors.Is(readErr, model.ErrInvalidCredentialMetadata):
		// A row exists but is corrupt. Fail closed as invalid_ref (no resolver
		// lookup) and report configured=true. Suppress the raw ref — it failed
		// validation and, if it bypassed the write path, could be DSN-shaped.
		// Echo enabled (a safe boolean) and policy only when it still validates.
		invalid := c
		invalid.CredentialRef = ""
		if pErr := invalid.EnvironmentPolicy.Validate(); pErr != nil {
			invalid.EnvironmentPolicy = model.QueryEnvPolicyDisabled
		}
		return buildCredentialStatusResponse(target, &invalid, model.QueryCredentialRuntimeInvalidRef), nil
	default:
		// Unexpected DB/read error — propagate; the handler maps it to 500.
		return model.QueryCredentialStatusResponse{}, readErr
	}
}

// GetStatusesBatch returns metadata-only credential statuses for up to
// MaxQueryCredentialBatchTargets target resources in two batched queries
// (targets + credentials), never returning DSNs or secrets. Unknown target IDs
// are omitted rather than failing the batch; corrupt rows fail closed as
// invalid_ref with the raw ref suppressed.
func (s *QueryCredentialService) GetStatusesBatch(ctx context.Context, targetIDs []uint64) (model.QueryCredentialBatchStatusResponse, error) {
	if len(targetIDs) == 0 {
		return model.QueryCredentialBatchStatusResponse{}, fmt.Errorf("%w: targetId is required", ErrQueryCredentialValidation)
	}
	uniqueIDs := make([]uint64, 0, len(targetIDs))
	seen := make(map[uint64]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		if id == 0 {
			return model.QueryCredentialBatchStatusResponse{}, fmt.Errorf("%w: targetId must be a positive integer", ErrQueryCredentialValidation)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) > model.MaxQueryCredentialBatchTargets {
		return model.QueryCredentialBatchStatusResponse{}, fmt.Errorf("%w: at most %d targetId values are allowed", ErrQueryCredentialValidation, model.MaxQueryCredentialBatchTargets)
	}

	targets, _, err := s.targets.ListQueryTargets(ctx, model.QueryTargetListQuery{TargetIDs: uniqueIDs})
	if err != nil {
		return model.QueryCredentialBatchStatusResponse{}, err
	}
	targetByID := make(map[uint64]model.QueryTarget, len(targets))
	for _, t := range targets {
		targetByID[t.ResourceID] = t
	}
	foundIDs := make([]uint64, 0, len(targets))
	for _, id := range uniqueIDs {
		if _, ok := targetByID[id]; ok {
			foundIDs = append(foundIDs, id)
		}
	}
	if len(foundIDs) == 0 {
		return model.QueryCredentialBatchStatusResponse{Items: []model.QueryCredentialStatusResponse{}}, nil
	}

	var (
		batchCreds map[uint64][]model.QueryCredentialMetadata
		haveBatch  bool
	)
	if batchReader, ok := s.store.(QueryCredentialBatchReader); ok {
		batchCreds, _, err = batchReader.ListCredentialsByResourceIDs(ctx, foundIDs)
		if err != nil {
			return model.QueryCredentialBatchStatusResponse{}, err
		}
		haveBatch = true
	}

	items := make([]model.QueryCredentialStatusResponse, 0, len(foundIDs))
	for _, id := range foundIDs {
		target := targetByID[id]
		managedNonProduction := s.managesNonProductionEngine(target.ConnectionContext.Engine)
		if isPGEngine(target.ConnectionContext.Engine) {
			var rows []model.QueryCredentialMetadata
			if haveBatch {
				rows = batchCreds[id]
			} else if lister, ok := s.store.(QueryConnectionLister); ok {
				rows, err = lister.ListCredentials(ctx, id)
				if err != nil {
					if errors.Is(err, model.ErrInvalidCredentialMetadata) {
						items = append(items, sanitizeCorruptCredentialStatus(target, model.QueryCredentialMetadata{ResourceID: id}))
						continue
					}
					return model.QueryCredentialBatchStatusResponse{}, err
				}
			}
			for _, c := range rows {
				items = append(items, s.evaluateBatchCredentialRow(ctx, target, c, managedNonProduction))
			}
			continue
		}

		if haveBatch {
			var legacy *model.QueryCredentialMetadata
			for i := range batchCreds[id] {
				if batchCreds[id][i].DatabaseName == "" {
					c := batchCreds[id][i]
					legacy = &c
					break
				}
			}
			if legacy == nil {
				runtime := inspectCredentialRuntime(ctx, s.resolver, target, nil, managedNonProduction)
				items = append(items, buildCredentialStatusResponse(target, nil, runtime))
			} else {
				items = append(items, s.evaluateBatchCredentialRow(ctx, target, *legacy, managedNonProduction))
			}
			continue
		}

		// Fallback for single-row stores in unit tests.
		c, readErr := s.store.GetCredential(ctx, id, "")
		switch {
		case readErr == nil:
			runtime := inspectCredentialRuntime(ctx, s.resolver, target, &c, managedNonProduction)
			items = append(items, s.buildStatusWithSource(ctx, target, &c, runtime))
		case errors.Is(readErr, sql.ErrNoRows):
			runtime := inspectCredentialRuntime(ctx, s.resolver, target, nil, managedNonProduction)
			items = append(items, buildCredentialStatusResponse(target, nil, runtime))
		case errors.Is(readErr, model.ErrInvalidCredentialMetadata):
			items = append(items, sanitizeCorruptCredentialStatus(target, c))
		default:
			return model.QueryCredentialBatchStatusResponse{}, readErr
		}
	}

	return model.QueryCredentialBatchStatusResponse{Items: items}, nil
}

func (s *QueryCredentialService) evaluateBatchCredentialRow(ctx context.Context, target model.QueryTarget, c model.QueryCredentialMetadata, managedNonProduction bool) model.QueryCredentialStatusResponse {
	if model.ValidateCredentialRef(c.CredentialRef) != nil || c.EnvironmentPolicy.Validate() != nil || c.ValidateConnectionIdentity() != nil {
		return sanitizeCorruptCredentialStatus(target, c)
	}
	runtime := inspectCredentialRuntime(ctx, s.resolver, target, &c, managedNonProduction)
	return s.buildStatusWithSource(ctx, target, &c, runtime)
}

func sanitizeCorruptCredentialStatus(target model.QueryTarget, c model.QueryCredentialMetadata) model.QueryCredentialStatusResponse {
	invalid := c
	invalid.CredentialRef = ""
	if pErr := invalid.EnvironmentPolicy.Validate(); pErr != nil {
		invalid.EnvironmentPolicy = model.QueryEnvPolicyDisabled
	}
	return buildCredentialStatusResponse(target, &invalid, model.QueryCredentialRuntimeInvalidRef)
}

// Upsert validates the request, derives the engine from the target, then
// atomically persists metadata AND records a query.credential.updated audit
// event (the store owns the transaction, so a failed audit rolls back the
// metadata). It returns the post-save status. Save succeeds even when the secret
// is not resolvable yet; the returned runtime status explains it and the target
// stays locked. Only an admin may upsert; a non-admin receives
// ErrQueryCredentialForbidden and nothing is written.
func (s *QueryCredentialService) Upsert(ctx context.Context, actor AuthenticatedUser, targetID uint64, databaseName string, req model.QueryCredentialUpsertRequest) (model.QueryCredentialStatusResponse, error) {
	if !isAdmin(actor) {
		return model.QueryCredentialStatusResponse{}, ErrQueryCredentialForbidden
	}
	if err := req.Validate(); err != nil {
		return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: %v", ErrQueryCredentialValidation, err)
	}
	target, err := s.findTarget(ctx, targetID)
	if err != nil {
		return model.QueryCredentialStatusResponse{}, err
	}
	managedNonProduction := s.managesNonProductionEngine(target.ConnectionContext.Engine)
	allowedNonProduction := managedNonProduction && isApprovedNonProduction(target.ConnectionContext.Environment) && req.EnvironmentPolicy != model.QueryEnvPolicyAllEnvironments
	if (!allowedNonProduction && !isCredentialManagedEngine(target.ConnectionContext.Engine)) || target.ConnectionContext.Host == "" || target.ConnectionContext.Port == 0 {
		return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: target is not a complete query target", ErrQueryCredentialValidation)
	}
	if err := validateConnectionSelector(target.ConnectionContext.Engine, databaseName); err != nil {
		return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: %v", ErrQueryCredentialValidation, err)
	}
	// defaultSchema is part of the PostgreSQL connection identity and required
	// at connection creation; for MySQL/TiDB it must stay empty so a legacy
	// (resource,'') row can never silently gain schema context.
	if isPGEngine(target.ConnectionContext.Engine) {
		if err := model.ValidateConnectionName("defaultSchema", req.DefaultSchema); err != nil {
			return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: %v", ErrQueryCredentialValidation, err)
		}
	} else if req.DefaultSchema != "" {
		return model.QueryCredentialStatusResponse{}, fmt.Errorf("%w: defaultSchema is only valid for postgresql targets", ErrQueryCredentialValidation)
	}
	meta := model.QueryCredentialMetadata{
		ResourceID:        target.ResourceID,
		DatabaseName:      databaseName,
		DefaultSchema:     req.DefaultSchema,
		Engine:            target.ConnectionContext.Engine,
		CredentialRef:     req.CredentialRef,
		Enabled:           req.Enabled,
		EnvironmentPolicy: req.EnvironmentPolicy,
	}
	if err := s.store.UpsertCredentialMetadataWithAudit(ctx, meta, actor.ID, queryCredentialUpdatedEvent, auditResultSuccess); err != nil {
		return model.QueryCredentialStatusResponse{}, err
	}
	runtime := inspectCredentialRuntime(ctx, s.resolver, target, &meta, managedNonProduction)
	return s.buildStatusWithSource(ctx, target, &meta, runtime), nil
}

// Delete atomically removes a target's credential metadata AND records a
// query.credential.deleted audit event (the store owns the transaction, so a
// failed audit leaves the original metadata in place). Only an admin may delete;
// a non-admin receives ErrQueryCredentialForbidden and nothing is removed.
func (s *QueryCredentialService) Delete(ctx context.Context, actor AuthenticatedUser, targetID uint64, databaseName string) error {
	if !isAdmin(actor) {
		return ErrQueryCredentialForbidden
	}
	target, err := s.findTarget(ctx, targetID)
	if err != nil {
		return err
	}
	if err := validateConnectionSelector(target.ConnectionContext.Engine, databaseName); err != nil {
		return fmt.Errorf("%w: %v", ErrQueryCredentialValidation, err)
	}
	return s.store.DeleteCredentialMetadataWithAudit(ctx, target.ResourceID, databaseName, actor.ID, queryCredentialDeletedEvent, auditResultSuccess)
}

// validateConnectionSelector enforces the composite-identity addressing rule
// on credential operations (spec G1): a PostgreSQL target requires a non-empty
// database segment selecting the (resource, database) connection row; every
// other engine requires it absent/empty so the legacy (resource, ”) row is
// addressed and behavior is unchanged.
func validateConnectionSelector(engine, databaseName string) error {
	if isPGEngine(engine) {
		return model.ValidateConnectionName("database", databaseName)
	}
	if databaseName != "" {
		return fmt.Errorf("database is only valid for postgresql targets")
	}
	return nil
}

// findTarget locates a single query target by id, mirroring the execute path.
// A read error or missing target maps to ErrQueryTargetNotFound so writes fail
// closed rather than against an unresolved target.
func (s *QueryCredentialService) findTarget(ctx context.Context, targetID uint64) (model.QueryTarget, error) {
	targets, _, err := s.targets.ListQueryTargets(ctx, model.QueryTargetListQuery{TargetID: targetID})
	if err != nil {
		return model.QueryTarget{}, ErrQueryTargetNotFound
	}
	for _, t := range targets {
		if t.ResourceID == targetID {
			return t, nil
		}
	}
	return model.QueryTarget{}, ErrQueryTargetNotFound
}

func (s *QueryCredentialService) buildStatusWithSource(
	ctx context.Context,
	target model.QueryTarget,
	cred *model.QueryCredentialMetadata,
	runtime model.QueryCredentialRuntimeStatus,
) model.QueryCredentialStatusResponse {
	resp := buildCredentialStatusResponse(target, cred, runtime)
	if cred != nil && cred.CredentialRef != "" && runtime != model.QueryCredentialRuntimeInvalidRef {
		if inspector, ok := s.resolver.(QueryCredentialSecretSourceInspector); ok {
			resp.SecretSource = inspector.InspectSecretSource(ctx, cred.CredentialRef)
		}
	}
	return resp
}

// buildCredentialStatusResponse assembles the metadata-only status response. It
// surfaces the opaque ref, enabled flag, and policy when configured, and the
// runtime status + eligibility otherwise. It never carries a DSN, host, or port.
func buildCredentialStatusResponse(target model.QueryTarget, cred *model.QueryCredentialMetadata, runtime model.QueryCredentialRuntimeStatus) model.QueryCredentialStatusResponse {
	resp := model.QueryCredentialStatusResponse{
		ResourceID:    target.ResourceID,
		Engine:        target.ConnectionContext.Engine,
		RuntimeStatus: runtime,
		// Eligibility mirrors the execution gate, not just secret resolution: a
		// resolved PostgreSQL secret is reported honestly (secret_resolved) but the
		// target is not executable until the governed PG chain lands.
		ExecutionEligible: runtime.IsResolved() && isExecutableEngine(target.ConnectionContext.Engine),
		Message:           credentialRuntimeMessage(runtime),
	}
	if cred != nil {
		resp.Configured = true
		resp.Database = cred.DatabaseName
		resp.DefaultSchema = cred.DefaultSchema
		resp.CredentialRef = cred.CredentialRef
		resp.Enabled = cred.Enabled
		resp.EnvironmentPolicy = cred.EnvironmentPolicy
	} else {
		resp.EnvironmentPolicy = model.QueryEnvPolicyDisabled
	}
	return resp
}

// credentialRuntimeMessage maps a runtime status to a fixed, client-safe
// message. None of these strings echoes a DSN, host, port, or password.
func credentialRuntimeMessage(status model.QueryCredentialRuntimeStatus) string {
	switch status {
	case model.QueryCredentialRuntimeMissingMetadata:
		return "No read-only credential reference is configured."
	case model.QueryCredentialRuntimeInvalidRef:
		return "The configured credential reference is invalid."
	case model.QueryCredentialRuntimeDisabled:
		return "The read-only credential is disabled."
	case model.QueryCredentialRuntimePolicyBlocked:
		return "Environment policy blocks execution for this target."
	case model.QueryCredentialRuntimeSecretMissing:
		return "The server could not resolve the configured credential secret."
	case model.QueryCredentialRuntimeBindingMismatch:
		return "The resolved credential does not bind to this target."
	case model.QueryCredentialRuntimeSecretResolved:
		return "Read-only credential is configured and bound to this target."
	case model.QueryCredentialRuntimeUnsupportedTarget:
		return "This target engine is not supported for query execution."
	case model.QueryCredentialRuntimeIncompleteConnection:
		return "Target connection metadata is incomplete."
	default:
		return "Credential status is unavailable."
	}
}
