// Package service provides the in-memory active query registry and kill-query orchestration.
package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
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

const (
	auditEventQueryExecutionKilled = "query_execution.killed"

	activeQueryLeaseTTL          = 30 * time.Second
	activeQueryLeasePruneTTL     = 60 * time.Second
	activeQueryPollInterval      = 200 * time.Millisecond
	activeQueryHeartbeatInterval = 5 * time.Second
	activeQueryPruneInterval     = 30 * time.Second
	activeQueryLeaseOpTimeout    = 2 * time.Second
)

// ActiveQueryLease represents one shared multi-replica in-flight query lease
// stored in MySQL so active-query visibility and kill signals work across replicas.
type ActiveQueryLease struct {
	ActiveID                  string
	ReplicaID                 string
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
	HeartbeatAt               time.Time
	CancelRequestedAt         *time.Time
	KilledByUserID            *uint64
}

// ActiveQueryCancelSignal notifies an owning replica that another replica
// requested cancellation for ActiveID.
type ActiveQueryCancelSignal struct {
	ActiveID          string
	KilledByUserID    uint64
	CancelRequestedAt time.Time
}

// ActiveQueryCancelOutcome reports the atomic result of RequestCancel.
type ActiveQueryCancelOutcome struct {
	Found          bool
	FirstCancel    bool
	KilledByUserID uint64
	KilledAt       time.Time
}

// ActiveQueryLeaseStore is the consumer-owned persistence interface backing
// multi-replica active query visibility, heartbeats, and cross-replica kill.
type ActiveQueryLeaseStore interface {
	UpsertLease(ctx context.Context, lease ActiveQueryLease) error
	DeleteLease(ctx context.Context, activeID string) error
	HeartbeatLeases(ctx context.Context, replicaID string, activeIDs []string, now time.Time) error
	ListLiveLeases(ctx context.Context, cutoff time.Time) ([]ActiveQueryLease, error)
	GetLiveLease(ctx context.Context, activeID string, cutoff time.Time) (*ActiveQueryLease, error)
	RequestCancel(ctx context.Context, activeID string, killedByUserID uint64, now time.Time) (ActiveQueryCancelOutcome, error)
	ListCancelRequestedForReplica(ctx context.Context, replicaID string) ([]ActiveQueryCancelSignal, error)
	PruneExpiredLeases(ctx context.Context, cutoff time.Time) error
}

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

// WithLeaseStore attaches a shared multi-replica lease store and starts the
// background cancel-poll / heartbeat / prune loop. Passing a nil store keeps
// the registry strictly in-memory with no background goroutine.
func (r *ActiveQueryRegistry) WithLeaseStore(store ActiveQueryLeaseStore, replicaID string) *ActiveQueryRegistry {
	if r == nil || store == nil {
		return r
	}
	repID := strings.TrimSpace(replicaID)
	if repID == "" {
		repID = generateReplicaID()
	}
	if len(repID) > 64 {
		repID = repID[:64]
	}

	r.mu.Lock()
	alreadyRunning := r.loopCancel != nil
	r.leaseStore = store
	r.replicaID = repID
	if r.pollInterval <= 0 {
		r.pollInterval = activeQueryPollInterval
	}
	if r.heartbeatInterval <= 0 {
		r.heartbeatInterval = activeQueryHeartbeatInterval
	}
	if r.pruneInterval <= 0 {
		r.pruneInterval = activeQueryPruneInterval
	}
	if r.clock == nil {
		r.clock = time.Now
	}
	var loopCtx context.Context
	if !alreadyRunning {
		loopCtx, r.loopCancel = context.WithCancel(context.Background())
		r.loopDone = make(chan struct{})
	}
	r.mu.Unlock()

	if !alreadyRunning {
		go r.runLeaseLoop(loopCtx, r.loopDone)
	}
	return r
}

// Close stops the background lease heartbeat/cancel-poll goroutine cleanly.
// It is idempotent and safe when no lease store is configured.
func (r *ActiveQueryRegistry) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		cancel := r.loopCancel
		done := r.loopDone
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
	})
}

func (r *ActiveQueryRegistry) nowUTC() time.Time {
	if r != nil && r.clock != nil {
		return r.clock().UTC()
	}
	return time.Now().UTC()
}

func (r *ActiveQueryRegistry) runLeaseLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	r.mu.Lock()
	pollInt := r.pollInterval
	hbInt := r.heartbeatInterval
	pruneInt := r.pruneInterval
	r.mu.Unlock()

	pollTicker := time.NewTicker(pollInt)
	defer pollTicker.Stop()
	hbTicker := time.NewTicker(hbInt)
	defer hbTicker.Stop()
	pruneTicker := time.NewTicker(pruneInt)
	defer pruneTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			if r.pollRemoteCancels(ctx) {
				return
			}
		case <-hbTicker.C:
			if r.refreshHeartbeats(ctx) {
				return
			}
		case <-pruneTicker.C:
			if r.pruneExpired(ctx) {
				return
			}
		}
	}
}

func isClosedLeaseDBError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sql.ErrConnDone) || strings.Contains(err.Error(), "database is closed")
}

func (r *ActiveQueryRegistry) pollRemoteCancels(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	repID := r.replicaID
	hasLocal := len(r.entries) > 0
	r.mu.Unlock()
	if store == nil || !hasLocal {
		return false
	}

	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	signals, err := store.ListCancelRequestedForReplica(opCtx, repID)
	if err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease cancel poll failed: %v", err)
		}
		return false
	}
	if len(signals) == 0 {
		return false
	}

	var toCancel []context.CancelFunc
	r.mu.Lock()
	for _, sig := range signals {
		entry, ok := r.entries[sig.ActiveID]
		if !ok {
			continue
		}
		if !entry.cancelRequested {
			entry.cancelRequested = true
			entry.killedByUserID = sig.KilledByUserID
			entry.killedAt = sig.CancelRequestedAt.UTC()
		}
		if !entry.localCanceled && entry.cancel != nil {
			entry.localCanceled = true
			toCancel = append(toCancel, entry.cancel)
		}
	}
	r.mu.Unlock()

	for _, fn := range toCancel {
		fn()
	}
	return false
}

func (r *ActiveQueryRegistry) refreshHeartbeats(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	repID := r.replicaID
	if store == nil || len(r.entries) == 0 {
		r.mu.Unlock()
		return false
	}
	activeIDs := make([]string, 0, len(r.entries))
	for id := range r.entries {
		activeIDs = append(activeIDs, id)
	}
	r.mu.Unlock()

	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	if err := store.HeartbeatLeases(opCtx, repID, activeIDs, r.nowUTC()); err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease heartbeat failed: %v", err)
		}
	}
	return false
}

func (r *ActiveQueryRegistry) pruneExpired(parentCtx context.Context) bool {
	r.mu.Lock()
	store := r.leaseStore
	r.mu.Unlock()
	if store == nil {
		return false
	}
	opCtx, cancel := context.WithTimeout(parentCtx, activeQueryLeaseOpTimeout)
	defer cancel()
	if err := store.PruneExpiredLeases(opCtx, r.nowUTC().Add(-activeQueryLeasePruneTTL)); err != nil {
		if isClosedLeaseDBError(err) {
			return true
		}
		if parentCtx.Err() == nil {
			log.Printf("active query lease prune failed: %v", err)
		}
	}
	return false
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
		lease = ActiveQueryLease{
			ActiveID:                  entry.activeID,
			ReplicaID:                 repID,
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
			HeartbeatAt:               heartbeatAt,
		}
	}
	r.mu.Unlock()

	if store != nil {
		opCtx, opCancel := context.WithTimeout(context.Background(), activeQueryLeaseOpTimeout)
		if err := store.UpsertLease(opCtx, lease); err != nil {
			log.Printf("active query lease upsert failed: %v", err)
		}
		opCancel()
	}

	var once sync.Once
	unregister := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.entries, activeID)
			delStore := r.leaseStore
			r.mu.Unlock()
			if delStore != nil {
				opCtx, opCancel := context.WithTimeout(context.Background(), activeQueryLeaseOpTimeout)
				if err := delStore.DeleteLease(opCtx, activeID); err != nil {
					log.Printf("active query lease delete failed: %v", err)
				}
				opCancel()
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
		opCtx, opCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
		leases, err := store.ListLiveLeases(opCtx, nowUTC.Add(-activeQueryLeaseTTL))
		opCancel()
		if err != nil {
			log.Printf("active query lease list failed: %v", err)
		} else {
			for _, lease := range leases {
				if !canAccessActiveQueryLease(caller, lease) {
					continue
				}
				if existing, dup := byID[lease.ActiveID]; dup {
					if lease.CancelRequestedAt != nil {
						existing.CancelRequested = true
						byID[lease.ActiveID] = existing
					}
					continue
				}
				elapsedMs := nowUTC.Sub(lease.StartedAt).Milliseconds()
				if elapsedMs < 0 {
					elapsedMs = 0
				}
				byID[lease.ActiveID] = model.ActiveQueryItem{
					ActiveID:                  lease.ActiveID,
					TargetResourceID:          lease.TargetResourceID,
					TargetDisplayName:         lease.TargetDisplayName,
					Engine:                    lease.Engine,
					Database:                  lease.Database,
					Schema:                    cloneStringPtr(lease.Schema),
					ActorType:                 lease.ActorType,
					ActorUserID:               cloneUint64Ptr(lease.ActorUserID),
					ActorEmail:                cloneStringPtr(lease.ActorEmail),
					ActorMachinePrincipalID:   cloneUint64Ptr(lease.ActorMachinePrincipalID),
					ActorMachinePrincipalName: cloneStringPtr(lease.ActorMachinePrincipalName),
					OwnerUserID:               cloneUint64Ptr(lease.OwnerUserID),
					StartedAt:                 lease.StartedAt,
					ElapsedMs:                 elapsedMs,
					CancelRequested:           lease.CancelRequestedAt != nil,
					CanKill:                   true,
				}
			}
		}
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
		// Record cancellation in DB first (best-effort fail-open), then trigger local cancel immediately.
		opCtx, opCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
		outcome, err := store.RequestCancel(opCtx, activeID, caller.ID, nowUTC)
		opCancel()

		r.mu.Lock()
		entry, stillLocal := r.entries[activeID]
		if !stillLocal {
			r.mu.Unlock()
			return ActiveQuerySnapshot{}, false, false
		}
		var firstCancel bool
		if err == nil && outcome.Found {
			firstCancel = outcome.FirstCancel
			entry.cancelRequested = true
			entry.killedByUserID = outcome.KilledByUserID
			entry.killedAt = outcome.KilledAt.UTC()
		} else {
			if err != nil {
				log.Printf("active query lease request-cancel failed: %v", err)
			}
			firstCancel = !entry.cancelRequested
			if firstCancel {
				entry.cancelRequested = true
				entry.killedByUserID = caller.ID
				entry.killedAt = nowUTC
			}
		}
		var cancel context.CancelFunc
		if !entry.localCanceled && entry.cancel != nil {
			entry.localCanceled = true
			cancel = entry.cancel
		}
		snap := entry.snapshot()
		r.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		return snap, firstCancel, true
	}

	// Remote replica path: look up live lease, enforce visibility, and request cancel in DB.
	lookupCtx, lookupCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	lease, err := store.GetLiveLease(lookupCtx, activeID, nowUTC.Add(-activeQueryLeaseTTL))
	lookupCancel()
	if err != nil {
		log.Printf("active query lease lookup failed: %v", err)
		return ActiveQuerySnapshot{}, false, false
	}
	if lease == nil || !canAccessActiveQueryLease(caller, *lease) {
		return ActiveQuerySnapshot{}, false, false
	}

	reqCtx, reqCancel := context.WithTimeout(ctx, activeQueryLeaseOpTimeout)
	outcome, err := store.RequestCancel(reqCtx, activeID, caller.ID, nowUTC)
	reqCancel()
	if err != nil {
		log.Printf("active query lease remote request-cancel failed: %v", err)
		return ActiveQuerySnapshot{}, false, false
	}
	if !outcome.Found {
		return ActiveQuerySnapshot{}, false, false
	}

	snap := ActiveQuerySnapshot{
		ActiveID:                  lease.ActiveID,
		TargetResourceID:          lease.TargetResourceID,
		TargetDisplayName:         lease.TargetDisplayName,
		Engine:                    lease.Engine,
		Database:                  lease.Database,
		Schema:                    cloneStringPtr(lease.Schema),
		ActorType:                 lease.ActorType,
		ActorUserID:               cloneUint64Ptr(lease.ActorUserID),
		ActorEmail:                cloneStringPtr(lease.ActorEmail),
		ActorMachinePrincipalID:   cloneUint64Ptr(lease.ActorMachinePrincipalID),
		ActorMachinePrincipalName: cloneStringPtr(lease.ActorMachinePrincipalName),
		OwnerUserID:               cloneUint64Ptr(lease.OwnerUserID),
		StartedAt:                 lease.StartedAt,
		CancelRequested:           true,
		KilledByUserID:            outcome.KilledByUserID,
		KilledAt:                  outcome.KilledAt.UTC(),
	}
	return snap, outcome.FirstCancel, true
}

func canAccessActiveQuery(caller AuthenticatedUser, entry *activeQueryEntry) bool {
	return canAccessActiveQueryOwner(caller, entry.actorUserID, entry.ownerUserID)
}

func canAccessActiveQueryLease(caller AuthenticatedUser, lease ActiveQueryLease) bool {
	return canAccessActiveQueryOwner(caller, lease.ActorUserID, lease.OwnerUserID)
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

func generateReplicaID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return "rep_" + hex.EncodeToString(raw[:])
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
	return s.activeQueries.ListContext(ctx, caller, now), nil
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
