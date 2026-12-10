// Package service provides the in-memory active query registry and kill-query orchestration.
package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// ErrActiveQueryNotFound is returned when an active query ID does not exist
// or is not visible to the caller (404 isolation).
var ErrActiveQueryNotFound = errors.New("active query not found")

const auditEventQueryExecutionKilled = "query_execution.killed"

type activeQueryActorEmailKey struct{}
type activeQueryMachineNameKey struct{}

// WithActiveQueryActorEmail attaches the verified operator email to ctx so
// in-flight active query entries display it without altering execution identity.
func WithActiveQueryActorEmail(ctx context.Context, email string) context.Context {
	email = strings.TrimSpace(email)
	if email == "" {
		return ctx
	}
	return context.WithValue(ctx, activeQueryActorEmailKey{}, email)
}

// WithActiveQueryMachinePrincipalName attaches the verified machine principal
// name to ctx so in-flight machine query entries display it.
func WithActiveQueryMachinePrincipalName(ctx context.Context, name string) context.Context {
	name = strings.TrimSpace(name)
	if name == "" {
		return ctx
	}
	return context.WithValue(ctx, activeQueryMachineNameKey{}, name)
}

func activeQueryActorEmailFromContext(ctx context.Context) string {
	email, _ := ctx.Value(activeQueryActorEmailKey{}).(string)
	return email
}

func activeQueryMachineNameFromContext(ctx context.Context) string {
	name, _ := ctx.Value(activeQueryMachineNameKey{}).(string)
	return name
}

// ActiveQueryMeta describes one in-flight governed query at registration time.
// It intentionally excludes raw SQL text.
type ActiveQueryMeta struct {
	TargetResourceID          uint64
	TargetDisplayName         string
	Engine                    string
	Database                  string
	Schema                    *string
	ActorType                 model.ActiveQueryActorType
	ActorUserID               *uint64
	ActorEmail                *string
	ActorMachinePrincipalID   *uint64
	ActorMachinePrincipalName *string
	OwnerUserID               *uint64
	StartedAt                 time.Time
}

// ActiveQuerySnapshot is an immutable point-in-time copy of one active query entry.
type ActiveQuerySnapshot struct {
	ActiveID                  string
	TargetResourceID          uint64
	TargetDisplayName         string
	Engine                    string
	Database                  string
	Schema                    *string
	ActorType                 model.ActiveQueryActorType
	ActorUserID               *uint64
	ActorEmail                *string
	ActorMachinePrincipalID   *uint64
	ActorMachinePrincipalName *string
	OwnerUserID               *uint64
	StartedAt                 time.Time
	CancelRequested           bool
	KilledByUserID            uint64
	KilledAt                  time.Time
}

type activeQueryEntry struct {
	activeID                  string
	targetResourceID          uint64
	targetDisplayName         string
	engine                    string
	database                  string
	schema                    *string
	actorType                 model.ActiveQueryActorType
	actorUserID               *uint64
	actorEmail                *string
	actorMachinePrincipalID   *uint64
	actorMachinePrincipalName *string
	ownerUserID               *uint64
	startedAt                 time.Time
	cancelRequested           bool
	localCanceled             bool
	killedByUserID            uint64
	killedAt                  time.Time
	cancel                    context.CancelFunc
}

func (e *activeQueryEntry) snapshot() ActiveQuerySnapshot {
	return ActiveQuerySnapshot{
		ActiveID:                  e.activeID,
		TargetResourceID:          e.targetResourceID,
		TargetDisplayName:         e.targetDisplayName,
		Engine:                    e.engine,
		Database:                  e.database,
		Schema:                    cloneStringPtr(e.schema),
		ActorType:                 e.actorType,
		ActorUserID:               cloneUint64Ptr(e.actorUserID),
		ActorEmail:                cloneStringPtr(e.actorEmail),
		ActorMachinePrincipalID:   cloneUint64Ptr(e.actorMachinePrincipalID),
		ActorMachinePrincipalName: cloneStringPtr(e.actorMachinePrincipalName),
		OwnerUserID:               cloneUint64Ptr(e.ownerUserID),
		StartedAt:                 e.startedAt,
		CancelRequested:           e.cancelRequested,
		KilledByUserID:            e.killedByUserID,
		KilledAt:                  e.killedAt,
	}
}

// ActiveQueryRegistry tracks in-flight governed queries in memory and, when
// configured with an ActiveQueryLeaseStore, coordinates multi-replica
// visibility, liveness heartbeats, and cross-replica cancellation.
type ActiveQueryRegistry struct {
	mu                sync.Mutex
	entries           map[string]*activeQueryEntry
	leaseStore        ActiveQueryLeaseStore
	replicaID         string
	pollInterval      time.Duration
	heartbeatInterval time.Duration
	pruneInterval     time.Duration
	clock             func() time.Time
	loopCancel        context.CancelFunc
	loopDone          chan struct{}
	closeOnce         sync.Once
}

// NewActiveQueryRegistry constructs an empty in-memory active query registry.
func NewActiveQueryRegistry() *ActiveQueryRegistry {
	return &ActiveQueryRegistry{
		entries:           make(map[string]*activeQueryEntry),
		pollInterval:      activeQueryPollInterval,
		heartbeatInterval: activeQueryHeartbeatInterval,
		pruneInterval:     activeQueryPruneInterval,
		clock:             time.Now,
	}
}

func (r *ActiveQueryRegistry) nowUTC() time.Time {
	if r != nil && r.clock != nil {
		return r.clock().UTC()
	}
	return time.Now().UTC()
}

// Register records one in-flight query and returns its generated activeId plus
// an idempotent unregister callback.
func (r *ActiveQueryRegistry) Register(meta ActiveQueryMeta, cancel context.CancelFunc) (string, func()) {
	nowUTC := r.nowUTC()
	startedAt := meta.StartedAt.UTC()
	if startedAt.IsZero() {
		startedAt = nowUTC
	}
	heartbeatAt := nowUTC
	if startedAt.After(heartbeatAt) {
		heartbeatAt = startedAt
	}

	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[string]*activeQueryEntry)
	}
	activeID := generateActiveQueryID()
	for _, exists := r.entries[activeID]; exists; _, exists = r.entries[activeID] {
		activeID = generateActiveQueryID()
	}
	entry := &activeQueryEntry{
		activeID:                  activeID,
		targetResourceID:          meta.TargetResourceID,
		targetDisplayName:         meta.TargetDisplayName,
		engine:                    meta.Engine,
		database:                  meta.Database,
		schema:                    cloneNonEmptyStringPtr(meta.Schema),
		actorType:                 meta.ActorType,
		actorUserID:               clonePositiveUint64Ptr(meta.ActorUserID),
		actorEmail:                cloneNonEmptyStringPtr(meta.ActorEmail),
		actorMachinePrincipalID:   clonePositiveUint64Ptr(meta.ActorMachinePrincipalID),
		actorMachinePrincipalName: cloneNonEmptyStringPtr(meta.ActorMachinePrincipalName),
		ownerUserID:               clonePositiveUint64Ptr(meta.OwnerUserID),
		startedAt:                 startedAt,
		cancel:                    cancel,
	}
	r.entries[activeID] = entry
	store := r.leaseStore
	repID := r.replicaID
	var lease ActiveQueryLease
	if store != nil {
		lease = buildActiveQueryLease(entry, repID, heartbeatAt)
	}
	r.mu.Unlock()

	if store != nil {
		upsertActiveQueryLease(store, lease)
	}

	var once sync.Once
	unregister := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.entries, activeID)
			delStore := r.leaseStore
			r.mu.Unlock()
			if delStore != nil {
				deleteActiveQueryLease(delStore, activeID)
			}
		})
	}
	return activeID, unregister
}

// List returns active queries visible to caller ordered by longest-running
// first (StartedAt ascending, tie-broken by ActiveID ascending).
func (r *ActiveQueryRegistry) List(caller AuthenticatedUser, now time.Time) []model.ActiveQueryItem {
	return r.ListContext(context.Background(), caller, now)
}

// ListContext returns active queries visible to caller across local and live
// multi-replica leases, deduplicated by ActiveID and ordered by StartedAt ascending.
func (r *ActiveQueryRegistry) ListContext(ctx context.Context, caller AuthenticatedUser, now time.Time) []model.ActiveQueryItem {
	nowUTC := now.UTC()
	byID := make(map[string]model.ActiveQueryItem)

	r.mu.Lock()
	store := r.leaseStore
	for _, entry := range r.entries {
		if !canAccessActiveQuery(caller, entry) {
			continue
		}
		elapsedMs := nowUTC.Sub(entry.startedAt).Milliseconds()
		if elapsedMs < 0 {
			elapsedMs = 0
		}
		byID[entry.activeID] = model.ActiveQueryItem{
			ActiveID:                  entry.activeID,
			TargetResourceID:          entry.targetResourceID,
			TargetDisplayName:         entry.targetDisplayName,
			Engine:                    entry.engine,
			Database:                  entry.database,
			Schema:                    cloneStringPtr(entry.schema),
			ActorType:                 entry.actorType,
			ActorUserID:               cloneUint64Ptr(entry.actorUserID),
			ActorEmail:                cloneStringPtr(entry.actorEmail),
			ActorMachinePrincipalID:   cloneUint64Ptr(entry.actorMachinePrincipalID),
			ActorMachinePrincipalName: cloneStringPtr(entry.actorMachinePrincipalName),
			OwnerUserID:               cloneUint64Ptr(entry.ownerUserID),
			StartedAt:                 entry.startedAt,
			ElapsedMs:                 elapsedMs,
			CancelRequested:           entry.cancelRequested,
			CanKill:                   true,
		}
	}
	r.mu.Unlock()

	if store != nil {
		mergeRemoteActiveQueryLeases(ctx, store, caller, nowUTC, byID)
	}

	items := make([]model.ActiveQueryItem, 0, len(byID))
	for _, item := range byID {
		items = append(items, item)
	}
	slices.SortFunc(items, func(a, b model.ActiveQueryItem) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ActiveID, b.ActiveID)
	})
	return items
}

// Kill requests cancellation of activeID if it exists and is accessible to
// caller. Foreign or unknown IDs both return (zero, false, false) for 404
// isolation.
func (r *ActiveQueryRegistry) Kill(caller AuthenticatedUser, activeID string, now time.Time) (ActiveQuerySnapshot, bool, bool) {
	return r.KillContext(context.Background(), caller, activeID, now)
}

// KillContext requests cancellation of activeID on the local replica and/or
// via the shared multi-replica lease store. Foreign or unknown IDs both return
// (zero, false, false) for 404 isolation. Only the first kill call records
// winning kill metadata and returns firstCancel=true; subsequent calls before
// unregister return (snap, false, true) idempotently.
func (r *ActiveQueryRegistry) KillContext(ctx context.Context, caller AuthenticatedUser, activeID string, now time.Time) (ActiveQuerySnapshot, bool, bool) {
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		nowUTC = time.Now().UTC()
	}

	r.mu.Lock()
	store := r.leaseStore
	entry, localFound := r.entries[activeID]
	if localFound {
		if !canAccessActiveQuery(caller, entry) {
			r.mu.Unlock()
			return ActiveQuerySnapshot{}, false, false
		}
		if store == nil {
			firstCancel := !entry.cancelRequested
			var cancel context.CancelFunc
			if firstCancel {
				entry.cancelRequested = true
				entry.killedByUserID = caller.ID
				entry.killedAt = nowUTC
				if !entry.localCanceled {
					entry.localCanceled = true
					cancel = entry.cancel
				}
			}
			snap := entry.snapshot()
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			return snap, firstCancel, true
		}
	}
	r.mu.Unlock()

	if store == nil {
		return ActiveQuerySnapshot{}, false, false
	}
	if localFound {
		return r.killLocalWithLeaseStore(ctx, store, caller, activeID, nowUTC)
	}
	return killRemoteActiveQueryLease(ctx, store, caller, activeID, nowUTC)
}

func canAccessActiveQuery(caller AuthenticatedUser, entry *activeQueryEntry) bool {
	return canAccessActiveQueryOwner(caller, entry.actorUserID, entry.ownerUserID)
}

func canAccessActiveQueryOwner(caller AuthenticatedUser, actorUserID, ownerUserID *uint64) bool {
	if caller.Role == "admin" {
		return true
	}
	if caller.ID == 0 {
		return false
	}
	if actorUserID != nil && *actorUserID == caller.ID {
		return true
	}
	return ownerUserID != nil && *ownerUserID == caller.ID
}

func generateActiveQueryID() string {
	var raw [model.ActiveQueryIDHexLen / 2]byte
	_, _ = rand.Read(raw[:])
	return model.ActiveQueryIDPrefix + hex.EncodeToString(raw[:])
}

func cloneStringPtr(src *string) *string {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func cloneNonEmptyStringPtr(src *string) *string {
	if src == nil || *src == "" {
		return nil
	}
	v := *src
	return &v
}

func cloneUint64Ptr(src *uint64) *uint64 {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func clonePositiveUint64Ptr(src *uint64) *uint64 {
	if src == nil || *src == 0 {
		return nil
	}
	v := *src
	return &v
}

// queryAuditChangesWriter is an optional extension of QueryExecutionRepository
// for audit-only events that attach structured server-owned AuditChange items.
type queryAuditChangesWriter interface {
	InsertAuditEventWithChanges(ctx context.Context, actorUserID uint64, targetResourceID uint64, eventType string, result string, changes []model.AuditChange) error
}

// WithActiveQueryLeaseStore enables multi-replica active query lease
// synchronization and cross-replica cancellation on the service's registry.
func (s *QueryExecutionService) WithActiveQueryLeaseStore(store ActiveQueryLeaseStore, replicaID string) *QueryExecutionService {
	if s == nil || s.activeQueries == nil || store == nil {
		return s
	}
	s.activeQueries.WithLeaseStore(store, replicaID)
	return s
}

// ActiveQueryRegistry returns the service's active query registry for lifecycle
// management (e.g. shutting down its lease loop on graceful exit).
func (s *QueryExecutionService) ActiveQueryRegistry() *ActiveQueryRegistry {
	if s == nil {
		return nil
	}
	return s.activeQueries
}

// ListActiveQueries returns live in-flight governed queries visible to caller.
func (s *QueryExecutionService) ListActiveQueries(ctx context.Context, caller AuthenticatedUser) ([]model.ActiveQueryItem, error) {
	if caller.ID == 0 {
		return nil, fmt.Errorf("%w: invalid actor identity", ErrQueryValidationFailed)
	}
	if s.activeQueries == nil {
		return []model.ActiveQueryItem{}, nil
	}
	now := time.Now().UTC()
	if s.clock != nil {
		now = s.clock.Now().UTC()
	}
	items := s.activeQueries.ListContext(ctx, caller, now)
	if scope, ok := model.AccessScopeFromContext(ctx); ok && !scope.Unrestricted && s.access != nil && len(items) > 0 {
		allowedTargets := make(map[uint64]bool, len(items))
		filtered := items[:0]
		for _, item := range items {
			okTarget, seen := allowedTargets[item.TargetResourceID]
			if !seen {
				_, err := s.access.findTarget(ctx, item.TargetResourceID)
				okTarget = err == nil
				allowedTargets[item.TargetResourceID] = okTarget
			}
			if okTarget {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	return items, nil
}

// KillActiveQuery cancels an accessible in-flight query and records a
// query_execution.killed audit event without raw SQL text.
func (s *QueryExecutionService) KillActiveQuery(ctx context.Context, caller AuthenticatedUser, activeID string, reason string) (model.KillActiveQueryResult, error) {
	if caller.ID == 0 {
		return model.KillActiveQueryResult{}, fmt.Errorf("%w: invalid actor identity", ErrQueryValidationFailed)
	}
	if !model.IsValidActiveQueryID(activeID) {
		return model.KillActiveQueryResult{}, fmt.Errorf("%w: invalid activeId", ErrQueryValidationFailed)
	}
	normalizedReason, err := model.NormalizeKillReason(reason)
	if err != nil {
		return model.KillActiveQueryResult{}, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	if s.activeQueries == nil {
		return model.KillActiveQueryResult{}, ErrActiveQueryNotFound
	}
	killedAt := time.Now().UTC()
	if s.clock != nil {
		killedAt = s.clock.Now().UTC()
	}
	if scope, ok := model.AccessScopeFromContext(ctx); ok && !scope.Unrestricted && s.access != nil {
		var matchedTarget uint64
		for _, item := range s.activeQueries.ListContext(ctx, caller, killedAt) {
			if item.ActiveID == activeID {
				matchedTarget = item.TargetResourceID
				break
			}
		}
		if matchedTarget == 0 {
			return model.KillActiveQueryResult{}, ErrActiveQueryNotFound
		}
		if _, err := s.access.findTarget(ctx, matchedTarget); err != nil {
			return model.KillActiveQueryResult{}, ErrActiveQueryNotFound
		}
	}
	snap, firstCancel, ok := s.activeQueries.KillContext(ctx, caller, activeID, killedAt)
	if !ok {
		return model.KillActiveQueryResult{}, ErrActiveQueryNotFound
	}
	if firstCancel {
		s.recordActiveQueryKilledAudit(ctx, caller, snap, normalizedReason)
		if s.webhooks != nil {
			targetID := snap.TargetResourceID
			actorID := caller.ID
			s.webhooks.Emit(model.GovernanceWebhookEvent{
				EventType:        model.WebhookEventQueryKilled,
				OccurredAt:       killedAt,
				ActorUserID:      &actorID,
				TargetResourceID: &targetID,
				Summary: map[string]any{
					"activeId":  snap.ActiveID,
					"engine":    snap.Engine,
					"database":  snap.Database,
					"actorType": string(snap.ActorType),
				},
			})
		}
	}
	return model.KillActiveQueryResult{
		ActiveID:       snap.ActiveID,
		Status:         model.ActiveQueryKillStatusCancelRequested,
		KilledByUserID: snap.KilledByUserID,
		KilledAt:       snap.KilledAt,
	}, nil
}

func (s *QueryExecutionService) recordActiveQueryKilledAudit(ctx context.Context, caller AuthenticatedUser, snap ActiveQuerySnapshot, reason string) {
	if s.executions == nil {
		return
	}
	changes := []model.AuditChange{
		{Field: "activeId", Operation: model.AuditChangeAdd, After: snap.ActiveID},
		{Field: "engine", Operation: model.AuditChangeAdd, After: snap.Engine},
		{Field: "database", Operation: model.AuditChangeAdd, After: snap.Database},
		{Field: "actorType", Operation: model.AuditChangeAdd, After: string(snap.ActorType)},
	}
	if snap.OwnerUserID != nil {
		changes = append(changes, model.AuditChange{Field: "ownerUserId", Operation: model.AuditChangeAdd, After: *snap.OwnerUserID})
	}
	if reason != "" {
		changes = append(changes, model.AuditChange{Field: "reason", Operation: model.AuditChangeAdd, After: reason})
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	if writer, ok := s.executions.(queryAuditChangesWriter); ok {
		_ = writer.InsertAuditEventWithChanges(auditCtx, caller.ID, snap.TargetResourceID, auditEventQueryExecutionKilled, model.ActiveQueryKillStatusCancelRequested, changes)
		return
	}
	_ = s.executions.InsertAuditEvent(auditCtx, caller.ID, snap.TargetResourceID, auditEventQueryExecutionKilled, model.ActiveQueryKillStatusCancelRequested)
}

func (s *QueryExecutionService) registerActiveQuery(
	ctx context.Context,
	target model.QueryTarget,
	identity model.QueryExecutionIdentity,
	database, schema string,
	cancel context.CancelFunc,
) func() {
	if s == nil || s.activeQueries == nil {
		return func() {}
	}
	now := time.Now().UTC()
	if s.clock != nil {
		now = s.clock.Now().UTC()
	}
	meta := buildActiveQueryMeta(ctx, target, identity, database, schema, now)
	_, unregister := s.activeQueries.Register(meta, cancel)
	return unregister
}

func (s *QueryExecutionService) trackActiveQuery(
	ctx context.Context,
	target model.QueryTarget,
	identity model.QueryExecutionIdentity,
	database, schema string,
) (context.Context, func()) {
	execCtx, execCancel := context.WithCancel(ctx)
	unregister := s.registerActiveQuery(ctx, target, identity, database, schema, execCancel)
	return execCtx, func() {
		unregister()
		execCancel()
	}
}

func buildActiveQueryMeta(
	ctx context.Context,
	target model.QueryTarget,
	identity model.QueryExecutionIdentity,
	database, schema string,
	startedAt time.Time,
) ActiveQueryMeta {
	displayName := target.DisplayName
	if displayName == "" {
		displayName = target.ResourceName
	}
	meta := ActiveQueryMeta{
		TargetResourceID:  target.ResourceID,
		TargetDisplayName: displayName,
		Engine:            target.ConnectionContext.Engine,
		Database:          database,
		StartedAt:         startedAt.UTC(),
	}
	if schema != "" {
		s := schema
		meta.Schema = &s
	}
	if identity.Kind == model.QueryExecutionActorMachine {
		meta.ActorType = model.ActiveQueryActorMachine
		if identity.ID > 0 {
			id := identity.ID
			meta.ActorMachinePrincipalID = &id
		}
		if name := activeQueryMachineNameFromContext(ctx); name != "" {
			meta.ActorMachinePrincipalName = &name
		}
		if identity.PersonalOwnerID > 0 {
			ownerID := identity.PersonalOwnerID
			meta.OwnerUserID = &ownerID
		}
		return meta
	}
	meta.ActorType = model.ActiveQueryActorOperator
	if identity.ID > 0 {
		id := identity.ID
		ownerID := identity.ID
		meta.ActorUserID = &id
		meta.OwnerUserID = &ownerID
	}
	if email := activeQueryActorEmailFromContext(ctx); email != "" {
		meta.ActorEmail = &email
	}
	return meta
}

func mysqlDatabaseName(dsn string) string {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return ""
	}
	return cfg.DBName
}
